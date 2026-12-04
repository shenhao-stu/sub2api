package service

import (
	"context"
	"strings"
	"time"
)

// Diagnose the persistent pool only after selection failed. Never infer a
// cooldown for an empty pool, a healthy alternative, or an unknown failure.
func modelPoolRetryAfter(ctx context.Context, accounts []*Account, model string, now time.Time) int {
	if len(accounts) == 0 {
		return 0
	}
	var earliest time.Time
	for _, account := range accounts {
		if account == nil {
			return 0
		}
		reset := now
		if account.RateLimitResetAt != nil && account.RateLimitResetAt.After(reset) {
			reset = *account.RateLimitResetAt
		}
		if until := account.TempUnschedulableUntil; account.Platform == PlatformCommandCode && until != nil && until.After(reset) &&
			(account.TempUnschedulableReason == commandCodeUsageLimitReason || strings.HasPrefix(account.TempUnschedulableReason, commandCodeUsageLimitReason+": ")) {
			reset = *until
		}
		for _, key := range account.modelRateLimitKeysForRequest(ctx, model) {
			if at := account.modelRateLimitResetAt(key); at != nil && at.After(reset) {
				reset = *at
			}
		}
		if !reset.After(now) {
			return 0
		}
		if earliest.IsZero() || reset.Before(earliest) {
			earliest = reset
		}
	}
	remaining := earliest.Sub(now)
	return int((remaining + time.Second - 1) / time.Second)
}

// accountCooldownRemaining reports how long an account stays unschedulable
// because of persisted cooldown state: account-level rate limit, overload, or
// temporary unschedulability windows plus per-model rate limits. Returns 0 when
// the account is not cooling down. When several windows overlap, the latest
// end wins because the account becomes schedulable only after all of them.
func accountCooldownRemaining(ctx context.Context, account *Account, requestedModel string) time.Duration {
	if account == nil {
		return 0
	}
	remaining := account.GetModelRateLimitRemainingTimeWithContext(ctx, requestedModel)
	now := time.Now()
	for _, until := range []*time.Time{
		account.RateLimitResetAt,
		account.OverloadUntil,
		account.TempUnschedulableUntil,
	} {
		if until == nil {
			continue
		}
		if wait := until.Sub(now); wait > remaining {
			remaining = wait
		}
	}
	return remaining
}

func poolCooldownHint(ctx context.Context, accounts []*Account, model string, maxSeconds int) int {
	var earliest time.Duration
	for _, account := range accounts {
		remaining := accountCooldownRemaining(ctx, account, model)
		if remaining <= 0 {
			return 0
		}
		if earliest == 0 || remaining < earliest {
			earliest = remaining
		}
	}
	return ceilRetryAfterSeconds(earliest, maxSeconds)
}
