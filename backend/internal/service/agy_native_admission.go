package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// AGY deliberately wraps request-scoped 429s in HTTP 400. Translate only
// authenticated AGY rejections, outside account failover and quota policy.
type agyAdmissionStop struct {
	kind, message string
	wait          int
	details       json.RawMessage
}

func agyOpsID(c *gin.Context, a *Account, h http.Header) string {
	if c == nil || c.Request == nil {
		return ""
	}
	for name := range c.Request.Header {
		if strings.EqualFold(name, agyReceiptHeader) {
			return ""
		}
	}
	return agyReceiptTurn(a, h)
}

func parseAGYAdmission(raw []byte, now time.Time) (agyAdmissionStop, bool) {
	var no agyAdmissionStop
	root, ok := geminiUniqueErrorObject(raw)
	if !ok || len(root) != 1 {
		return no, false
	}
	e, ok := geminiUniqueErrorObject(root["error"])
	var msg string
	if !ok || len(e) != 4 || string(e["code"]) != "400" || string(e["status"]) != `"INVALID_ARGUMENT"` || json.Unmarshal(e["message"], &msg) != nil || strings.TrimSpace(msg) == "" || msg == "Please use positive and appropriate prompts." || strings.HasPrefix(msg, "上游拒绝了当前请求提示词（429 内容触发过滤") {
		return no, false
	}
	var list []json.RawMessage
	if json.Unmarshal(e["details"], &list) != nil || len(list) != 1 {
		return no, false
	}
	i, ok := geminiUniqueErrorObject(list[0])
	if !ok || len(i) != 3 || string(i["@type"]) != `"type.googleapis.com/google.rpc.ErrorInfo"` || string(i["reason"]) != `"gemini_throttle_unknown"` {
		return no, false
	}
	m, ok := geminiUniqueErrorObject(i["metadata"])
	if !ok || string(m["upstream_status"]) != `"429"` {
		return no, false
	}
	switch string(m["upstream_type"]) {
	case `"RESOURCE_EXHAUSTED"`:
		if len(m) == 4 && string(m["reason"]) == `"RESOURCE_EXHAUSTED"` && string(m["attempts"]) == `"1"` {
			return agyAdmissionStop{"agy_resource_limit", "Gemini reported RESOURCE_EXHAUSTED (429) on this request. Wait before retrying.", 60, e["details"]}, true
		}
	case `"throttle_memo"`:
		var from, until time.Time
		var strikes string
		if len(m) != 6 || string(m["reason"]) != `"throttled_recently"` || json.Unmarshal(m["refused_at"], &from) != nil || json.Unmarshal(m["held_until"], &until) != nil || json.Unmarshal(m["refusals"], &strikes) != nil || strikes == "" || len(strikes) > 10 || strikes[0] == '0' || strings.Trim(strikes, "0123456789") != "" {
			return no, false
		}
		window := 15 * time.Minute
		if strikes == "1" {
			window = time.Minute
		} else if strikes == "2" {
			window = 5 * time.Minute
		}
		if until.Sub(from) != window || from.After(now.Add(5*time.Second)) || !until.After(now) {
			return no, false
		}
		wait := min(window, until.Sub(now))
		return agyAdmissionStop{"agy_local_hold", "AGY held a matching turn after a recent 429. No new provider attempt.", int((wait + time.Second - 1) / time.Second), e["details"]}, true
	}
	return no, false
}

// Preserve the original status in Ops and return the classified status only
// to the caller. Do not forward arbitrary error fields, headers or messages.
func agyAdmissionError(c *gin.Context, a *Account, resp *http.Response, action string) error {
	const limit = 8192
	if resp == nil || resp.StatusCode != 400 || resp.Body == nil || resp.ContentLength > limit || (action != "generateContent" && action != "streamGenerateContent") {
		return nil
	}
	id := agyOpsID(c, a, resp.Header)
	if id == "" || c.Request.Method != "POST" || c.Writer.Written() {
		return nil
	}
	typ, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || typ != "application/json" || len(resp.Header.Values("Content-Type")) != 1 || resp.Header.Get("Content-Encoding") != "" {
		return nil
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if readErr != nil || len(raw) > limit || resp.ContentLength > 0 && resp.ContentLength != int64(len(raw)) {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(raw), resp.Body), resp.Body}
		return nil
	}
	stop, ok := parseAGYAdmission(raw, time.Now())
	if !ok {
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return nil
	}
	_ = resp.Body.Close()
	setOpsUpstreamError(c, 400, stop.message, "")
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{AccountID: a.ID, AccountName: a.Name, Platform: a.Platform, ProxyID: opsUpstreamProxyID(a), ProxyName: opsUpstreamProxyName(a), UpstreamStatusCode: 400, UpstreamRequestID: id, Kind: stop.kind, Message: stop.message})
	c.Header("Retry-After", strconv.Itoa(stop.wait))
	MarkResponseCommitted(c)
	c.JSON(429, gin.H{"error": gin.H{"code": 429, "status": "RESOURCE_EXHAUSTED", "message": stop.message, "details": stop.details}})
	return errors.New(stop.kind)
}

// recordAGYStreamCut settles the books of a turn whose connection AGY broke, as when its
// control plane is replaced. The turn has ended and will report no usage, but without a
// usage row and an error record of its own the caller's reserve waits for them for good.
// It gets the all-zero row and the record of a stream that failed in band. A stream with
// counted tokens, an image or a finish is left alone: its cost is not known to be zero.
func (s *GeminiMessagesCompatService) recordAGYStreamCut(c *gin.Context, a *Account, h http.Header, res *geminiNativeStreamResult, err error) bool {
	turn := agyOpsID(c, a, h)
	if turn == "" || res == nil || res.finished || res.usage.hasObservedTokens() || observedGeminiImageOutputs(c) > 0 ||
		errors.Is(err, context.Canceled) || c.Request.Context().Err() != nil {
		return false
	}
	s.markGeminiResponseSignal(c, a, geminiResponseSignal{
		Kind:    geminiSignalAbnormalStop,
		Reason:  "upstream_stream_cut",
		Message: "AGY closed the connection before the stream ended",
		Status:  http.StatusBadGateway,
	}, true, turn)
	return true
}
