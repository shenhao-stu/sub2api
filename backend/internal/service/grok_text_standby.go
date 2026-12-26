package service

import (
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"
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

const grokStandbyInitialPause = 2 * time.Second

// Shorten only isolated wire-level gateway errors for metered Grok text.
// A synthetic stream terminal has nil headers. Keep the existing minute for
// truncation, unclassified failures and persistent supplier outages.
func grokStandbyHTTPFloor(status int, h http.Header, now, reset time.Time, observed bool) time.Duration {
	if h == nil || (status != http.StatusBadGateway && status != http.StatusServiceUnavailable && status != http.StatusGatewayTimeout) {
		return 0
	}
	if observed || strings.TrimSpace(h.Get("Retry-After")) != "" {
		delay, _ := parseRetryAfterDelay(now, h)
		if reset.After(now.Add(delay)) {
			delay = reset.Sub(now)
		}
		if delay < time.Minute {
			return time.Minute
		}
		return delay
	}
	return grokStandbyInitialPause
}

func (s *OpenAIGatewayService) recordGrokTransientFailure(a *Account, d GrokUpstreamFailureDecision, now time.Time) openAIAccountModelTransientDecision {
	if s != nil && a.grokTextStandby() && d.Class == GrokFailureServer && d.standbyHTTPFloor == grokStandbyInitialPause && strings.HasPrefix(strings.ToLower(d.Model), "grok-4.") {
		return s.getOpenAIAccountModelTransientState().recordFailureWithWindow(a.ID, d.Model, now, grokStandbyInitialPause, time.Minute)
	}
	return s.recordOpenAIAccountModelTransientFailure(a, d.Model, now)
}

func applyGrokStandbyBackoff(a *Account, d GrokUpstreamFailureDecision, failure openAIAccountModelTransientDecision, now time.Time) time.Duration {
	if !a.grokTextStandby() {
		return failure.Cooldown
	}
	if failure.Coalesced {
		markGrokModelQuotaBlock(a.ID, d.Model, failure.BlockUntil)
		return failure.Cooldown
	}
	wait := time.Minute
	if d.Class == GrokFailureServer && d.standbyHTTPFloor > 0 && strings.HasPrefix(strings.ToLower(d.Model), "grok-4.") {
		if failure.FailureStreak == 1 || failure.FailureStreak == 2 {
			wait = failure.Cooldown
		}
		if d.standbyHTTPFloor > wait {
			wait = d.standbyHTTPFloor
		}
	}
	wait = min(wait, grokModelQuotaBlockMaxTTL)
	markGrokModelQuotaBlock(a.ID, d.Model, now.Add(wait))
	return wait
}

// A metered standby can wrap a single rejected Chat request in HTTP 502.
// This says nothing about whether the next conversation is admissible. Do
// not guess an inner status, retry on another account, or treat this as usage
// evidence. The caller already handled responses carrying a real meter.
func grokStandbyChatRejected(a *Account, model string, status int, h http.Header, body []byte, complete bool) bool {
	if !complete || status != http.StatusBadGateway || !a.grokTextStandby() ||
		!strings.HasPrefix(strings.ToLower(model), "grok-4.") || h == nil || h.Get("Retry-After") != "" ||
		!gjson.ValidBytes(body) || strings.TrimSpace(extractUpstreamErrorMessage(body)) != openAIUpstreamClientErrorFallbackMessage {
		return false
	}
	for _, path := range []string{"usage", "error.usage", "response.usage", "response", "choices", "output"} {
		if gjson.GetBytes(body, path).Exists() {
			return false
		}
	}
	for _, path := range []string{"error.code", "error.type", "type", "code"} {
		switch gjson.GetBytes(body, path).String() {
		case "", "error", "upstream_error", "invalid_request_error", "api_error", "bad_gateway", "502":
		default:
			return false
		}
	}
	for _, path := range []string{"status_code", "error.status_code", "status", "error.status"} {
		v := gjson.GetBytes(body, path)
		if v.Exists() && v.Int() != http.StatusBadGateway {
			return false
		}
	}
	now := time.Now()
	_, hint := observedGrokRateLimitResetAt(parseGrokQuotaSnapshot(h, status, now), now)
	return !hint && classifyGrokUpstreamFailure(status, body, model).Class == GrokFailureServer
}
