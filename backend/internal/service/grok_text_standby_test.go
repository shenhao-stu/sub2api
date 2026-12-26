//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func testGrokStandby(rate float64, age time.Duration) *Account {
	a := upstreamCostTestAccount(38102, UpstreamBillingProbeStatusOK, rate, time.Now().Add(-age), 30*time.Minute)
	a.Platform = PlatformGrok
	a.Status = StatusActive
	a.Schedulable = true
	a.Priority = 100
	a.Concurrency = 1
	a.Credentials = map[string]any{"model_mapping": map[string]any{"grok-4.6": "grok-4.6", "grok-4.7": "grok-4.7"}}
	a.Extra[GrokTextStandbyMaxRateKey] = .14
	return a
}

func TestGrokTextStandbyRate(t *testing.T) {
	now := time.Now()
	require.True(t, grokStandbyRateAllowed(testGrokStandby(.14, time.Minute), now))
	for _, a := range []*Account{testGrokStandby(.1401, time.Minute), testGrokStandby(0, time.Minute), testGrokStandby(.14, 2*time.Hour)} {
		require.False(t, grokStandbyRateAllowed(a, now))
	}
	a := testGrokStandby(.14, time.Minute)
	for _, v := range []any{nil, "NaN", "Inf", 0, -.5, "bogus"} {
		a.Extra[GrokTextStandbyMaxRateKey] = v
		require.False(t, grokStandbyRateAllowed(a, now))
	}
	a.Extra[GrokTextStandbyMaxRateKey] = .14
	delete(a.Extra, UpstreamBillingProbeExtraKey)
	require.False(t, grokStandbyRateAllowed(a, now))
	a.Type = AccountTypeOAuth
	require.True(t, grokStandbyRateAllowed(a, now))
	a.Type = AccountTypeAPIKey
	delete(a.Extra, GrokTextStandbyMaxRateKey)
	require.True(t, grokStandbyRateAllowed(a, now))
}
func TestGrokTextStandbyRateStickyAndFallback(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	gid := int64(38100)
	ctx := context.Background()
	for _, load := range []bool{true, false} {
		for _, rate := range []float64{.14, .16} {
			accounts := newLegacySchedulerDecisionTestAccounts(gid, false)
			accounts[0].Platform = PlatformGrok
			accounts[0].Type = AccountTypeOAuth
			accounts[1] = *testGrokStandby(rate, time.Minute)
			accounts[1].GroupIDs = []int64{gid}
			svc := newLegacySchedulerDecisionTestService(accounts, load, schedulerTestConcurrencyCache{})
			require.NoError(t, svc.setStickySessionAccountID(ctx, &gid, "sticky", 38102, time.Hour))
			for _, session := range []string{"sticky", ""} {
				sel, _, err := svc.SelectAccountWithSchedulerForCapability(ctx, &gid, "", session, "grok-4.7", map[int64]struct{}{38101: {}}, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityChatCompletions, false, false, true, PlatformGrok)
				if rate > .14 {
					require.Error(t, err)
					require.Nil(t, sel)
					continue
				}
				require.NoError(t, err)
				releaseLegacySchedulerDecisionSelection(sel)
				require.Equal(t, int64(38102), sel.Account.ID)
			}
		}
	}
}
func TestGrokTextStandbyTerminal(t *testing.T) {
	a := testGrokStandby(.14, time.Minute)
	a.ID = 982301
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	now := time.Now()
	svc.handleGrokStreamTerminalError(nil, a, 502, []byte(`{"error":{"type":"upstream_error","message":"temporarily unavailable"}}`), "grok-4.7")
	require.True(t, isGrokModelQuotaBlocked(a.ID, "grok-4.7", now.Add(20*time.Second)))
	require.False(t, isGrokModelQuotaBlocked(a.ID, "grok-4.6", now))
	require.False(t, isGrokModelQuotaBlocked(a.ID, "grok-4.7", now.Add(70*time.Second)))
	require.False(t, grokRetryableOnSameAccount(a, 429, []byte("too many concurrent requests")))
	a.Type = AccountTypeOAuth
	require.True(t, grokRetryableOnSameAccount(a, 429, []byte("too many concurrent requests")))
}
func TestGrokTextStandbyPartialNeverReplayed(t *testing.T) {
	a := testGrokStandby(.14, time.Minute)
	a.ID = 982302
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, ChatReceiptEndpoint, nil)
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	raw := "data: " + `{"choices":[{"delta":{"content":"partial"}}]}` + "\n\n"
	_, err := svc.streamRawChatCompletions(c, &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(raw))}, a, "grok-4.7", "grok-4.7", "grok-4.7", nil, nil, time.Now(), 100)
	require.Error(t, err)
	var fo *UpstreamFailoverError
	require.False(t, errors.As(err, &fo))
	require.True(t, isGrokModelQuotaBlocked(a.ID, "grok-4.7", time.Now()))
	require.False(t, isGrokModelQuotaBlocked(a.ID, "grok-4.6", time.Now()))
}
func TestGrokTextStandbyAdminUpdate(t *testing.T) {
	a := testGrokStandby(.14, time.Minute)
	extra, err := normalizeGrokMediaEligibilityUpdateExtra(a, &UpdateAccountInput{Extra: map[string]any{}}, nil)
	require.NoError(t, err)
	require.Equal(t, .14, extra[GrokTextStandbyMaxRateKey])
	extra, err = normalizeGrokMediaEligibilityUpdateExtra(a, &UpdateAccountInput{Extra: map[string]any{GrokTextStandbyMaxRateKey: nil}}, extra)
	require.NoError(t, err)
	require.NotContains(t, extra, GrokTextStandbyMaxRateKey)
}

