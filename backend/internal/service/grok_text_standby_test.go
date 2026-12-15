//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
