//go:build unit

package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIWSUpgradeEmptyContentEcho(t *testing.T) {
	const reason = `{"type":"reasoning","content":[],"summary":[],"encrypted_content":"c2a_v51_encrypted:placeholder"}`
	const tool = `{"type":"function_call","namespace":"clock","name":"sleep","arguments":"{}","call_id":"a"}`
	const out = `{"type":"function_call_output","call_id":"a","output":"Sleep completed."}`
	const start = `{"type":"message","role":"user","content":"fixture"}`
	const wire = start + "," + tool + "," + out
	for _, tc := range []struct {
		name, echo string
		ok         bool
	}{
		{"empty array omitted", strings.Replace(reason, `"content":[],`, "", 1), true},
		{"nonempty", strings.Replace(reason, `"content":[]`, `"content":[{"type":"reasoning_text","text":"different"}]`, 1), false},
		{"changed metadata", strings.Replace(reason, `"content":[]`, `"metadata":{"k":1}`, 1), false},
		{"empty string", strings.Replace(reason, `"content":[]`, `"content":""`, 1), false},
		{"changed state", strings.Replace(reason, "placeholder", "other", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &openAIWSUpgrader{}
			first, err := u.parseUpgradeTurn(wsHistoryRequest(t, "A", start), 11, "proxy")
			require.NoError(t, err)
			s := &openAIWSUpgradeSession{key: first.key, accountID: 11, createdAt: time.Now(), busy: true}
			b := &openAIWSUpgradeBody{ctx: context.Background(), upgrader: u, sess: s, turn: first}
			for _, item := range []string{reason, tool} {
				b.accept([]byte(`{"item":`+item+`}`), "response.output_item.done")
			}
			b.accept([]byte(`{"response":{"id":"resp_fixture","status":"completed","output":[`+reason+","+tool+`]}}`), "response.completed")
			if s.idle != nil {
				defer s.idle.Stop()
			}
			wrap := func(x string) []byte { return []byte(`{"input":[` + x + `]}`) }
			req := wsHistoryRequest(t, "A", wire)
			ctx := wsRememberOmissions(req.Context(), wrap(start+","+tc.echo+","+tool+","+out), wrap(wire))
			turn, err := u.parseUpgradeTurn(req.WithContext(ctx), 11, "proxy")
			require.NoError(t, err)
			f, inc, err := turn.frame(s)
			require.NoError(t, err)
			require.Equal(t, tc.ok, inc)
			require.NotContains(t, string(f), "encrypted_content")
			if inc {
				require.Equal(t, "resp_fixture", gjson.GetBytes(f, "previous_response_id").Str)
				require.Equal(t, int64(1), gjson.GetBytes(f, "input.#").Int())
			}
		})
	}
}

func TestOpenAIWSUpgradeClockTickAudit(t *testing.T) {
	const call = `{"type":"function_call","namespace":"clock","name":"sleep","arguments":"{}","call_id":"old"}`
	const out = `{"type":"function_call_output","call_id":"old","output":"Sleep completed."}`
	const tick = `{"type":"message","role":"developer","id":"msg_a","content":[{"type":"input_text","text":"<current_time_reminder>It is 2026-12-31 12:00:00 UTC.</current_time_reminder>"}]}`
	for _, tc := range []struct {
		msg  string
		want bool
	}{
		{tick, true}, {strings.Replace(tick, "developer", "user", 1), false}, {strings.Replace(tick, "2026-12", "2026-13", 1), false},
		{strings.Replace(tick, "UTC.", "UTC. New task", 1), false},
		{strings.Replace(tick, `"role"`, `"extra":true,"role"`, 1), false},
		{strings.Replace(tick, `"role"`, `"role":"user","role"`, 1), false},
		{strings.Replace(tick, `"text"`, `"other":1,"text"`, 1), false},
		{strings.Replace(tick, `"}]`, `"},{"type":"input_text","text":"x"}]`, 1), false},
	} {
		var prev, now wsTurnShape
		prev.add(gjson.Parse(call))
		now.add(gjson.Parse(strings.Replace(call, "old", "new", 1)))
		s := &openAIWSUpgradeSession{lastID: "a", responseID: "a", items: make([][32]byte, 1), evidence: wsTurnEvidence{call: prev.call, streak: 3, controls: 3}}
		turn := &openAIWSUpgradeTurn{items: make([][32]byte, 3), input: []json.RawMessage{json.RawMessage(call), json.RawMessage(out), json.RawMessage(tc.msg)}}
		b := &openAIWSUpgradeBody{sess: s, turn: turn, shape: now, doneCount: 1}
		b.trackControlTurns([]byte(`{"response":{"usage":{"output_tokens_details":{"reasoning_tokens":0}}}}`))
		require.Equal(t, tc.want, s.evidence.streak == 4)
		require.Equal(t, tc.msg, string(turn.input[2]))
		input := append(turn.input, json.RawMessage(strings.Replace(call, "old", "new", 1)), json.RawMessage(strings.Replace(out, "old", "new", 1)))
		require.Equal(t, tc.want, wsInspectHistory(input).pairs == 2)
	}
}
