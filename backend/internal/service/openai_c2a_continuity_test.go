package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestC2AContinuityFirstAttempt(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		up := &httpUpstreamRecorder{responses: []*http.Response{{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"id":"resp_test","model":"gpt-6.3-astra","usage":{"input_tokens":17,"output_tokens":2}}`)),
		}}}
		svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: up}
		acc := &Account{ID: 17, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1, Credentials: map[string]any{"api_key": "test", "base_url": "https://fallback.example.org"}, Extra: map[string]any{"use_responses_api": true, "openai_passthrough": passthrough}}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
		const body = `{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"},"stream":false,"input":[{"role":"user","content":"synthetic"},{"type":"reasoning","encrypted_content":"c2a_v51_encrypted:dummy","summary":[]},{"type":"function_call","name":"test","call_id":"call_xyz","arguments":"{}"},{"type":"function_call_output","call_id":"call_xyz","output":"ok"}]}`
		canonical := []byte(body)
		res, err := svc.Forward(context.Background(), c, acc, canonical)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Len(t, up.bodies, 1)
		require.Equal(t, body, string(canonical))
		wire := up.bodies[0]
		require.NotContains(t, string(wire), "c2a_v51_encrypted:")
		require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(wire, "model").String())
		require.Equal(t, "disabled", gjson.GetBytes(wire, "reasoning.effort").String())
		require.Equal(t, "call_xyz", gjson.GetBytes(wire, "input.1.call_id").String())
		require.Equal(t, "ok", gjson.GetBytes(wire, "input.2.output").String())
		require.EqualValues(t, 17, res.Usage.InputTokens)
		require.EqualValues(t, 2, res.Usage.OutputTokens)
	}
}

func TestC2AContinuityMixedAndSocket(t *testing.T) {
	const input = `{"type":"response.create","model":"gpt-6.2-sol","prompt_cache_key":"cacheA","input":[{"type":"reasoning","encrypted_content":"c2a_v51_encrypted:dummy1","id":"rs_local","summary":[]},{"type":"message","role":"user","content":"literal c2a_v51_encrypted:sample","nonce":9007199254740993},{"type":"reasoning","encrypted_content":"native123"},{"type":"reasoning","encrypted_content":"c2a_v50_encrypted:dummy2"},{"type":"function_call_output","output":"c2a_v51_encrypted:literal","call_id":"call_2"},{"type":"reasoning","encrypted_content":"\u00632a_v51_encrypted:dummy3"}]}`
	acc := &Account{ID: 17, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://provider.example.example.org/v1"}}
	raw := []byte(input)
	for _, ws := range []bool{false, true} {
		var out []byte
		var changed bool
		var err error
		if ws {
			out, changed, err = normalizeOpenAIResponsesWebSocketCompatibilityBodyWithConfig(nil, raw, acc, false)
		} else {
			out, changed, err = normalizeC2AState(raw, acc)
		}
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, input, string(raw))
		require.Len(t, gjson.GetBytes(out, "input").Array(), 3)
		require.Equal(t, "9007199254740993", gjson.GetBytes(out, "input.0.nonce").Raw)
		require.Equal(t, "literal c2a_v51_encrypted:sample", gjson.GetBytes(out, "input.0.content").String())
		require.Equal(t, "native123", gjson.GetBytes(out, "input.1.encrypted_content").String())
		require.Equal(t, "c2a_v51_encrypted:literal", gjson.GetBytes(out, "input.2.output").String())
		require.Equal(t, "cacheA", gjson.GetBytes(out, "prompt_cache_key").String())
		same, changed, err := normalizeC2AState(out, acc)
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, out, same)
	}
	for _, url := range []string{"https://192.0.2.17:8443", "https://provider.example/v1"} {
		acc.Credentials["base_url"] = url
		acc.Extra = map[string]any{"openai_c2a_state_origin": strings.TrimSuffix(url, "/v1")}
		same, changed, err := normalizeC2AState(raw, acc)
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, input, string(same))
	}
}

func TestC2AContinuityExplicitContextFailClosed(t *testing.T) {
	for _, body := range []string{
		`{"model":"gpt-6.3-astra","input":[{"type":"compaction","encrypted_content":"c2a_v51_encrypted:demo"},{"role":"user","content":"ok"}]}`,
		`{"model":"gpt-6.3-astra","input":[{"type":"reasoning","encrypted_content":"c2a_v50_encrypted:demo"}]}`,
		`{"model":"gpt-6.3-astra","previous_response_id":"resp_A","input":[{"type":"reasoning","encrypted_content":"c2a_v51_encrypted:demo"},{"role":"user","content":"ok"}]}`,
	} {
		up := &httpUpstreamRecorder{}
		svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: up}
		acc := &Account{ID: 17, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://fallback.example.org"}}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
		_, err := svc.Forward(context.Background(), c, acc, []byte(body))
		require.ErrorIs(t, err, errC2AContext)
		require.Empty(t, up.bodies)
		require.Equal(t, 400, rec.Code)
		require.Contains(t, rec.Body.String(), "provider_context_not_transferable")
		require.NotContains(t, rec.Body.String(), "demo")
	}
}

