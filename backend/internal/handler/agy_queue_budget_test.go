package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

const geminiBusy = `{"error":{"code":503,"message":"busy","status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"gemini_pool_overloaded","metadata":{"delivery":"not_dispatched","attempt_count":"0","queue_wait_ms":"10023","queue_limit_ms":"10000","reason":"gemini_pool_overloaded","retry_after":"1"}}]}}`

func queuePeer() *service.Account {
	return &service.Account{ID: 42, Platform: service.PlatformGemini, Type: service.AccountTypeAPIKey, Extra: map[string]any{"agy_queue_budget_ms": float64(20000), service.AccountExtraUpstreamRequestIDHeader: "X-AGY-Request-Id"}, Credentials: map[string]any{"pool_mode": true, "pool_mode_retry_count": 1}}
}
func queueError(body string) *service.UpstreamFailoverError {
	return &service.UpstreamFailoverError{StatusCode: http.StatusServiceUnavailable, ResponseBody: []byte(body), SameAccountRetryDelay: time.Nanosecond}
}

func TestAGYQueueBudgetPreservesRecoveryAndStopsReselection(t *testing.T) {
	ctx := context.Background()
	a := queuePeer()
	fs := NewFailoverState(10, true)
	fs.SetBoundAccountID(a.ID)
	u := new(mockTempUnscheduler)
	for i := 1; i <= 2; i++ {
		e := queueError(geminiBusy)
		e.RetryableOnSameAccount = true
		fs.limitAGYRequeue(a, e)
		require.Equal(t, FailoverContinue, fs.HandleFailoverError(ctx, u, a.ID, a.Platform, a.GetPoolModeRetryCount(), e))
		require.Equal(t, i == 2, e.ExcludeFromRetry)
		require.Equal(t, 10000*i, fs.agyQueueSpentMS[a.ID])
		require.False(t, fs.ForceCacheBillingFor(a.ID))
		require.Empty(t, u.calls)
	}
	require.Equal(t, FailoverExhausted, fs.HandleSelectionExhausted(ctx))
	require.Contains(t, fs.FailedAccountIDs, a.ID)
	// A distinct peer or a new client turn keeps its own recovery opportunity.
	a.ID++
	next := queueError(geminiBusy)
	fs.limitAGYRequeue(a, next)
	require.False(t, next.ExcludeFromRetry)
	a.ID--
	NewFailoverState(3, false).limitAGYRequeue(a, next)
	require.False(t, next.ExcludeFromRetry)
}
func TestAGYQueueBudgetDoesNotStartANewRetry(t *testing.T) {
	a := queuePeer()

	fs := NewFailoverState(3, false)
	a.Extra["agy_queue_budget_ms"] = 50000
	for i := 1; i <= 5; i++ {
		e := queueError(geminiBusy)
		fs.limitAGYRequeue(a, e)
		require.Equal(t, i == 5, e.ExcludeFromRetry)
		require.False(t, e.RetryableOnSameAccount)
	}
	for _, elapsed := range []string{"0", "150", "9500"} {
		e := queueError(strings.Replace(geminiBusy, "10023", elapsed, 1))
		fs = NewFailoverState(3, false)
		fs.limitAGYRequeue(a, e)
		require.False(t, e.ExcludeFromRetry)
		require.False(t, e.RetryableOnSameAccount)
	}
}

func TestAGYQueueBudgetIgnoresUntrustedOrAmbiguous(t *testing.T) {
	for _, test := range []struct {
		change func(*service.Account, *service.UpstreamFailoverError)
	}{
		{func(a *service.Account, e *service.UpstreamFailoverError) { a.Extra["agy_queue_budget_ms"] = nil }},
		{func(a *service.Account, e *service.UpstreamFailoverError) { a.Extra["agy_queue_budget_ms"] = "100000" }},
		{func(a *service.Account, e *service.UpstreamFailoverError) { a.Extra["agy_queue_budget_ms"] = 0 }},
		{func(a *service.Account, e *service.UpstreamFailoverError) { a.Extra["agy_queue_budget_ms"] = 800000 }},
		{func(a *service.Account, e *service.UpstreamFailoverError) { a.Type = service.AccountTypeOAuth }},
		{func(a *service.Account, e *service.UpstreamFailoverError) { a.Platform = service.PlatformOpenAI }},
		{func(a *service.Account, e *service.UpstreamFailoverError) {
			a.Extra[service.AccountExtraUpstreamRequestIDHeader] = ""
		}},
		{func(a *service.Account, e *service.UpstreamFailoverError) { a.Credentials = nil }},
		{func(a *service.Account, e *service.UpstreamFailoverError) { e.StatusCode = 429 }},
		{func(a *service.Account, e *service.UpstreamFailoverError) { e.StatusCode = 502 }},
		{func(a *service.Account, e *service.UpstreamFailoverError) {
			e.StreamFailedFrame = &service.OpenAIStreamFailedFrame{}
		}},
		{func(a *service.Account, e *service.UpstreamFailoverError) { e.BoundUpstreamPassthrough = true }},
	} {
		a := queuePeer()
		e := queueError(geminiBusy)
		test.change(a, e)
		_, _, _, ok := e.AGYQueueWait(a)
		require.False(t, ok)
	}
	for _, pair := range [][2]string{
		{`"attempt_count":"0"`, `"attempt_count":"1"`},
		{`"attempt_count":"0"`, `"attempt_count":"1","attempt_count":"0"`},
		{`"attempt_count":"0"`, `"attempt_count":0`},
		{`"queue_limit_ms":"10000"`, `"queue_limit_ms":"0"`},
		{`"queue_wait_ms":"10023"`, `"queue_wait_ms":"1.0"`},
		{`"queue_wait_ms":"10023"`, `"queue_wait_ms":"-1"`},
		{`"retry_after":"1"`, `"retry_after":"1","usage":null`},
		{`"delivery":"not_dispatched",`, ""},
		{"not_dispatched", "dispatched"},
		{"gemini_pool_overloaded", "gemini_operation_busy"},
		{"UNAVAILABLE", "UNKNOWN"},
		{"google.rpc.ErrorInfo", "google.rpc.Other"},
		{`{"error":`, `{"usageMetadata":{"totalTokenCount":4},"error":`},
		{`"details":`, `"result":{},"details":`},
	} {
		e := queueError(strings.Replace(geminiBusy, pair[0], pair[1], 1))
		_, _, _, ok := e.AGYQueueWait(queuePeer())
		require.False(t, ok, "case %s", pair[0])
	}
}
