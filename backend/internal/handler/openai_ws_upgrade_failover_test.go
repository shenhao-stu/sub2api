//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type upgradeSpare struct {
	service.HTTPUpstream
	t         *testing.T
	failFirst bool
	calls     []int64
}

func (u *upgradeSpare) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.calls = append(u.calls, accountID)
	payload, err := io.ReadAll(req.Body)
	require.NoError(u.t, err)
	require.Equal(u.t, "gpt-6.3-astra", gjson.GetBytes(payload, "model").String())
	require.Equal(u.t, "test", gjson.GetBytes(payload, "prompt_cache_key").String())
	require.Equal(u.t, 132000, len(gjson.GetBytes(payload, "instructions").String()))
	checkUpgradeCodexTools(u.t, payload, req.Header, false)
	if u.failFirst && accountID == 9911 {
		return &http.Response{StatusCode: 503, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"service unavailable"}}`))}, nil
	}
	body := `{"id":"resp_healthy","object":"response","model":"gpt-6.3-astra","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":33000,"input_tokens_details":{"cached_tokens":24000},"output_tokens":3,"total_tokens":33003}}`
	mime := "application/json"
	if gjson.GetBytes(payload, "stream").Bool() {
		mime = "text/event-stream"
		body = "data: " + `{"type":"response.created","response":{"id":"resp_healthy"}}` + "\n\ndata: " + `{"type":"response.output_text.delta","delta":"ok"}` + "\n\ndata: " + `{"type":"response.completed","response":` + body + "}\n\n"
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {mime}, "X-Request-Id": {"req_spare"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// Drive the actual handler's exclusion loop through a real WS first hop. The
// spare HTTP transport records exactly which account received the second hop.
func TestResponsesUpgradeCapacityRoutesToSpare(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		fallback bool
	}{
		{"capacity", true}, {"stream", true}, {"two-spares", true}, {"EOF", false}, {"unknown", false}, {"after-start", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			var starts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := coderws.Accept(w, r, nil)
				if err != nil {
					t.Errorf("upgrade: %v", err)
					return
				}
				defer conn.CloseNow()
				ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
				defer cancel()
				conn.SetReadLimit(512 << 10)
				_, frame, err := conn.Read(ctx)
				if err != nil {
					t.Errorf("read turn: %v", err)
					return
				}
				starts.Add(1)
				checkUpgradeCodexTools(t, frame, r.Header, true)
				if gjson.GetBytes(frame, "model").String() != "gpt-6.3-astra" {
					t.Error("wrong model")
				}
				switch tc.mode {
				case "EOF":
					return
				case "unknown":
					_ = conn.Close(coderws.StatusTryAgainLater, "lease expired")
					return
				case "after-start":
					_ = conn.Write(ctx, coderws.MessageText, []byte(`{"type":"response.created","response":{"id":"resp_inflight"}}`))
					_ = conn.Write(ctx, coderws.MessageText, []byte(`{"type":"response.output_text.delta","delta":"started"}`))
				}
				_ = conn.Close(coderws.StatusTryAgainLater, "no available account")
			}))
			defer server.Close()
			groupID := int64(133)
			accounts := []service.Account{
				{ID: 9910, Name: "preferred", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Priority: 1, Credentials: map[string]any{"api_key": "test-primary", "base_url": server.URL}, Extra: map[string]any{service.OpenAIWSUpgradeMinBytesExtraKey: 131072}},
				{ID: 9911, Name: "spare", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Priority: 10, Credentials: map[string]any{"api_key": "test-spare", "base_url": "https://fallback.invalid"}},
			}
			if tc.mode == "two-spares" {
				accounts = append(accounts, service.Account{ID: 9912, Name: "second-spare", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Priority: 20, Credentials: map[string]any{"api_key": "test-spare2", "base_url": "https://spare2.invalid"}})
			}
			cfg := &config.Config{RunMode: config.RunModeSimple}
			cfg.Default.RateMultiplier = 1
			cfg.Security.URLAllowlist.AllowInsecureHTTP = true
			cfg.Gateway.MaxAccountSwitches = 2
			accountRepo := &openAIWSFailoverHandlerAccountRepoStub{accounts: accounts}
			upstream := &upgradeSpare{t: t, failFirst: tc.mode == "two-spares"}
			rateLimitSvc := service.NewRateLimitService(accountRepo, nil, cfg, nil, nil)
			billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billingCacheSvc.Stop)
			gatewaySvc := service.NewOpenAIGatewayService(accountRepo, nil, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), rateLimitSvc, billingCacheSvc, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
			h := NewOpenAIGatewayHandler(gatewaySvc, service.NewConcurrencyService(nil), billingCacheSvc, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			body := fmt.Sprintf(`{"model":"gpt-6.3-astra","instructions":"%s","input":[`+upgradeCodexDeclarations+`,{"role":"user","content":"synthetic"},{"type":"function_call","namespace":"multi_agent","name":"list_agents","arguments":"{}","call_id":"call_A"},{"type":"function_call_output","call_id":"call_A","output":"synthetic-tool-output"}],"stream":%t,"prompt_cache_key":"test","reasoning":{"context":"all_turns","effort":"low"},"parallel_tool_calls":false,"client_metadata":{"ws_request_header_x_openai_internal_codex_responses_lite":"true"} }`, strings.Repeat("q", 132000), tc.mode != "capacity")
			if tc.mode == "capacity" {
				body = strings.Replace(body, `,"client_metadata":{"ws_request_header_x_openai_internal_codex_responses_lite":"true"}`, "", 1)
			}
			c.Request = httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request.Header.Set("User-Agent", "Codex Desktop/0.180.0")
			if tc.mode != "two-spares" {
				c.Request.Header.Set("X-OpenAI-Internal-Codex-Responses-Lite", "true")
			}
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 1803, GroupID: &groupID, UserID: 1703, User: &service.User{ID: 1703, Status: service.StatusActive}, Group: &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive}})
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 1703})
			h.Responses(c)
			require.EqualValues(t, 1, starts.Load())
			if tc.fallback {
				want := []int64{9911}
				if tc.mode == "two-spares" {
					want = append(want, 9912)
				}
				require.Equal(t, want, upstream.calls)
				require.Equal(t, http.StatusOK, rec.Code)
				require.Contains(t, rec.Body.String(), "resp_healthy")
				require.Contains(t, rec.Body.String(), `"cached_tokens":24000`)
				require.Contains(t, rec.Body.String(), `"output_tokens":3`)
				if tc.mode != "capacity" {
					require.Contains(t, rec.Body.String(), "response.completed")
				}
			} else {
				require.Empty(t, upstream.calls, "ambiguous or consumed request must not be resent")
				require.NotContains(t, rec.Body.String(), "resp_healthy")
			}
		})
	}
}

const upgradeCodexDeclarations = `{"type":"additional_tools","role":"developer","id":"at_fixture","tools":[{"type":"namespace","name":"multi_agent","tools":[{"name":"list_agents","type":"function","parameters":{"type":"object","properties":{},"required":[]}}]},{"type":"namespace","name":"computer_use","tools":[{"name":"js","type":"function","parameters":{"type":"object","properties":{"code":{"type":"string"}}}}]}]}`

func checkUpgradeCodexTools(t *testing.T, data []byte, headers http.Header, ws bool) {
	t.Helper()
	if !ws && headers.Get("X-OpenAI-Internal-Codex-Responses-Lite") != "true" {
		t.Error("HTTP spare lost Lite routing signal")
	}
	if ws && gjson.GetBytes(data, "client_metadata.ws_request_header_x_openai_internal_codex_responses_lite").String() != "true" {
		t.Error("lost WS Lite signal")
	}
	if gjson.GetBytes(data, "tools").Exists() {
		t.Error("tool hoist")
	}
	if gjson.GetBytes(data, "input.2.namespace").String() != "multi_agent" || gjson.GetBytes(data, "input.3.output").String() != "synthetic-tool-output" {
		t.Error("invalid call history")
	}
	if gjson.GetBytes(data, "input.0").Raw != upgradeCodexDeclarations {
		t.Errorf("declarations changed %s", gjson.GetBytes(data, "input.0").Raw)
	}
}
