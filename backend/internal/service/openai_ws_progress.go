package service

import (
	"io"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// Raw frame arrival is timestamped by the resident reader, before the
// per-connection queue. Only timings and fixed categories reach the audit.
// A missing content event must never be treated as a zero-latency delta.
type wsTurnTiming struct {
	sent, first, read, tool, lastTool, finished time.Time
	kind                                        string
	fragments                                   int
}

func (t *wsTurnTiming) category() string {
	if t.kind == "" {
		return "none"
	}
	return t.kind
}

func (t *wsTurnTiming) sinceSend(at time.Time) int64 {
	if at.IsZero() || t.sent.IsZero() {
		return -1
	}
	if at.Before(t.sent) {
		return 0
	}
	return at.Sub(t.sent).Milliseconds()
}

func (t *wsTurnTiming) queueMS() int64 {
	if t.first.IsZero() || t.read.IsZero() {
		return -1
	}
	if t.read.Before(t.first) {
		return 0
	}
	return t.read.Sub(t.first).Milliseconds()
}

func wsDeltaCategory(event string) string {
	switch event {
	case "response.function_call_arguments.delta":
		return "arguments"
	case "response.custom_tool_call_input.delta":
		return "custom"
	case "response.output_text.delta":
		return "text"
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		return "reasoning"
	case "response.refusal.delta":
		return "refusal"
	}
	if strings.HasSuffix(event, ".delta") {
		return "other"
	}
	return ""
}

func (t *wsTurnTiming) observe(data []byte, event string, at time.Time) {
	if at.IsZero() {
		return
	}
	if event == "response.completed" {
		t.finished = at
		return
	}
	kind := wsDeltaCategory(event)
	tool := kind == "arguments" || kind == "custom"
	if kind == "" || (!tool && t.kind != "") {
		return
	}
	v := gjson.GetBytes(data, "delta")
	if v.Type != gjson.String || strings.TrimSpace(v.Str) == "" {
		return
	}
	if t.kind == "" {
		t.kind, t.first, t.read = kind, at, time.Now()
	}
	if tool {
		if t.tool.IsZero() {
			t.tool = at
		}
		t.lastTool = at
		t.fragments++
	}
}

// Keep this independent from semantic TTFT and retry eligibility. A tool
// call may be the only visible work in an otherwise reasoning-only turn.
type wsFirstDeltas struct{ text, reasoning, tool bool }

func (p *wsFirstDeltas) take(event, data string) bool {
	var seen *bool
	switch wsDeltaCategory(event) {
	case "arguments", "custom":
		seen = &p.tool
	case "text", "refusal":
		seen = &p.text
	case "reasoning":
		seen = &p.reasoning
	default:
		return false
	}
	if *seen {
		return false
	}
	v := gjson.Get(data, "delta")
	if v.Type != gjson.String || strings.TrimSpace(v.Str) == "" {
		return false
	}
	*seen = true
	return true
}

// The timeout and client-tool adapters may wrap the upgrade reader.
// Only introspect local wrappers, never trust an upstream header.
func wsIsUpgradeBody(body io.Closer) bool {
	for depth := 0; depth < 5; depth++ {
		switch x := body.(type) {
		case *openAIWSUpgradeBody:
			return x != nil
		case *openAIRequestContextReadCloser:
			body = x.ReadCloser
		case *responsesClientToolStreamBody:
			body = x.source
		default:
			return false
		}
	}
	return false
}
