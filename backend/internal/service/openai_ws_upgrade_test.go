//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const wsUpgradeRequired = `{"error":{"message":"Large context request (491 KB >= 128 KB) requires Responses WebSocket v2 incremental mode."}}`

// wsUpgradeProvider refuses HTTP bodies of httpLimit bytes and more, and serves
// WebSocket turns through onTurn.
type wsUpgradeProvider struct {
	*httptest.Server
	httpLimit   int
	wsStatus    int                // non-zero: refuse the handshake
	closeWith   coderws.StatusCode // non-zero: close with this status instead of answering
	closeReason string
	onTurn      func(turn int, frame []byte, send func(string)) (keepOpen bool)

	mu     sync.Mutex
	https  int
	dials  int // accepted handshakes
	asked  int // all handshakes
	frames [][]byte
	conns  []int // connection index of each frame
	header http.Header
}

func newWSUpgradeProvider(t *testing.T) *wsUpgradeProvider {
	p := &wsUpgradeProvider{httpLimit: 200}
	p.onTurn = func(turn int, _ []byte, send func(string)) bool {
		sendWSUpgradeAnswer(turn, send)
		return true
	}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			p.mu.Lock()
			p.https++
			p.mu.Unlock()
			if len(body) >= p.httpLimit {
				w.WriteHeader(http.StatusUpgradeRequired)
				_, _ = io.WriteString(w, wsUpgradeRequired)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_http\",\"usage\":{\"input_tokens\":3,\"output_tokens\":1}}}\n\n")
			return
		}
		p.mu.Lock()
		p.asked++
		p.mu.Unlock()
		if p.wsStatus != 0 {
			http.Error(w, "no websocket here", p.wsStatus)
			return
		}
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(-1)
		p.mu.Lock()
		p.dials++
		index := p.dials
		p.header = r.Header.Clone()
		p.mu.Unlock()
		for {
			_, frame, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			p.mu.Lock()
			p.frames, p.conns = append(p.frames, frame), append(p.conns, index)
			turn := len(p.frames)
			p.mu.Unlock()
			if p.closeWith != 0 {
				_ = conn.Close(p.closeWith, p.closeReason)
				return
			}
			if !p.onTurn(turn, frame, func(event string) { _ = conn.Write(r.Context(), coderws.MessageText, []byte(event)) }) {
				return
			}
		}
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *wsUpgradeProvider) received() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]byte(nil), p.frames...)
}

func sendWSUpgradeAnswer(turn int, send func(string)) {
	send(`{"type":"codex.rate_limits","rate_limits":{}}`)
	send(fmt.Sprintf(`{"type":"response.created","response":{"id":"resp_%d"}}`, turn))
	send(fmt.Sprintf(`{"type":"response.output_text.delta","delta":"answer %d"}`, turn))
	send(fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_%d","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"answer %d","annotations":[],"logprobs":[]}]}}`, turn, turn))
	send(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer %d"}]}],"usage":{"input_tokens":%d,"output_tokens":7,"input_tokens_details":{"cached_tokens":40}}}}`, turn, turn, 100*turn))
}

type directUpstream struct{ HTTPUpstream }

func (directUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return http.DefaultClient.Do(req)
}

func newWSUpgradeService() *OpenAIGatewayService {
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	return &OpenAIGatewayService{cfg: cfg, httpUpstream: directUpstream{}}
}

func (p *wsUpgradeProvider) account(extra map[string]any) *Account {
	return &Account{ID: 7, Name: "ws", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true,
		Concurrency: 5, RateMultiplier: f64p(1), Credentials: map[string]any{"api_key": "sk-test", "base_url": p.URL}, Extra: extra}
}

func wsUpgradeBody(session string, stream bool, items ...string) []byte {
	return []byte(fmt.Sprintf(`{"model":"gpt-6.3-astra","stream":%v,"store":false,"instructions":"%s","prompt_cache_key":%q,"client_metadata":{"n":"%d"},"input":[%s]}`,
		stream, strings.Repeat("x", 200), session, time.Now().UnixNano(), strings.Join(items, ",")))
}

func wsUpgradeUser(text string) string {
	return fmt.Sprintf(`{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}`, text)
}

