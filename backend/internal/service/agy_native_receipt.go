package service

import (
	"context"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

const AGYNativeReceiptEndpoint = "/v1beta/models"
const agyReceiptHeader = "X-AGY-Request-Id"

// Only these families have AGY's verifiedToolUsage gate. Plain text can
// receive an earlier estimate on STOP. Never infer terminal evidence from it.
var agyReceiptModel = regexp.MustCompile(`^gemini-(4-carbon(-(low|medium|high|xhigh))?|3\.8-flash(-(tiered|minimal|low|medium|high))?)$`)

func agySameModel(a, b string) bool {
	return a == b || (a == "gemini-3.8-flash" && b == "gemini-3.8-flash-tiered") || (b == "gemini-3.8-flash" && a == "gemini-3.8-flash-tiered")
}

// An AGY turn ID is correlation evidence only. It must never replace the
// authenticated key's original client request ID or the billing dedup key.
func agyReceiptTurn(a *Account, h http.Header) string {
	if a == nil || a.ID <= 0 || a.Platform != PlatformGemini || a.Type != AccountTypeAPIKey || a.Extra[AccountExtraUpstreamRequestIDHeader] != agyReceiptHeader {
		return ""
	}
	values := h.Values(agyReceiptHeader)
	if len(values) != 1 {
		return ""
	}
	for k := range h {
		if strings.EqualFold(k, agyReceiptHeader) && k != http.CanonicalHeaderKey(agyReceiptHeader) {
			return ""
		}
	}
	id, err := uuid.Parse(values[0])
	if err != nil || id.Version() != 4 || id.Variant() != uuid.RFC4122 || id.String() != values[0] {
		return ""
	}
	return values[0]
}

// This is a witness to a completed native wire response, not a fallback for
// Gemini's cumulative accounting. It keeps no prompts, tool arguments or text.
type agyNativeEvidence struct {
	clientID, turnID, model, responseID, wireModel string
	declared                                       map[string]bool
	invalid, event, delivered                      bool
	final                                          *UsageReceipt
}

func newAGYNativeEvidence(c *gin.Context, account *Account, resp *http.Response, action string, body []byte) *agyNativeEvidence {
	turn := agyReceiptTurn(account, resp.Header)
	if turn == "" || action != "streamGenerateContent" || len(body) > 4<<20 || resp.StatusCode != http.StatusOK || c == nil || c.Request == nil || c.Request.Method != http.MethodPost {
		return nil
	}
	for k := range c.Request.Header {
		if strings.EqualFold(k, agyReceiptHeader) {
			return nil
		}
	}
	typ, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || typ != "text/event-stream" || len(resp.Header.Values("Content-Type")) != 1 {
		return nil
	}
	model := strings.TrimSuffix(strings.TrimPrefix(c.Request.URL.Path, AGYNativeReceiptEndpoint+"/"), ":streamGenerateContent")
	if !agyReceiptModel.MatchString(model) || c.Request.URL.Path != AGYNativeReceiptEndpoint+"/"+model+":streamGenerateContent" {
		return nil
	}
	client, _ := c.Request.Context().Value(ctxkey.ClientRequestID).(string)
	if !ValidUsageReceiptID(client) || client == turn {
		return nil
	}
	// This observer uses only the names offered in this request. Built-in
	// tools can add separate charges and are intentionally out of scope.
	tools := gjson.GetBytes(body, "tools")
	if !tools.IsArray() || len(tools.Raw) > 256<<10 || !gjson.Valid(tools.Raw) {
		return nil
	}
	declared := make(map[string]bool)
	for _, tool := range tools.Array() {
		if !agyFields(tool, "functionDeclarations") || !tool.Get("functionDeclarations").IsArray() {
			return nil
		}
		for _, fn := range tool.Get("functionDeclarations").Array() {
			name := fn.Get("name").Str
			if strings.TrimSpace(name) == "" || len(name) > 256 || declared[name] || len(declared) >= 256 {
				return nil
			}
			declared[name] = true
		}
	}
	if len(declared) == 0 {
		return nil
	}
	return &agyNativeEvidence{clientID: client, turnID: turn, model: model, declared: declared}
}

// Observe only after the existing writer accepted all bytes. An SSE event is
// complete only after its blank line. AGY emits one data line per event.
func (e *agyNativeEvidence) observe(line string, n int, err error) {
	if e == nil || e.invalid {
		return
	}
	if err != nil || n != len(line) || len(line) > 256<<10 || !strings.HasSuffix(line, "\n") {
		e.invalid = true
		return
	}
	s := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if strings.ContainsRune(s, '\r') {
		e.invalid = true
		return
	}
	if s == "" {
		e.event = false
		return
	}
	if strings.HasPrefix(s, ":") {
		return
	}
	if e.event || e.final != nil || !strings.HasPrefix(s, "data: ") || !utf8.ValidString(s) || !e.frame(s[6:]) {
		e.invalid = true
		return
	}
	e.event = true
}

// Reject additional fields, aliases and duplicate JSON keys. Reading a
// first/last occurrence from ambiguous JSON would risk attesting a different
// meter from the one the client saw.
func agyFields(v gjson.Result, names ...string) bool {
	if !v.IsObject() {
		return false
	}
	var seen uint64
	ok := true
	v.ForEach(func(k, _ gjson.Result) bool {
		for i, name := range names {
			if name == k.Str && (seen&(1<<i)) == 0 {
				seen |= 1 << i
				return true
			}
		}
		ok = false
		return false
	})
	return ok
}

func (e *agyNativeEvidence) frame(s string) bool {
	if !gjson.Valid(s) {
		return false
	}
	v := gjson.Parse(s)
	if !agyFields(v, "candidates", "modelVersion", "responseId", "usageMetadata") || !agySameModel(e.model, v.Get("modelVersion").Str) {
		return false
	}
	if e.wireModel == "" {
		e.wireModel = strings.Clone(v.Get("modelVersion").Str)
	} else if e.wireModel != v.Get("modelVersion").Str {
		return false
	}
	if id := v.Get("responseId"); id.Exists() {
		if id.Str == "" || len(id.Str) > 256 || (e.responseID != "" && e.responseID != id.Str) {
			return false
		}
		if e.responseID == "" {
			e.responseID = strings.Clone(id.Str)
		}
	}
	candidates := v.Get("candidates")
	if !candidates.IsArray() || candidates.Get("#").Int() != 1 {
		return false
	}
	candidate := candidates.Get("0")
	if !agyFields(candidate, "index", "content", "finishReason") || candidate.Get("index").Raw != "0" {
		return false
	}
	content := candidate.Get("content")
	if !agyFields(content, "role", "parts") || content.Get("role").Str != "model" {
		return false
	}
	parts := content.Get("parts")
	if !parts.IsArray() {
		return false
	}
	meter := v.Get("usageMetadata")
	if reason := candidate.Get("finishReason"); reason.Exists() {
		if reason.Str != "STOP" || parts.Get("#").Int() != 0 || !e.delivered {
			return false
		}
		e.final = agyTerminalUsage(meter)
		return e.final != nil
	}
	if meter.Exists() || parts.Get("#").Int() != 1 {
		return false
	}
	part := parts.Get("0")
	if sig := part.Get("thoughtSignature"); sig.Exists() && sig.Str == "" {
		return false
	}
	if call := part.Get("functionCall"); call.Exists() {
		if !agyFields(part, "functionCall", "thoughtSignature") || !agyFields(call, "name", "id", "args") || !e.declared[call.Get("name").Str] || !call.Get("args").IsObject() {
			return false
		}
		if id := call.Get("id"); id.Exists() && id.Type != gjson.String {
			return false
		}
		e.delivered = true
		return true
	}
	if !agyFields(part, "text", "thought", "thoughtSignature") || part.Get("text").Type != gjson.String {
		return false
	}
	thought := part.Get("thought")
	if thought.Exists() && thought.Type != gjson.True {
		return false
	}
	// Visible text cannot establish that AGY applied its strict tool meter.
	if !thought.Exists() && strings.TrimSpace(part.Get("text").Str) != "" {
		return false
	}
	return true
}

func agyTerminalUsage(m gjson.Result) *UsageReceipt {
	if !agyFields(m, "promptTokenCount", "cachedContentTokenCount", "candidatesTokenCount", "thoughtsTokenCount", "totalTokenCount") {
		return nil
	}
	var p, cache, out, think, total int
	for _, f := range []struct {
		name     string
		n        *int
		optional bool
	}{
		{"promptTokenCount", &p, false},
		{"cachedContentTokenCount", &cache, true},
		{"candidatesTokenCount", &out, false},
		{"thoughtsTokenCount", &think, true},
		{"totalTokenCount", &total, false},
	} {
		v := m.Get(f.name)
		if !v.Exists() && f.optional {
			continue
		}
		n, ok := receiptInteger([]byte(v.Raw))
		if !ok || n > 1<<31-1 {
			return nil
		}
		*f.n = n
	}
	if p <= 0 || out <= 0 || cache > p || int64(total) != int64(p)+int64(out)+int64(think) {
		return nil
	}
	return &UsageReceipt{InputTokens: p - cache, CacheReadTokens: cache, OutputTokens: out + think, ReasoningTokens: think}
}

func (e *agyNativeEvidence) freeze(c *gin.Context, u *ClaudeUsage) {
	if e == nil || e.invalid || e.event || e.final == nil || !e.delivered || c.Request.Context().Err() != nil || c.Writer.Status() != http.StatusOK || len(GetOpsStreamErrors(c)) != 0 {
		return
	}
	if !agyMeterMatches(e.final, u) {
		return
	}
	e.final.InboundEndpoint = AGYNativeReceiptEndpoint
	e.final.RequestID = e.clientID
	e.final.Model = e.model
	u.receiptMeasured = e.final
	u.agyReceiptTurn = e.turnID
}

func agyMeterMatches(m *UsageReceipt, u *ClaudeUsage) bool {
	return m.InputTokens == u.InputTokens && m.OutputTokens == u.OutputTokens && m.CacheReadTokens == u.CacheReadInputTokens &&
		u.ImageOutputTokens == 0 && u.CacheCreationInputTokens == 0 && u.CacheCreation5mTokens == 0 && u.CacheCreation1hTokens == 0
}

func validAGYReceiptBinding(ctx context.Context, in *recordUsageCoreInput, id, model string) bool {
	r := in.Result
	m := r.Usage.receiptMeasured
	clientID, _ := ctx.Value(ctxkey.ClientRequestID).(string)
	return in.InboundEndpoint == AGYNativeReceiptEndpoint && m.InboundEndpoint == in.InboundEndpoint && !in.ForceCacheBilling &&
		id == clientID && m.RequestID == id && m.Model == model && agySameModel(model, r.Model) && agySameModel(model, r.UpstreamModel) &&
		agySameModel(model, r.UpstreamResponseModel) && !r.UpstreamResponseModelConflict && !r.ClientDisconnect &&
		!r.ImageEndpoint && !r.geminiImageOutputObserved && r.ServiceTier == nil && r.UpstreamResponseServiceTier == "" &&
		r.Usage.agyReceiptTurn != "" && agyReceiptTurn(in.Account, r.UpstreamHeaders) == r.Usage.agyReceiptTurn && agyMeterMatches(m, &r.Usage)
}

// This attests the AGY terminal wire counters, not Google's original total
// (AGY may derive total from the verified components) or proof of a debit.
// ValidateAGYNativeReceipt is the additional v1 journal branch. Reasoning is
// a subset of output, never a second line item. Cache reads are disjoint input.
func ValidateAGYNativeReceipt(r *UsageReceipt) bool {
	return r != nil && r.Version == 1 && r.Object == "sub2api.usage_receipt" && r.Source == "wire_final" &&
		r.InboundEndpoint == AGYNativeReceiptEndpoint && ValidUsageReceiptID(r.RequestID) && agyReceiptModel.MatchString(r.Model) &&
		r.BillingMode == "token" && r.TerminalState == "" && r.HTTPStatus == 0 && !r.RecordedAt.IsZero() &&
		r.InputTokens >= 0 && r.CacheReadTokens >= 0 && r.OutputTokens > 0 && (r.InputTokens > 0 || r.CacheReadTokens > 0) &&
		r.InputTokens <= 1<<31-1 && r.CacheReadTokens <= 1<<31-1 && r.OutputTokens <= 1<<31-1 &&
		int64(r.InputTokens)+int64(r.CacheReadTokens)+int64(r.OutputTokens) <= 1<<31-1 &&
		r.ReasoningTokens >= 0 && r.ReasoningTokens < r.OutputTokens &&
		r.WebSearchCalls == 0 && r.CacheCreationTokens == 0 && r.CacheCreation5mTokens == 0 && r.CacheCreation1hTokens == 0 &&
		r.ServiceTier == "" && !r.FastCharged && !r.UseReturnedTier
}
