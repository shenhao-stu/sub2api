//go:build unit

package handler

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// requestFeatureGenericUpstream 记下每次上游请求用的是哪个账号，并回一份正常的 Gemini 响应。
type requestFeatureGenericUpstream struct {
	mu         sync.Mutex
	accountIDs []int64
}

func (u *requestFeatureGenericUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	u.accountIDs = append(u.accountIDs, accountID)
	u.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5}}`)),
	}, nil
}

func (u *requestFeatureGenericUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

func (u *requestFeatureGenericUpstream) calls() []int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int64(nil), u.accountIDs...)
}

const (
	requestFeatureGenericGroupID    = int64(9601)
	requestFeatureGenericDeclared   = int64(9611)
	requestFeatureGenericUndeclared = int64(9612)
)

// gemini 分组经通用入口进来的三种请求，各配一份带 Office 文档的请求体和一份只带 PDF 的请求体。
var requestFeatureGenericEntries = []struct {
	name   string
	path   string
	serve  func(h *GatewayHandler, c *gin.Context)
	office string
	plain  string
}{
	{
		name:   "chat completions",
		path:   "/v1/chat/completions",
		serve:  func(h *GatewayHandler, c *gin.Context) { h.ChatCompletions(c) },
		office: `{"model":"gemini-2.5-pro","stream":false,"messages":[{"role":"user","content":[{"type":"text","text":"读一下"},{"type":"file","file":{"filename":"report.bin","file_data":"data:` + requestFeatureRoutingDocx + `;base64,UEsDBA=="}}]}]}`,
		plain:  `{"model":"gemini-2.5-pro","stream":false,"messages":[{"role":"user","content":[{"type":"text","text":"读一下 report.docx"},{"type":"file","file":{"filename":"report.pdf","file_data":"data:application/pdf;base64,JVBERg=="}}]}]}`,
	},
	{
		name:   "responses",
		path:   "/v1/responses",
		serve:  func(h *GatewayHandler, c *gin.Context) { h.Responses(c) },
		office: `{"model":"gemini-2.5-pro","stream":false,"input":[{"role":"user","content":[{"type":"input_text","text":"读一下"},{"type":"input_file","filename":"report.docx","file_data":"data:` + requestFeatureRoutingDocx + `;base64,UEsDBA=="}]}]}`,
		plain:  `{"model":"gemini-2.5-pro","stream":false,"input":[{"role":"user","content":[{"type":"input_text","text":"读一下 report.docx"},{"type":"input_file","filename":"report.pdf","file_data":"data:application/pdf;base64,JVBERg=="}]}]}`,
	},
	{
		name:   "messages",
		path:   "/v1/messages",
		serve:  func(h *GatewayHandler, c *gin.Context) { h.Messages(c) },
		office: `{"model":"gemini-2.5-pro","max_tokens":64,"stream":false,"messages":[{"role":"user","content":[{"type":"text","text":"读一下"},{"type":"document","source":{"type":"base64","media_type":"` + requestFeatureRoutingDocx + `","data":"UEsDBA=="}}]}]}`,
		plain:  `{"model":"gemini-2.5-pro","max_tokens":64,"stream":false,"messages":[{"role":"user","content":[{"type":"text","text":"读一下 report.docx"},{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERg=="}}]}]}`,
	},
}

// serveRequestFeatureGenericRequest 用一个 gemini 分组跑通用入口，返回上游收到请求的账号。
// 声明读不了 Office 文档的账号优先级更高。
func serveRequestFeatureGenericRequest(t *testing.T, path string, serve func(*GatewayHandler, *gin.Context), body string, accountIDs ...int64) (calls []int64, rec *httptest.ResponseRecorder, c *gin.Context) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	group := &service.Group{ID: requestFeatureGenericGroupID, Hydrated: true, Platform: service.PlatformGemini, Status: service.StatusActive}
	var accounts []*service.Account
	for _, id := range accountIDs {
		account := &service.Account{
			ID:            id,
			Platform:      service.PlatformGemini,
			Type:          service.AccountTypeAPIKey,
			Status:        service.StatusActive,
			Schedulable:   true,
			Concurrency:   2,
			Priority:      10,
			AccountGroups: []service.AccountGroup{{AccountID: id, GroupID: requestFeatureGenericGroupID}},
			Credentials:   map[string]any{"api_key": "google-key", "base_url": "https://generativelanguage.googleapis.com"},
		}
		if id == requestFeatureGenericDeclared {
			account.Priority = 1
			account.Extra = map[string]any{service.AccountExtraUnsupportedRequestFeatures: []any{service.RequestFeatureOfficeDocument}}
		}
		accounts = append(accounts, account)
	}

	upstream := &requestFeatureGenericUpstream{}
	cfg := &config.Config{
		RunMode:  config.RunModeSimple,
		Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true}},
	}
	schedulerCache := &groupScopedSchedulerCache{fakeSchedulerCache: &fakeSchedulerCache{accounts: accounts}}
	groupRepo := &groupMapRepo{fakeGroupRepo: &fakeGroupRepo{}, groups: map[int64]*service.Group{requestFeatureGenericGroupID: group}}
	snapshot := service.NewSchedulerSnapshotService(schedulerCache, nil, nil, nil, nil)
	gatewayService := service.NewGatewayService(
		nil, groupRepo, nil, nil, nil, nil, nil, nil, cfg,
		snapshot,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	geminiCompat := service.NewGeminiMessagesCompatService(nil, groupRepo, nil, snapshot, nil, nil, upstream, nil, cfg)
	billingCacheService := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCacheService.Stop)
	h := &GatewayHandler{
		gatewayService:           gatewayService,
		geminiCompatService:      geminiCompat,
		billingCacheService:      billingCacheService,
		concurrencyHelper:        NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatClaude, 0),
		maxAccountSwitches:       1,
		maxAccountSwitchesGemini: 2,
		cfg:                      cfg,
	}

	gid := requestFeatureGenericGroupID
	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	ctx := context.WithValue(context.Background(), ctxkey.Group, group)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	c.Request = req
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{
		ID: 9620, UserID: 9630, GroupID: &gid, Group: group, Status: service.StatusActive,
		User: &service.User{ID: 9630, Concurrency: 10, Balance: 100},
	})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9630, Concurrency: 10})
	serve(h, c)
	return upstream.calls(), rec, c
}

