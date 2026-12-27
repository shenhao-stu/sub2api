//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type usageLimitStateRepo struct {
	mockAccountRepoForGemini
	account       *Account
	setErrorCalls int
}

func (r *usageLimitStateRepo) GetByID(context.Context, int64) (*Account, error) {
	return r.account, nil
}

func (r *usageLimitStateRepo) SetError(context.Context, int64, string) error {
	r.setErrorCalls++
	return nil
}

func (r *usageLimitStateRepo) SetRateLimited(_ context.Context, _ int64, resetAt time.Time) error {
	r.account.RateLimitResetAt = &resetAt
	return nil
}

func (r *usageLimitStateRepo) SetRateLimitedIfLater(ctx context.Context, id int64, resetAt time.Time) error {
	if current := r.account.RateLimitResetAt; current != nil && !current.Before(resetAt) {
		return nil
	}
	return r.SetRateLimited(ctx, id, resetAt)
}

func (r *usageLimitStateRepo) SetModelRateLimit(_ context.Context, _ int64, scope string, resetAt time.Time, _ ...string) error {
	r.account.Extra = map[string]any{"model_rate_limits": map[string]any{
		scope: map[string]any{"rate_limit_reset_at": resetAt.UTC().Format(time.RFC3339)},
	}}
	return nil
}

// 并发请求可能先写入了明确的长冷却；随后到达的无重置时间 usage_limit_reached 只有
// 兜底短冷却，不得把账号提前放回调度。
func TestOpenAIUsageLimitFallbackKeepsLongerCooldown(t *testing.T) {
	const spark = "gpt-5.3-codex-spark"
	streamPayload := []byte(`{"type":"response.failed","response":{"error":{"code":"usage_limit_reached"}}}`)
	httpPayload := []byte(`{"error":{"type":"usage_limit_reached"}}`)

	for _, tc := range []struct {
		name  string
		model string
		send  func(*OpenAIGatewayService, *Account, string)
	}{
		{"stream", "gpt-5.4", func(s *OpenAIGatewayService, a *Account, model string) {
			s.handleOpenAIStreamTerminalAccountSideEffects(nil, a, streamPayload, "", http.Header{}, model)
		}},
		{"http", "gpt-5.4", func(s *OpenAIGatewayService, a *Account, model string) {
			s.handleOpenAIAccountUpstreamError(context.Background(), a, http.StatusTooManyRequests, http.Header{}, httpPayload, model)
		}},
		{"spark stream", spark, func(s *OpenAIGatewayService, a *Account, model string) {
			s.handleOpenAIStreamTerminalAccountSideEffects(nil, a, streamPayload, "", http.Header{}, model)
		}},
	} {
		for _, existing := range []struct {
			name   string
			offset time.Duration
			want   time.Duration
		}{
			{"active cooldown is kept", 7 * 24 * time.Hour, 7 * 24 * time.Hour},
			{"expired cooldown is replaced", -time.Hour, defaultRateLimit429CooldownSeconds * time.Second},
		} {
			t.Run(tc.name+"/"+existing.name, func(t *testing.T) {
				start := time.Now()
				repo := &usageLimitStateRepo{account: &Account{ID: 940, Platform: PlatformOpenAI, Type: AccountTypeOAuth}}
				previous := start.Add(existing.offset)
				if tc.model == spark {
					require.NoError(t, repo.SetModelRateLimit(context.Background(), 940, spark, previous))
				} else {
					repo.account.RateLimitResetAt = &previous
				}
				rateLimits := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
				svc := &OpenAIGatewayService{rateLimitService: rateLimits}
				rateLimits.SetAccountRuntimeBlocker(svc)

				// 请求持有的是选号时的旧快照，看不到并发写入的冷却。
				tc.send(svc, &Account{ID: 940, Platform: PlatformOpenAI, Type: AccountTypeOAuth}, tc.model)

				got := repo.account.RateLimitResetAt
				if tc.model == spark {
					got = repo.account.modelRateLimitResetAt(spark)
				}
				require.NotNil(t, got)
				require.WithinDuration(t, start.Add(existing.want), *got, 3*time.Second)
			})
		}
	}
}

func TestOpenAIStreamUsageLimitStatus(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frame string
		want  int
	}{
		{"failed code", `{"type":"response.failed","response":{"error":{"code":"usage_limit_reached"}}}`, http.StatusTooManyRequests},
		{"bare error type", `{"type":"error","error":{"type":"usage_limit_reached"}}`, http.StatusTooManyRequests},
		{"explicit status wins", `{"type":"error","status":401,"error":{"code":"usage_limit_reached"}}`, http.StatusUnauthorized},
		{"unrelated failure", `{"type":"response.failed","response":{"error":{"code":"server_error"}}}`, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := openAIStreamFailureStatus([]byte(tc.frame), ""); got != tc.want {
				t.Fatalf("openAIStreamFailureStatus() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestClassifyOpenAIOAuth429UsageLimit(t *testing.T) {
	exhausted := http.Header{}
	exhausted.Set("x-codex-primary-used-percent", "100")
	exhausted.Set("x-codex-primary-reset-after-seconds", "604800")
	exhausted.Set("x-codex-primary-window-minutes", "10080")

	for _, tc := range []struct {
		name      string
		headers   http.Header
		body      string
		want      openAIOAuth429Disposition
		wantReset bool
	}{
		{name: "failed event code", body: `{"type":"response.failed","response":{"error":{"code":"usage_limit_reached"}}}`, want: openAIOAuth429UsageLimit},
		{name: "bare error type", body: `{"type":"error","error":{"type":"usage_limit_reached","code":"rate_limit_exceeded"}}`, want: openAIOAuth429UsageLimit},
		{name: "reset time keeps precedence", body: `{"error":{"type":"usage_limit_reached","resets_in_seconds":3600}}`, want: openAIOAuth429QuotaReset, wantReset: true},
		{name: "exhausted window keeps precedence", headers: exhausted, body: `{"error":{"type":"usage_limit_reached"}}`, want: openAIOAuth429Quota7d, wantReset: true},
		{name: "ordinary rate limit", body: `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded"}}`, want: openAIOAuth429Transient},
		{name: "message text is ignored", body: `{"error":{"type":"rate_limit_error","message":"usage_limit_reached"}}`, want: openAIOAuth429Transient},
		{name: "non-json body", body: `usage_limit_reached`, want: openAIOAuth429Transient},
		{name: "empty body", want: openAIOAuth429Transient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, resetAt := classifyOpenAIOAuth429(tc.headers, []byte(tc.body))
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantReset, resetAt != nil)
		})
	}
}
