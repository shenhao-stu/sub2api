//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"github.com/stretchr/testify/require"
)

func quotaWaitFixture(now time.Time, products []xai.BillingProductSummary) *Account {
	return &Account{ID: 900001, Platform: PlatformGrok, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true,
		Extra: map[string]any{grokBillingExtraKey: &xai.BillingSummary{PeriodType: "weekly", UsagePercent: floatPtr(100),
			PeriodStart: now.Add(-time.Hour).Format(time.RFC3339), PeriodEnd: now.Add(72 * time.Hour).Format(time.RFC3339),
			WeeklyStatusCode: 200, WeeklyUpdatedAt: now.Format(time.RFC3339), ProductUsage: products}}}
}

func TestGrokQuotaWaitUsesTextScopeNotImageReset(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tt := range []struct {
		name     string
		products []xai.BillingProductSummary
		official bool
	}{
		{"api", []xai.BillingProductSummary{{Product: "Api", UsagePercent: floatPtr(100)}}, true},
		{"build", []xai.BillingProductSummary{{Product: "GrokBuild", UsagePercent: floatPtr(100)}}, true},
		{"image", []xai.BillingProductSummary{{Product: "GrokImagine", UsagePercent: floatPtr(100)}}, false},
		{"mixed_only_image_exhausted", []xai.BillingProductSummary{{Product: "GrokBuild", UsagePercent: floatPtr(30)}, {Product: "GrokImagine", UsagePercent: floatPtr(100)}}, false},
		{"mixed_api_only_image_exhausted", []xai.BillingProductSummary{{Product: "Api", UsagePercent: floatPtr(30)}, {Product: "GrokImagine", UsagePercent: floatPtr(100)}}, false},
		{"mixed_api_exhausted", []xai.BillingProductSummary{{Product: "Api", UsagePercent: floatPtr(100)}, {Product: "GrokImagine", UsagePercent: floatPtr(20)}}, true},
		{"mixed_build_exhausted", []xai.BillingProductSummary{{Product: "GrokBuild", UsagePercent: floatPtr(100)}, {Product: "GrokImagine", UsagePercent: floatPtr(20)}}, true},
		{"unknown_product", []xai.BillingProductSummary{{Product: "FutureUnknown", UsagePercent: floatPtr(100)}}, false},
		{"legacy_unscoped", nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := quotaWaitFixture(now, tt.products)
			p := grokQuotaWaitPlan(a, now)
			require.Equal(t, tt.official, p.OfficialResetAt != nil)
			if tt.official {
				require.Equal(t, now.Add(72*time.Hour), p.RetryAt)
			} else {
				require.Equal(t, now.Add(grokSpendingLimitProbeCooldown), p.RetryAt)
				require.Equal(t, "retry_probe", p.Source)
			}
		})
	}
}

func TestGrokQuotaWaitRejectsInvalidWindowAndBounds(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, mutate := range []func(*xai.BillingSummary){
		func(b *xai.BillingSummary) { b.PeriodEnd = now.Add(-time.Second).Format(time.RFC3339) },
		func(b *xai.BillingSummary) { b.PeriodEnd = now.Add(40 * 24 * time.Hour).Format(time.RFC3339) },
		func(b *xai.BillingSummary) { b.WeeklyUpdatedAt = now.Add(time.Minute).Format(time.RFC3339) },
		func(b *xai.BillingSummary) { b.WeeklyUpdatedAt = "" },
		func(b *xai.BillingSummary) { b.WeeklyStatusCode = 503 },
	} {
		a := quotaWaitFixture(now, []xai.BillingProductSummary{{Product: "GrokBuild", UsagePercent: floatPtr(100)}})
		mutate(a.Extra[grokBillingExtraKey].(*xai.BillingSummary))
		p := grokQuotaWaitPlan(a, now)
		require.Nil(t, p.OfficialResetAt)
		require.Equal(t, now.Add(grokSpendingLimitProbeCooldown), p.RetryAt)
	}
	p := grokQuotaWaitPlan(&Account{}, now)
	require.Nil(t, p.OfficialResetAt)
	require.Equal(t, now.Add(grokSpendingLimitProbeCooldown), p.RetryAt)
	// One invalid longer window must not mask another valid observed boundary.
	a := quotaWaitFixture(now, nil)
	billing := a.Extra[grokBillingExtraKey].(*xai.BillingSummary)
	billing.UsedPercent = floatPtr(100)
	billing.BillingPeriodStart = now.Add(-time.Hour).Format(time.RFC3339)
	billing.BillingPeriodEnd = now.Add(40 * 24 * time.Hour).Format(time.RFC3339)
	billing.MonthlyUpdatedAt = now.Format(time.RFC3339)
	billing.MonthlyStatusCode = 200
	require.Equal(t, now.Add(72*time.Hour), grokQuotaWaitPlan(a, now).RetryAt)
}

