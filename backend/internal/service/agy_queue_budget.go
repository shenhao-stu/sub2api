package service

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (e *UpstreamFailoverError) agyQueueBudget(a *Account, status int) int {
	if e == nil || a == nil || a.ID <= 0 || a.Type != AccountTypeAPIKey ||
		a.Platform != PlatformGemini || !a.IsPoolMode() || a.Extra[AccountExtraUpstreamRequestIDHeader] != agyReceiptHeader ||
		e.StatusCode != status || e.StreamFailedFrame != nil ||
		e.BoundUpstreamPassthrough || e.ExcludeFromRetry || len(e.ResponseBody) >= sessionAdmissionBodyLimit {
		return 0
	}
	// A missing, disabled, non-numeric or out-of-range setting leaves the
	// existing retry policy intact.
	configured, exists := a.Extra["agy_queue_budget_ms"]
	if !exists {
		return 0
	}
	v, err := json.Marshal(configured)
	if err != nil {
		return 0
	}
	budget, err := strconv.Atoi(string(v))
	if err != nil || budget < 100 || budget > 600000 {
		return 0
	}

	return budget
}

func (e *UpstreamFailoverError) agyPoolMetadata(code int, status string) map[string]json.RawMessage {
	// Preserve existing 503 parsing. Quota signals require exact field names.
	decode := receiptObject
	if code == http.StatusTooManyRequests {
		decode = geminiUniqueErrorObject
	}
	root, valid := decode(e.ResponseBody)
	if !valid || len(root) != 1 {
		return nil
	}
	failure, valid := decode(root["error"])
	var message string
	if !valid || !onlyPoolWindowFields(failure, "code", "status", "message", "details") ||
		string(failure["code"]) != strconv.Itoa(code) || string(failure["status"]) != status ||
		json.Unmarshal(failure["message"], &message) != nil || strings.TrimSpace(message) == "" {
		return nil
	}
	var details []json.RawMessage
	if json.Unmarshal(failure["details"], &details) != nil || len(details) != 1 {
		return nil
	}
	info, valid := decode(details[0])
	if !valid || !onlyPoolWindowFields(info, "@type", "reason", "metadata") ||
		string(info["@type"]) != `"type.googleapis.com/google.rpc.ErrorInfo"` || string(info["reason"]) != `"gemini_pool_overloaded"` {
		return nil
	}
	fields, valid := decode(info["metadata"])
	if !valid || string(fields["reason"]) != `"gemini_pool_overloaded"` {
		return nil
	}
	return fields
}

func poolSecondsOrMillis(field json.RawMessage) int {
	// Native ErrorInfo metadata is string-valued. Ignore mixed payloads.
	var raw string
	if json.Unmarshal(field, &raw) != nil {
		return -1
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || strconv.Itoa(n) != raw {
		return -1
	}
	return n
}

// RespectAGYQuota only removes this peer from the current request. A 429
// does not establish delivery, authorize another attempt, or prove usage.
func (e *UpstreamFailoverError) RespectAGYQuota(a *Account) bool {
	if e.agyQueueBudget(a, http.StatusTooManyRequests) == 0 || !e.RetryableOnSameAccount || !e.ShouldRetryNextAccount() ||
		agyReceiptTurn(a, e.ResponseHeaders) == "" {
		return false
	}
	fields := e.agyPoolMetadata(http.StatusTooManyRequests, `"RESOURCE_EXHAUSTED"`)
	if !onlyPoolWindowFields(fields, "reason", "retry_after") {
		return false
	}
	seconds := poolSecondsOrMillis(fields["retry_after"])
	// Leave brief, malformed and out-of-window signals under the current policy.
	if seconds < 5 || seconds > 7*24*60*60 {
		return false
	}
	e.ExcludeFromRetry = true
	e.UpstreamRetryAfter = time.Duration(seconds) * time.Second
	e.agyQuotaUntil = time.Now().Add(e.UpstreamRetryAfter)
	return true
}

// AGYQuotaDelay is for the final unsuccessful response only.
func (e *UpstreamFailoverError) AGYQuotaDelay() int {
	if e == nil || !e.ExcludeFromRetry || e.StatusCode != http.StatusTooManyRequests || e.agyQuotaUntil.IsZero() {
		return 0
	}
	remaining := time.Until(e.agyQuotaUntil)
	if remaining <= 0 {
		return 0
	}
	return int((remaining + time.Second - 1) / time.Second)
}

// AGYQueueWait reads a pre-dispatch capacity refusal from an opted-in
// native Gemini pool. This evidence can only narrow request retries.
// It never grants permission to replay a request or settle a charge.
func (e *UpstreamFailoverError) AGYQueueWait(a *Account) (wait, limit, budget int, ok bool) {
	budget = e.agyQueueBudget(a, http.StatusServiceUnavailable)
	if budget == 0 {
		return
	}
	fields := e.agyPoolMetadata(http.StatusServiceUnavailable, `"UNAVAILABLE"`)
	if !onlyPoolWindowFields(fields, "reason", "retry_after", "delivery", "attempt_count", "queue_wait_ms", "queue_limit_ms") ||
		string(fields["delivery"]) != `"not_dispatched"` ||
		string(fields["attempt_count"]) != `"0"` {
		return
	}
	wait, limit = poolSecondsOrMillis(fields["queue_wait_ms"]), poolSecondsOrMillis(fields["queue_limit_ms"])
	ok = poolSecondsOrMillis(fields["retry_after"]) > 0 && wait >= 0 && wait <= 3600000 && limit >= 100 && limit <= 600000
	return
}
