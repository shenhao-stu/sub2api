//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAstraScopedIdle(t *testing.T) {
	fixture := func() *openAIWSUpgradeBody {
		return &openAIWSUpgradeBody{direct: true, shape: wsTurnShape{calls: 1}, turn: &openAIWSUpgradeTurn{scopedAstra: true, fields: map[string]json.RawMessage{"model": json.RawMessage(`"gpt-6.3-astra"`)}}, sess: &openAIWSUpgradeSession{key: "k", responseID: "r", items: make([][32]byte, 2)}}
	}
	b := fixture()
	end := []byte(`{"response":{"status":"completed","usage":{"input_tokens":18942}}}`)
	require.True(t, b.keepToolTransport(end))
	for _, edit := range []func(*openAIWSUpgradeBody){
		func(x *openAIWSUpgradeBody) { x.turn.scopedAstra = false },
		func(x *openAIWSUpgradeBody) { x.turn.omitted.invalid = true },
		func(x *openAIWSUpgradeBody) { x.sess.items = nil },
		func(x *openAIWSUpgradeBody) { x.sess.responseID = "" },
		func(x *openAIWSUpgradeBody) { x.shape.calls = 2 },
		func(x *openAIWSUpgradeBody) { x.opaque = true },
	} {
		x := fixture()
		edit(x)
		require.False(t, x.keepToolTransport(end))
	}
	for _, row := range []string{`{}`, `{"response":{"status":"completed","usage":{"input_tokens":0}}}`, `{"response":{"status":"incomplete","usage":{"input_tokens":14000}}}`} {
		require.False(t, b.keepToolTransport([]byte(row)))
	}
}

func TestAstraWaitSignalsMetadataPartition(t *testing.T) {
	p := newWSUpgradeProvider(t)
	acct := p.account(astraTestPolicy())
	scope := func(user, thread, turn string) string {
		c := astraTestRequest(user)
		c.Request.Header.Del("Thread-Id")
		raw := []byte(astraNativeStart + `],"client_metadata":{"thread_id":"` + thread + `","turn_id":"` + turn + `"}}`)
		req := httptest.NewRequest("POST", "https://example.test/v1/responses", nil)
		req.Header.Set(responsesLiteHeader, "true")
		req = scopeOpenAIResponsesTransport(req, c, acct, raw)
		require.True(t, astraPersistentWS(req))
		return req.Context().Value(openAIWSUpgradeScopeKey{}).(string)
	}
	require.Equal(t, scope("7", "a", "1"), scope("7", "a", "2"))
	require.NotEqual(t, scope("7", "a", "1"), scope("7", "b", "1"))
	require.NotEqual(t, scope("7", "a", "1"), scope("8", "a", "1"))
}

const syntheticTimer = `{"type":"function_call","name":"sleep","namespace":"clock","arguments":"{\"duration_ms\":1}","call_id":"private-timer"}`
const syntheticTick = `{"type":"message","role":"developer","content":[{"type":"input_text","text":"<current_time_reminder>It is 2026-12-31 03:00:00 UTC.</current_time_reminder>"}]}`
const syntheticReceipt = `{"type":"function_call_output","call_id":"private-timer","output":"private-result"}`

func TestAstraWaitSignals(t *testing.T) {
	require.True(t, json.Valid([]byte(syntheticTimer)))
	raw := []json.RawMessage{[]byte(`{"type":"message","role":"user","content":"private-words"}`), []byte(`{"type":"compaction"}`), []byte(`{"type":"configuration_update"}`), []byte(syntheticTick)}
	got := astraWaitSignals(raw)
	require.Equal(t, "config", got.last)
	require.Equal(t, "absent", got.prior)
	require.True(t, got.tick && got.user && got.compact && got.config)
	input := append(raw, []byte(syntheticTimer), []byte(syntheticReceipt), []byte(syntheticTick))
	got = astraWaitSignals(input)
	require.Equal(t, "result", got.last)
	require.Equal(t, "present", got.prior)
	require.NotContains(t, got.last, "private")
	require.Equal(t, "unknown", astraWaitSignals(append(input, []byte(strings.Repeat(" ", 256<<10)))).prior)
	require.Equal(t, "unknown", astraWaitSignals(append(input, make([]json.RawMessage, 128)...)).prior)
	require.Equal(t, "absent", astraWaitSignals([]json.RawMessage{[]byte(strings.Replace(syntheticTimer, ":1}", ":10}", 1))}).prior)
	var a wsTurnShape
	a.add(gjson.Parse(syntheticTimer))
	a.add(gjson.Parse(`{"type":"function_call","name":"private-name"}`))
	require.True(t, a.hasShortSleep)
	require.Equal(t, "multiple", a.call.kind)
}