func TestGrokTextStandbyHTTPBackoff(t *testing.T) {
	a := testGrokStandby(.14, time.Minute)
	a.ID = 982308
	ctx := withGrokTeamRateLimitModel(context.Background(), "grok-4.7")
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	key := grokModelQuotaBlockKey(a.ID, "grok-4.7")
	clearBlock := func() {
		globalGrokModelQuotaBlocks.mu.Lock()
		delete(globalGrokModelQuotaBlocks.items, key)
		globalGrokModelQuotaBlocks.mu.Unlock()
	}
	t.Cleanup(clearBlock)
	fail := func(status int, headers http.Header, want time.Duration) {
		t.Helper()
		start := time.Now()
		svc.handleGrokUnmeteredTextHTTPError(ctx, a, status, headers, []byte("upstream temporarily unavailable"))
		globalGrokModelQuotaBlocks.mu.Lock()
		until := globalGrokModelQuotaBlocks.items[key].Until
		globalGrokModelQuotaBlocks.mu.Unlock()
		require.WithinDuration(t, start.Add(want), until, time.Second)
		require.False(t, isGrokModelQuotaBlocked(a.ID, "grok-4.6", start))
		require.Nil(t, a.RateLimitResetAt)
	}
	for _, code := range []int{502, 503, 504, 502} {
		fail(code, http.Header{}, 2*time.Second)
	}
	clearBlock()
	svc.ReportOpenAIAccountScheduleResult(a, "grok-4.7", true, nil)
	fail(502, http.Header{}, 2*time.Second)
	clearBlock()
	fail(502, http.Header{"Retry-After": {"120"}}, 2*time.Minute)
	svc.ReportOpenAIAccountScheduleResult(a, "grok-4.7", true, nil)
	fail(502, http.Header{}, 2*time.Minute) // a shorter block cannot win
	clearBlock()
	fail(503, http.Header{"Retry-After": {"invalid"}}, time.Minute)
	clearBlock()
	svc.ReportOpenAIAccountScheduleResult(a, "grok-4.7", true, nil)
	fail(500, http.Header{}, time.Minute)
	clearBlock()
	fail(502, nil, time.Minute)
	clearBlock()
	svc.ReportOpenAIAccountScheduleResult(a, "grok-4.7", true, nil)
	svc.handleGrokAccountUpstreamError(ctx, a, 502, http.Header{}, []byte("temporarily unavailable"))
	require.True(t, isGrokModelQuotaBlocked(a.ID, "grok-4.7", time.Now().Add(55*time.Second)))
	clearBlock()
	a.Type = AccountTypeOAuth
	svc.handleGrokUnmeteredTextHTTPError(ctx, a, 502, http.Header{}, []byte("unavailable"))
	require.False(t, isGrokModelQuotaBlocked(a.ID, "grok-4.7", time.Now()))
}

