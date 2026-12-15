package service

import (
	"math"
	"time"
)

// GrokTextStandbyMaxRateKey opts a metered Grok API key into a supplier
// multiplier cap. This does not set prices, disable accounts or affect OAuth.
const GrokTextStandbyMaxRateKey = "grok_text_standby_max_rate"

func (a *Account) grokTextStandby() bool {
	if a == nil || !a.IsGrok() || a.Type != AccountTypeAPIKey {
		return false
	}
	_, ok := a.Extra[GrokTextStandbyMaxRateKey]
	return ok
}

func grokStandbyRateAllowed(a *Account, now time.Time) bool {
	if !a.grokTextStandby() {
		return true
	}
	limit, ok := resolveAccountExtraNumber(a.Extra, GrokTextStandbyMaxRateKey)
	if !ok || !(limit > 0) || math.IsInf(limit, 0) {
		return false
	}
	// Use the current peak window, not the static account statistics multiplier.
	rate, fresh := openAIFreshUpstreamBillingRate(a, now)
	return fresh && rate > 0 && rate <= limit
}

// Give explicit supplier failures and truncated streams a short respite on
// this model only. Stronger quota or Retry-After blocks always take priority.
func coolGrokTextStandby(a *Account, model string) {
	if a.grokTextStandby() {
		markGrokModelTransientBlock(a.ID, model, time.Now().Add(time.Minute))
	}
}
