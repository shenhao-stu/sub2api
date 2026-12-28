//go:build unit

package service

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const agyQuotaRefusal = `{"error":{"code":429,"message":"busy","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"gemini_pool_overloaded","metadata":{"reason":"gemini_pool_overloaded","retry_after":"7062"}}]}}`

func TestAGYQuotaBackoffNative(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stream, ok bool
	}{
		{"generate", false, true}, {"stream", true, true}, {"no-turn", true, false}, {"client-turn", false, false}, {"two-turns", true, false}, {"no-budget", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newGeminiNativeTestContext(t)
			c.Request.URL.Path = agyPath
			s := newGeminiSignalService("application/json", agyQuotaRefusal)
			stub := s.httpUpstream.(*geminiCompatHTTPUpstreamStub)
			stub.response.StatusCode = 429
			stub.response.Header.Set(agyReceiptHeader, agyWireID)
			a := geminiSignalTestAccount()
			a.Credentials["pool_mode"] = true
			a.Credentials["pool_mode_retry_count"] = 1
			a.Extra = map[string]any{AccountExtraUpstreamRequestIDHeader: agyReceiptHeader, "agy_queue_budget_ms": float64(450000)}
			switch tc.name {
			case "no-turn":
				stub.response.Header.Del(agyReceiptHeader)
			case "client-turn":
				c.Request.Header.Set(agyReceiptHeader, agyClientID)
			case "two-turns":
				stub.response.Header.Add(agyReceiptHeader, agyClientID)
			case "no-budget":
				delete(a.Extra, "agy_queue_budget_ms")
			}
			action := "generateContent"
			if tc.stream {
				action = "streamGenerateContent"
			}
			r, err := s.ForwardNative(c.Request.Context(), c, a, agyModel, action, tc.stream, geminiSignalTestRequest())
			require.Nil(t, r)
			var f *UpstreamFailoverError
			require.ErrorAs(t, err, &f)
			require.Equal(t, 1, stub.calls)
			require.Equal(t, tc.ok, f.RespectAGYQuota(a))
			require.Equal(t, tc.ok, f.ExcludeFromRetry)
			require.False(t, c.Writer.Written())
			require.Empty(t, rec.Header().Get("Retry-After"))
			require.Len(t, upstreamErrorEventsFromContext(t, c), 1)
			if tc.ok {
				require.Equal(t, 7062, f.AGYQuotaDelay())
				f.agyQuotaUntil = time.Now().Add(-time.Second)
				require.Zero(t, f.AGYQuotaDelay())
			}
		})
	}
}

func TestAGYQuotaBackoffRejectsAmbiguity(t *testing.T) {
	a := geminiSignalTestAccount()
	a.Credentials["pool_mode"] = true
	a.Extra = map[string]any{AccountExtraUpstreamRequestIDHeader: agyReceiptHeader, "agy_queue_budget_ms": 450000}
	makeError := func(body string) *UpstreamFailoverError {
		h := make(http.Header)
		h.Set(agyReceiptHeader, agyWireID)
		return &UpstreamFailoverError{StatusCode: 429, ResponseHeaders: h, ResponseBody: []byte(body), RetryableOnSameAccount: true}
	}
	for _, pair := range [][2]string{
		{`"7062"`, `0`}, {`"7062"`, `"07"`}, {`"7062"`, `"4"`}, {`"7062"`, `"604801"`},
		{`"7062"`, `"12","retry_after":"9"`}, {`"7062"`, `"9","attempt_count":"1"`},
		{`"7062"`, `"9","usage":null`}, {`"error":`, `"usageMetadata":{},"error":`},
		{"RESOURCE_EXHAUSTED", "UNAVAILABLE"}, {"google.rpc.ErrorInfo", "google.rpc.RetryInfo"},
		{"gemini_pool_overloaded", "gemini_throttle_unknown"}, {`"code":429`, `"code":503`},
		{`"details":`, `"candidates":[],"details":`}, {"metadata", "Metadata"},
	} {
		f := makeError(strings.Replace(agyQuotaRefusal, pair[0], pair[1], 1))
		require.False(t, f.RespectAGYQuota(a), pair[1])
		require.False(t, f.ExcludeFromRetry)
		require.Zero(t, f.AGYQuotaDelay())
	}
	for _, mutate := range []func(*UpstreamFailoverError){
		func(f *UpstreamFailoverError) { f.BoundUpstreamPassthrough = true },
		func(f *UpstreamFailoverError) { f.StreamFailedFrame = &OpenAIStreamFailedFrame{} },
		func(f *UpstreamFailoverError) { f.RetryableOnSameAccount = false },
		func(f *UpstreamFailoverError) { f.NextAccountAction = NextAccountStop },
		func(f *UpstreamFailoverError) { f.ResponseHeaders.Set(agyReceiptHeader, "invalid") },
		func(f *UpstreamFailoverError) { f.ResponseBody = append(f.ResponseBody, '{') },
	} {
		f := makeError(agyQuotaRefusal)
		mutate(f)
		require.False(t, f.RespectAGYQuota(a))
		require.Zero(t, f.AGYQuotaDelay())
	}
}