// What a client sends back for an answer: no server id, no status, no empties.
func wsUpgradeEcho(turn int) string {
	return fmt.Sprintf(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer %d"}]}`, turn)
}

func wsUpgradeForward(t *testing.T, svc *OpenAIGatewayService, account *Account, body []byte) (*OpenAIForwardResult, *httptest.ResponseRecorder, error) {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set("api_key", &APIKey{ID: 103, UserID: 203})
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.180.0")
	c.Request.Header.Set("Content-Type", "application/json")
	result, err := svc.Forward(context.Background(), c, account, body)
	return result, rec, err
}

func TestOpenAIWSUpgradeAfter426SendsIncrementsAndMetersEveryTurn(t *testing.T) {
	p := newWSUpgradeProvider(t)
	svc, account := newWSUpgradeService(), p.account(nil)
	history := []string{wsUpgradeUser("one")}
	seen := map[string]bool{}
	for turn := 1; turn <= 3; turn++ {
		result, rec, err := wsUpgradeForward(t, svc, account, wsUpgradeBody("s", true, history...))
		require.NoError(t, err)
		require.Equal(t, 100*turn, result.Usage.InputTokens, "usage is the provider's full context, not the increment")
		require.Equal(t, 40, result.Usage.CacheReadInputTokens)
		require.Equal(t, 7, result.Usage.OutputTokens)
		require.NotNil(t, result.FirstTokenMs)
		require.False(t, seen[result.RequestID], "usage identity must be unique per turn")
		seen[result.RequestID] = true
		require.Contains(t, rec.Body.String(), fmt.Sprintf("answer %d", turn))
		require.Contains(t, rec.Body.String(), "response.completed")
		require.NotContains(t, rec.Body.String(), "codex.rate_limits")
		history = append(history, wsUpgradeEcho(turn), wsUpgradeUser(fmt.Sprintf("next %d", turn)))
	}
	require.Equal(t, 1, p.https, "one refused probe, then the size is known")
	require.Equal(t, []int{1, 1, 1}, p.conns)
	require.Equal(t, "Bearer sk-test", p.header.Get("Authorization"))
	require.Equal(t, openAIWSBetaV2Value, p.header.Get("OpenAI-Beta"))
	require.False(t, gjson.GetBytes(p.frames[0], "previous_response_id").Exists())
	for i, frame := range p.frames {
		require.Equal(t, "response.create", gjson.GetBytes(frame, "type").String())
		require.Equal(t, int64(1), gjson.GetBytes(frame, "input.#").Int())
		require.Len(t, gjson.GetBytes(frame, "instructions").String(), 200)
		if i > 0 {
			require.Equal(t, fmt.Sprintf("resp_%d", i), gjson.GetBytes(frame, "previous_response_id").String())
			require.Equal(t, fmt.Sprintf("next %d", i), gjson.GetBytes(frame, "input.0.content.0.text").String())
		}
	}
}

func TestOpenAIWSUpgradeSendsFullRequestUnlessItStrictlyExtends(t *testing.T) {
	first := []string{wsUpgradeUser("one")}
	grown := []string{wsUpgradeUser("one"), wsUpgradeEcho(1), wsUpgradeUser("two")}
	for name, second := range map[string][]byte{
		"edited history":   wsUpgradeBody("s", true, wsUpgradeUser("ONE"), wsUpgradeEcho(1), wsUpgradeUser("two")),
		"edited answer":    wsUpgradeBody("s", true, wsUpgradeUser("one"), wsUpgradeEcho(9), wsUpgradeUser("two")),
		"same request":     wsUpgradeBody("s", true, first...),
		"no new item":      wsUpgradeBody("s", true, grown[:2]...),
		"other option":     []byte(strings.Replace(string(wsUpgradeBody("s", true, grown...)), `"store":false`, `"store":false,"max_output_tokens":5`, 1)),
		"other session":    wsUpgradeBody("other", true, grown...),
		"compacted prefix": wsUpgradeBody("s", true, wsUpgradeUser("summary"), wsUpgradeUser("two")),
		"rotated key":      wsUpgradeBody("s", true, grown...),
	} {
		t.Run(name, func(t *testing.T) {
			p := newWSUpgradeProvider(t)
			svc, account := newWSUpgradeService(), p.account(map[string]any{OpenAIWSUpgradeMinBytesExtraKey: 1})
			_, _, err := wsUpgradeForward(t, svc, account, wsUpgradeBody("s", true, first...))
			require.NoError(t, err)
			if name == "rotated key" {
				account.Credentials["api_key"] = "sk-rotated"
			}
			_, _, err = wsUpgradeForward(t, svc, account, second)
			require.NoError(t, err)
			require.Zero(t, p.https)
			require.False(t, gjson.GetBytes(p.frames[1], "previous_response_id").Exists())
			require.JSONEq(t, gjson.GetBytes(second, "input").Raw, gjson.GetBytes(p.frames[1], "input").Raw)
		})
	}
}

func TestOpenAIWSUpgradeRejectedIncrementFallsBackToFullOnce(t *testing.T) {
	for _, code := range []string{"previous_response_not_found", "websocket_connection_limit_reached"} {
		t.Run(code, func(t *testing.T) {
			p := newWSUpgradeProvider(t)
			p.onTurn = func(turn int, _ []byte, send func(string)) bool {
				if turn == 2 {
					send(`{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"` + code + `","message":"no"}}`)
					return true
				}
				sendWSUpgradeAnswer(turn, send)
				return true
			}
			svc, account := newWSUpgradeService(), p.account(map[string]any{OpenAIWSUpgradeMinBytesExtraKey: 1})
			_, _, err := wsUpgradeForward(t, svc, account, wsUpgradeBody("s", true, wsUpgradeUser("one")))
			require.NoError(t, err)
			result, _, err := wsUpgradeForward(t, svc, account, wsUpgradeBody("s", true, wsUpgradeUser("one"), wsUpgradeEcho(1), wsUpgradeUser("two")))
			require.NoError(t, err)
			require.Equal(t, 300, result.Usage.InputTokens)
			require.Len(t, p.frames, 3)
			require.True(t, gjson.GetBytes(p.frames[1], "previous_response_id").Exists())
			require.False(t, gjson.GetBytes(p.frames[2], "previous_response_id").Exists())
			require.Equal(t, int64(3), gjson.GetBytes(p.frames[2], "input.#").Int())
		})
	}
}

func TestOpenAIWSUpgradeHandshakeRefusedKeepsHTTPAndFailsOver(t *testing.T) {
	p := newWSUpgradeProvider(t)
	p.wsStatus = http.StatusNotFound
	svc, account := newWSUpgradeService(), p.account(nil)
	for i := 1; i <= 2; i++ {
		_, rec, err := wsUpgradeForward(t, svc, account, wsUpgradeBody("s", true, wsUpgradeUser("one")))
		var failover *UpstreamFailoverError
		require.ErrorAs(t, err, &failover)
		require.Equal(t, http.StatusUpgradeRequired, failover.StatusCode)
		require.False(t, failover.RetryableOnSameAccount)
		require.Empty(t, rec.Body.String())
		require.Equal(t, i, p.https)
	}
	require.Equal(t, 1, p.asked, "a refused handshake is not repeated for every request")
	// An opted-in account still serves over HTTP what HTTP accepts.
	p.httpLimit = 1 << 20
	svc = newWSUpgradeService()
	result, _, err := wsUpgradeForward(t, svc, p.account(map[string]any{OpenAIWSUpgradeMinBytesExtraKey: 1}), wsUpgradeBody("s", true, wsUpgradeUser("one")))
	require.NoError(t, err)
	require.Equal(t, 3, result.Usage.InputTokens)
}

func TestOpenAIWSUpgradeIgnoresA426ForAnotherProtocol(t *testing.T) {
	require.True(t, openAIWSUpgradeDemanded(http.Header{"Upgrade": {"websocket"}}, nil))
	require.True(t, openAIWSUpgradeDemanded(nil, []byte(wsUpgradeRequired)))
	require.False(t, openAIWSUpgradeDemanded(http.Header{"Upgrade": {"TLS/1.3"}}, []byte(`{"error":{"message":"update your client"}}`)))
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		w.WriteHeader(http.StatusUpgradeRequired)
		_, _ = io.WriteString(w, `{"error":{"message":"update your client"}}`)
	}))
	defer upstream.Close()
	account := (&wsUpgradeProvider{Server: upstream}).account(nil)
	_, _, err := wsUpgradeForward(t, newWSUpgradeService(), account, wsUpgradeBody("s", true, wsUpgradeUser("one")))
	var failover *UpstreamFailoverError
	require.ErrorAs(t, err, &failover)
}

