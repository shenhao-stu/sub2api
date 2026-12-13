package service

import (
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestCodexMeterObservation(t *testing.T) {
	old := codexMeterAccounts
	t.Cleanup(func() { codexMeterAccounts = old })
	codexMeterAccounts = ""
	require.Nil(t, newCodexMeterObservation(&Account{ID: 42}))
	codexMeterAccounts = "442, 326"
	require.Nil(t, newCodexMeterObservation(&Account{ID: 42}))
	m := newCodexMeterObservation(&Account{ID: 442})
	require.NotNil(t, m)
	o := &upstreamResponseModelObserver{meter: m}
	o.ObserveOpenAI([]byte(`{"response":{"usage":{"input_tokens":100,"output_tokens":780,"output_tokens_details":{"reasoning_tokens":518}}}}`), "response.in_progress")
	require.Equal(t, int64(518), m.reasoning)
	require.Empty(t, o.Model())
	o.ObserveOpenAI([]byte(`{"response":{"usage":{"input_tokens":200,"input_tokens_details":{"cached_tokens":0},"output_tokens":800}}}`), "response.completed")
	require.Equal(t, 0, m.declared)
	require.Equal(t, int64(518), m.prior)
	require.Equal(t, int64(-1), m.reasoning)
	require.Equal(t, int64(200), m.input)
	require.Equal(t, int64(0), m.cached)
	require.Equal(t, 1, m.terminal)
	o.ObserveOpenAI([]byte(`{"model":"gpt-6-astra","usage":{"prompt_tokens":56,"completion_tokens":50,"completion_tokens_details":{"reasoning_tokens":0}}}`), "")
	require.Equal(t, "gpt-6-astra", o.Model())
	require.Equal(t, int64(0), m.reasoning)
	require.Equal(t, int64(50), m.output)
	require.Equal(t, int64(-1), m.cached)
	o.ObserveOpenAI([]byte(`{"response":{"model":"gpt-5.6-luna","usage":{"input_tokens":-2,"output_tokens":"abc"}}}`), "response.completed")
	require.Equal(t, "gpt-5.6-luna", o.Model())
	require.True(t, o.conflict)
	require.Equal(t, int64(-1), m.input)
	require.Equal(t, int64(-1), m.output)
}
func TestCodexMeterBaseline(t *testing.T) {
	for _, v := range []string{"previous_response_id", "file_id", "image_url", "input_image", "web_search", "encrypted_content"} {
		eligible, n := meterBaseline([]byte(v), 8000)
		require.Zero(t, eligible)
		require.Equal(t, -1, n)
	}
	_, n := meterBaseline([]byte(strings.Repeat("a", 66000)), 80000)
	require.Equal(t, -1, n)
	eligible, n := meterBaseline([]byte(`{"input":"This is an independent count."}`), 2000)
	require.Equal(t, 1, eligible)
	require.Positive(t, n)
	require.Less(t, n, 50)
}
