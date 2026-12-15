//go:build unit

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
)

const openAIPolicyBlockedFixture = `{"error":{"code":"policy_blocked","message":"请求被协议拦截","request_id":"6eeddc55-32da-4daf-ae0f-f9981c14a88f","type":"permission_error"}}`

type openAI403CounterSpy struct {
	incrementCalls int
	resetCalls     int
}

func (s *openAI403CounterSpy) IncrementOpenAI403Count(_ context.Context, _ int64, _ int) (int64, error) {
	s.incrementCalls++
	return int64(s.incrementCalls), nil
}

func (s *openAI403CounterSpy) ResetOpenAI403Count(_ context.Context, _ int64) error {
	s.resetCalls++
	return nil
}

func TestOpenAIPolicyBlocked403NeverCoolsDownOrFailsOver(t *testing.T) {
	bodies := []struct {
		name string
		body string
	}{
		{"protocol_policy_blocked", openAIPolicyBlockedFixture},
		{"content_policy_violation", `{"error":{"type":"permission_error","code":"content_policy_violation","message":"blocked"}}`},
		{"content_refusal", `{"error":{"type":"content_refusal","message":"refused"}}`},
	}

	accounts := []*Account{
		{ID: 34042, Platform: PlatformOpenAI, Type: AccountTypeAPIKey},
		{ID: 34032, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{
			"custom_error_codes_enabled": true,
			"custom_error_codes":         []any{float64(403)},
		}},
		{ID: 34099, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
			"temp_unschedulable_enabled": true,
			"temp_unschedulable_rules": []any{
				map[string]any{
					"error_code":       float64(403),
					"keywords":         []any{"协议拦截", "policy_blocked", "blocked", "refused"},
					"duration_minutes": float64(10),
				},
			},
		}},
	}

	for _, bc := range bodies {
		for _, account := range accounts {
			t.Run(bc.name, func(t *testing.T) {
				repo := &rateLimitAccountRepoStub{}
				counter := &openAI403CounterSpy{}
				limits := NewRateLimitService(repo, nil, nil, nil, nil)
				limits.SetOpenAI403CounterCache(counter)
				svc := &OpenAIGatewayService{rateLimitService: limits}
				body := []byte(bc.body)

				require.Equal(t, ErrorPolicySkipped, limits.CheckErrorPolicy(context.Background(), account, http.StatusForbidden, body, "gpt-6.1-terra"))
				require.False(t, limits.HandleUpstreamError(context.Background(), account, http.StatusForbidden, nil, body, "gpt-6.1-terra"))
				require.False(t, svc.shouldFailoverOpenAIUpstreamResponse(account, http.StatusForbidden, "请求被协议拦截", body))
				require.False(t, shouldFailoverOpenAIPassthroughResponse(account, http.StatusForbidden, body))
				require.False(t, svc.handleOpenAIAccountUpstreamError(context.Background(), account, http.StatusForbidden, nil, body, "gpt-6.1-terra"))

				require.Zero(t, counter.incrementCalls, "policy_blocked 403 must not increment OpenAI 403 counter")
				require.Zero(t, repo.tempCalls, "policy_blocked 403 must not set temp unschedulable")
				require.Zero(t, repo.setErrorCalls, "policy_blocked 403 must not mark account error")
				require.Zero(t, repo.rateLimitedCalls, "policy_blocked 403 must not rate limit account")
			})
		}
	}
}

