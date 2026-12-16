//go:build unit

package service

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// A relay can send a structured failure over an intact connection. Once
// output is committed, neither transport may turn that event into a retry,
// a completed response or inferred usage.
func TestNestedHTTP2StreamFailureOnCleanHTTPTransport(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, proto := range []int{1, 2} {
		for _, kind := range []string{"response.output_text.delta", "response.reasoning_summary_text.delta", "response.function_call_arguments.delta"} {
			t.Run(fmt.Sprintf("HTTP%d/%s", proto, kind), func(t *testing.T) {
				var calls atomic.Int32
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("X-Request-Id", "synthetic-peer")
					fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_synthetic\"}}\n\n")
					fmt.Fprintf(w, "event: %s\ndata: {\"type\":%q,\"delta\":\"partial\"}\n\n", kind, kind)
					w.(http.Flusher).Flush()
					fmt.Fprint(w, "event: response.failed\ndata: "+`{"response":{"error":{"code":"upstream_http2_stream_error","message":"Upstream HTTP/2 stream failed"},"id":"resp_synthetic","model":"gpt-6.2-sol","object":"response","output":[],"status":"failed"},"sequence_number":0,"type":"response.failed"}`+"\n\n")
				}))
				server.EnableHTTP2 = proto == 2
				server.StartTLS()
				defer server.Close()
				client := server.Client()
				client.Timeout = 5 * time.Second
				resp, err := client.Post(server.URL, "application/json", nil)
				require.NoError(t, err)
				defer resp.Body.Close()
				require.Equal(t, proto, resp.ProtoMajor)
				require.Equal(t, http.StatusOK, resp.StatusCode)
				svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize, LogUpstreamErrorBody: true}}}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				c.Request.Header.Set("User-Agent", "pi/1.7.0")
				result, err := svc.handleStreamingResponse(c.Request.Context(), resp, c, &Account{ID: 9091, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, time.Now(), "gpt-6.2-sol", "gpt-6.2-sol")
				require.Error(t, err)
				var failover *UpstreamFailoverError
				require.False(t, errors.As(err, &failover))
				require.EqualValues(t, 1, calls.Load())
				require.Contains(t, rec.Body.String(), "partial")
				require.Contains(t, rec.Body.String(), "upstream_http2_stream_error")
				require.NotContains(t, rec.Body.String(), "response.completed")
				require.NotNil(t, result)
				require.False(t, openAIUsageHasTokens(result.usage))
				list := c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
				require.Len(t, list, 1)
				require.Equal(t, openAIStreamFailedAfterOutputKind, list[0].Kind)
				require.Equal(t, "synthetic-peer", list[0].UpstreamRequestID)
				require.Equal(t, http.StatusBadGateway, list[0].UpstreamStatusCode)
				require.Contains(t, list[0].Detail, "upstream_http2_stream_error")
			})
		}
	}
}