func TestAstraTurnBoundaryReasons(t *testing.T) {
	const prefix = `{"type":"reasoning","action":"removed","reason":"`
	for _, c := range [][2]string{
		{`{}`, "unknown"}, {`[]`, "none"}, {`[{"type":"tool","action":"removed"}]`, "none"},
		{"[" + prefix + `prefix_mismatch"}]`, "prefix"}, {"[" + prefix + `model_mismatch"}]`, "model"},
		{"[" + prefix + `organization_mismatch"}]`, "org"}, {"[" + prefix + `end_user_mismatch"}]`, "user"},
		{"[" + prefix + `turn_boundary"}]`, "boundary"}, {"[" + prefix + `private-name"}]`, "other"},
		{"[" + prefix + `turn_boundary"},` + prefix + `model_mismatch"}]`, "mixed"},
	} {
		require.Equal(t, c[1], astraRemoval(gjson.Parse(c[0])))
	}
	require.True(t, astraInterrupted([]byte(`{"response":{"incomplete_details":{"reason":"interrupted"}}}`)))
	require.False(t, astraInterrupted([]byte(`{"response":{"incomplete_details":{"reason":"other"}}}`)))
	require.Equal(t, "yes", astraEndState(gjson.Parse("true")))
	require.Equal(t, "no", astraEndState(gjson.Parse("false")))
	require.Equal(t, "unknown", astraEndState(gjson.Parse(`"true"`)))
	b := &openAIWSUpgradeBody{turn: &openAIWSUpgradeTurn{}, sess: &openAIWSUpgradeSession{}}
	require.Equal(t, "no_done", b.astraTrackState(nil))
	b.doneCount = 1
	require.Equal(t, "no_input_prefix", b.astraTrackState(nil))
	b.turn.items = make([][32]byte, 1)
	require.Equal(t, "no_response_id", b.astraTrackState(nil))
	b.sess.lastID = "r"
	b.opaque = true
	require.Equal(t, "count_mismatch", b.astraTrackState([]byte(`{"response":{"output":[]}}`)))
	require.Equal(t, "not_completed", b.astraTrackState([]byte(`{"response":{"status":"incomplete"}}`)))
	require.Equal(t, "item_decode", b.astraTrackState(nil))
	b.opaque = false
	require.Equal(t, "ok", b.astraTrackState(nil))
}

func TestAstraTurnBoundaryPairing(t *testing.T) {
	// Neither a non-trackable child nor a missing terminal ID means the
	// gateway forgot its parent's tool reply. Do not advance the counters.
	var buf bytes.Buffer
	save := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(save)
	for _, delta := range []bool{true, false} {
		buf.Reset()
		var prev wsTurnShape
		prev.add(gjson.Parse(syntheticTimer))
		s := &openAIWSUpgradeSession{responseID: "previous", items: make([][32]byte, 1), evidence: wsTurnEvidence{call: prev.call, controls: 1}, lastTurn: astraTurnSummary{ending: "no", tool: prev.call.kind, window: [32]byte{42}}}
		q := &openAIWSUpgradeTurn{scopedAstra: true, items: make([][32]byte, 3), input: []json.RawMessage{[]byte(syntheticTimer), []byte(syntheticReceipt), []byte(syntheticTick)}, fields: map[string]json.RawMessage{"client_metadata": []byte(`{"x-codex-window-id":"private-window"}`)}}
		b := &openAIWSUpgradeBody{incremental: delta, ctx: context.Background(), turn: q, sess: s, doneCount: 1, shape: prev}
		b.trackControlTurns([]byte(`{"response":{"end_turn":false,"input_transformations":[{"type":"reasoning","action":"removed","reason":"private-reason"}]}}`))
		require.Zero(t, s.evidence.controls)
		require.Equal(t, astraTurnSummary{}, s.lastTurn)
		log := buf.String()
		require.NotContains(t, log, "private-")
		require.Contains(t, log, `"next_state":"no_response_id"`)
		require.Contains(t, log, `"prior_1ms":"present"`)
		if delta {
			require.Contains(t, log, `"input_paired":true`)
			require.Contains(t, log, `"window":"changed"`)
		} else {
			require.Contains(t, log, `"input_paired":false`)
			require.Contains(t, log, `"window":"unknown"`)
		}
	}
}
