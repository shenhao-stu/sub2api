package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func repeatFixture(n int) (*gin.Context, *Account, []byte) {
	c, a := budgetFixture(17)
	k := getAPIKeyFromContext(c)
	k.UserID, k.ID = 5, 9
	a.Extra["native_relay_repeat_wait_group"] = "17"
	return c, a, []byte(`{"metadata":{"user_id":"local-session"},"model":"claude-opus-5-5","stream":true,"messages":[{"role":"user","content":"test"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_local","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_local","content":"` + strings.Repeat("x", n) + `"}]}],"max_tokens":42}`)
}

func TestNativeIngressRepeatScope(t *testing.T) {
	c, a, w := repeatFixture(64)
	s := &GatewayService{}
	candidate := func() *nativeStreamOwner { return s.nativeStreamCandidate(c, a, w) }
	o := candidate()
	require.NotNil(t, o)
	for _, event := range []string{"", `{"type":"ping"}`, `{"type":"message_start","message":{"role":"assistant"}}`, `{"type":"error"}`} {
		o.start(event)
		require.False(t, o.registered)
	}
	o.start(budgetMessageStart)
	require.True(t, o.registered)
	defer o.finish()
	require.True(t, o.waiting.CompareAndSwap(false, true))
	require.ErrorIs(t, candidate().join(c), errNativeRepeat)
	require.Equal(t, 400, c.Writer.Status())
	require.True(t, IsResponseCommitted(c))
	k := getAPIKeyFromContext(c)
	k.ID++
	require.NoError(t, candidate().join(c))
	k.ID--
	k.UserID++
	require.NoError(t, candidate().join(c))
	k.UserID--
	a.ID++
	require.NoError(t, candidate().join(c))
	a.ID--
	require.NoError(t, s.nativeStreamCandidate(c, a, []byte(strings.Replace(string(w), "toolu_local", "toolu_other", 2))).join(c))
	require.NoError(t, s.nativeStreamCandidate(c, a, append(w, ' ')).join(c))
	require.Nil(t, s.nativeStreamCandidate(c, a, []byte("{}")))
	*k.GroupID = 18
	require.Nil(t, candidate())
	a.Extra["native_relay_repeat_wait_group"] = "18"
	require.NoError(t, candidate().join(c))
	*k.GroupID = 17
	for _, off := range []any{nil, 17, "017", "*", ""} {
		a.Extra["native_relay_repeat_wait_group"] = off
		require.Nil(t, candidate())
	}
	a.Extra["native_relay_repeat_wait_group"] = "17"
	a.Extra["native_relay_large_body_queue"] = false
	require.Nil(t, candidate())
}

func TestNativeIngressRepeatBudget(t *testing.T) {
	for _, tc := range []struct {
		name             string
		size             int
		hold             time.Duration
		complete, cancel bool
	}{
		{"long_small", 880000, 355 * time.Second, true, false},
		{"long_large", 1550000, 439 * time.Second, true, false},
		{"finished", 1024, 85 * time.Second, true, false},
		{"interrupted", 1024, 3 * time.Second, false, false},
		{"canceled", 1024, time.Second, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, a, w := repeatFixture(tc.size)
				s := &GatewayService{}
				owner := s.nativeStreamCandidate(c, a, w)
				owner.start(budgetMessageStart)
				ctx, cancel := context.WithCancel(c.Request.Context())
				defer cancel()
				c.Request = c.Request.WithContext(ctx)
				start := time.Now()
				done := make(chan error, 1)
				go func() { done <- s.nativeStreamCandidate(c, a, w).join(c) }()
				synctest.Wait()
				require.True(t, owner.waiting.Load())
				if tc.hold > nativeRepeatWait {
					time.Sleep(nativeRepeatWait)
					err := <-done
					require.ErrorIs(t, err, errNativeRepeat)
					require.True(t, IsResponseCommitted(c))
					require.Equal(t, 400, c.Writer.Status())
					require.Equal(t, 240*time.Second, time.Since(start))
					require.False(t, owner.waiting.Load())
					_, stillLive := owner.lane.streams.Load(owner.key)
					require.True(t, stillLive)
					time.Sleep(tc.hold - nativeRepeatWait)
				} else {
					time.Sleep(tc.hold)
				}
				if tc.cancel {
					cancel()
					synctest.Wait()
				}
				owner.ok = tc.complete
				owner.finish()
				if tc.hold <= nativeRepeatWait {
					err := <-done
					switch {
					case tc.cancel:
						require.ErrorIs(t, err, context.Canceled)
						require.False(t, c.Writer.Written())
					case !tc.complete:
						require.ErrorIs(t, err, errNativeRepeat)
					default:
						require.NoError(t, err)
						require.False(t, c.Writer.Written())
					}
				}
				require.Equal(t, tc.hold, time.Since(start))
				_, stillLive := owner.lane.streams.Load(owner.key)
				require.False(t, stillLive)
				require.False(t, owner.waiting.Load())
			})
		})
	}
}