type quotaWaitRepo struct {
	AccountRepository
	account         *Account
	setCalls        int
	concurrentUntil *time.Time
	writeErr        error
}

func (r *quotaWaitRepo) GetByID(context.Context, int64) (*Account, error) {
	copy := *r.account
	return &copy, nil
}
func (r *quotaWaitRepo) SetRateLimited(context.Context, int64, time.Time) error {
	panic("must use atomic extend")
}
func (r *quotaWaitRepo) SetRateLimitedIfLater(_ context.Context, _ int64, until time.Time) error {
	r.setCalls++
	if r.writeErr != nil {
		return r.writeErr
	}
	if r.concurrentUntil != nil {
		r.account.RateLimitResetAt = r.concurrentUntil
		r.account.Schedulable = false
	}
	if r.account.RateLimitResetAt == nil || until.After(*r.account.RateLimitResetAt) {
		r.account.RateLimitResetAt = &until
		now := time.Now()
		r.account.RateLimitedAt = &now
	}
	return nil
}

func TestGrokQuotaWaitSetterPreservesManualOffAndLongerConcurrentHold(t *testing.T) {
	a := quotaWaitFixture(time.Now().UTC(), nil)
	a.Schedulable = false
	longer := time.Now().Add(90 * time.Hour)
	r := &quotaWaitRepo{account: a, concurrentUntil: &longer}
	s := &GrokQuotaService{accountRepo: r}
	result, err := s.SetQuotaCooldown(context.Background(), a.ID, GrokQuotaWaitUsageLimitReached)
	require.NoError(t, err)
	require.Equal(t, 1, r.setCalls)
	require.False(t, r.account.Schedulable)
	require.Equal(t, longer, *r.account.RateLimitResetAt)
	require.Equal(t, longer, result.RetryAt)
	require.False(t, result.ManualSchedulable)
	require.False(t, result.EffectiveSchedulable)
	// Expiry only opens the temporal gate. The admin off switch always wins.
	expired := time.Now().Add(-time.Second)
	r.account.RateLimitResetAt = &expired
	require.False(t, r.account.IsSchedulable())
	r.account.Schedulable = true
	require.True(t, r.account.IsSchedulable())
}

func TestGrokQuotaWaitSetterRejectsUnsupportedEvidenceAndNeverEnablesInactive(t *testing.T) {
	r := &quotaWaitRepo{account: &Account{ID: 900001, Platform: PlatformGrok, Type: AccountTypeOAuth, Status: StatusActive}}
	s := &GrokQuotaService{accountRepo: r}
	_, err := s.SetQuotaCooldown(context.Background(), 900001, "arbitrary_future_reset")
	require.Error(t, err)
	require.Zero(t, r.setCalls)
	_, err = s.SetQuotaCooldown(context.Background(), 900001, "")
	require.Error(t, err)
	require.Zero(t, r.setCalls)
	r.account.Status = "inactive"
	_, err = s.SetQuotaCooldown(context.Background(), 900001, GrokQuotaWaitUsageLimitReached)
	require.Error(t, err)
	require.Zero(t, r.setCalls)
	r.account.Status = StatusActive
	r.writeErr = errors.New("synthetic persistence failed")
	_, err = s.SetQuotaCooldown(context.Background(), 900001, GrokQuotaWaitUsageLimitReached)
	require.Error(t, err)
}

func TestGrokQuotaWaitSetterUsesDatabasePrecisionWithoutEarlyAdmission(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	a := quotaWaitFixture(now, nil)
	billing := a.Extra[grokBillingExtraKey].(*xai.BillingSummary)
	official := now.Add(time.Hour + 123*time.Nanosecond)
	billing.PeriodEnd = official.Format(time.RFC3339Nano)
	r := &quotaWaitRepo{account: a}
	s := &GrokQuotaService{accountRepo: r}
	result, err := s.SetQuotaCooldown(context.Background(), a.ID, "")
	require.NoError(t, err)
	require.Equal(t, official, *result.OfficialResetAt)
	require.Equal(t, 0, result.RetryAt.Nanosecond()%1000)
	require.False(t, result.RetryAt.Before(official))
	require.Less(t, result.RetryAt.Sub(official), time.Microsecond)
	r.account.Extra = nil
	result, err = s.SetQuotaCooldown(context.Background(), a.ID, GrokQuotaWaitUsageLimitReached)
	require.NoError(t, err)
	require.Nil(t, result.OfficialResetAt)
	require.Equal(t, 0, result.RetryAt.Nanosecond()%1000)
}

