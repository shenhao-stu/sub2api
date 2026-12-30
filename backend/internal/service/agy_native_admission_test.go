//go:build unit

package service

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const agyLimitFixture = `{"error":{"code":400,"message":"private provider message","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"gemini_throttle_unknown","metadata":{"upstream_status":"429","upstream_type":"RESOURCE_EXHAUSTED","reason":"RESOURCE_EXHAUSTED","attempts":"1"}}]}}`
const agyMemoFixture = `{"error":{"code":400,"message":"private","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"gemini_throttle_unknown","metadata":{"upstream_status":"429","upstream_type":"throttle_memo","reason":"throttled_recently","refusals":"1","refused_at":"%s","held_until":"%s"}}]}}`

func TestAGYScopedNativeError(t *testing.T) {
	now := time.Now().Add(-time.Second)
	stamp := func(delta time.Duration) string { return now.Add(delta).UTC().Format(time.RFC3339Nano) }
	memo := fmt.Sprintf(agyMemoFixture, stamp(0), stamp(time.Minute))
	for _, tc := range []struct {
		name, raw, kind string
		want            int
	}{
		{"upstream", agyLimitFixture, "agy_resource_limit", 429},
		{"memo", memo, "agy_local_hold", 429},
		{"expired", fmt.Sprintf(agyMemoFixture, stamp(-2*time.Minute), stamp(-time.Minute)), "http_error", 400},
		{"actual-filter", strings.Replace(agyLimitFixture, "gemini_throttle_unknown", "gemini_content_rejected", 1), "http_error", 400},
		{"missing-header", agyLimitFixture, "http_error", 400},
		{"no-opt-in", agyLimitFixture, "http_error", 400},
		{"caller-header", agyLimitFixture, "http_error", 400},
		{"duplicate", strings.Replace(agyLimitFixture, `"attempts"`, `"attempts":"2","attempts"`, 1), "http_error", 400},
		{"ambiguous", agyLimitFixture + "{}", "http_error", 400},
		{"extra", strings.Replace(agyLimitFixture, `"message"`, `"usage":{},"message"`, 1), "http_error", 400},
		{"invalid", `{"error":{"message":"RESOURCE_EXHAUSTED","code":400}}`, "http_error", 400},
		{"not-first", strings.Replace(agyLimitFixture, `"attempts":"1"`, `"attempts":"2"`, 1), "http_error", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newGeminiNativeTestContext(t)
			c.Request.URL.Path = agyPath
			s := newGeminiSignalService("application/json; charset=UTF-8", tc.raw)
			st := s.httpUpstream.(*geminiCompatHTTPUpstreamStub)
			st.response.StatusCode = 400
			st.response.Header.Set(agyReceiptHeader, agyWireID)
			a := geminiSignalTestAccount()
			a.Extra = map[string]any{AccountExtraUpstreamRequestIDHeader: agyReceiptHeader}
			switch tc.name {
			case "no-opt-in":
				a.Extra = nil
			case "caller-header":
				c.Request.Header.Set(agyReceiptHeader, agyClientID)
			case "missing-header":
				st.response.Header.Del(agyReceiptHeader)
			}
			r, err := s.ForwardNative(c.Request.Context(), c, a, agyModel, "streamGenerateContent", true, []byte(`{"contents":[{"role":"user","parts":[{"text":"call save"}]}],"tools":[{"functionDeclarations":[{"name":"save"}]}]}`))
			require.Error(t, err)
			require.Nil(t, r)
			require.Equal(t, 1, st.calls)
			require.Equal(t, tc.want, rec.Code)
			var retry *UpstreamFailoverError
			require.NotErrorAs(t, err, &retry)
			require.True(t, IsResponseCommitted(c))
			events := c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
			require.Len(t, events, 1)
			require.Equal(t, tc.kind, events[0].Kind)
			require.Equal(t, 400, events[0].UpstreamStatusCode)
			if tc.want == 429 {
				require.Equal(t, agyWireID, events[0].UpstreamRequestID)
				require.NotEmpty(t, rec.Header().Get("Retry-After"))
				require.Contains(t, rec.Body.String(), `"status":"RESOURCE_EXHAUSTED"`)
				require.NotContains(t, rec.Body.String(), "private")
				require.NotContains(t, rec.Body.String(), agyWireID)
			} else {
				require.Equal(t, tc.raw, rec.Body.String())
				require.Empty(t, rec.Header().Get("Retry-After"))
			}
		})
	}
}
func TestAGYAdmissionBodyCompleteness(t *testing.T) {
	c, _ := newGeminiNativeTestContext(t)
	a := geminiSignalTestAccount()
	a.Extra = map[string]any{AccountExtraUpstreamRequestIDHeader: agyReceiptHeader}
	for _, b := range []string{agyLimitFixture, agyLimitFixture + strings.Repeat(" ", 10000)} {
		r := &http.Response{Header: http.Header{}, Body: io.NopCloser(strings.NewReader(b))}
		r.Header.Set(agyReceiptHeader, agyWireID)
		r.Header.Set("Content-Type", "application/json")
		r.StatusCode = 400
		r.ContentLength = int64(len(b) + 1)
		if len(b) > 8192 {
			r.ContentLength = -1
		}
		require.NoError(t, agyAdmissionError(c, a, r, "generateContent"))
		original, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, b, string(original))
	}
}
func TestAGYSignalAuditOnly(t *testing.T) {
	c, _ := newGeminiNativeTestContext(t)
	c.Request.URL.Path = agyPath
	s := newGeminiSignalService("text/event-stream", "data: "+`{"error":{"code":400,"message":"Please use positive and appropriate prompts.","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"content_filter"}]}}`+"\n\n")
	st := s.httpUpstream.(*geminiCompatHTTPUpstreamStub)
	st.response.Header.Set(agyReceiptHeader, agyWireID)
	st.response.Header.Del("x-request-id")
	a := geminiSignalTestAccount()
	a.Extra = map[string]any{AccountExtraUpstreamRequestIDHeader: agyReceiptHeader}
	result, _ := s.ForwardNative(c.Request.Context(), c, a, agyModel, "streamGenerateContent", true, []byte(`{"contents":[{"role":"user","parts":[{"text":"synthetic"}]}]}`))
	if result != nil {
		require.NotEqual(t, agyWireID, result.RequestID)
	}
	require.Equal(t, 1, st.calls)
	events := c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
	require.Equal(t, agyWireID, events[0].UpstreamRequestID)
}