func TestGatewayHandler_RequestFeatureRouting_GeminiGroup(t *testing.T) {
	for _, entry := range requestFeatureGenericEntries {
		t.Run(entry.name, func(t *testing.T) {
			t.Run("office document skips the declared account", func(t *testing.T) {
				calls, rec, c := serveRequestFeatureGenericRequest(t, entry.path, entry.serve, entry.office, requestFeatureGenericDeclared, requestFeatureGenericUndeclared)
				require.Equal(t, []int64{requestFeatureGenericUndeclared}, calls, rec.Body.String())
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.Equal(t, []string{service.RequestFeatureOfficeDocument}, service.RequestFeaturesFromContext(c.Request.Context()))
			})

			t.Run("other attachments still use it first", func(t *testing.T) {
				calls, rec, c := serveRequestFeatureGenericRequest(t, entry.path, entry.serve, entry.plain, requestFeatureGenericDeclared, requestFeatureGenericUndeclared)
				require.Equal(t, []int64{requestFeatureGenericDeclared}, calls, rec.Body.String())
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.Empty(t, service.RequestFeaturesFromContext(c.Request.Context()))
			})

			t.Run("office document finds no account when only the declared one exists", func(t *testing.T) {
				calls, rec, _ := serveRequestFeatureGenericRequest(t, entry.path, entry.serve, entry.office, requestFeatureGenericDeclared)
				require.Empty(t, calls, "宁可没有可用账号，也不交给读不了文档的账号")
				require.GreaterOrEqual(t, rec.Code, http.StatusBadRequest, rec.Body.String())

				calls, rec, _ = serveRequestFeatureGenericRequest(t, entry.path, entry.serve, entry.plain, requestFeatureGenericDeclared)
				require.Equal(t, []int64{requestFeatureGenericDeclared}, calls, rec.Body.String())
			})
		})
	}
}
