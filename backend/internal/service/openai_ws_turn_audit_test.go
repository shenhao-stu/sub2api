//go:build unit

package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestOpenAIWSUpgradeAuditPairing(t *testing.T) {
	const sleep = `{"type":"function_call","name":"sleep","namespace":"clock","arguments":"{\"duration_ms\":1}","call_id":"new"}`
	const zero = `{"response":{"usage":{"output_tokens_details":{"reasoning_tokens":0}}}}`
	const out = `{"type":"function_call_output","call_id":"old","output":"ready"}`
	for _, tc := range []struct {
		label, item, reply, usage string
		want                      int
	}{
		{"with sibling reasoning", sleep, out, zero, 4},
		{"wrong id", sleep, strings.Replace(out, "old", "no", 1), zero, 1},
		{"wrong type", sleep, strings.Replace(out, "function", "custom_tool", 1), zero, 1},
		{"missing output", sleep, `{"type":"function_call_output","call_id":"old"}`, zero, 1},
		{"changed args", strings.Replace(sleep, ":1", ":2", 1), out, zero, 1},
		{"missing reasoning", sleep, out, "{}", 0},
		{"nonzero reasoning", sleep, out, strings.Replace(zero, ":0", ":10", 1), 0},
		{"unknown namespace", strings.Replace(sleep, "clock", "private", 1), out, zero, 0},
		{"different tool", `{"type":"function_call","name":"list_agents","call_id":"new","arguments":"{}"}`, out, zero, 1},
		{"unrelated", `{"type":"function_call","name":"poll_secret","call_id":"new","arguments":"{}"}`, out, zero, 0},
		{"multiple", sleep, out, zero, 0}, {"message", sleep, out, zero, 0}, {"sibling", sleep, out, zero, 1}, {"incomplete", sleep, out, zero, 0},
	} {
		t.Run(tc.label, func(t *testing.T) {
			var before, now wsTurnShape
			before.add(gjson.Parse(strings.Replace(sleep, "new", "old", 1)))
			now.add(gjson.Parse(`{"type":"reasoning"}`))
			now.add(gjson.Parse(tc.item))
			now.add(gjson.Parse(`{"type":"reasoning"}`))
			if tc.label == "multiple" {
				now.add(gjson.Parse(sleep))
			}
			if tc.label == "message" {
				now.add(gjson.Parse(`{"type":"message"}`))
			}
			s := &openAIWSUpgradeSession{lastID: "child", responseID: "parent", items: make([][32]byte, 1), evidence: wsTurnEvidence{streak: 3, controls: 3, call: before.call}}
			turn := &openAIWSUpgradeTurn{items: make([][32]byte, 2), input: []json.RawMessage{nil, json.RawMessage(tc.reply)}}
			if tc.label == "sibling" {
				turn.items[0][0] = 1
			}
			b := openAIWSUpgradeBody{sess: s, turn: turn, shape: now, doneCount: 3, opaque: tc.label == "incomplete"}
			b.trackControlTurns([]byte(tc.usage))
			require.Equal(t, tc.want, s.evidence.streak)
			if tc.label == "different tool" {
				require.Equal(t, 4, s.evidence.controls)
			}
			if tc.label == "wrong id" {
				require.Equal(t, 1, s.evidence.controls)
			}
			require.Equal(t, tc.reply, string(turn.input[1]))
			require.Equal(t, "parent", s.responseID)
		})
	}
}

func TestOpenAIWSUpgradeAuditSafeValues(t *testing.T) {
	for k, want := range map[string]string{
		`{"namespace":"multi_agent","name":"list_agents"}`:                       "list_agents",
		`{"namespace":"computer_use","name":"js"}`:                               "js",
		`{"namespace":"clock","name":"sleep","arguments":"{\"duration_ms\":1}"}`: "sleep_1ms",
		`{"name":"clock.sleep","arguments":"{\"duration_ms\":10}"}`:              "sleep",
		`{"namespace":"collaboration","name":"list_agents"}`:                     "list_agents",
		`{"namespace":"mcp__cua_repl","name":"js"}`:                              "js",
		`{"namespace":"private","name":"js"}`:                                    "other",
		`{"name":"secret-name"}`:                                                 "other",
	} {
		require.Equal(t, want, wsToolKind(gjson.Parse(k)))
	}
	for k, want := range map[string]int64{"0": 0, "17": 17, "-8": -1, "": -1, "1.0": -1, "null": -1, `"0"`: -1} {
		require.Equal(t, want, wsUsageInt(gjson.Parse(k)))
	}
	require.Zero(t, wsMark(gjson.Parse(`"`+strings.Repeat("a", 16385)+`"`), false))
	require.Zero(t, wsMark(gjson.Parse(`""`), true))
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/", nil)
	c.Request.Header.Set("X-Client-Request-Id", "not-trusted")
	req := httptest.NewRequest("POST", "/", nil)
	require.Empty(t, scopeOpenAIWSUpgrade(req, c).Context().Value(wsTurnRefKey{}))
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.ClientRequestID, "server-assigned"))
	got := scopeOpenAIWSUpgrade(req, c)
	sum := sha256.Sum256([]byte("ws-turn-v1:server-assigned"))
	require.Equal(t, hex.EncodeToString(sum[:16]), got.Context().Value(wsTurnRefKey{}))
	require.Empty(t, got.Header.Get("X-Client-Request-Id"))
}

func TestOpenAIWSUpgradeHistorySignals(t *testing.T) {
	var input []json.RawMessage
	add := func(raw string) { input = append(input, json.RawMessage(raw)) }
	for i := 0; i < 132; i++ {
		id := strconv.Itoa(i)
		add(`{"type":"reasoning"}`)
		add(`{"type":"function_call","name":"sleep","namespace":"clock","arguments":"{\"duration_ms\":1}","call_id":"` + id + `"}`)
		add(`{"type":"function_call_output","call_id":"` + id + `","output":"ok"}`)
	}
	require.Equal(t, wsHistoryRun{"sleep_1ms", 132, 131, 131}, wsInspectHistory(input))
	input[3*64] = json.RawMessage(`{"type":"message"}`)
	require.Equal(t, 68, wsInspectHistory(input).pairs)
	input[3*80+2] = json.RawMessage(`{"type":"function_call_output","call_id":"wrong","output":"ok"}`)
	require.Equal(t, 64, wsInspectHistory(input).pairs)
	require.Zero(t, wsInspectHistory(input[:2]))
	require.Zero(t, wsInspectHistory(input[1:2]))
	require.Zero(t, wsInspectHistory(append(input, json.RawMessage(make([]byte, (2<<20)+1)))))
	input[4] = json.RawMessage(`{"type":"function_call","name":"private-name","arguments":"{}","call_id":"1"}`)
	require.Equal(t, wsHistoryRun{"mixed", 2, 0, 0}, wsInspectHistory(input[:6]))
}
