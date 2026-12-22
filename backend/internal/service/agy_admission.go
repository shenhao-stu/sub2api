package service

import (
	"encoding/json"
	"net/http"
	"strings"
)

// Only a pre-dispatch AGY error envelope is eligible. A stream, a partial
// result, a usage receipt or an ambiguous JSON object keeps the usual policy.
func agyAdmissionDetails(body []byte, code, kind string) (map[string]json.RawMessage, bool) {
	if len(body) >= sessionAdmissionBodyLimit {
		return nil, false
	}
	root, ok := receiptObject(body)
	if !ok || !onlyPoolWindowFields(root, "type", "error") || string(root["type"]) != `"error"` {
		return nil, false
	}
	err, ok := receiptObject(root["error"])
	if !ok || !onlyPoolWindowFields(err, "code", "type", "message", "details") ||
		string(err["code"]) != code || string(err["type"]) != kind {
		return nil, false
	}
	var message string
	if json.Unmarshal(err["message"], &message) != nil || strings.TrimSpace(message) == "" ||
		containsModelNotFoundKeyword(normalizeModelNotFoundBody([]byte(message))) {
		return nil, false
	}
	details, ok := receiptObject(err["details"])
	return details, ok && string(details["attempts"]) == "1"
}

// The relay's generic not_found_error describes a failed catalog lookup.
// Its type and gemini_model_unavailable code together accidentally match
// the text classifier even for a working model on an AGY relay.
func agyCatalogMiss(account *Account, model string, body []byte) bool {
	if !account.IsAnthropicAPIKeyPassthroughEnabled() || !strings.HasPrefix(model, "ag-claude-") {
		return false
	}
	d, ok := agyAdmissionDetails(body, `"gemini_model_unavailable"`, `"not_found_error"`)
	return ok && onlyPoolWindowFields(d, "attempts", "upstream_status") &&
		string(d["upstream_status"]) == "404"
}

// AGYWorkerUnavailable indicates that the native CLI never took the turn.
func (e *UpstreamFailoverError) AGYWorkerUnavailable() bool {
	if e == nil || e.StatusCode != http.StatusServiceUnavailable || e.StreamFailedFrame != nil {
		return false
	}
	d, ok := agyAdmissionDetails(e.ResponseBody, `"gemini_native_worker_unavailable"`, `"api_error"`)
	return ok && onlyPoolWindowFields(d, "attempts", "upstream_code", "upstream_type", "upstream_status") &&
		string(d["upstream_status"]) == "503" &&
		string(d["upstream_type"]) == `"native_cli_unavailable"` &&
		string(d["upstream_code"]) == `"native_cli_unavailable"`
}
