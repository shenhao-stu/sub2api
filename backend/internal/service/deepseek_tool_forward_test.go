//go:build unit

package service

import (
	"context"
	"encoding/json"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDeepSeekToolForwardErrors(t *testing.T) {
	for _, tt := range []struct {
		tool            string
		status          int
		raw, code       string
		scoped, neutral bool
	}{
		{"fetch", 404, `{"error":{"message":"failed to fetch URL (request_id: SECRET)","code":"not_found_error"}}`, "deepseek_fetch_unavailable", true, true},
		{"fetch", 404, "404 page not found SECRET", "deepseek_tool_not_found", false, false},
		{"search", 404, `{"error":{"message":"failed to fetch URL","code":"not_found_error"}}`, "deepseek_tool_not_found", false, false},
		{"fetch", 504, "SECRET", "deepseek_tool_timeout", false, true},
		{"fetch", 429, `{"error":{"message":"SECRET"}}`, "deepseek_tool_rate_limited", false, true},
		{"fetch", 403, "SECRET", "deepseek_tool_access_denied", false, false},
		{"fetch", 200, `{"content":"text"}`, "", false, false},
		{"fetch", 200, `{"content":""}`, "", false, false},
	} {
		t.Run(tt.tool+http.StatusText(tt.status), func(t *testing.T) {
			a := &Account{ID: 13, Platform: PlatformDeepseek, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fake", "base_url": "https://relay.example", "api_protocol": "adaptive", "model_mapping": map[string]any{"deepseek-tools-fetch": "deepseek-tools-fetch", "deepseek-tools-search": "deepseek-tools-search"}}}
			resp := newJSONResponse(tt.status, tt.raw)
			resp.Header.Set("X-Request-ID", "aabbccdd-aabb-4aaf-bfcd-001122334455")
			resp.Header.Set("Retry-After", "4")
			upstream := &httpUpstreamRecorder{resp: resp}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			w := httptest.NewRecorder()
			route := "/v1/tools/" + tt.tool
			engine := gin.New()
			engine.POST(route, func(c *gin.Context) {
				payload := []byte(`{"url":"https://example.com/SECRET"}`)
				if tt.tool == "search" {
					payload = []byte(`{"query":"SECRET"}`)
				}
				result, err := svc.ForwardDeepSeekTool(context.Background(), c, a, DeepSeekToolModel(route), payload)
				if tt.status == 200 {
					require.NoError(t, err)
					if strings.Contains(tt.raw, "text") {
						require.NotNil(t, result)
						require.EqualValues(t, 1, result.WebSearchCalls)
					} else {
						require.Nil(t, result)
					}
					return
				}
				require.Error(t, err)
				require.Nil(t, result)
				if tt.neutral {
					require.ErrorIs(t, err, errDeepSeekToolScoped)
				} else {
					require.NotErrorIs(t, err, errDeepSeekToolScoped)
				}
				require.Equal(t, tt.scoped, IsOpsRequestScopedError(c))
				require.Equal(t, tt.status, c.GetInt(OpsUpstreamStatusCodeKey))
				events := c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
				require.Len(t, events, 1)
				require.Equal(t, tt.code, events[0].Reason)
				require.Equal(t, resp.Header.Get("X-Request-ID"), events[0].UpstreamRequestID)
				b, _ := json.Marshal(events)
				require.NotContains(t, string(b), "SECRET")
				require.NotContains(t, w.Body.String(), "SECRET")
				require.Contains(t, w.Body.String(), tt.code)
			})
			engine.ServeHTTP(w, httptest.NewRequest("POST", route, nil))
			require.Len(t, upstream.requests, 1)
			require.Equal(t, tt.status, w.Code)
			if tt.status == 429 {
				require.Equal(t, "4", w.Header().Get("Retry-After"))
			} else {
				require.Empty(t, w.Header().Get("Retry-After"))
			}
		})
	}
}
func TestDeepSeekToolSearchLimits(t *testing.T) {
	for _, n := range []int{0, 128, 129, 10000, 10001} {
		body, _ := json.Marshal(map[string]any{"query": strings.Repeat("字", n), "ori_question": strings.Repeat("q", n)})
		require.Equal(t, n > 0 && n <= 10000, ValidateDeepSeekToolBody("deepseek-tools-search", body) == nil)
	}
}
