//go:build unit

package service

import (
	"context"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"strings"
	"testing"
	"time"
)

func TestOpenAIWSUpgradeLocalStateEcho(t *testing.T) {
	const user = `{"type":"message","role":"user","content":"hello"}`
	const reason = `{"type":"reasoning","encrypted_content":"c2a_v51_encrypted:fixture","summary":[]}`
	const call = `{"type":"function_call","name":"list_agents","namespace":"multi_agent","arguments":"{}","call_id":"a"}`
	const out = `{"type":"function_call_output","call_id":"a","output":"ok"}`
	const visible = user + "," + call + "," + out
	const raw = user + "," + reason + "," + call + "," + out
	const done = `{"response":{"id":"respA","status":"completed","output":[` + reason + "," + call + `],"usage":{"output_tokens_details":{"reasoning_tokens":0}}}}`
	wrap := func(items string) []byte { return []byte(`{"input":[` + items + `]}`) }
	for _, tc := range []struct {
		name, before, wire, final string
		want                      bool
	}{
		{"same", raw, visible, done, true},
		{"new item id", strings.Replace(raw, `"summary"`, `"id":"rs_a","summary"`, 1), visible, done, true},
		{"missing proof", visible, visible, done, false},
		{"other state", strings.Replace(raw, "fixture", "sibling", 1), visible, done, false},
		{"reordered", reason + "," + visible, visible, done, false},
		{"different tool", raw, strings.Replace(visible, "list_agents", "sleep", 1), done, false},
		{"different history", raw, strings.Replace(visible, "hello", "new", 1), done, false},
		{"summary", strings.Replace(raw, "[]", `[{"text":"new"}]`, 1), visible, done, false},
		{"changed terminal", raw, visible, strings.Replace(done, "fixture", "bad", 1), false},
		{"wrong credential", raw, visible, done, false},
		{"wrong user", raw, visible, done, false},
		{"wrong route", raw, visible, done, false},
		{"bad status", raw, visible, strings.Replace(done, "completed", "incomplete", 1), false},
		{"other metadata", strings.Replace(raw, `"summary"`, `"metadata":{"x":"new"},"summary"`, 1), visible, done, false},
		{"duplicate", strings.Replace(raw, `"summary"`, `"summary":[],"summary"`, 1), visible, done, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &openAIWSUpgrader{}
			first, err := u.parseUpgradeTurn(wsHistoryRequest(t, "A", user), 11, "proxy")
			require.NoError(t, err)
			s := &openAIWSUpgradeSession{key: first.key, accountID: 11, createdAt: time.Now(), busy: true}
			b := &openAIWSUpgradeBody{ctx: context.Background(), upgrader: u, sess: s, turn: first}
			b.accept([]byte(`{"item":`+reason+`}`), "response.output_item.done")
			b.accept([]byte(`{"item":`+call+`}`), "response.output_item.done")
			b.accept([]byte(tc.final), "response.completed")
			if s.idle != nil {
				defer s.idle.Stop()
			}
			scope, route := "A", "proxy"
			if tc.name == "wrong user" {
				scope = "B"
			}
			if tc.name == "wrong route" {
				route = "other"
			}
			req := wsHistoryRequest(t, scope, tc.wire)
			if tc.name == "wrong credential" {
				req.Header.Set("Authorization", "Bearer other")
			}
			ctx := wsRememberOmissions(req.Context(), wrap(tc.before), wrap(tc.wire))
			ctx, cancel := detachUpstreamContext(ctx)
			defer cancel()
			turn, err := u.parseUpgradeTurn(req.WithContext(ctx), 11, route)
			require.NoError(t, err)
			frame, incremental, err := turn.frame(s)
			require.NoError(t, err)
			require.Equal(t, tc.want, incremental)
			require.NotContains(t, string(frame), "encrypted_content")
			if incremental {
				require.Equal(t, "respA", gjson.GetBytes(frame, "previous_response_id").Str)
				require.Equal(t, int64(1), gjson.GetBytes(frame, "input.#").Int())
				require.Equal(t, "a", gjson.GetBytes(frame, "input.0.call_id").Str)
				s.responseID = ""
				f, inc, err := turn.frame(s)
				require.NoError(t, err)
				require.False(t, inc)
				require.NotContains(t, string(f), "encrypted_content")
			}
		})
	}
}