func TestOpenAIWSUpgradeDisabledAccountsStayOnHTTP(t *testing.T) {
	for name, extra := range map[string]map[string]any{
		"negative floor": {OpenAIWSUpgradeMinBytesExtraKey: -1}, "force http": {"openai_ws_force_http": true},
	} {
		t.Run(name, func(t *testing.T) {
			p := newWSUpgradeProvider(t)
			_, _, err := wsUpgradeForward(t, newWSUpgradeService(), p.account(extra), wsUpgradeBody("s", true, wsUpgradeUser("one")))
			var failover *UpstreamFailoverError
			require.ErrorAs(t, err, &failover)
			require.Equal(t, 1, p.https)
			require.Zero(t, p.dials)
		})
	}
}

func TestOpenAIWSUpgradeFirstEventErrorIsAnHTTPError(t *testing.T) {
	p := newWSUpgradeProvider(t)
	p.onTurn = func(_ int, _ []byte, send func(string)) bool {
		send(`{"type":"error","status":429,"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"slow down"},"headers":{"retry-after":"7"}}`)
		return true
	}
	_, rec, err := wsUpgradeForward(t, newWSUpgradeService(), p.account(nil), wsUpgradeBody("s", true, wsUpgradeUser("one")))
	var failover *UpstreamFailoverError
	require.ErrorAs(t, err, &failover)
	require.Equal(t, http.StatusTooManyRequests, failover.StatusCode)
	require.Equal(t, "7", failover.ResponseHeaders.Get("Retry-After"))
	require.Empty(t, rec.Body.String())
}

func TestOpenAIWSUpgradeDispatchedTurnIsNeverReplayed(t *testing.T) {
	p := newWSUpgradeProvider(t)
	p.onTurn = func(turn int, _ []byte, send func(string)) bool {
		if turn == 1 {
			sendWSUpgradeAnswer(turn, send)
			return true
		}
		return false // close without any event: the provider may have generated and billed
	}
	svc, account := newWSUpgradeService(), p.account(nil)
	_, _, err := wsUpgradeForward(t, svc, account, wsUpgradeBody("s", true, wsUpgradeUser("one")))
	require.NoError(t, err)
	_, _, err = wsUpgradeForward(t, svc, account, wsUpgradeBody("s", true, wsUpgradeUser("one"), wsUpgradeEcho(1), wsUpgradeUser("two")))
	require.Error(t, err)
	var failover *UpstreamFailoverError
	require.NotErrorAs(t, err, &failover)
	require.Len(t, p.received(), 2)
	require.Equal(t, 1, p.https)
}

func TestOpenAIWSUpgradeInterruptedStreamKeepsReportedUsage(t *testing.T) {
	p := newWSUpgradeProvider(t)
	p.onTurn = func(turn int, _ []byte, send func(string)) bool {
		send(`{"type":"response.created","response":{"id":"resp_cut"}}`)
		send(`{"type":"response.output_text.delta","delta":"partial"}`)
		send(`{"type":"response.in_progress","response":{"id":"resp_cut","usage":{"input_tokens":55,"output_tokens":2}}}`)
		return false
	}
	svc, account := newWSUpgradeService(), p.account(nil)
	result, rec, err := wsUpgradeForward(t, svc, account, wsUpgradeBody("s", true, wsUpgradeUser("one")))
	require.Error(t, err)
	require.NotNil(t, result, "a cut stream must still reach usage accounting")
	require.Contains(t, rec.Body.String(), "partial")
	require.Len(t, p.received(), 1)
	require.Empty(t, svc.openaiWSUpgrade.sessions)
}

func TestOpenAIWSUpgradeNonStreamingClientGetsJSON(t *testing.T) {
	p := newWSUpgradeProvider(t)
	result, rec, err := wsUpgradeForward(t, newWSUpgradeService(), p.account(nil), wsUpgradeBody("s", false, wsUpgradeUser("one")))
	require.NoError(t, err)
	require.Equal(t, 100, result.Usage.InputTokens)
	require.True(t, json.Valid(rec.Body.Bytes()), rec.Body.String())
	require.Equal(t, "answer 1", gjson.Get(rec.Body.String(), "output.0.content.0.text").String())
}

func TestOpenAIWSUpgradeClosedIdleConnectionIsRedialed(t *testing.T) {
	p := newWSUpgradeProvider(t)
	p.onTurn = func(turn int, _ []byte, send func(string)) bool {
		sendWSUpgradeAnswer(turn, send)
		return false
	}
	svc, account := newWSUpgradeService(), p.account(nil)
	_, _, err := wsUpgradeForward(t, svc, account, wsUpgradeBody("s", true, wsUpgradeUser("one")))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		svc.openaiWSUpgrade.mu.Lock()
		defer svc.openaiWSUpgrade.mu.Unlock()
		for _, sessions := range svc.openaiWSUpgrade.sessions {
			return len(sessions[0].frames) > 0
		}
		return false
	}, 5*time.Second, time.Millisecond)
	_, _, err = wsUpgradeForward(t, svc, account, wsUpgradeBody("s", true, wsUpgradeUser("one"), wsUpgradeEcho(1), wsUpgradeUser("two")))
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, p.conns)
	require.Equal(t, int64(3), gjson.GetBytes(p.frames[1], "input.#").Int())
}