func TestGrokUsageLimitReached402UsesRecoverableNativeCooldown(t *testing.T) {
	a := quotaWaitFixture(time.Now().UTC(), []xai.BillingProductSummary{{Product: "GrokImagine", UsagePercent: floatPtr(100)}})
	r := &grokQuotaAccountRepo{}
	s := &OpenAIGatewayService{accountRepo: r}
	body := []byte(`{"error":"You have reached your usage limit."}`)
	d := classifyGrokUpstreamFailure(http.StatusPaymentRequired, body, "grok-4.7-build-fast")
	require.Equal(t, GrokFailureBilling, d.Class)
	start := time.Now()
	require.True(t, s.applyGrokUpstreamFailureDecision(context.Background(), a, d))
	require.Equal(t, 1, r.rateLimitedCalls)
	require.Zero(t, r.tempUnschedCalls)
	require.WithinDuration(t, start.Add(grokSpendingLimitProbeCooldown), r.lastRateLimitResetAt, time.Second)
	require.True(t, isGrokSpendingLimitError(body))
	require.False(t, isGrokSpendingLimitError([]byte(`{"error":"input exceeds context limit"}`)))
	for _, message := range []string{"not_usage_limit_reached", "You have not reached your usage limit.", "Usage limit increased", "The usage limit could not be read"} {
		require.False(t, isGrokUsageLimitReachedText(message), message)
	}
}

func TestGrokBillingFailureUsesVerifiedTextWindowRegardlessOfWording(t *testing.T) {
	for _, message := range []string{"Grok Build usage balance exhausted", "payment required"} {
		t.Run(message, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			a := quotaWaitFixture(now, []xai.BillingProductSummary{{Product: "GrokBuild", UsagePercent: floatPtr(100)}})
			a.Schedulable = false
			r := &grokQuotaAccountRepo{}
			s := &OpenAIGatewayService{accountRepo: r}
			d := classifyGrokUpstreamFailure(http.StatusPaymentRequired, []byte(message), "grok-4.7")
			require.Equal(t, GrokFailureBilling, d.Class)
			require.True(t, s.applyGrokUpstreamFailureDecision(context.Background(), a, d))
			require.Equal(t, 1, r.rateLimitedCalls)
			require.Zero(t, r.tempUnschedCalls)
			require.Equal(t, now.Add(72*time.Hour), r.lastRateLimitResetAt)
			require.False(t, a.Schedulable, "never lift a manual stop")
		})
	}
}

func TestGrokBillingFailureDoesNotUseImageOnlyOrUnverifiedWindow(t *testing.T) {
	for _, product := range []string{"GrokImagine", "FutureUnknown"} {
		t.Run(product, func(t *testing.T) {
			a := quotaWaitFixture(time.Now().UTC(), []xai.BillingProductSummary{{Product: product, UsagePercent: floatPtr(100)}})
			r := &grokQuotaAccountRepo{}
			s := &OpenAIGatewayService{accountRepo: r}
			d := classifyGrokUpstreamFailure(http.StatusPaymentRequired, []byte("Grok Build usage balance exhausted"), "grok-4.7")
			require.True(t, s.applyGrokUpstreamFailureDecision(context.Background(), a, d))
			require.Zero(t, r.rateLimitedCalls)
			require.Equal(t, 1, r.tempUnschedCalls)
		})
	}
}

type asyncGrokBillingRepo struct {
	AccountRepository
	mu      sync.Mutex
	account *Account
}

func cloneAsyncGrokAccount(src *Account) *Account {
	if src == nil {
		return nil
	}
	cp := *src
	if src.Credentials != nil {
		cp.Credentials = make(map[string]any, len(src.Credentials))
		for k, v := range src.Credentials {
			cp.Credentials[k] = v
		}
	}
	if src.Extra != nil {
		cp.Extra = make(map[string]any, len(src.Extra))
		for k, v := range src.Extra {
			cp.Extra[k] = v
		}
	}
	return &cp
}

func (r *asyncGrokBillingRepo) GetByID(context.Context, int64) (*Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneAsyncGrokAccount(r.account), nil
}

func (r *asyncGrokBillingRepo) UpdateExtra(_ context.Context, _ int64, updates map[string]any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.account.Extra == nil {
		r.account.Extra = make(map[string]any)
	}
	for k, v := range updates {
		r.account.Extra[k] = v
	}
	return nil
}

func (r *asyncGrokBillingRepo) SetRateLimited(_ context.Context, _ int64, until time.Time) error {
	return r.SetRateLimitedIfLater(context.Background(), 0, until)
}