func TestNativeIngressRepeatStreamLifecycle(t *testing.T) {
	c, a, w := repeatFixture(63)
	a.Type, a.Platform = AccountTypeAPIKey, PlatformAnthropic
	s := newForwardPartialUsageServiceForTest(nil)
	owner := s.nativeStreamCandidate(c, a, w)
	stream := "event: message_start\ndata: " + budgetMessageStart + "\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream))}
	_, err := s.streamAnthropicPassthrough(c.Request.Context(), resp, c, a, time.Now(), "claude-opus-5-5", nil, owner)
	require.NoError(t, err)
	require.True(t, owner.registered)
	owner.ok = true
	owner.finish()
	require.NoError(t, s.nativeStreamCandidate(c, a, w).join(c))
}

func TestNativeIngressRepeatToolForward(t *testing.T) {
	for _, tc := range []struct {
		name string
		hold time.Duration
		ping int
	}{
		{"short", 85 * time.Second, 0}, {"long", 355 * time.Second, 0}, {"committed", 439 * time.Second, 15},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				original, _, w := repeatFixture(1100000)
				duplicate, _, _ := repeatFixture(1)
				a := newAnthropicAPIKeyAccountForTest()
				a.Concurrency = 20
				a.Extra["native_relay_large_body_queue"] = true
				a.Extra["native_relay_repeat_wait_group"] = "17"
				s := newForwardPartialUsageServiceForTest(nil)
				s.cfg.Gateway.StreamKeepaliveInterval = tc.ping
				start := "event: message_start\ndata: " + budgetMessageStart + "\n\n"
				stop := "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
				r, writer := io.Pipe()
				response := func(body io.ReadCloser) *http.Response {
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: body}
				}
				up := &queuedHTTPUpstreamStub{responses: []*http.Response{response(r), response(io.NopCloser(strings.NewReader(start + stop)))}}
				s.httpUpstream = up
				forward := func(c *gin.Context) error {
					_, err := s.forwardAnthropicAPIKeyPassthrough(c.Request.Context(), c, a, w, "claude-opus-5-5", "claude-opus-5-5", true, time.Now())
					return err
				}
				first := make(chan error, 1)
				go func() { first <- forward(original) }()
				_, err := io.WriteString(writer, start)
				require.NoError(t, err)
				synctest.Wait()
				require.Equal(t, 1, up.callCount)
				second := make(chan error, 1)
				go func() { second <- forward(duplicate) }()
				synctest.Wait()
				require.Equal(t, 1, up.callCount)
				if tc.hold > nativeRepeatWait {
					time.Sleep(nativeRepeatWait)
					require.ErrorIs(t, <-second, errNativeRepeat)
					require.True(t, IsResponseCommitted(duplicate))
					if tc.ping == 0 {
						require.Equal(t, 400, duplicate.Writer.Status())
					} else {
						require.Equal(t, 200, duplicate.Writer.Status())
					}
					require.Equal(t, 1, up.callCount)
					time.Sleep(tc.hold - nativeRepeatWait)
				} else {
					time.Sleep(tc.hold)
				}
				_, err = io.WriteString(writer, stop)
				require.NoError(t, err)
				require.NoError(t, writer.Close())
				require.NoError(t, <-first)
				if tc.hold < nativeRepeatWait {
					require.NoError(t, <-second)
					require.Equal(t, 2, up.callCount)
					require.True(t, string(up.requestBodies[0]) == string(up.requestBodies[1]), "native replay lookup changed the tool body")
				}
				lane := s.nativeIngressLaneFor(a.ID)
				require.True(t, lane.slots.TryAcquire(nativeIngressBudget))
				lane.slots.Release(nativeIngressBudget)
				lane.streams.Range(func(_, _ any) bool { t.Error("stream retained"); return false })
			})
		})
	}
}