func TestOpenAIWSUpgradeConcurrentTurnsNeverShareAConnection(t *testing.T) {
	p := newWSUpgradeProvider(t)
	p.onTurn = func(_ int, frame []byte, send func(string)) bool {
		text := gjson.GetBytes(frame, "input.0.content.0.text").String()
		time.Sleep(20 * time.Millisecond)
		send(`{"type":"response.created","response":{"id":"r-` + text + `"}}`)
		send(`{"type":"response.output_text.delta","delta":"echo-` + text + `"}`)
		send(`{"type":"response.completed","response":{"id":"r-` + text + `","usage":{"input_tokens":1,"output_tokens":1}}}`)
		return true
	}
	svc, account := newWSUpgradeService(), p.account(map[string]any{OpenAIWSUpgradeMinBytesExtraKey: 1})
	for i := range 3 { // every conversation already has an idle connection to compete for
		_, _, err := wsUpgradeForward(t, svc, account, wsUpgradeBody(fmt.Sprint("s", i), true, wsUpgradeUser("seed")))
		require.NoError(t, err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			text := fmt.Sprintf("u%02d", i)
			_, rec, err := wsUpgradeForward(t, svc, account, wsUpgradeBody(fmt.Sprint("s", i%3), true, wsUpgradeUser(text)))
			if own := strings.Count(rec.Body.String(), "echo-"+text); err != nil || own == 0 || own != strings.Count(rec.Body.String(), "echo-") {
				t.Errorf("turn %s: err=%v body=%s", text, err, rec.Body.String())
			}
		}()
	}
	wg.Wait()
	require.Len(t, svc.openaiWSUpgrade.sessions, 3)
	for _, sessions := range svc.openaiWSUpgrade.sessions {
		require.LessOrEqual(t, len(sessions), openAIWSUpgradeMaxPerKey)
		for _, sess := range sessions {
			require.False(t, sess.busy)
		}
	}
}

// Sub-agents share the client's conversation identity and run at the same time.
func TestOpenAIWSUpgradeParallelBranchesEachSendIncrements(t *testing.T) {
	p := newWSUpgradeProvider(t)
	var together sync.WaitGroup
	together.Add(3)
	p.onTurn = func(turn int, _ []byte, send func(string)) bool {
		if turn <= 3 { // all three branches are open before any of them ends
			together.Done()
			together.Wait()
		}
		sendWSUpgradeAnswer(turn, send)
		return true
	}
	svc, account := newWSUpgradeService(), p.account(map[string]any{OpenAIWSUpgradeMinBytesExtraKey: 1})
	history := make([][]string, 3)
	ask := func(branch int) {
		_, rec, err := wsUpgradeForward(t, svc, account, wsUpgradeBody("s", true, history[branch]...))
		if err != nil {
			t.Error(err)
			return
		}
		var turn int
		_, answer, _ := strings.Cut(rec.Body.String(), `"delta":"answer `)
		_, _ = fmt.Sscanf(answer, "%d", &turn)
		history[branch] = append(history[branch], wsUpgradeEcho(turn), wsUpgradeUser(fmt.Sprintf("branch %d goes on", branch)))
	}
	var wg sync.WaitGroup
	for branch := range history {
		history[branch] = []string{wsUpgradeUser("shared"), wsUpgradeUser(fmt.Sprintf("branch %d", branch))}
		wg.Add(1)
		go func() { defer wg.Done(); ask(branch) }()
	}
	wg.Wait()
	for round := range 3 {
		for step := range history {
			ask((step + round) % 3) // the order changes from round to round
		}
	}
	require.Equal(t, 3, p.dials)
	owner := map[int]string{}
	for i, frame := range p.frames {
		text := gjson.GetBytes(frame, "input.@reverse.0.content.0.text").String()
		if i < 3 {
			owner[p.conns[i]] = text
			continue
		}
		require.True(t, gjson.GetBytes(frame, "previous_response_id").Exists(), "turn %d", i+1)
		require.Equal(t, int64(1), gjson.GetBytes(frame, "input.#").Int())
		require.Equal(t, owner[p.conns[i]]+" goes on", text, "a branch stays on its own connection")
	}
}

