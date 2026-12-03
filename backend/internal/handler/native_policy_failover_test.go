//go:build unit

package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

const policyUnavailableFixture = `{"error":{"type":"upstream_error","code":"upstream_error","message":"native_policy_not_ready_no_dispatch","details":{"upstream_status":503,"upstream_type":"api_error"}}}`

func TestMessagesNativePolicyFailureExcludesOnlyThatPeerForThisRequest(t *testing.T) {
	ctx := context.Background()
	scheduler := &mockTempUnscheduler{}
	fs := NewFailoverState(10, true)
	for _, id := range []int64{1, 2, 3} {
		peer := &service.Account{ID: id, Type: service.AccountTypeAPIKey, Platform: service.PlatformAnthropic}
		require.NotContains(t, fs.FailedAccountIDs, id)
		err := &service.UpstreamFailoverError{StatusCode: 503, ResponseBody: []byte(policyUnavailableFixture)}
		require.Equal(t, FailoverContinue, fs.handleMessagesFailover(ctx, scheduler, peer, err))
		require.Contains(t, fs.nonRetryableAccountIDs, id)
	}
	require.Equal(t, FailoverExhausted, fs.HandleSelectionExhausted(ctx))
	require.Empty(t, scheduler.calls)
	require.Empty(t, NewFailoverState(10, true).FailedAccountIDs)
}

func TestMessagesNativePolicyFailurePreservesOtherRetryPolicies(t *testing.T) {
	for _, tc := range []struct {
		name, body, platform, acctType string
		status                         int
	}{
		{"in flight", strings.Replace(policyUnavailableFixture, "native_policy_not_ready_no_dispatch", "native_request_in_flight_no_replay", 1), service.PlatformAnthropic, service.AccountTypeAPIKey, 503},
		{"ambiguous code", strings.Replace(policyUnavailableFixture, `"code":"upstream_error"`, `"code":"other","code":"upstream_error"`, 1), service.PlatformAnthropic, service.AccountTypeAPIKey, 503},
		{"generic 503", `{"error":{"message":"Service Unavailable"}}`, service.PlatformAnthropic, service.AccountTypeAPIKey, 503},
		{"wrong cause", strings.Replace(policyUnavailableFixture, "api_error", "permission_error", 1), service.PlatformAnthropic, service.AccountTypeAPIKey, 503},
		{"wrong http status", policyUnavailableFixture, service.PlatformAnthropic, service.AccountTypeAPIKey, http.StatusBadGateway},
		{"other provider", policyUnavailableFixture, "other", service.AccountTypeAPIKey, 503},
		{"other credential", policyUnavailableFixture, service.PlatformAnthropic, "oauth", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := NewFailoverState(10, false)
			peer := &service.Account{ID: 1, Type: tc.acctType, Platform: tc.platform}
			fs.handleMessagesFailover(context.Background(), &mockTempUnscheduler{}, peer, &service.UpstreamFailoverError{StatusCode: tc.status, ResponseBody: []byte(tc.body)})
			require.Empty(t, fs.nonRetryableAccountIDs)
		})
	}
}

func TestMessagesNativePolicyFailureRespectsStopAndExistingAlternatives(t *testing.T) {
	ctx := context.Background()
	scheduler := &mockTempUnscheduler{}
	account := &service.Account{ID: 11, Type: service.AccountTypeAPIKey, Platform: service.PlatformAnthropic}
	original := &service.UpstreamFailoverError{StatusCode: 503, ResponseBody: []byte(policyUnavailableFixture), NextAccountAction: service.NextAccountStop}
	fs := NewFailoverState(10, true)
	require.Equal(t, FailoverExhausted, fs.handleMessagesFailover(ctx, scheduler, account, original))
	require.Zero(t, fs.SwitchCount)

	fs = NewFailoverState(10, true)
	policy := &service.UpstreamFailoverError{StatusCode: 503, ResponseBody: []byte(policyUnavailableFixture), RetryableOnSameAccount: true}
	require.Equal(t, FailoverContinue, fs.handleMessagesFailover(ctx, scheduler, account, policy))
	require.Empty(t, fs.SameAccountRetryCount)
	peer := &service.Account{ID: 12, Type: service.AccountTypeAPIKey, Platform: service.PlatformAnthropic}
	generic := &service.UpstreamFailoverError{StatusCode: 503, ResponseBody: []byte(`{"error":{"message":"busy"}}`)}
	require.Equal(t, FailoverContinue, fs.handleMessagesFailover(ctx, scheduler, peer, generic))
	require.Equal(t, FailoverContinue, fs.HandleSelectionExhausted(ctx))
	require.Contains(t, fs.FailedAccountIDs, account.ID)
	require.NotContains(t, fs.FailedAccountIDs, peer.ID)
	require.Empty(t, scheduler.calls)
}
