package service

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Answers with which a native relay proves that a request did not run there, so
// that one other account may run it. nativeSeatRefusal sets them; it knows the account.
const (
	// NativeSeatNoRoom: no room for another CLI. The relay checks for a repeat of a
	// running or finished request first and has sent nothing. It can hold a request
	// for 45 seconds before it says so, hence one other account, not all.
	NativeSeatNoRoom GatewayFailureReason = "native_seat_no_room"
	// NativeSeatGatewayRefused: the provider's gateway turned the call away before
	// it produced or counted anything. The provider was called, hence one other
	// account: a refusal that follows the request must not visit every account.
	NativeSeatGatewayRefused GatewayFailureReason = "native_seat_gateway_refused"
)

const nativeUpstreamGatewayError = "native_upstream_gateway_error"

// IsNativeSeatRefusal reports one of the answers above.
func (e *UpstreamFailoverError) IsNativeSeatRefusal() bool {
	return e != nil && (e.Reason == NativeSeatNoRoom || e.Reason == NativeSeatGatewayRefused)
}

func nativeSeatRefusalReason(status int, body []byte) GatewayFailureReason {
	switch sessionAdmissionRejectionMessage(status, body) {
	case nativeSessionCapacity, nativeMemoryPressure:
		return NativeSeatNoRoom
	}
	if status != http.StatusServiceUnavailable || len(body) >= sessionAdmissionBodyLimit || !gjson.ValidBytes(body) {
		return ""
	}
	// The relay sends all of this only if its operator lets a pool move the call.
	mark := gjson.GetManyBytes(body, "error.code", "error.details.retry", "error.details.unbilled")
	if mark[0].Str == nativeUpstreamGatewayError && mark[1].Str == "same_request" && mark[2].Type == gjson.True {
		return NativeSeatGatewayRefused
	}
	return ""
}

// nativeSeatRefusal turns such an answer of a passthrough account into a
// failover. It is about this one request: the account is neither cooled nor
// paused, and the conversations it runs stay where they are.
func (s *GatewayService) nativeSeatRefusal(c *gin.Context, account *Account, resp *http.Response) *UpstreamFailoverError {
	if !account.IsAnthropicAPIKeyPassthroughEnabled() || resp == nil || resp.Body == nil || !admissionResponseStatus(resp.StatusCode) {
		return nil
	}
	source := resp.Body
	body, readErr := awaitAnthropicBody(c, source, func() ([]byte, error) { return io.ReadAll(io.LimitReader(source, sessionAdmissionBodyLimit)) })
	resp.Body = &anthropicErrorPrefixBody{prefix: bytes.NewReader(body), source: source, readErr: readErr}
	reason := nativeSeatRefusalReason(resp.StatusCode, body)
	if readErr != nil || reason == "" {
		return nil
	}
	_ = source.Close()
	if reason == NativeSeatNoRoom {
		s.noteNativePressure(account)
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		Platform: account.Platform, AccountID: account.ID, AccountName: account.Name,
		UpstreamStatusCode: resp.StatusCode, UpstreamRequestID: resp.Header.Get("x-request-id"),
		Passthrough: true, Kind: "failover", Message: extractUpstreamErrorMessage(body),
	})
	return &UpstreamFailoverError{StatusCode: resp.StatusCode, ResponseBody: body, ResponseHeaders: resp.Header.Clone(), ExcludeFromRetry: true, Reason: reason}
}

// WriteNativeSeatRefusal tells the client what it would have read had the
// request not been offered to another account. It reports whether it answered.
func WriteNativeSeatRefusal(c *gin.Context, failure *UpstreamFailoverError) bool {
	if !failure.IsNativeSeatRefusal() {
		return false
	}
	if failure.Reason == NativeSeatGatewayRefused {
		writeNativeGatewayRefusal(c, failure)
		return true
	}
	fields := nativeNoRoomFields(sessionAdmissionRejectionMessage(failure.StatusCode, failure.ResponseBody))
	if !c.Writer.Written() && failure.ResponseHeaders.Get("Retry-After") == "1" {
		c.Header("Retry-After", "1")
	}
	setOpsUpstreamError(c, failure.StatusCode, fields.Message, "")
	MarkResponseCommitted(c)
	WriteAnthropicErrorResponse(c, fields.StatusCode, gin.H{"type": "error", "error": fields})
	return true
}

func nativeNoRoomFields(code string) openAIClientErrorFields {
	return openAIClientErrorFields{Type: "overloaded_error", Code: code, Message: "The model relay is temporarily at capacity. Please retry shortly.", StatusCode: http.StatusTooManyRequests}
}

// A relay that may not move the call answers 400 with the same words: nothing was
// produced or counted, and the same request can be sent again. The client reads
// exactly that, through the same rules, not a 503 that says nothing.
func writeNativeGatewayRefusal(c *gin.Context, failure *UpstreamFailoverError) {
	message := extractUpstreamErrorMessage(failure.ResponseBody)
	body, _ := json.Marshal(gin.H{"error": gin.H{
		"type": "invalid_request_error", "code": "upstream_invalid_request", "message": message,
		"details": gin.H{"upstream_type": "api_error", "upstream_status": http.StatusBadRequest},
	}})
	setOpsUpstreamError(c, failure.StatusCode, sanitizeUpstreamErrorMessage(message), "")
	MarkResponseCommitted(c)
	if status, errType, errMsg, matched := applyErrorPassthroughRule(c, PlatformAnthropic, http.StatusBadRequest, body,
		http.StatusBadGateway, "upstream_error", "Upstream request failed"); matched {
		WriteAnthropicErrorResponse(c, status, gin.H{"type": "error", "error": gin.H{"type": errType, "message": errMsg}})
		return
	}
	writeAnthropicErrorBody(c, http.StatusBadRequest, body)
}
