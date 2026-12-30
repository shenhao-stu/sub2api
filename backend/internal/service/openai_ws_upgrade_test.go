//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const wsUpgradeRequired = `{"error":{"message":"Large context request (491 KB >= 128 KB) requires Responses WebSocket v2 incremental mode."}}`

// wsUpgradeProvider refuses HTTP bodies of httpLimit bytes and more, and serves
// WebSocket turns through onTurn.
type wsUpgradeProvider struct {
	*httptest.Server
	httpLimit int
	wsStatus  int // non-zero: refuse the handshake
	onTurn    func(turn int, frame []byte, send func(string)) (keepOpen bool)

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
	cfg := &config.Config{}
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
		for _, sess := range svc.openaiWSUpgrade.sessions {
			return len(sess.frames) > 0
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
	require.LessOrEqual(t, len(svc.openaiWSUpgrade.sessions), 3)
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