func TestOpenAIWSUpgradeConnectionChoice(t *testing.T) {
	p := newWSUpgradeProvider(t)
	svc, account := newWSUpgradeService(), p.account(map[string]any{OpenAIWSUpgradeMinBytesExtraKey: 1})
	send := func(body []byte) (conn int, incremental bool) {
		_, _, err := wsUpgradeForward(t, svc, account, body)
		require.NoError(t, err)
		return p.conns[len(p.conns)-1], gjson.GetBytes(p.frames[len(p.frames)-1], "previous_response_id").Exists()
	}
	expect := func(why string, wantConn int, wantIncremental bool, body []byte) {
		t.Helper()
		conn, incremental := send(body)
		require.Equal(t, wantConn, conn, why)
		require.Equal(t, wantIncremental, incremental, why)
	}
	expect("first request", 1, false, wsUpgradeBody("s", true, wsUpgradeUser("one")))
	expect("unrelated request", 2, false, wsUpgradeBody("s", true, wsUpgradeUser("two")))
	expect("repeated request", 1, false, wsUpgradeBody("s", true, wsUpgradeUser("one")))
	expect("answer the client changed", 2, false, wsUpgradeBody("s", true, wsUpgradeUser("two"), wsUpgradeEcho(99), wsUpgradeUser("more")))
	expect("fork of the first branch", 1, true, wsUpgradeBody("s", true, wsUpgradeUser("one"), wsUpgradeEcho(3), wsUpgradeUser("fork")))
	expect("first branch after its fork", 3, false, wsUpgradeBody("s", true, wsUpgradeUser("one"), wsUpgradeEcho(3), wsUpgradeUser("own")))
	expect("longest history wins", 3, true, wsUpgradeBody("s", true, wsUpgradeUser("one"), wsUpgradeEcho(3), wsUpgradeUser("own"), wsUpgradeEcho(6), wsUpgradeUser("next")))
	expect("other options on the same branch", 3, false, []byte(strings.Replace(string(wsUpgradeBody("s", true,
		wsUpgradeUser("one"), wsUpgradeEcho(3), wsUpgradeUser("own"), wsUpgradeEcho(6), wsUpgradeUser("next"), wsUpgradeEcho(7), wsUpgradeUser("then"))), `"store":false`, `"store":false,"max_output_tokens":5`, 1)))
	expect("state the provider holds", 3, true, []byte(strings.Replace(string(wsUpgradeBody("s", true, wsUpgradeUser("held"))), `"store":false`, `"store":false,"previous_response_id":"resp_8"`, 1)))
	for i := 4; i <= openAIWSUpgradeMaxPerKey; i++ {
		expect("room for another branch", i, false, wsUpgradeBody("s", true, wsUpgradeUser(fmt.Sprint("branch ", i))))
	}
	expect("no room: the longest idle connection", 2, false, wsUpgradeBody("s", true, wsUpgradeUser("one too many")))
	require.Equal(t, openAIWSUpgradeMaxPerKey, p.dials)
	require.Zero(t, p.https)
}

// A client returns the whole answer, but request normalization does not let all
// of it through to the provider.
func TestOpenAIWSUpgradeAnswerIsComparedAsItWillBeEchoed(t *testing.T) {
	p := newWSUpgradeProvider(t)
	items := []string{
		`{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"thinking"}],"encrypted_content":null}`,
		`{"id":"rs_2","type":"reasoning","summary":[],"encrypted_content":"opaque"}`,
		`{"id":"msg_1","type":"message","status":"completed","role":"assistant","call_id":"call_0","content":[{"type":"output_text","text":"doing it","annotations":[]}],"phase":"commentary"}`,
		`{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"shell_command","arguments":"{\"command\": \"ls\"}","encrypted_function_args":["command"],"encrypted_content":"sealed"}`,
	}
	echoed := slices.Clone(items) // Codex leaves the sealed forms out
	echoed[3] = `{"type":"function_call","call_id":"call_1","name":"shell_command","arguments":"{\"command\": \"ls\"}"}`
	p.onTurn = func(turn int, _ []byte, send func(string)) bool {
		for _, item := range items {
			send(`{"type":"response.output_item.done","item":` + item + `}`)
		}
		send(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d","usage":{"input_tokens":1,"output_tokens":1}}}`, turn))
		return true
	}
	svc, account := newWSUpgradeService(), p.account(map[string]any{OpenAIWSUpgradeMinBytesExtraKey: 1})
	history := []string{wsUpgradeUser("one")}
	for range 3 {
		_, _, err := wsUpgradeForward(t, svc, account, wsUpgradeBody("s", true, history...))
		require.NoError(t, err)
		history = append(append(history, echoed...), `{"type":"function_call_output","call_id":"call_1","output":"a.txt"}`)
	}
	require.Equal(t, 1, p.dials)
	for i, frame := range p.frames[1:] {
		require.Equal(t, fmt.Sprintf("resp_%d", i+1), gjson.GetBytes(frame, "previous_response_id").String())
		require.Equal(t, "function_call_output", gjson.GetBytes(frame, "input.0.type").String())
		require.Equal(t, int64(1), gjson.GetBytes(frame, "input.#").Int())
	}
}

// A provider without capacity says so by closing the connection. Only the
// reasons given before a request is forwarded allow another account to serve it.
func TestOpenAIWSUpgradeRefusalMovesToAnotherAccount(t *testing.T) {
	reasons := map[string]bool{
		"websocket ingress capacity lease lost; please reconnect": false,
		openAIWSSessionPreemptedCloseReason:                       false,
		"upstream service temporarily unavailable":                false,
		"": false,
	}
	for _, reason := range openAIWSUpgradeRefusals {
		reasons[reason] = true
	}
	for reason, refused := range reasons {
		for _, reused := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q reused=%v", reason, reused), func(t *testing.T) {
				p := newWSUpgradeProvider(t)
				svc, account := newWSUpgradeService(), p.account(map[string]any{OpenAIWSUpgradeMinBytesExtraKey: 1})
				turns := 1
				if reused {
					_, _, err := wsUpgradeForward(t, svc, account, wsUpgradeBody("s", true, wsUpgradeUser("one")))
					require.NoError(t, err)
					turns = 2
				}
				p.closeWith, p.closeReason = coderws.StatusTryAgainLater, reason
				_, rec, err := wsUpgradeForward(t, svc, account, wsUpgradeBody("s", true, wsUpgradeUser("one"), wsUpgradeEcho(1), wsUpgradeUser("two")))
				require.Error(t, err)
				var failover *UpstreamFailoverError
				require.Equal(t, refused, errors.As(err, &failover))
				if refused {
					require.Equal(t, http.StatusServiceUnavailable, failover.StatusCode)
					require.False(t, failover.RetryableOnSameAccount)
					require.True(t, failover.ShouldRetryNextAccount())
					require.Empty(t, rec.Body.String())
				}
				require.Len(t, p.received(), turns, "the turn is sent once")
				require.Zero(t, p.https)
				require.Empty(t, svc.openaiWSUpgrade.sessions)
			})
		}
	}
	require.False(t, openAIWSUpgradeRefused(coderws.CloseError{Code: coderws.StatusInternalError, Reason: "no available account"}))
}

