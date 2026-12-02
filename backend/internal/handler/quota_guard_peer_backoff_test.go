//go:build unit

package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestQuotaGuardFallbackHonorsPoolPeer503Policy(t *testing.T) {
	for _, tc := range []struct {
		name                                                         string
		firstAttempt, pool, allow503, isAnthropic, preserveExclusion bool
	}{
		{"guard then pool with default status list", true, true, false, true, true},
		{"ordinary upstream quota", false, true, false, true, false},
		{"non-pool peer", true, false, false, true, false},
		{"explicit 503 retry policy", true, true, true, true, false},
		{"different provider", true, true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := NewFailoverState(10, true)
			ctx := context.Background()
			scheduler := &mockTempUnscheduler{}
			source := &service.Account{ID: 11, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey}
			guard := &service.UpstreamFailoverError{StatusCode: 429, FirstAttemptQuotaGuard: tc.firstAttempt, ExcludeFromRetry: true, Reason: service.AnthropicQuotaGuardCode, ResponseBody: []byte(admissionGuardFixture)}
			require.Equal(t, FailoverContinue, fs.handleMessagesFailover(ctx, scheduler, source, guard))
			peer := &service.Account{ID: 22, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey, Credentials: map[string]any{"pool_mode": tc.pool}}
			if tc.allow503 {
				peer.Credentials["pool_mode_retry_status_codes"] = []any{float64(503)}
			}
			if !tc.isAnthropic {
				peer.Platform = "other"
			}
			failure := &service.UpstreamFailoverError{StatusCode: http.StatusServiceUnavailable, ResponseBody: []byte(`{"error":{"type":"api_error","message":"Service Unavailable"}}`)}
			require.Equal(t, FailoverContinue, fs.handleMessagesFailover(ctx, scheduler, peer, failure))
			require.Contains(t, fs.FailedAccountIDs, peer.ID)
			require.NotContains(t, fs.FailedAccountIDs, int64(33), "other candidates remain eligible")
			_, pinned := fs.nonRetryableAccountIDs[peer.ID]
			require.Equal(t, tc.preserveExclusion, pinned)
			if pinned {
				require.Equal(t, FailoverExhausted, fs.HandleSelectionExhausted(ctx))
				require.Same(t, failure, fs.LastFailoverErr)
			}
			require.Empty(t, scheduler.calls, "one request must not pause an account")
		})
	}
}
