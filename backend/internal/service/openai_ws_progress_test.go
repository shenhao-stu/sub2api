package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIWSUpgradeFrameTiming(t *testing.T) {
	t0 := time.Now().Add(-20 * time.Second)
	timing := wsTurnTiming{sent: t0}
	require.Equal(t, int64(-1), timing.queueMS())
	require.Equal(t, int64(-1), timing.sinceSend(timing.first))
	require.Equal(t, "none", timing.category())
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	item := func(ms int, ty, s string) {
		data, err := json.Marshal(map[string]any{"type": ty, "delta": s})
		require.NoError(t, err)
		timing.observe(data, ty, at(ms))
	}
	item(4300, "response.created", "test")
	item(4321, "response.output_item.added", "opaque")
	item(6000, "response.function_call_arguments.delta", " \t\n")
	item(7000, "response.custom_tool_call_input.delta", "")
	require.Empty(t, timing.kind)
	item(12000, "response.reasoning_summary_text.delta", "first")
	item(12100, "response.function_call_arguments.delta", "part1")
	item(12150, "response.function_call_arguments.delta", "part2")
	item(12200, "response.completed", "")
	require.Equal(t, "reasoning", timing.category())
	require.Equal(t, int64(12000), timing.sinceSend(timing.first))
	require.GreaterOrEqual(t, timing.queueMS(), int64(8000))
	require.Equal(t, int64(12100), timing.sinceSend(timing.tool))
	require.Equal(t, int64(12150), timing.sinceSend(timing.lastTool))
	require.Equal(t, 2, timing.fragments)
	require.Equal(t, int64(12200), timing.sinceSend(timing.finished))
	for _, x := range []struct{ ev, category string }{
		{"response.custom_tool_call_input.delta", "custom"}, {"response.function_call_arguments.delta", "arguments"},
		{"response.output_text.delta", "text"}, {"response.refusal.delta", "refusal"}, {"untrustedSecret.delta", "other"},
	} {
		timing = wsTurnTiming{sent: t0}
		item(100, x.ev, "never-store-this")
		require.Equal(t, x.category, timing.category())
		require.NotContains(t, timing.kind, "untrusted")
	}
}

func TestOpenAIWSUpgradeFrameTimingReader(t *testing.T) {
	data := []byte("{\"type\":\"response.custom_tool_call_input.delta\",\"delta\":\"never-log\"}")
	arrival := time.Now().Add(-time.Second)
	sess := &openAIWSUpgradeSession{frames: make(chan openAIWSUpgradeFrame, 2)}
	sess.frames <- openAIWSUpgradeFrame{data: []byte("{\"type\":\"codex.metadata\"}"), arrived: arrival.Add(-time.Second)}
	sess.frames <- openAIWSUpgradeFrame{data: data, arrived: arrival}
	b := &openAIWSUpgradeBody{ctx: context.Background(), sess: sess, timing: wsTurnTiming{sent: arrival.Add(-25 * time.Millisecond)}}
	dst := make([]byte, 2048)
	n, err := b.Read(dst)
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(string(dst[:n]), "data: "+string(data)+"\n\n"))
	require.Equal(t, int64(25), b.timing.sinceSend(b.timing.first))
	require.GreaterOrEqual(t, b.timing.queueMS(), int64(1000))
	require.Equal(t, "custom", b.timing.kind)
}

func TestOpenAIWSUpgradeForceFirstDelta(t *testing.T) {
	for _, event := range []string{"response.custom_tool_call_input.delta", "response.function_call_arguments.delta"} {
		for _, preamble := range []bool{true, false} {
			var seen wsFirstDeltas
			body := "{\"delta\":\"part\"}"
			require.False(t, seen.take("response.created", body))
			require.False(t, seen.take("response.output_item.added", body))
			require.False(t, seen.take("untrusted.delta", body))
			require.False(t, seen.take(event, "{\"delta\":\"   \"}"))
			require.False(t, seen.take(event, "{}"))
			if preamble {
				require.True(t, seen.take("response.reasoning_summary_text.delta", body))
				require.False(t, seen.take("response.reasoning_summary_text.delta", body))
			}
			require.True(t, seen.take(event, body))
			require.False(t, seen.take(event, body))
			require.True(t, seen.take("response.output_text.delta", body))
			require.False(t, seen.take("response.output_text.delta", body))
		}
	}
}

func TestOpenAIWSUpgradeWrappedProgress(t *testing.T) {
	b := &openAIWSUpgradeBody{}
	w := &openAIRequestContextReadCloser{ReadCloser: b}
	require.True(t, wsIsUpgradeBody(b))
	require.True(t, wsIsUpgradeBody(w))
	require.True(t, wsIsUpgradeBody(&responsesClientToolStreamBody{source: w}))
	require.False(t, wsIsUpgradeBody(&responsesClientToolStreamBody{}))
	w.ReadCloser = w
	require.False(t, wsIsUpgradeBody(w))
}