func TestOpenAIPolicyBlocked403Returns403ToCallerAcrossPaths(t *testing.T) {
	redactedFixture := `{"error":{"code":"policy_blocked","message":"请求被协议拦截 https://private-origin.invalid/help?token=secret","request_id":"6eeddc55-32da-4daf-ae0f-f9981c14a88f","type":"permission_error"}}`

	cases := []struct {
		mode string
		path string
	}{
		{"responses", "/v1/responses"},
		{"passthrough", "/v1/responses"},
		{"compat_chat", "/v1/chat/completions"},
		{"compat_messages", "/v1/messages"},
	}

	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, nil)

			repo := &rateLimitAccountRepoStub{}
			counter := &openAI403CounterSpy{}
			limits := NewRateLimitService(repo, nil, nil, nil, nil)
			limits.SetOpenAI403CounterCache(counter)
			svc := &OpenAIGatewayService{
				cfg:              &config.Config{Gateway: config.GatewayConfig{LogUpstreamErrorBody: true, LogUpstreamErrorBodyMaxBytes: 2048}},
				rateLimitService: limits,
			}
			account := &Account{ID: 34042, Name: "Storyboard", Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
			resp := &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"X-Request-Id": []string{"up-req-403"}},
				Body:       io.NopCloser(strings.NewReader(redactedFixture)),
			}

			var err error
			switch tc.mode {
			case "responses":
				_, err = svc.handleErrorResponse(context.Background(), resp, c, account, nil, "gpt-6.1-terra")
			case "passthrough":
				err = svc.handleErrorResponsePassthrough(context.Background(), resp, c, account, nil, []byte(redactedFixture))
			case "compat_chat":
				_, err = svc.handleCompatErrorResponse(resp, c, account, writeChatCompletionsError, "gpt-6.1-terra")
			case "compat_messages":
				_, err = svc.handleCompatErrorResponse(resp, c, account, writeAnthropicError, "gpt-6.1-terra")
			}

			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.NotErrorAs(t, err, &failover, "policy_blocked 403 must never fail over to another account")
			require.Equal(t, http.StatusForbidden, rec.Code)

			bodyStr := rec.Body.String()
			require.Contains(t, bodyStr, `"code":"policy_blocked"`)
			require.Contains(t, bodyStr, `"type":"permission_error"`)
			require.Contains(t, bodyStr, `请求被协议拦截`)
			require.Contains(t, bodyStr, `"status_code":403`)
			require.NotContains(t, bodyStr, "Upstream access forbidden")
			require.NotContains(t, bodyStr, "temporarily unavailable")
			require.NotContains(t, bodyStr, "private-origin.invalid")
			require.NotContains(t, bodyStr, "token=secret")
			require.NotContains(t, bodyStr, "6eeddc55-32da-4daf-ae0f-f9981c14a88f")
			if tc.mode == "compat_messages" {
				require.Contains(t, bodyStr, `"type":"error"`)
			}

			require.Zero(t, counter.incrementCalls)
			require.Zero(t, repo.tempCalls)
			require.Zero(t, repo.setErrorCalls)

			rawEvents, exists := c.Get(OpsUpstreamErrorsKey)
			require.True(t, exists)
			events := rawEvents.([]*OpsUpstreamErrorEvent)
			require.Len(t, events, 1)
			require.Equal(t, "request_rejection", events[0].Kind)
			require.Equal(t, http.StatusForbidden, events[0].UpstreamStatusCode)
			require.Equal(t, "up-req-403", events[0].UpstreamRequestID)
			require.Contains(t, events[0].Message, "请求被协议拦截")
		})
	}
}

func TestOpenAIPolicyBlocked403DoesNotMaskGenuine403(t *testing.T) {
	nonMatching := []struct {
		name   string
		status int
		body   string
	}{
		{"plain_forbidden", http.StatusForbidden, `{"error":{"message":"Forbidden"}}`},
		{"unstructured_message_only", http.StatusForbidden, `{"error":{"type":"permission_error","message":"请求被协议拦截"}}`},
		{"account_suspended", http.StatusForbidden, `{"error":{"type":"permission_error","code":"account_suspended","message":"Account suspended"}}`},
		{"status_401_with_policy_code", http.StatusUnauthorized, openAIPolicyBlockedFixture},
	}

	for _, tc := range nonMatching {
		t.Run(tc.name, func(t *testing.T) {
			repo := &rateLimitAccountRepoStub{}
			counter := &openAI403CounterSpy{}
			limits := NewRateLimitService(repo, nil, nil, nil, nil)
			limits.SetOpenAI403CounterCache(counter)
			svc := &OpenAIGatewayService{rateLimitService: limits}
			account := &Account{ID: 34042, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
			body := []byte(tc.body)

			require.True(t, svc.shouldFailoverOpenAIUpstreamResponse(account, tc.status, "", body))
			require.True(t, limits.HandleUpstreamError(context.Background(), account, tc.status, nil, body, "gpt-6.1-terra"))
			if tc.status == http.StatusForbidden {
				require.Equal(t, 1, counter.incrementCalls, "genuine 403 must still count toward OpenAI 403 cooldown")
				require.Equal(t, 1, repo.tempCalls, "genuine 403 must still trigger temporary cooldown")
			} else {
				require.Equal(t, 1, repo.setErrorCalls, "401 must still trigger auth error")
			}
		})
	}
}
