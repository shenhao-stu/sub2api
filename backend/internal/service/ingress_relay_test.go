package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNativeIngressToolContinuation(t *testing.T) {
	legacy := forwardTestTool(t, false)
	candidate := forwardTestTool(t, true)
	require.True(t, legacy == candidate, "the candidate altered the passthrough body")
}
func forwardTestTool(t *testing.T, enabled bool) string {
	c, _ := budgetFixture(17)
	s := newForwardPartialUsageServiceForTest(nil)
	billing, key, _ := pricingAdmissionFixture()
	s.billingService, s.resolver = billing.billingService, billing.resolver
	group := int64(17)
	key.GroupID = &group
	key.Group.ID = group
	key.Group.Platform = PlatformAnthropic
	price := 0.000003
	key.Group.ModelPricing = []ChannelModelPricing{{Models: []string{"claude-opus-5-5"}, BillingMode: BillingModeToken, InputPrice: &price, OutputPrice: &price}}
	c.Set("api_key", key)
	a := newAnthropicAPIKeyAccountForTest()
	a.Concurrency = 20
	a.Extra["anthropic_passthrough"] = true
	a.Extra["native_relay_large_body_queue"] = true
	const units = nativeFullWeight
	if enabled {
		// Non-streaming calls retain full weight through completion.
		a.Extra["native_relay_medium_body_group"] = "17"
	}
	lane := newNativeIngressLane()
	s.nativeIngressLanes.Store(a.ID, lane)
	require.True(t, lane.slots.TryAcquire(units))
	defer lane.slots.Release(units)
	body := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"test"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_local","name":"lookup","input":{"k":"test"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_local","content":"` + strings.Repeat("x", nativeLargeBodyMin) + `","cache_control":{"type":"ephemeral"}}]}],"tools":[{"name":"lookup","input_schema":{"type":"object","properties":{"k":{"type":"string"}}}}],"max_tokens":42}`
	response := `{"type":"message","id":"msg_test","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":7,"output_tokens":1,"cache_read_input_tokens":130000,"cache_creation_input_tokens":35}}`
	up := &queuedHTTPUpstreamStub{responses: []*http.Response{{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(response))}}}
	s.httpUpstream = up
	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	defer cancel()
	c.Request = c.Request.WithContext(ctx)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
	require.NoError(t, err)
	res, err := s.Forward(ctx, c, a, parsed)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 1, up.callCount)
	require.Len(t, up.requestBodies, 1)
	out := string(up.requestBodies[0])
	expected := strings.Replace(body, `"type":"ephemeral"`, `"type":"ephemeral","ttl":"1h"`, 1)
	require.True(t, expected == out, "unexpected change to tool history or the pre-existing TTL policy")
	require.EqualValues(t, 130000, res.Usage.CacheReadInputTokens)
	require.EqualValues(t, 35, res.Usage.CacheCreationInputTokens)
	require.True(t, lane.slots.TryAcquire(units))
	lane.slots.Release(units)
	return out
}

func TestNativeIngressCommittedStreamInterruption(t *testing.T) {
	// The worker's internal api_error is wrapped on the vm2api client leg.
	const socketError = `{"type":"error","error":{"type":"upstream_error","details":{"upstream_status":502,"upstream_type":"api_error"},"code":"upstream_stream_interrupted","message":"The socket connection was closed unexpectedly."}}`
	require.Equal(t, http.StatusInternalServerError, anthropicStreamErrorStatus([]byte(`{"type":"error","error":{"type":"api_error"}}`)))
	for _, tc := range []struct {
		name   string
		prefix string
		units  int64
	}{
		{"ping_only", "event: ping\ndata: {\"type\":\"ping\"}\n\n", 2},
		{"started", "event: message_start\ndata: " + strings.TrimSuffix(budgetMessageStart, "}}") + `,"usage":{"input_tokens":9,"cache_read_input_tokens":130000}}}` + "\n\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, a := budgetFixture(17)
			a.Type = AccountTypeAPIKey
			a.Platform = PlatformAnthropic
			s := newForwardPartialUsageServiceForTest(nil)
			l, err := s.acquireNativeIngress(c, a, nativeLargeBodyMin)
			require.NoError(t, err)
			defer l.release()
			stream := tc.prefix + "event: error\ndata: " + socketError + "\n\n"
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream))}
			result, err := s.streamAnthropicPassthrough(c.Request.Context(), resp, c, a, time.Now(), "claude-opus-5-5", l, nil)
			require.Error(t, err)
			require.NotErrorAs(t, err, new(*UpstreamFailoverError))
			require.True(t, IsResponseCommitted(c))
			require.Equal(t, http.StatusBadGateway, anthropicStreamErrorStatus([]byte(socketError)))
			require.Equal(t, tc.units, l.held)
			if tc.units == 1 {
				require.Equal(t, 9, result.usage.InputTokens)
				require.Equal(t, 130000, result.usage.CacheReadInputTokens)
			}
			require.False(t, result.usage.receiptFinal)
			l.release()
			require.True(t, l.lane.slots.TryAcquire(nativeIngressBudget))
			l.lane.slots.Release(nativeIngressBudget)
		})
	}
}
