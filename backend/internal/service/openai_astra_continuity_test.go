//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const astraNativeStart = `{"model":"gpt-6.3-astra","stream":true,"store":false,"prompt_cache_key":"shared-cache","reasoning":{"effort":"disabled","context":"all_turns"},"include":["reasoning.encrypted_content"],"tool_choice":"auto","parallel_tool_calls":false,"input":[{"type":"additional_tools","role":"developer","id":"at_demo","tools":[{"type":"namespace","name":"job","tools":[{"type":"function","name":"status","parameters":{"type":"object","properties":{}}}]}]},{"type":"message","role":"user","content":"status"}`

func astraTestRequest(uid string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	g := int64(26)
	c.Set("api_key", &APIKey{ID: 103, UserID: 203, GroupID: &g})
	for k, v := range map[string]string{"User-Agent": "codex_cli_rs/0.180.0", "Content-Type": "application/json", responsesLiteHeader: "true", "Session-Id": "same", "Thread-Id": "lane", AccountAffinityHeader: uid} {
		c.Request.Header.Set(k, v)
	}
	return c
}
func astraTestPolicy() map[string]any {
	return map[string]any{OpenAIWSUpgradeMinBytesExtraKey: 131072, OpenAIWSAstraPersistentScopeExtraKey: "26:103", "openai_responses_supported": true}
}
func TestAstraScopedShortBodySelection(t *testing.T) {
	body := astraNativeStart + `]}`
	p := newWSUpgradeProvider(t)
	a := p.account(astraTestPolicy())
	selected := func(c *gin.Context, raw string) bool {
		req := httptest.NewRequest("POST", "https://example.test/v1/responses", nil)
		req.Header.Set(responsesLiteHeader, "true")
		return astraPersistentWS(scopeOpenAIResponsesTransport(req, c, a, []byte(raw)))
	}
	c := astraTestRequest("9")
	require.True(t, selected(c, body))
	for _, s := range []string{"", "0", "bad", "1,2", " 9"} {
		require.False(t, selected(astraTestRequest(s), body))
	}
	for _, k := range []string{"26:104", "25:103", "", "garbage"} {
		a.Extra[OpenAIWSAstraPersistentScopeExtraKey] = k
		require.False(t, selected(c, body))
	}
	a.Extra = astraTestPolicy()
	a.Extra[OpenAIWSUpgradeMinBytesExtraKey] = 0
	require.False(t, selected(c, body))
	a.Extra = astraTestPolicy()
	for _, kv := range [][2]string{{"disabled", "high"}, {"gpt-6.3-astra", "gpt-6.2-sol"}, {"all_turns", "latest"}, {"shared-cache", ""}, {`"stream":true`, `"stream":false`}, {`"store":false`, `"store":true`}, {`"store":false`, `"store":false,"previous_response_id":"prior"`}, {`"store":false`, `"store":false,"conversation":"other"`}} {
		require.False(t, selected(c, strings.Replace(body, kv[0], kv[1], 1)), kv)
	}
	next := astraNativeStart + `,{"type":"configuration_update","reasoning":{"effort":"xhigh"}}`
	require.False(t, selected(c, next+`]}`))
	require.True(t, selected(c, next+`,{"type":"configuration_update","reasoning":{"effort":"disabled"}}]}`))
	c.Request.Header.Add(AccountAffinityHeader, "10")
	require.False(t, selected(c, body))
	c = astraTestRequest("9")
	c.Set("api_key", nil)
	require.False(t, selected(c, body))
}

func TestAstraScopedShortTurnContinuation(t *testing.T) {
	const reasoning = `{"type":"reasoning","summary":[],"encrypted_content":"c2a_v51_encrypted:synthetic"}`
	const call = `{"type":"function_call","namespace":"job","name":"status","call_id":"call_abc","arguments":"{}"}`
	const result = `{"type":"function_call_output","call_id":"call_abc","output":"done"}`
	const start = astraNativeStart + `]}`
	const next = astraNativeStart + `,` + reasoning + `,` + call + `,` + result + `]}`
	for _, kind := range []string{"same", "user", "thread", "session", "changed_echo", "other_branch", "handshake", "other_mode", "not_enabled"} {
		t.Run(kind, func(t *testing.T) {
			p := newWSUpgradeProvider(t)
			p.httpLimit = 131072
			svc, a := newWSUpgradeService(), p.account(astraTestPolicy())
			if kind == "handshake" {
				p.wsStatus = 503
			}
			if kind == "not_enabled" {
				delete(a.Extra, OpenAIWSAstraPersistentScopeExtraKey)
			}
			p.onTurn = func(n int, b []byte, send func(string)) bool {
				if n > 1 {
					sendWSUpgradeAnswer(n, send)
					return true
				}
				send(`{"type":"response.created","response":{"id":"resp_t"}}`)
				send(`{"type":"response.output_item.done","output_index":0,"item":` + reasoning + `}`)
				send(`{"type":"response.output_item.done","output_index":1,"item":` + call + `}`)
				send(`{"type":"response.completed","response":{"id":"resp_t","status":"completed","output":[` + reasoning + `,` + call + `],"usage":{"input_tokens":244,"output_tokens":20}}}`)
				return true
			}
			ctx := astraTestRequest("9")
			first := start
			if kind == "other_mode" {
				first = strings.Replace(first, "disabled", "xhigh", 1)
			}
			r, err := svc.Forward(context.Background(), ctx, a, []byte(first))
			require.NoError(t, err)
			if kind == "handshake" || kind == "other_mode" || kind == "not_enabled" {
				require.Empty(t, p.received())
				require.Equal(t, 1, p.https)
				return
			}
			require.Equal(t, 244, r.Usage.InputTokens)
			require.Equal(t, 20, r.Usage.OutputTokens)
			require.Len(t, p.received(), 1)
			require.Equal(t, "job", gjson.GetBytes(p.received()[0], "input.0.tools.0.name").String())
			ctx = astraTestRequest("9")
			follow := next
			switch kind {
			case "user":
				ctx.Request.Header.Set(AccountAffinityHeader, "10")
			case "session":
				ctx.Request.Header.Set("Session-Id", "other")
			case "thread":
				ctx.Request.Header.Set("Thread-Id", "other")
			case "changed_echo":
				follow = strings.Replace(follow, "synthetic", "other", 1)
			case "other_branch":
				follow = strings.Replace(follow, `"content":"status"`, `"content":"different"`, 1)
			}
			r, err = svc.Forward(context.Background(), ctx, a, []byte(follow))
			require.NoError(t, err)
			require.Zero(t, p.https)
			frames := p.received()
			require.Len(t, frames, 2)
			b := frames[1]
			require.NotContains(t, string(b), "encrypted_content\":")
			require.NotContains(t, string(b), "c2a_v51")
			require.Equal(t, 200, r.Usage.InputTokens)
			require.Equal(t, 40, r.Usage.CacheReadInputTokens)
			require.Equal(t, 7, r.Usage.OutputTokens)
			if kind == "same" {
				require.Equal(t, "resp_t", gjson.GetBytes(b, "previous_response_id").Str)
				require.JSONEq(t, `[`+result+`]`, gjson.GetBytes(b, "input").Raw)
			} else {
				require.False(t, gjson.GetBytes(b, "previous_response_id").Exists())
				require.Equal(t, 4, len(gjson.GetBytes(b, "input").Array()))
			}
		})
	}
}