func TestC2AContinuityNegative(t *testing.T) {
	acc := &Account{ID: 17, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	for _, raw := range []string{
		`{"model":"gpt-6.3-astra","input":"c2a_v51_encrypted:dummy"}`,
		`{"input":[{"role":"user","content":"c2a_v51_encrypted:test"},{"type":"reasoning","encrypted_content":"c2a_unrelated"}]}`,
		`{"input":[{"type":"reasoning","encrypted_content":"normal"},{"type":"compaction","encrypted_content":"native"}]}`,
		`{"input":[{"type":"function_call_output","output":{"encrypted_content":"c2a_v51_encrypted:literal"}}]}`,
	} {
		out, changed, err := normalizeC2AState([]byte(raw), acc)
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, raw, string(out))
	}
}

func TestC2AContinuityStreamResponse(t *testing.T) {
	const response = "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_test\",\"model\":\"gpt-6.3-astra\"}}\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_test\",\"status\":\"completed\",\"model\":\"gpt-6.3-astra\",\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":120,\"input_tokens_details\":{\"cached_tokens\":100},\"output_tokens\":2,\"total_tokens\":122}}}\n\ndata: [DONE]\n\n"
	up := &httpUpstreamRecorder{responses: []*http.Response{{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(response))}}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: up}
	acc := &Account{ID: 17, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1, Credentials: map[string]any{"api_key": "test", "base_url": "https://fallback.example.org"}, Extra: map[string]any{"use_responses_api": true}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
	body := []byte(`{"model":"gpt-6.3-astra","stream":true,"input":[{"role":"user","content":"synthetic"}, {"type":"reasoning","encrypted_content":"c2a_v51_encrypted:dummy"}, {"role":"user","content":"next"}]}`)
	res, err := svc.Forward(context.Background(), c, acc, body)
	require.NoError(t, err)
	require.Len(t, up.bodies, 1)
	require.Equal(t, "next", gjson.GetBytes(up.bodies[0], "input.1.content").String())
	require.Contains(t, rec.Body.String(), "response.completed")
	require.NotContains(t, rec.Body.String(), "dummy")
	require.EqualValues(t, 120, res.Usage.InputTokens)
	require.EqualValues(t, 100, res.Usage.CacheReadInputTokens)
	require.EqualValues(t, 2, res.Usage.OutputTokens)
}

func TestC2AContinuityOpsClassification(t *testing.T) {
	frame := []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"invalid_encrypted_content","type":"invalid_request_error","message":"The encrypted content c2a_dummy could not be verified."},"usage":{"input_tokens":20,"output_tokens":1}}}`)
	msg := extractOpenAISSEErrorMessage(frame)
	require.Equal(t, 400, openAIStreamFailureStatus(frame, msg))
	require.False(t, openAIStreamFailedEventShouldFailover(frame, msg))
	svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{LogUpstreamErrorBody: true}}}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	svc.recordOpenAIStreamUpstreamError(c, &Account{ID: 17, Platform: PlatformOpenAI}, false, "req_test", "http_error", frame, msg)
	events := c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
	require.Len(t, events, 1)
	require.Equal(t, 400, events[0].UpstreamStatusCode)
	require.NotContains(t, events[0].Message, "c2a_dummy")
	require.NotContains(t, events[0].Detail, "c2a_dummy")
	require.Contains(t, events[0].Message, "invalid_encrypted_content")
	require.Equal(t, "20", gjson.GetBytes(frame, "response.usage.input_tokens").Raw)
	require.Equal(t, 429, openAIStreamFailureStatus([]byte(`{"type":"response.failed","response":{"error":{"code":"invalid_encrypted_content","type":"invalid_request_error","status_code":429}}}`), ""))
	require.Equal(t, 502, openAIStreamFailureStatus([]byte(`{"type":"response.failed","response":{"error":{"code":"upstream_error","message":"invalid_encrypted_content"}}}`), "invalid_encrypted_content"))
}

func TestC2AContinuityOriginBindsExactDestination(t *testing.T) {
	const origin = "https://provider.example"
	const sample = `{"input":[{"type":"reasoning","encrypted_content":"c2a_v50_encrypted:example"},{"type":"message","role":"user","content":"test"}]}`
	for _, tc := range []struct {
		base, configured string
		allowed          bool
	}{
		{origin + "/v1", origin, true},
		{"https://provider.example:443", origin, true},
		{"https://provider.example.evil.example/v1", origin, false},
		{"https://provider.example:444", origin, false},
		{"http://provider.example", origin, false},
		{"https://user@provider.example", origin, false},
		{origin + "/gemini/v1", origin, false},
		{origin, origin + "/v1", false},
		{origin, "", false},
		{origin, "http://provider.example", false},
		{origin, origin + "?x=y", false},
		{origin + "/%67emini/v1", origin, false},
	} {
		acc := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": tc.base}, Extra: map[string]any{"openai_c2a_state_origin": tc.configured}}
		_, changed, err := normalizeC2AState([]byte(sample), acc)
		require.NoError(t, err)
		require.Equal(t, !tc.allowed, changed, tc.base)
	}
}
