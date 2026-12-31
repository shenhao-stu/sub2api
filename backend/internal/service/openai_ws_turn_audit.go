package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/tidwall/gjson"
)

// The reference is derived from the gateway correlation ID alone. Neither
// client-controlled labels nor tool/session fingerprints belong in logs.
type wsTurnRefKey struct{}

func wsTurnRef(ctx context.Context) string {
	id, _ := ctx.Value(ctxkey.ClientRequestID).(string)
	if id == "" || len(id) > 256 {
		return ""
	}
	h := sha256.Sum256([]byte("ws-turn-v1:" + id))
	return hex.EncodeToString(h[:16])
}

type wsToolMark struct {
	kind     string
	address  [32]byte
	custom   bool
	id, args [32]byte
}
type wsTurnShape struct {
	call                   wsToolMark
	calls, thoughts, other int
	hasShortSleep          bool
}
type wsTurnEvidence struct {
	call     wsToolMark
	result   [32]byte
	streak   int // same address and identical arguments
	controls int // includes alternating controls, not a block signal
}

// Only compare small, present values on this branch. A missing/oversized
// value is unknown, never evidence of a repeat. No body bytes are retained.
func wsMark(value gjson.Result, id bool) [32]byte {
	if !value.Exists() || value.Type == gjson.Null || len(value.Raw) > 16384 {
		return [32]byte{}
	}
	if id {
		if value.Type != gjson.String || value.Str == "" || len(value.Str) > 512 {
			return [32]byte{}
		}
		return sha256.Sum256([]byte(value.Str))
	}
	return sha256.Sum256([]byte(value.Raw))
}

func wsToolKind(item gjson.Result) string {
	name, ns := item.Get("name").Str, item.Get("namespace").Str
	if ns != "" {
		switch ns {
		case "clock", "collaboration", "mcp__cua_repl", "functions", "computer_use", "multi_agent":
		default:
			return "other"
		}
		if len(name) > 64 {
			return "other"
		}
		if ns != "functions" {
			name = ns + "." + name
		}
	}
	switch name {
	case "sleep", "clock.sleep", "functions.sleep":
		arg := item.Get("arguments")
		if arg.Type == gjson.String && len(arg.Str) <= 16384 && gjson.Valid(arg.Str) {
			if n := gjson.Get(arg.Str, "duration_ms"); n.Type == gjson.Number && n.Float() == 1 {
				return "sleep_1ms"
			}
		}
		return "sleep"
	case "list_agents", "multi_agent.list_agents", "collaboration.list_agents", "functions.list_agents":
		return "list_agents"
	case "js", "computer_use.js", "mcp__cua_repl.js", "functions.js":
		return "js"
	case "wait_agent", "collaboration.wait_agent":
		return "wait_agent"
	case "exec_command", "functions.exec_command":
		return "exec_command"
	case "write_stdin", "functions.write_stdin":
		return "write_stdin"
	default:
		return "other"
	}
}

func (a *wsTurnShape) add(item gjson.Result) {
	switch item.Get("type").Str {
	case "reasoning":
		a.thoughts++
	case "function_call", "custom_tool_call":
		a.calls++
		kind := wsToolKind(item)
		if kind == "sleep_1ms" {
			a.hasShortSleep = true
		}
		if a.calls > 1 {
			a.call = wsToolMark{kind: "multiple"}
			return
		}
		custom := item.Get("type").Str == "custom_tool_call"
		arg := "arguments"
		if custom {
			arg = "input"
		}
		a.call = wsToolMark{kind: kind,
			address: sha256.Sum256([]byte(item.Get("namespace").Raw + "\x00" + item.Get("name").Raw)),
			custom:  custom, id: wsMark(item.Get("call_id"), true), args: wsMark(item.Get(arg), false)}
	default:
		a.other++
	}
}

func wsUsageInt(v gjson.Result) int64 {
	if v.Type == gjson.Number {
		if n, err := strconv.ParseInt(v.Raw, 10, 64); err == nil && n >= 0 {
			return n
		}
	}
	return -1 // absent is distinct from zero
}