// The control plane was replaced twice on 2026-12-29 while turns were running. The broken
// connection left no row here, so nothing ever told the site that the turn had ended.
func TestAGYCutStreamLeavesItsRecord(t *testing.T) {
	text := `data: {"candidates":[{"content":{"parts":[{"text":"part"}],"role":"model"}}]}` + "\n\n"
	for name, tc := range map[string]struct {
		sse, header string
		gone        bool
		recorded    bool
	}{
		"before any output":      {sse: "", header: agyReceiptHeader, recorded: true},
		"in the answer":          {sse: text, header: agyReceiptHeader, recorded: true},
		"after counted tokens":   {sse: geminiAbortUsageChunk, header: agyReceiptHeader},
		"after the finish":       {sse: `data: {"candidates":[{"finishReason":"STOP"}]}` + "\n\n", header: agyReceiptHeader},
		"after an image":         {sse: `data: {"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"aGVsbG8="}}],"role":"model"}}]}` + "\n\n", header: agyReceiptHeader},
		"the client left":        {sse: text, header: agyReceiptHeader, gone: true},
		"another Gemini account": {sse: text},
	} {
		t.Run(name, func(t *testing.T) {
			body := []byte(`{"contents":[{"role":"user","parts":[{"text":"synthetic"}]}]}`)
			s, c, _ := newGeminiAbortingStreamService(t, agyPath, body, tc.sse, tc.gone)
			st := s.httpUpstream.(*geminiCompatHTTPUpstreamStub)
			st.response.Header.Set(agyReceiptHeader, agyWireID)
			a := geminiSignalTestAccount()
			a.Extra = map[string]any{AccountExtraUpstreamRequestIDHeader: tc.header}
			result, err := s.ForwardNative(c.Request.Context(), c, a, "gemini-3-pro-image", "streamGenerateContent", true, body)
			require.Equal(t, 1, st.calls)
			if !tc.recorded {
				require.Error(t, err)
				require.Nil(t, result)
				require.Empty(t, GetOpsStreamErrors(c))
				return
			}
			require.NoError(t, err)
			require.Equal(t, ClaudeUsage{}, result.Usage)
			require.Zero(t, result.ImageCount)
			require.NotEqual(t, agyWireID, result.RequestID)
			events := c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
			require.Len(t, events, 1)
			require.Equal(t, agyWireID, events[0].UpstreamRequestID)
			require.Equal(t, http.StatusBadGateway, events[0].UpstreamStatusCode)
			require.Len(t, GetOpsStreamErrors(c), 1)
			require.True(t, GetOpsStreamErrors(c)[0].CountTowardsSLA)
		})
	}
}
