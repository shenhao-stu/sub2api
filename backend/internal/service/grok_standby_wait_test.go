//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGrokTextStandbyWait(t *testing.T) {
	gid := int64(38100)
	a := testGrokStandby(.14, time.Minute)
	a.ID = 982483
	a.GroupIDs = []int64{gid}
	svc := newLegacySchedulerDecisionTestService([]Account{*a}, true, schedulerTestConcurrencyCache{})
	const m = "grok-4.7"
	start := time.Now().Add(-1800 * time.Millisecond)
	d := GrokUpstreamFailureDecision{Class: GrokFailureServer, Model: m, standbyHTTPFloor: grokStandbyInitialPause}
	f := svc.recordGrokTransientFailure(a, d, start)
	applyGrokStandbyBackoff(a, d, f, start)
	require.True(t, isGrokModelQuotaBlocked(a.ID, m, time.Now()))
	sel, _, err := svc.SelectAccountWithSchedulerForCapability(context.Background(), &gid, "", "", m, nil, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityChatCompletions, false, false, true, PlatformGrok)
	require.NoError(t, err)
	defer releaseLegacySchedulerDecisionSelection(sel)
	require.Equal(t, a.ID, sel.Account.ID)
	require.False(t, time.Now().Before(f.BlockUntil))
}
func TestGrokTextStandbyWaitLimits(t *testing.T) {
	a := testGrokStandby(.14, time.Minute)
	a.ID = 982484
	const m = "grok-4.7"
	defer func() { isGrokModelQuotaBlocked(a.ID, m, time.Now().Add(2*time.Hour)) }()
	svc := &OpenAIGatewayService{}
	cause := noAvailableOpenAISelectionError(m, false, "")
	mk := func() error { return svc.grokStandbyBusyError([]Account{*a}, m, cause) }
	markGrokModelQuotaBlock(a.ID, m, time.Now().Add(time.Second))
	require.Equal(t, cause, mk())
	d := GrokUpstreamFailureDecision{Class: GrokFailureServer, Model: m, standbyHTTPFloor: grokStandbyInitialPause}
	now := time.Now()
	f := svc.recordGrokTransientFailure(a, d, now)
	applyGrokStandbyBackoff(a, d, f, now)
	busy := mk()
	require.ErrorIs(t, busy, ErrNoAvailableAccounts)
	require.IsType(t, &grokStandbyBusy{}, busy)
	require.EqualError(t, busy, cause.Error())
	require.Equal(t, cause, svc.grokStandbyBusyError([]Account{*a, *a}, m, cause))
	require.Equal(t, cause, svc.grokStandbyBusyError([]Account{*a}, "grok-4.6", cause))
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	require.False(t, waitForGrokStandby(context.Background(), busy, slots))
	<-slots
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.False(t, waitForGrokStandby(ctx, busy, slots))
	ctx2, stop := context.WithCancel(context.Background())
	defer stop()
	time.AfterFunc(5*time.Millisecond, stop)
	require.False(t, waitForGrokStandby(ctx2, busy, slots))
	require.Empty(t, slots)
	markGrokModelQuotaBlock(a.ID, m, time.Now().Add(time.Minute))
	require.Equal(t, cause, mk())
	f = svc.recordGrokTransientFailure(a, d, f.BlockUntil)
	require.Equal(t, 2, f.FailureStreak)
	f = svc.recordGrokTransientFailure(a, d, f.BlockUntil)
	applyGrokStandbyBackoff(a, d, f, f.BlockUntil.Add(-f.Cooldown))
	require.Equal(t, cause, mk())
}

func TestGrokTextStandbyWaitRechecksQuota(t *testing.T) {
	gid := int64(38100)
	a := testGrokStandby(.14, time.Minute)
	a.ID = 982485
	a.GroupIDs = []int64{gid}
	svc := newLegacySchedulerDecisionTestService([]Account{*a}, true, schedulerTestConcurrencyCache{})
	const m = "grok-4.7"
	defer func() { isGrokModelQuotaBlocked(a.ID, m, time.Now().Add(2*time.Hour)) }()
	now := time.Now().Add(-1600 * time.Millisecond)
	d := GrokUpstreamFailureDecision{Class: GrokFailureServer, Model: m, standbyHTTPFloor: grokStandbyInitialPause}
	f := svc.recordGrokTransientFailure(a, d, now)
	applyGrokStandbyBackoff(a, d, f, now)
	selectChat := func(skip map[int64]struct{}) error {
		sel, _, err := svc.SelectAccountWithSchedulerForCapability(context.Background(), &gid, "", "", m, skip, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityChatCompletions, false, false, true, PlatformGrok)
		require.Nil(t, sel)
		return err
	}
	require.ErrorIs(t, selectChat(map[int64]struct{}{1: {}}), ErrNoAvailableAccounts)
	require.True(t, time.Now().Before(f.BlockUntil))
	done := make(chan struct{})
	time.AfterFunc(50*time.Millisecond, func() {
		markGrokModelQuotaBlock(a.ID, m, time.Now().Add(time.Minute))
		close(done)
	})
	err := selectChat(nil)
	<-done
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	require.False(t, time.Now().Before(f.BlockUntil))
	require.False(t, waitForGrokStandby(context.Background(), err, make(chan struct{}, 1)))
}
