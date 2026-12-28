package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const agyQuotaJSON = `{"error":{"code":429,"message":"busy","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"gemini_pool_overloaded","metadata":{"reason":"gemini_pool_overloaded","retry_after":"7062"}}]}}`

func quotaFailure(body string) *service.UpstreamFailoverError {
	return &service.UpstreamFailoverError{ResponseHeaders: http.Header{"X-Agy-Request-Id": {"68842d9c-90ae-413e-b827-12b7b8658932"}}, StatusCode: 429, ResponseBody: []byte(body), RetryableOnSameAccount: true, SameAccountRetryDelay: time.Nanosecond}
}

func TestAGYLongQuotaRejection(t *testing.T) {
	ctx := context.Background()
	a := queuePeer()
	f := quotaFailure(agyQuotaJSON)
	fs := NewFailoverState(3, false)
	u := new(mockTempUnscheduler)
	fs.limitAGYRequeue(a, f)
	action := fs.HandleFailoverError(ctx, u, a.ID, a.Platform, a.GetPoolModeRetryCount(), f)
	require.Equal(t, FailoverContinue, action)
	require.Contains(t, fs.FailedAccountIDs, a.ID, "must skip this pool and allow existing alternative selection")
	require.NotContains(t, fs.FailedAccountIDs, a.ID+1)
	require.Zero(t, fs.SameAccountRetryCount[a.ID])
	require.Empty(t, u.calls)
	require.Empty(t, fs.agyQueueSpentMS)
	require.False(t, fs.ForceCacheBilling)
	require.Equal(t, FailoverExhausted, fs.HandleSelectionExhausted(ctx))
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	(&GatewayHandler{}).handleGeminiFailoverExhausted(c, fs.LastFailoverErr)
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	require.Equal(t, "7062", w.Header().Get("Retry-After"))
	require.NotContains(t, w.Body.String(), "gemini_pool_overloaded")
}

// The previous turn's Retry-After must not leak into a successful recovery,
// or replace a different provider's final error.
func TestAGYLongQuotaOnlyFinalResponseCarriesDelay(t *testing.T) {
	for _, final := range []int{200, 429, 503} {
		a := queuePeer()
		f := quotaFailure(agyQuotaJSON)
		fs := NewFailoverState(3, true)
		fs.SetBoundAccountID(a.ID)
		u := new(mockTempUnscheduler)
		fs.limitAGYRequeue(a, f)
		require.Equal(t, FailoverContinue, fs.HandleFailoverError(context.Background(), u, a.ID, a.Platform, 1, f))
		require.False(t, fs.ForceCacheBillingFor(a.ID))
		require.Contains(t, fs.nonRetryableAccountIDs, a.ID)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		if final == 200 {
			c.String(200, "ok")
		} else {
			next := &service.UpstreamFailoverError{StatusCode: final}
			fs.HandleFailoverError(context.Background(), u, a.ID+1, a.Platform, 0, next)
			(&GatewayHandler{}).handleGeminiFailoverExhausted(c, fs.LastFailoverErr)
		}
		require.Equal(t, final, w.Code)
		require.Empty(t, w.Header().Get("Retry-After"))
		require.Empty(t, u.calls)
	}
}