func TestGrokTextStandbyHTTPBurst(t *testing.T) {
	a := testGrokStandby(.14, time.Minute)
	a.ID = 982309
	a.Credentials["model_mapping"].(map[string]any)["grok-4.7-latest"] = "grok-4.7"
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	now := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc.handleGrokUnmeteredTextHTTPError(withGrokTeamRateLimitModel(context.Background(), "grok-4.7"), a, 502, http.Header{}, []byte("temporarily unavailable"))
		}()
	}
	wg.Wait()
	for _, m := range []string{"grok-4.7", "grok-4.7-latest"} {
		require.Empty(t, filterGrokModelQuotaBlockedAccounts([]Account{*a}, m, now.Add(time.Second)))
	}
	for _, m := range []string{"grok-4.7", "grok-4.7-latest"} {
		require.Len(t, filterGrokModelQuotaBlockedAccounts([]Account{*a}, m, now.Add(3*time.Second)), 1)
	}
	require.Len(t, filterGrokModelQuotaBlockedAccounts([]Account{*a}, "grok-4.6", now), 1)
	require.False(t, isGrokModelQuotaBlocked(a.ID, "grok-4.7", now.Add(65*time.Second)))
}

func TestGrokTextStandbyTimingHints(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	date := now.Add(3 * time.Minute).Format(http.TimeFormat)
	require.Equal(t, 3*time.Minute, grokStandbyHTTPFloor(503, http.Header{"Retry-After": {date}}, now, time.Time{}, false))
	require.Equal(t, 4*time.Minute, grokStandbyHTTPFloor(503, http.Header{"Retry-After": {"30"}}, now, now.Add(4*time.Minute), true))
	require.Equal(t, time.Minute, grokStandbyHTTPFloor(504, http.Header{"Retry-After": {"4"}}, now, time.Time{}, false))
	for _, code := range []int{200, 400, 401, 402, 403, 429, 500, 501, 505} {
		require.Zero(t, grokStandbyHTTPFloor(code, http.Header{}, now, time.Time{}, false))
	}
	for _, msg := range []string{"overloaded", "rate limit", "empty model output", "used all free usage for model grok-4.7"} {
		require.NotEqual(t, GrokFailureServer, classifyGrokUpstreamFailure(503, []byte(msg), "grok-4.7").Class)
	}
}

func TestGrokTextStandbyResponsesBillingBoundary(t *testing.T) {
	for i, tc := range []struct {
		body    string
		metered bool
	}{
		{`{"error":{"message":"Upstream service temporarily unavailable","type":"upstream_error"}}`, false},
		{`{"error":{"message":"Upstream service temporarily unavailable","type":"upstream_error"},"usage":{"input_tokens":100,"output_tokens":7}}`, true},
	} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		upstream := &httpUpstreamRecorder{responses: []*http.Response{{
			StatusCode: 502, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body)),
		}}}
		svc := &OpenAIGatewayService{httpUpstream: upstream, cfg: rawChatCompletionsTestConfig()}
		a := testGrokStandby(.14, time.Minute)
		a.ID = int64(982311 + i)
		a.Credentials["api_key"] = "test-only"
		a.Credentials["base_url"] = "https://api.x.ai/v1"
		res, err := svc.forwardGrokResponses(c.Request.Context(), c, a, []byte(`{"model":"grok-4.7","input":"test","stream":true}`), "grok-4.7", true, time.Now())
		require.Error(t, err)
		require.Len(t, upstream.requests, 1)
		var failover *UpstreamFailoverError
		now := time.Now()
		require.True(t, isGrokModelQuotaBlocked(a.ID, "grok-4.7", now))
		if tc.metered {
			require.False(t, errors.As(err, &failover))
			require.NotNil(t, res)
			require.Equal(t, 100, res.Usage.InputTokens)
			require.Equal(t, 7, res.Usage.OutputTokens)
			require.True(t, isGrokModelQuotaBlocked(a.ID, "grok-4.7", now.Add(55*time.Second)))
		} else {
			require.ErrorAs(t, err, &failover)
			require.False(t, failover.RetryableOnSameAccount)
			require.Nil(t, res)
			require.Empty(t, recorder.Body.String())
			require.False(t, isGrokModelQuotaBlocked(a.ID, "grok-4.7", now.Add(3*time.Second)))
		}
		require.False(t, isGrokModelQuotaBlocked(a.ID, "grok-4.7", now.Add(61*time.Second)))
	}
}