func (r *asyncGrokBillingRepo) SetRateLimitedIfLater(_ context.Context, _ int64, until time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.account.RateLimitResetAt == nil || until.After(*r.account.RateLimitResetAt) {
		u := until
		now := time.Now()
		r.account.RateLimitResetAt = &u
		r.account.RateLimitedAt = &now
	}
	return nil
}

func (r *asyncGrokBillingRepo) SetTempUnschedulable(_ context.Context, _ int64, until time.Time, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	u := until
	r.account.TempUnschedulableUntil = &u
	r.account.TempUnschedulableReason = reason
	return nil
}

type asyncGrokBillingUpstream struct {
	httpUpstreamRecorder
	creditsPayload string
}

func (u *asyncGrokBillingUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	if req.URL.RawQuery == "format=credits" {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(u.creditsPayload)),
		}, nil
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`{"config":{"monthlyLimit":{"val":30000},"used":{"val":100}}}`)),
	}, nil
}

func TestGrokBillingFailureRefreshesStaleSnapshotAndAlignsOfficialReset(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	officialEnd := now.Add(96 * time.Hour)
	for _, tc := range []struct {
		name        string
		product     string
		errBody     string
		usagePct    float64
		wantResetAt time.Time
	}{
		{
			name:        "grok_ultra_api_credits_exhausted",
			product:     "Api",
			errBody:     `{"error":"You have run out of credits or need a Grok subscription."}`,
			usagePct:    100,
			wantResetAt: officialEnd,
		},
		{
			name:        "grok_heavy_build_balance_exhausted",
			product:     "GrokBuild",
			errBody:     `{"error":"Grok Build usage balance exhausted"}`,
			usagePct:    100,
			wantResetAt: officialEnd,
		},
		{
			name:     "image_only_exhausted_does_not_extend_to_weekly_end",
			product:  "GrokImagine",
			errBody:  `{"error":"You have run out of credits or need a Grok subscription."}`,
			usagePct: 100,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			staleAccount := &Account{
				ID:          34039,
				Platform:    PlatformGrok,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: true,
				Credentials: map[string]any{
					"access_token":  "token-34039",
					"refresh_token": "refresh-34039",
					"expires_at":    now.Add(2 * time.Hour).Format(time.RFC3339),
				},
				Extra: map[string]any{
					grokBillingExtraKey: &xai.BillingSummary{
						PeriodType:       "weekly",
						UsagePercent:     floatPtr(9),
						PeriodStart:      now.Add(-6 * time.Hour).Format(time.RFC3339),
						PeriodEnd:        officialEnd.Format(time.RFC3339),
						WeeklyStatusCode: http.StatusOK,
						WeeklyUpdatedAt:  now.Add(-5 * time.Hour).Format(time.RFC3339),
						ProductUsage:     []xai.BillingProductSummary{{Product: tc.product, UsagePercent: floatPtr(9)}},
					},
				},
			}
			repo := &asyncGrokBillingRepo{account: cloneAsyncGrokAccount(staleAccount)}
			upstream := &asyncGrokBillingUpstream{
				creditsPayload: fmt.Sprintf(
					`{"config":{"currentPeriod":{"type":"WEEKLY","start":%q,"end":%q},"creditUsagePercent":%v,"productUsage":[{"product":%q,"usagePercent":%v}]}}`,
					now.Add(-6*time.Hour).Format(time.RFC3339),
					officialEnd.Format(time.RFC3339),
					tc.usagePct,
					tc.product,
					tc.usagePct,
				),
			}
			quotaSvc := NewGrokQuotaService(repo, nil, NewGrokTokenProvider(repo, nil), upstream, nil)
			gw := &OpenAIGatewayService{accountRepo: repo}
			gw.SetGrokQuotaService(quotaSvc)

			d := classifyGrokUpstreamFailure(http.StatusPaymentRequired, []byte(tc.errBody), "grok-4.7")
			require.Equal(t, GrokFailureBilling, d.Class)
			require.True(t, gw.applyGrokUpstreamFailureDecision(context.Background(), cloneAsyncGrokAccount(staleAccount), d))
			gw.grokBillingRefreshWG.Wait()

			latest, err := repo.GetByID(context.Background(), staleAccount.ID)
			require.NoError(t, err)
			require.True(t, latest.Schedulable, "manual schedulable switch must stay true")
			if !tc.wantResetAt.IsZero() {
				require.NotNil(t, latest.RateLimitResetAt)
				require.Equal(t, tc.wantResetAt, *latest.RateLimitResetAt)
				require.True(t, gw.isOpenAIAccountRuntimeBlocked(latest))
			} else {
				require.NotNil(t, latest.RateLimitResetAt)
				require.Less(t, latest.RateLimitResetAt.Sub(now), time.Hour)
			}
		})
	}
}