func TestOpenAIWSUpgradeNamesWhatChanged(t *testing.T) {
	turn := func(body []byte) *openAIWSUpgradeTurn {
		req, err := http.NewRequest(http.MethodPost, "http://upstream.invalid/v1/responses", strings.NewReader(string(body)))
		require.NoError(t, err)
		parsed, err := newOpenAIWSUpgradeTurn(scopeOpenAIWSUpgrade(req, relayScopeContext(1, 101, "", "s")), 1, "")
		require.NoError(t, err)
		return parsed
	}
	first := turn(wsUpgradeBody("s", true, wsUpgradeUser("one")))
	answer, err := first.answered(`{"id":"fc_1","type":"function_call","call_id":"c","name":"run","arguments":"secret-a","extra":true}`)
	require.NoError(t, err)
	require.Len(t, answer, 1)
	digest, err := digestOpenAIWSUpgradeJSON(answer[0])
	require.NoError(t, err)
	sess := &openAIWSUpgradeSession{responseID: "resp", options: first.options, items: append(first.items, digest),
		answer: []openAIWSUpgradeMembers{digestOpenAIWSUpgradeMembers(answer[0])}}
	echo := func(arguments, extra string) string {
		return `{"type":"function_call","call_id":"c","name":"run","arguments":"` + arguments + `"` + extra + `}`
	}
	for want, body := range map[string][]byte{
		"":                               wsUpgradeBody("s", true, wsUpgradeUser("one"), echo("secret-a", `,"extra":true`), wsUpgradeUser("two")),
		"answer:function_call:other":     wsUpgradeBody("s", true, wsUpgradeUser("one"), echo("secret-a", ""), wsUpgradeUser("two")),
		"answer:function_call:arguments": wsUpgradeBody("s", true, wsUpgradeUser("one"), echo("secret-b", `,"extra":true`), wsUpgradeUser("two")),
		"answer:message:arguments,call_id,content,name,other,role,type": wsUpgradeBody("s", true, wsUpgradeUser("one"), wsUpgradeUser("two")),
		"history":           wsUpgradeBody("s", true, wsUpgradeUser("secret-c"), wsUpgradeUser("two")),
		"options:reasoning": []byte(strings.Replace(string(wsUpgradeBody("s", true, wsUpgradeUser("one"))), `"store":false`, `"store":false,"reasoning":{"effort":"secret-d"}`, 1)),
	} {
		require.Equal(t, want, turn(body).changed(sess))
	}
	require.Empty(t, first.changed(&openAIWSUpgradeSession{}), "a new connection has nothing to compare with")
	long := turn([]byte(strings.Replace(string(wsUpgradeBody("s", true, wsUpgradeUser("one"))), `"store":false`, `"`+strings.Repeat("k", 500)+`":1`, 1)))
	require.LessOrEqual(t, len(long.changed(sess)), 130)
}

func TestOpenAIWSUpgradeCapsIdleConnectionsPerAccount(t *testing.T) {
	p := newWSUpgradeProvider(t)
	svc, account := newWSUpgradeService(), p.account(map[string]any{OpenAIWSUpgradeMinBytesExtraKey: 1})
	for i := 0; i < openAIWSUpgradeMaxPerAccount+3; i++ {
		_, _, err := wsUpgradeForward(t, svc, account, wsUpgradeBody(fmt.Sprint("s", i), true, wsUpgradeUser("one")))
		require.NoError(t, err)
	}
	require.Len(t, svc.openaiWSUpgrade.sessions, openAIWSUpgradeMaxPerAccount)
}

func TestOpenAIWSUpgradeAbandonedBodyDropsConnection(t *testing.T) {
	p := newWSUpgradeProvider(t)
	release := make(chan struct{})
	defer close(release)
	p.onTurn = func(_ int, _ []byte, send func(string)) bool {
		send(`{"type":"response.created","response":{"id":"r"}}`)
		<-release
		return false
	}
	svc, account := newWSUpgradeService(), p.account(map[string]any{OpenAIWSUpgradeMinBytesExtraKey: 1})
	req, err := http.NewRequest(http.MethodPost, p.URL+"/v1/responses", strings.NewReader(string(wsUpgradeBody("s", true, wsUpgradeUser("one")))))
	require.NoError(t, err)
	resp, err := svc.doOpenAIUpstream(req, "", account)
	require.NoError(t, err)
	time.AfterFunc(20*time.Millisecond, func() { _ = resp.Body.Close() })
	_, err = io.ReadAll(resp.Body)
	require.ErrorIs(t, err, errOpenAIWSUpgradeBodyClosed)
	require.Empty(t, svc.openaiWSUpgrade.sessions)
}

func TestOpenAIWSUpgradeSelectsLongestSafeIdlePrefix(t *testing.T) {
	parse := func(history ...string) *openAIWSUpgradeTurn {
		req, err := http.NewRequest("POST", "https://provider.invalid/v1/responses", strings.NewReader(string(wsUpgradeBody("s", true, history...))))
		require.NoError(t, err)
		turn, err := newOpenAIWSUpgradeTurn(scopeOpenAIWSUpgrade(req, relayScopeContext(1, 101, "", "s")), 1, "")
		require.NoError(t, err)
		return turn
	}
	turn := parse(wsUpgradeUser("one"), wsUpgradeEcho(1), wsUpgradeUser("two"), wsUpgradeEcho(2), wsUpgradeUser("three"))
	makeSession := func(n int) *openAIWSUpgradeSession {
		return &openAIWSUpgradeSession{responseID: fmt.Sprint(n), items: turn.items[:n], answer: make([]openAIWSUpgradeMembers, 1), options: turn.options}
	}
	short, long, busy := makeSession(2), makeSession(4), makeSession(4)
	busy.busy = true
	require.Nil(t, turn.choose([]*openAIWSUpgradeSession{busy}))
	require.Same(t, long, turn.choose([]*openAIWSUpgradeSession{busy, short, long}))
	changed := makeSession(4)
	changed.options = nil
	require.Same(t, short, turn.choose([]*openAIWSUpgradeSession{changed, short}))
}

