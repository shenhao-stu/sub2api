package service

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"
)

// Limit retained Chat requests across the process. The caller has not yet
// acquired an account slot or forwarded anything. Never wait on a failover.
var grokStandbyWaiters = make(chan struct{}, 8)

type grokStandbyBusy struct {
	cause error
	until time.Time
}

func (b *grokStandbyBusy) Error() string { return b.cause.Error() }
func (b *grokStandbyBusy) Unwrap() error { return b.cause }

// Hint only when the sole standby's matching fixed HTTP backoff is the
// current block. Quota, Retry-After, stream failures and longer windows
// must not be treated as short recovery opportunities.
func (s *OpenAIGatewayService) grokStandbyBusyError(accounts []Account, model string, cause error) error {
	if len(accounts) != 1 || !accounts[0].grokTextStandby() {
		return cause
	}
	a := &accounts[0]
	m := canonicalOpenAIAccountSchedulingModel(a, model)
	k, ok := openAIAccountModelTransientKey(a.ID, m)
	now := time.Now()
	if !ok || isGrokTeamModelRateLimited(a, m, now) || !grokStandbyRateAllowed(a, now) {
		return cause
	}
	st := s.getOpenAIAccountModelTransientState()
	st.mu.Lock()
	e := st.entries[k]
	st.mu.Unlock()
	if !e.fixedWindow || e.failureStreak < 1 || e.failureStreak > 2 || !e.blockUntil.After(now) || e.blockUntil.Sub(e.lastFailure) > openAIModelTransientShortCooldown {
		return cause
	}
	globalGrokModelQuotaBlocks.mu.Lock()
	q := globalGrokModelQuotaBlocks.items[grokModelQuotaBlockKey(a.ID, m)]
	globalGrokModelQuotaBlocks.mu.Unlock()
	if !q.Until.Equal(e.blockUntil) {
		return cause
	}
	return &grokStandbyBusy{cause: cause, until: e.blockUntil}
}

func waitForGrokStandby(ctx context.Context, err error, slots chan struct{}) bool {
	var busy *grokStandbyBusy
	if !errors.As(err, &busy) || ctx.Err() != nil {
		return false
	}
	// Stagger the new selections instead of releasing a burst on the same tick.
	delay := time.Until(busy.until) + time.Millisecond + rand.N(300*time.Millisecond)
	if delay < 0 {
		delay = 0
	}
	if delay > openAIModelTransientShortCooldown+301*time.Millisecond {
		return false
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay+time.Second {
		return false
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		return false
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}
