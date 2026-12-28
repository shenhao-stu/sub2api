package service

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// AGYQueueWait reads a pre-dispatch capacity refusal from an opted-in
// native Gemini pool. This evidence can only narrow request retries.
// It never grants permission to replay a request or settle a charge.
func (e *UpstreamFailoverError) AGYQueueWait(a *Account) (wait, limit, budget int, ok bool) {
	if e == nil || a == nil || a.ID <= 0 || a.Type != AccountTypeAPIKey ||
		a.Platform != PlatformGemini || !a.IsPoolMode() || a.Extra[AccountExtraUpstreamRequestIDHeader] != agyReceiptHeader ||
		e.StatusCode != http.StatusServiceUnavailable || e.StreamFailedFrame != nil ||
		e.BoundUpstreamPassthrough || e.ExcludeFromRetry || len(e.ResponseBody) >= sessionAdmissionBodyLimit {
		return
	}
	// A missing, disabled, non-numeric or out-of-range setting leaves the
	// existing retry policy intact.
	configured, exists := a.Extra["agy_queue_budget_ms"]
	if !exists {
		return
	}
	v, err := json.Marshal(configured)
	if err != nil {
		return
	}
	budget, err = strconv.Atoi(string(v))
	if err != nil || budget < 100 || budget > 600000 {
		return
	}

	root, valid := receiptObject(e.ResponseBody)
	if !valid || len(root) != 1 {
		return
	}
	failure, valid := receiptObject(root["error"])
	var message string
	if !valid || !onlyPoolWindowFields(failure, "code", "status", "message", "details") ||
		string(failure["code"]) != "503" || string(failure["status"]) != `"UNAVAILABLE"` ||
		json.Unmarshal(failure["message"], &message) != nil || strings.TrimSpace(message) == "" {
		return
	}
	var details []json.RawMessage
	if json.Unmarshal(failure["details"], &details) != nil || len(details) != 1 {
		return
	}
	info, valid := receiptObject(details[0])
	if !valid || !onlyPoolWindowFields(info, "@type", "reason", "metadata") ||
		string(info["@type"]) != `"type.googleapis.com/google.rpc.ErrorInfo"` || string(info["reason"]) != `"gemini_pool_overloaded"` {
		return
	}
	fields, valid := receiptObject(info["metadata"])
	if !valid || !onlyPoolWindowFields(fields, "reason", "retry_after", "delivery", "attempt_count", "queue_wait_ms", "queue_limit_ms") ||
		string(fields["reason"]) != `"gemini_pool_overloaded"` || string(fields["delivery"]) != `"not_dispatched"` ||
		string(fields["attempt_count"]) != `"0"` {
		return
	}
	// Native ErrorInfo metadata is string-valued. Ignore mixed payloads.
	number := func(key string) int {
		var raw string
		if json.Unmarshal(fields[key], &raw) != nil {
			return -1
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || strconv.Itoa(n) != raw {
			return -1
		}
		return n
	}
	wait, limit = number("queue_wait_ms"), number("queue_limit_ms")
	ok = number("retry_after") > 0 && wait >= 0 && wait <= 3600000 && limit >= 100 && limit <= 600000
	return
}
