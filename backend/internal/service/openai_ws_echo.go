package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
)

// A provider-format marker is not an issuer identity. Keep the cross-origin
// filter intact. A completed socket can still recognize an exact echo of its
// OWN opaque output, without forwarding the envelope on any wire.
type wsOmittedKey struct{}
type wsOmitted struct {
	digest  [32]byte
	count   int
	invalid bool
}

func wsLocalReasoning(v gjson.Result) bool {
	if v.Get("type").Str != "reasoning" {
		return false
	}
	sealed := v.Get("encrypted_content").Str
	return strings.HasPrefix(sealed, "c2a_v51_encrypted:") || strings.HasPrefix(sealed, "c2a_v50_encrypted:")
}

// Only id and status are transport fields. A changed summary, metadata,
// position, encrypted value or item order must break the match.
func (w *wsOmitted) add(pos int, v gjson.Result) {
	if w.invalid || pos < 0 || w.count >= 1024 || hasDuplicateJSONObjectKeys(v) {
		w.invalid = true
		return
	}
	var obj map[string]any
	if err := decodeOpenAIJSONUseNumber([]byte(v.Raw), &obj); err != nil || obj == nil {
		w.invalid = true
		return
	}
	delete(obj, "id")
	delete(obj, "status")
	if obj["summary"] == nil {
		obj["summary"] = []any{}
	}
	// Getoken's responsesWSHistoryItem omits an empty reasoning content
	// array. Only this representation is equivalent to absent. Keep every
	// non-empty field, encrypted value, metadata and ordering constraint.
	content, array := obj["content"].([]any)
	if obj["content"] == nil || (array && len(content) == 0) {
		delete(obj, "content")
	}
	item, err := digestOpenAIWSUpgradeJSON(obj)
	if err != nil {
		w.invalid = true
		return
	}
	var preimage [72]byte
	copy(preimage[:], w.digest[:])
	binary.BigEndian.PutUint64(preimage[32:], uint64(pos))
	copy(preimage[40:], item[:])
	w.count++
	w.digest = sha256.Sum256(preimage[:])
}

// Called per attempt, before the Lite and client identity transformations.
// Hold a rolling comparison value, never the original input. Missing evidence
// leaves the existing complete-request path in charge.
func wsRememberOmissions(ctx context.Context, before, after []byte) context.Context {
	if len(before) <= len(after) || !bytes.Contains(before, []byte("c2a_v5")) {
		return ctx
	}
	var w wsOmitted
	root := parseRawJSONView(before)
	i := 0
	root.Get("input").ForEach(func(_, v gjson.Result) bool {
		if wsLocalReasoning(v) {
			w.add(i-w.count, v)
		}
		i++
		return !w.invalid
	})
	if w.count == 0 && !w.invalid {
		return ctx
	}
	if hasDuplicateJSONObjectKeys(root) || int(parseRawJSONView(after).Get("input.#").Int()) != i-w.count {
		w.invalid = true
	}
	return context.WithValue(ctx, wsOmittedKey{}, w)
}

type wsTurnBridge struct {
	expected wsOmitted
	visible  [][32]byte
}

// Require the terminal and the previously streamed items to agree in full.
// Never infer a state match from byte counts, model identity or a hostname.
func (b *openAIWSUpgradeBody) turnBridge(data []byte) *wsTurnBridge {
	if !b.hasLocalState || b.turn.omitted.invalid || b.doneCount != len(b.outputs) {
		return nil
	}
	reply := parseRawJSONView(data).Get("response")
	output := reply.Get("output")
	if !output.IsArray() || reply.Get("status").Str != "completed" || hasDuplicateJSONObjectKeys(reply) {
		return nil
	}
	alt := &wsTurnBridge{expected: b.turn.omitted}
	i := 0
	valid := true
	output.ForEach(func(_, v gjson.Result) bool {
		xs, err := b.turn.answered(v.Raw)
		if i >= len(b.outputs) || hasDuplicateJSONObjectKeys(v) || err != nil || len(xs) != 1 {
			valid = false
			return false
		}
		digest, err := digestOpenAIWSUpgradeJSON(xs[0])
		if err != nil || digest != b.outputs[i] {
			valid = false
			return false
		}
		if wsLocalReasoning(v) {
			alt.expected.add(len(b.turn.items)+len(alt.visible), v)
		} else {
			alt.visible = append(alt.visible, digest)
		}
		i++
		return !alt.expected.invalid
	})
	if !valid || i != b.doneCount || alt.expected.invalid || alt.expected.count == b.turn.omitted.count {
		return nil
	}
	return alt
}

// A positive match can only select previous_response_id on an already
// authenticated connection. It never reinserts a filtered item, changes the
// full frame, or provides a response ID to an unrelated branch.
func (t *openAIWSUpgradeTurn) prefixLen(s *openAIWSUpgradeSession) int {
	if t.omitted.invalid || s.omitted.invalid {
		return -1
	}
	if t.omitted == s.omitted {
		return len(s.items)
	}
	alt := s.bridge
	if alt == nil || t.key == "" || t.key != s.key || t.omitted != alt.expected {
		return -1
	}
	n := len(s.items) - len(s.answer)
	if n < 0 || len(t.items) < n+len(alt.visible) || !slices.Equal(t.items[n:n+len(alt.visible)], alt.visible) {
		return -1
	}
	return n + len(alt.visible)
}

// Fixed diagnostics only. No identifiers, item digests or matched state.
func (t *openAIWSUpgradeTurn) echoPath(s *openAIWSUpgradeSession, incremental bool) string {
	if s == nil || s.responseID == "" {
		return "cold"
	}
	if t.omitted.invalid || s.omitted.invalid {
		return "ambiguous"
	}
	if t.omitted == s.omitted {
		return "unchanged"
	}
	if incremental {
		return "continued"
	}
	if s.bridge == nil {
		return "no_match_candidate"
	}
	if t.omitted != s.bridge.expected {
		return "state_changed"
	}
	return "history_changed"
}