func TestGrokTextStandbyRecoveryWindows(t *testing.T) {
	a := testGrokStandby(.14, time.Minute)
	a.ID = 982407
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	now := time.Now()
	d := GrokUpstreamFailureDecision{Class: GrokFailureServer, Model: "grok-4.7", standbyHTTPFloor: grokStandbyHTTPFloor(502, http.Header{}, now, time.Time{}, false)}
	for i, want := range []time.Duration{2 * time.Second, 10 * time.Second, time.Minute, time.Minute} {
		f := svc.recordGrokTransientFailure(a, d, now)
		require.False(t, f.Coalesced)
		require.Equal(t, i+1, f.FailureStreak)
		require.Equal(t, want, f.Cooldown)
		for _, delta := range []time.Duration{121 * time.Millisecond, 0, -time.Millisecond, want - time.Nanosecond} {
			joined := svc.recordGrokTransientFailure(a, d, now.Add(delta))
			require.True(t, joined.Coalesced)
			require.Equal(t, f.FailureStreak, joined.FailureStreak)
			require.Equal(t, f.BlockUntil, joined.BlockUntil)
			require.Equal(t, want-delta, joined.Cooldown)
		}
		now = f.BlockUntil
	}
	svc.ReportOpenAIAccountScheduleResult(a, d.Model, true, nil)
	require.Equal(t, 1, svc.recordGrokTransientFailure(a, d, now).FailureStreak)
	d.standbyHTTPFloor = time.Minute
	require.False(t, svc.recordGrokTransientFailure(a, d, now).Coalesced)
	a.Type = AccountTypeOAuth
	d.standbyHTTPFloor = grokStandbyInitialPause
	for i := 3; i <= 5; i++ {
		f := svc.recordGrokTransientFailure(a, d, now)
		require.False(t, f.Coalesced)
		require.Equal(t, i, f.FailureStreak)
	}
}

func TestGrokTextStandbyRejectedChatScope(t *testing.T) {
	a := testGrokStandby(.14, time.Minute)
	a.ID = 982410
	a.Credentials["api_key"] = "test-only"
	a.Credentials["base_url"] = "https://api.x.ai/v1"
	const msg = `{"error":{"type":"upstream_error","message":"Upstream rejected the request"}}`
	ctx := context.Background()
	for i, tc := range []struct {
		body    string
		metered bool
	}{
		{msg, false},
		{`{"error":{"message":"Upstream rejected the request"},"usage":{"prompt_tokens":100,"completion_tokens":7}}`, true},
	} {
		a.ID += int64(i)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
		up := &httpUpstreamRecorder{responses: []*http.Response{{StatusCode: 502, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body))}}}
		svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: up}
		result, err := svc.forwardAsRawChatCompletions(ctx, c, a, []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":"test"}]}`), "")
		require.Error(t, err)
		var fo *UpstreamFailoverError
		require.False(t, errors.As(err, &fo))
		require.Len(t, up.requests, 1)
		require.Equal(t, 502, rec.Code)
		if tc.metered {
			require.NotNil(t, result)
			require.Equal(t, 100, result.Usage.InputTokens)
			require.Equal(t, 7, result.Usage.OutputTokens)
		} else {
			require.Nil(t, result)
			require.ErrorIs(t, err, errGrokRequestScoped)
			require.Contains(t, rec.Body.String(), "upstream_request_rejected")
			require.False(t, isGrokModelQuotaBlocked(a.ID, "grok-4.7", time.Now()))
			require.Zero(t, svc.getOpenAIAccountModelTransientState().size())
		}
	}
	for _, other := range []string{
		`{"error":{"message":"Upstream access forbidden"}}`,
		`{"error":{"message":"Upstream service temporarily unavailable"}}`,
		`{"error":{"message":"Upstream rejected the request","code":"insufficient_quota"}}`,
		`{"error":{"message":"Upstream rejected the request","status_code":429}}`,
		`{"error":{"message":"Upstream rejected the request"},"usage":{}}`,
	} {
		require.False(t, grokStandbyChatRejected(a, "grok-4.7", 502, http.Header{}, []byte(other), true))
	}
	require.False(t, grokStandbyChatRejected(a, "grok-4.7", 502, http.Header{}, []byte(msg), false))
	require.False(t, grokStandbyChatRejected(a, "grok-4.7", 502, http.Header{"Retry-After": {"15"}}, []byte(msg), true))
	require.False(t, grokStandbyChatRejected(a, "grok-4.7", 429, http.Header{}, []byte(msg), true))
	a.Type = AccountTypeOAuth
	require.False(t, grokStandbyChatRejected(a, "grok-4.7", 502, http.Header{}, []byte(msg), true))
}
