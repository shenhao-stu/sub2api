package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

type pool502TempUnscheduleSpyRepo struct {
	AccountRepository
	calls int
}

func (r *pool502TempUnscheduleSpyRepo) SetTempUnschedulable(_ context.Context, _ int64, _ time.Time, _ string) error {
	r.calls++
	return nil
}

func TestPoolModeGemini502DoesNotTempUnscheduleEntirePool(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	svc := &GeminiMessagesCompatService{}
	account := &Account{
		ID:       34063,
		Name:     "Getoken Gemini Ultra Native",
		Platform: PlatformGemini,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"pool_mode":                    true,
			"pool_mode_retry_count":        1,
			"pool_mode_retry_status_codes": []any{float64(429), float64(500), float64(502), float64(503), float64(504)},
		},
	}

	failoverErr := svc.skippedErrorPolicyFailoverError(c, account, http.StatusBadGateway, []byte(`{"error":{"message":"native_bridge_not_claimed"}}`), "req-pool-502")
	if failoverErr == nil {
		t.Fatal("expected failover error for 502 on pool_mode account")
	}
	if !failoverErr.RetryableOnSameAccount {
		t.Fatal("expected RetryableOnSameAccount=true for configured 502 pool_mode retry status")
	}
	if !failoverErr.RequestScopedTransient {
		t.Fatal("expected RequestScopedTransient=true so pool_mode 502 does not temp-unschedule whole group for 1m")
	}

	repo := &pool502TempUnscheduleSpyRepo{}
	gw := &GatewayService{accountRepo: repo}
	gw.TempUnscheduleRetryableError(context.Background(), account.ID, failoverErr)
	if repo.calls != 0 {
		t.Fatalf("expected 0 SetTempUnschedulable calls for pool_mode 502, got %d", repo.calls)
	}
}

func TestGeminiPool502Scope(t *testing.T) {
	for _, tc := range []struct {
		pool       bool
		platform   string
		status     int
		configured int
	}{
		{false, PlatformGemini, 502, 502}, {true, PlatformGemini, 502, 503}, {true, PlatformGemini, 401, 401},
		{true, PlatformGemini, 429, 429}, {true, PlatformGemini, 503, 503}, {true, PlatformOpenAI, 502, 502},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		a := &Account{ID: 33, Platform: tc.platform, Type: AccountTypeAPIKey, Credentials: map[string]any{"pool_mode": tc.pool, "pool_mode_retry_status_codes": []any{float64(tc.configured)}}}
		e := (&GeminiMessagesCompatService{}).skippedErrorPolicyFailoverError(c, a, tc.status, nil, "")
		if e == nil || e.RequestScopedTransient {
			t.Errorf("unexpected scope %+v", tc)
		}
	}
}