func TestOpenAIWSUpgradeEchoNormalizesNonPairCallIDWithStoredState(t *testing.T) {
	turn := &openAIWSUpgradeTurn{fields: map[string]json.RawMessage{"store": json.RawMessage("true")}}
	items, err := turn.answered(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}],"call_id":"auxiliary"}`)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.NotContains(t, items[0], "call_id")
	items, err = turn.answered(`{"type":"function_call","call_id":"pair","name":"read","arguments":"{}"}`)
	require.NoError(t, err)
	require.Equal(t, "pair", items[0]["call_id"])
}

func TestOpenAIWSUpgradeExplicitParentAndLogPrivacy(t *testing.T) {
	newTurn := func(override string) *openAIWSUpgradeTurn {
		payload := strings.Replace(string(wsUpgradeBody("common", true, wsUpgradeUser("one"))), `"store":false`, `"store":false`+override, 1)
		req, err := http.NewRequest("POST", "https://provider.invalid/v1/responses", strings.NewReader(payload))
		require.NoError(t, err)
		turn, err := newOpenAIWSUpgradeTurn(scopeOpenAIWSUpgrade(req, relayScopeContext(1, 101, "", "common")), 7, "")
		require.NoError(t, err)
		return turn
	}
	a := &openAIWSUpgradeSession{responseID: "resp_A", lastUsed: time.Now().Add(-time.Second)}
	b := &openAIWSUpgradeSession{responseID: "resp_B", lastUsed: time.Now()}
	pool := []*openAIWSUpgradeSession{a, b}
	explicit := newTurn(`,"previous_response_id":"resp_A"`)
	require.Same(t, a, explicit.choose(pool))
	require.Same(t, b, newTurn(`,"conversation":"conv_one"`).choose(pool))
	a.busy = true
	require.Nil(t, explicit.choose(pool))
	require.Nil(t, newTurn(`,"previous_response_id":"resp_unknown"`).choose(pool))
	b.options = newTurn("").options
	require.NotContains(t, newTurn(`,"secret_name_from_customer":123`).changed(b), "secret_name_from_customer")
}

func TestOpenAIWSUpgradeNoRetryAfterGenerationStarts(t *testing.T) {
	p := newWSUpgradeProvider(t)
	svc, account := newWSUpgradeService(), p.account(map[string]any{OpenAIWSUpgradeMinBytesExtraKey: 1})
	p.onTurn = func(turn int, _ []byte, send func(string)) bool {
		send(`{"type":"response.created","response":{"id":"resp_started"}}`)
		send(`{"type":"response.output_text.delta","delta":"partial"}`)
		return false
	}
	_, _, err := wsUpgradeForward(t, svc, account, wsUpgradeBody("s", true, wsUpgradeUser("one")))
	require.Error(t, err)
	var switchErr *UpstreamFailoverError
	require.NotErrorAs(t, err, &switchErr)
	require.Len(t, p.received(), 1)
	require.Zero(t, p.https)
}

type wsUpgradeDiscardConn struct{ openAIWSClientConn }

func (wsUpgradeDiscardConn) Close() error { return nil }

func TestOpenAIWSUpgradeDiscardsDeadConnection(t *testing.T) {
	u := &openAIWSUpgrader{}
	sess := &openAIWSUpgradeSession{createdAt: time.Now(), lastUsed: time.Now(), stop: func() {}, conn: wsUpgradeDiscardConn{}, frames: make(chan openAIWSUpgradeFrame, 1)}
	sess.frames <- openAIWSUpgradeFrame{err: io.EOF}
	u.store(sess, "k")
	require.Nil(t, u.checkout(context.Background(), &openAIWSUpgradeTurn{key: "k"}))
	require.Empty(t, u.sessions)
}

func TestOpenAIWSUpgradePoolIsolation(t *testing.T) {
	for _, pass := range []bool{false, true} {
		key := func(user, k int64, tag, sid, proxy string) string {
			c := relayScopeContext(user, k, tag, "s")
			c.Request.Header.Set("Session-Id", sid)
			req, err := relayScopeBuild(openCodeSessionTestService(), c, relayScopeAccount(false), wsUpgradeBody("s", true, wsUpgradeUser("same")), pass)
			require.NoError(t, err)
			turn, err := newOpenAIWSUpgradeTurn(req, 81, proxy)
			require.NoError(t, err)
			return turn.key
		}
		base := key(1, 101, "getoken:101", "S", "direct")
		require.NotEmpty(t, base)
		require.Equal(t, base, key(1, 101, "getoken:101", "S", "direct"))
		require.NotEqual(t, base, key(1, 101, "getoken:102", "S", "direct"))
		require.NotEqual(t, base, key(1, 102, "getoken:101", "S", "direct"))
		require.NotEqual(t, base, key(2, 101, "getoken:101", "S", "direct"))
		require.NotEqual(t, base, key(1, 101, "getoken:101", "other", "direct"))
		require.NotEqual(t, base, key(1, 101, "getoken:101", "S", "other"))
		require.Empty(t, key(0, 0, "getoken:101", "S", "direct"))
	}
}

// A transit key may carry several users without account-affinity privileges.
// Even a colliding cache key, session ID and identical input must stay isolated.
func TestOpenAIWSUpgradeMultiplexedKeyDoesNotJoinCallers(t *testing.T) {
	for _, pass := range []bool{false, true} {
		key := func(uid string) string {
			c := relayScopeContext(1, 101, "", "collision")
			c.Request.Header.Set(AccountAffinityHeader, uid)
			req, err := relayScopeBuild(openCodeSessionTestService(), c, relayScopeAccount(false), wsUpgradeBody("collision", true, wsUpgradeUser("same")), pass)
			require.NoError(t, err)
			require.Empty(t, req.Header.Get(AccountAffinityHeader))
			turn, err := newOpenAIWSUpgradeTurn(req, 81, "direct")
			require.NoError(t, err)
			return turn.key
		}
		first := key("1001")
		require.NotEmpty(t, first)
		require.Equal(t, first, key("1001"))
		require.NotEqual(t, first, key("1002"))
		require.NotEqual(t, first, key(""))
	}
}

// Native tool carriers are executable schemas, not messages. A null default
// and an empty array can both be meaningful to the client.
func TestOpenAIWSUpgradeNativeToolSchemaChanges(t *testing.T) {
	p := newWSUpgradeProvider(t)
	svc, account := newWSUpgradeService(), p.account(map[string]any{OpenAIWSUpgradeMinBytesExtraKey: 1})
	const declaration = `{"type":"additional_tools","role":"developer","id":"at_fixture","tools":[{"type":"namespace","name":"computer_use","tools":[{"type":"function","name":"js","parameters":{"type":"object","properties":{"arg":{"type":["null","string"],"default":null}},"required":[]}}]}]}`
	for _, field := range []string{`,"required":[]`, `,"default":null`} {
		session := "test" + fmt.Sprint(len(field))
		input := []string{declaration, wsUpgradeUser("one")}
		for turn := 1; turn <= 3; turn++ {
			if turn == 3 {
				input[0] = strings.Replace(declaration, field, "", 1)
			}
			_, _, err := wsUpgradeForward(t, svc, account, wsUpgradeBody(session, true, input...))
			require.NoError(t, err)
			frames := p.received()
			last := frames[len(frames)-1]
			if turn == 2 {
				require.True(t, gjson.GetBytes(last, "previous_response_id").Exists())
				require.Equal(t, int64(1), gjson.GetBytes(last, "input.#").Int())
			} else {
				require.False(t, gjson.GetBytes(last, "previous_response_id").Exists(), field)
				require.JSONEq(t, input[0], gjson.GetBytes(last, "input.0").Raw)
			}
			input = append(input, wsUpgradeEcho(len(frames)), wsUpgradeUser("next"))
		}
	}
}

func TestOpenAIWSUpgradeNativeToolAddress(t *testing.T) {
	const decl = `{"type":"additional_tools","role":"developer","id":"native","tools":[{"name":"multi_agent","type":"namespace","tools":[{"type":"function","name":"list_agents","parameters":{"type":"object","properties":{}}}]}]}`
	b := []byte(`{"model":"gpt-6.3-astra","input":[` + decl + `,{"type":"function_call","name":"list_agents","namespace":"multi_agent","call_id":"call_1","arguments":"{}"}]}`)
	clean, changed, err := normalizeOpenAIResponsesLiteAPIKeyPayload(b)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "all_turns", gjson.GetBytes(clean, "reasoning.context").Str)
	require.Equal(t, "false", gjson.GetBytes(clean, "parallel_tool_calls").Raw)
	assert.Equal(t, decl, gjson.GetBytes(clean, "input.0").Raw)
	_, _, retry, err := removeOpenAIResponsesRejectedNamespaceAtIndex(b, 1)
	require.NoError(t, err)
	require.False(t, retry, "retry must not change the tool address")
}

func TestOpenAIWSUpgradeNativeControlTurns(t *testing.T) {
	const usage = `{"response":{"usage":{"output_tokens_details":{"reasoning_tokens":0}}}}`
	const out = `{"type":"function_call_output","call_id":"call_b","output":"ok"}`
	for _, test := range []struct {
		label, item, usage string
		want               int
	}{
		{"repeat", out, usage, 4}, {"missing", out, "{}", 0}, {"positive", out, strings.Replace(usage, ":0", ":9", 1), 0}, {"new message", wsUpgradeUser("poll"), usage, 1},
	} {
		t.Run(test.label, func(t *testing.T) {
			var a wsTurnShape
			a.add(gjson.Parse(`{"type":"function_call","name":"sleep","arguments":"{}","call_id":"call_b"}`))
			s := &openAIWSUpgradeSession{evidence: wsTurnEvidence{call: a.call, streak: 3}, items: make([][32]byte, 1), responseID: "parent", lastID: "new"}
			b := &openAIWSUpgradeBody{sess: s, turn: &openAIWSUpgradeTurn{items: make([][32]byte, 2), input: []json.RawMessage{nil, json.RawMessage(test.item)}}, shape: a, doneCount: 1}
			b.trackControlTurns([]byte(test.usage))
			require.Equal(t, test.want, s.evidence.streak)
		})
	}
	for _, name := range []string{"sleep", "list_agents", "js", "exec"} {
		require.Equal(t, name != "exec", wsToolKind(gjson.Parse(`{"type":"function_call","name":"`+name+`"}`)) != "other")
	}
}
func TestOpenAIWSUpgradeNativeLiteIsolation(t *testing.T) {
	var keys []string
	for _, lite := range []bool{false, true} {
		req, err := http.NewRequest("POST", "https://test.invalid/v1/responses", strings.NewReader(`{"input":[],"prompt_cache_key":"fixture","client_metadata":{"safe":"unchanged"}}`))
		require.NoError(t, err)
		req = req.WithContext(context.WithValue(req.Context(), openAIWSUpgradeScopeKey{}, "test"))
		if lite {
			req.Header.Set(responsesLiteHeader, "true")
		}
		turn, err := newOpenAIWSUpgradeTurn(req, 12, "")
		require.NoError(t, err)
		keys = append(keys, turn.key)
		require.Equal(t, lite, gjson.GetBytes(turn.fields["client_metadata"], responsesLiteWSMetadataKey).Exists())
		require.Equal(t, "unchanged", gjson.GetBytes(turn.fields["client_metadata"], "safe").Str)
	}
	require.NotEqual(t, keys[0], keys[1])
}