// A matching result is evidence of a round trip, not proof that the
// application made no progress. Never abort, inject, replay or change billing.
func (b *openAIWSUpgradeBody) trackControlTurns(data []byte) {
	s, t, a := b.sess, b.turn, b.shape
	prev := s.evidence
	s.evidence = wsTurnEvidence{}
	if b.doneCount == 0 {
		gjson.GetBytes(data, "response.output").ForEach(func(_, v gjson.Result) bool { a.add(v); return true })
	}
	usage := gjson.GetBytes(data, "response.usage")
	r := wsUsageInt(usage.Get("output_tokens_details.reasoning_tokens"))
	n := t.prefixLen(s)
	ok := !b.opaque && s.lastID != "" && t.items != nil && b.doneCount > 0
	paired, sameArgs, sameResult := false, false, false
	var result [32]byte
	tick := (ok || t.scopedAstra) && n >= 0 && len(t.input) == n+2 && wsClientClock(t.input[n+1])
	inputPaired := false
	if (ok || t.scopedAstra) && n >= 0 && prev.call.id != ([32]byte{}) && (len(t.input) == n+1 || tick) && len(t.input[n]) <= 32<<10 && t.extends(s) {
		out := gjson.ParseBytes(t.input[n])
		inputPaired = wsMatchesResult(out, prev.call)
		paired = ok && inputPaired
		if paired {
			result = wsMark(out.Get("output"), false)
			sameArgs = a.call.address == prev.call.address && a.call.kind == prev.call.kind && a.call.custom == prev.call.custom && a.call.args != ([32]byte{}) && a.call.args == prev.call.args
			sameResult = sameArgs && result != ([32]byte{}) && result == prev.result
		}
	}
	if ok && a.calls == 1 && a.other == 0 && a.call.id != ([32]byte{}) {
		s.evidence.call = a.call
		if sameArgs {
			s.evidence.result = result
		}
		switch a.call.kind {
		case "sleep", "sleep_1ms", "js", "list_agents":
			if r == 0 && a.call.args != ([32]byte{}) {
				s.evidence.controls = 1
				if paired {
					s.evidence.controls += prev.controls
				}
				s.evidence.streak = 1
				if sameArgs {
					s.evidence.streak += prev.streak
				}
			}
		}
	}
	if t.scopedAstra {
		b.auditAstraTurn(data, a, inputPaired && b.incremental, tick, ok)
	}
	count := s.evidence.streak
	if count == 4 || (count > 0 && count%16 == 0) {
		slog.Warn("openai_ws_zero_reasoning_control_turns", "account_id", s.accountID, "turns", count, "tool", a.call.kind, "same_result", sameResult)
	}
	ref := b.turn.ref
	slog.Info("openai_ws_turn_shape", "account_id", s.accountID, "request_ref", ref,
		"tool", a.call.kind, "calls", a.calls, "thought_items", a.thoughts, "other_items", a.other,
		"paired", paired, "clock_tail", tick && paired, "same_args", sameArgs, "same_result", sameResult, "streak", count, "control_run", s.evidence.controls, "trackable", ok,
		"input_tokens", wsUsageInt(usage.Get("input_tokens")), "cached_tokens", wsUsageInt(usage.Get("input_tokens_details.cached_tokens")),
		"output_tokens", wsUsageInt(usage.Get("output_tokens")), "reasoning_tokens", r,
		"first_delta_kind", b.timing.category(), "wire_delta_ms", b.timing.sinceSend(b.timing.first),
		"wire_tool_ms", b.timing.sinceSend(b.timing.tool), "wire_last_tool_ms", b.timing.sinceSend(b.timing.lastTool),
		"wire_tool_fragments", b.timing.fragments, "wire_final_ms", b.timing.sinceSend(b.timing.finished),
		"delta_read_queue_ms", b.timing.queueMS())
}

