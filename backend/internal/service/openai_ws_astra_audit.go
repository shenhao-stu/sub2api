package service

import (
	"encoding/json"
	"log/slog"

	"github.com/tidwall/gjson"
)

// Only remember fixed categories for the most recent turn in this socket.
// A window digest stays in memory and is compared only for proven deltas.
// No message content, arguments, user-defined names, or identifiers in logs.
type astraTurnSummary struct {
	window [32]byte
	ending string
	tool   string
	other  bool
}

func astraEndState(v gjson.Result) string {
	switch v.Type {
	case gjson.True:
		return "yes"
	case gjson.False:
		return "no"
	default:
		return "unknown"
	}
}

// The field is optional. An absent field is not a negative acknowledgement.
// Never interpolate upstream strings (including future reason codes).
func astraRemoval(v gjson.Result) string {
	if !v.IsArray() {
		return "unknown"
	}
	reason := "none"
	v.ForEach(func(_, item gjson.Result) bool {
		if item.Get("type").Str != "reasoning" || item.Get("action").Str != "removed" {
			return true
		}
		k := "other"
		switch item.Get("reason").Str {
		case "model_mismatch":
			k = "model"
		case "organization_mismatch":
			k = "org"
		case "end_user_mismatch":
			k = "user"
		case "prefix_mismatch":
			k = "prefix"
		case "turn_boundary":
			k = "boundary"
		}
		if reason != "none" && reason != k {
			reason = "mixed"
			return false
		}
		reason = k
		return true
	})
	return reason
}

type astraWaitInput struct {
	prior                       string
	last                        string
	tick, compact, config, user bool
}

func astraWaitSignals(input []json.RawMessage) astraWaitInput {
	a := astraWaitInput{prior: "absent", last: "none"}
	// A finite scan is intentionally not evidence that the customer has
	// never waited. "unknown" includes a truncated or ambiguous history.
	budget := 256 << 10
	for i := len(input) - 1; i >= 0; i-- {
		raw := input[i]
		if len(input)-i > 128 || len(raw) > budget {
			if a.prior == "absent" {
				a.prior = "unknown"
			}
			break
		}
		budget -= len(raw)
		kind := "other"
		x := gjson.ParseBytes(raw)
		switch x.Get("type").Str {
		case "function_call", "custom_tool_call":
			kind = "tool"
			if wsToolKind(x) == "sleep_1ms" {
				a.prior = "present"
			}
		case "function_call_output", "custom_tool_call_output":
			kind = "result"
		case "configuration_update":
			kind = "config"
			a.config = true
		case "compaction", "context_compaction", "compaction_summary":
			kind = "compact"
			a.compact = true
		case "reasoning":
			kind = "reasoning"
		case "additional_tools":
			kind = "tools"
		case "message", "":
			switch x.Get("role").Str {
			case "user":
				kind = "user"
				a.user = true
			case "developer":
				if i == len(input)-1 && wsClientClock(raw) {
					a.tick = true
					continue
				}
				kind = "developer"
			case "assistant":
				kind = "assistant"
			}
		}
		if a.last == "none" {
			a.last = kind
		}
	}
	return a
}

func (b *openAIWSUpgradeBody) astraTrackState(data []byte) string {
	if b.doneCount == 0 {
		return "no_done"
	}
	if b.turn.items == nil {
		return "no_input_prefix"
	}
	if b.sess.lastID == "" {
		return "no_response_id"
	}
	if b.opaque {
		if n := gjson.GetBytes(data, "response.output.#"); n.Exists() && int(n.Int()) != b.doneCount {
			return "count_mismatch"
		}
		if s := gjson.GetBytes(data, "response.status").Str; s != "" && s != "completed" {
			return "not_completed"
		}
		return "item_decode"
	}
	return "ok"
}

func (b *openAIWSUpgradeBody) auditAstraTurn(data []byte, a wsTurnShape, paired, ticked, trackable bool) {
	s, t := b.sess, b.turn
	prev := s.lastTurn
	s.lastTurn = astraTurnSummary{}
	now := astraTurnSummary{
		window: wsMark(gjson.GetBytes(t.fields["client_metadata"], "x-codex-window-id"), true),
		ending: astraEndState(gjson.GetBytes(data, "response.end_turn")), tool: a.call.kind, other: a.other != 0,
	}
	if trackable {
		s.lastTurn = now
	}
	if !b.incremental {
		prev = astraTurnSummary{}
	}
	if !a.hasShortSleep && trackable && !paired && now.ending != "no" {
		return
	}
	window := "unknown"
	if now.window != ([32]byte{}) && prev.window != ([32]byte{}) {
		if now.window == prev.window {
			window = "same"
		} else {
			window = "changed"
		}
	}
	removal := astraRemoval(gjson.GetBytes(data, "response.input_transformations"))
	slog.Info("openai_ws_astra_boundary", "request_ref", t.ref, "account_id", s.accountID,
		"sent_delta", b.incremental, "input_paired", paired, "input_tick", ticked && paired,
		"next_state", b.astraTrackState(data), "provider_reasoning_removed", removal,
		"end_turn", now.ending, "prior_end", prev.ending, "prior_tool", prev.tool, "prior_other", prev.other,
		"window", window, "has_1ms", a.hasShortSleep)
	if a.hasShortSleep {
		x := astraWaitSignals(t.input)
		slog.Info("openai_ws_astra_wait", "request_ref", t.ref, "account_id", s.accountID,
			"prior_1ms", x.prior, "last_input", x.last, "last_tick", x.tick, "has_config", x.config,
			"has_compaction", x.compact, "has_user", x.user, "local_filter", t.omitted.count > 0,
			"other_output", a.other > 0, "calls", a.calls)
	}
}

// Distinguish an upstream interruption which can lead to client
// resampling from an ordinary completed turn. Never log error details.
func astraInterrupted(data []byte) bool {
	return gjson.GetBytes(data, "response.incomplete_details.reason").Str == "interrupted"
}