// A cold socket may receive a history that started before observation.
// Count the longest sequence in a bounded suffix, never report it as new
// execution. Only adjacent, individually paired calls qualify. Arguments
// and results stay local to this pass, even for a previously unseen tool.
type wsHistoryRun struct {
	kind                         string
	pairs, sameArgs, sameResults int
}

func wsInspectHistory(input []json.RawMessage) wsHistoryRun {
	var run, best wsHistoryRun
	var pending, prev wsToolMark
	var prevResult [32]byte
	start, remaining := len(input), 2<<20
	for start > 0 && len(input)-start < 1024 && len(input[start-1]) <= remaining {
		start--
		remaining -= len(input[start])
	}
	allowTick := false
	for _, raw := range input[start:] {
		if allowTick {
			allowTick = false
			if wsClientClock(raw) {
				continue
			}
		}
		if len(raw) > 32<<10 {
			run, pending = wsHistoryRun{}, wsToolMark{}
			continue
		}
		switch gjson.GetBytes(raw, "type").Str {
		case "reasoning":
			continue
		case "function_call", "custom_tool_call":
			if pending.id != ([32]byte{}) {
				run = wsHistoryRun{}
			}
			var a wsTurnShape
			a.add(gjson.ParseBytes(raw))
			pending = a.call
			if pending.id == ([32]byte{}) {
				run = wsHistoryRun{}
			}
			continue
		case "function_call_output", "custom_tool_call_output":
			out := gjson.ParseBytes(raw)
			if pending.id != ([32]byte{}) && wsMatchesResult(out, pending) && (run.pairs == 0 || pending.id != prev.id) {
				result := wsMark(out.Get("output"), false)
				if run.pairs == 0 {
					run.kind = pending.kind
				} else {
					if run.kind != pending.kind {
						run.kind = "mixed"
					}
					if pending.address == prev.address && pending.custom == prev.custom && pending.args != ([32]byte{}) && pending.args == prev.args {
						run.sameArgs++
						if result != ([32]byte{}) && result == prevResult {
							run.sameResults++
						}
					}
				}
				run.pairs++
				allowTick = true
				if run.pairs >= best.pairs {
					best = run
				}
				prev, prevResult, pending = pending, result, wsToolMark{}
				continue
			}
		}
		run, pending = wsHistoryRun{}, wsToolMark{}
	}
	return best
}

func wsMatchesResult(out gjson.Result, call wsToolMark) bool {
	typ := "function_call_output"
	if call.custom {
		typ = "custom_tool_call_output"
	}
	return out.Get("type").Str == typ && out.Get("output").Type != gjson.Null && wsMark(out.Get("call_id"), true) == call.id
}

// Only the native, plain UTC tick immediately following a matched result
// is transparent to audit pairing. Never remove it from a frame or use this
// check to select an upstream, accept a prefix or reject a request.
func wsClientClock(raw json.RawMessage) bool {
	if len(raw) > 1024 {
		return false
	}
	v := gjson.ParseBytes(raw)
	if v.Get("type").Str != "message" || v.Get("role").Str != "developer" || hasDuplicateJSONObjectKeys(v) {
		return false
	}
	valid := true
	v.ForEach(func(k, val gjson.Result) bool {
		switch k.Str {
		case "id":
			valid = val.Type == gjson.String
		case "type", "content", "role":
		default:
			valid = false
		}
		return valid
	})
	parts := v.Get("content")
	if !valid || !parts.IsArray() || parts.Get("#").Int() != 1 {
		return false
	}
	item := parts.Get("0")
	if item.Get("type").Str != "input_text" || !item.IsObject() || hasDuplicateJSONObjectKeys(item) {
		return false
	}
	item.ForEach(func(k, val gjson.Result) bool {
		valid = (k.Str == "type" || k.Str == "text") && val.Type == gjson.String
		return valid
	})
	const layout = "<current_time_reminder>It is 2006-01-02 15:04:05 UTC.</current_time_reminder>"
	s := item.Get("text").Str
	if !valid || len(s) != len(layout) {
		return false
	}
	ts, err := time.Parse(layout, s)
	return err == nil && ts.Format(layout) == s
}
