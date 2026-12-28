//go:build unit

package handler

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const requestFeatureRoutingDocx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"

// OpenAI 兼容分组的三个入口，各配一份带 Office 文档的请求体和一份只带 PDF 的请求体。
var requestFeatureRoutingEntries = []struct {
	name   string
	path   string
	serve  func(h *OpenAIGatewayHandler, c *gin.Context)
	office string
	plain  string
}{
	{
		name:   "chat completions",
		path:   "/v1/chat/completions",
		serve:  func(h *OpenAIGatewayHandler, c *gin.Context) { h.ChatCompletions(c) },
		office: `{"model":"gpt-5.4","stream":false,"messages":[{"role":"user","content":[{"type":"text","text":"读一下"},{"type":"file","file":{"filename":"report.bin","file_data":"data:` + requestFeatureRoutingDocx + `;base64,UEsDBA=="}}]}]}`,
		plain:  `{"model":"gpt-5.4","stream":false,"messages":[{"role":"user","content":[{"type":"text","text":"读一下 report.docx"},{"type":"file","file":{"filename":"report.pdf","file_data":"data:application/pdf;base64,JVBERg=="}}]}]}`,
	},
	{
		name:   "responses",
		path:   "/v1/responses",
		serve:  func(h *OpenAIGatewayHandler, c *gin.Context) { h.Responses(c) },
		office: `{"model":"gpt-5.4","stream":false,"input":[{"role":"user","content":[{"type":"input_text","text":"读一下"},{"type":"input_file","filename":"report.docx","file_data":"UEsDBA=="}]}]}`,
		plain:  `{"model":"gpt-5.4","stream":false,"input":[{"role":"user","content":[{"type":"input_text","text":"读一下 report.docx"},{"type":"input_file","filename":"report.pdf","file_data":"data:application/pdf;base64,JVBERg=="}]}]}`,
	},
	{
		name:   "messages",
		path:   "/v1/messages",
		serve:  func(h *OpenAIGatewayHandler, c *gin.Context) { h.Messages(c) },
		office: `{"model":"gpt-5.4","max_tokens":64,"stream":false,"messages":[{"role":"user","content":[{"type":"text","text":"读一下"},{"type":"document","source":{"type":"base64","media_type":"` + requestFeatureRoutingDocx + `","data":"UEsDBA=="}}]}]}`,
		plain:  `{"model":"gpt-5.4","max_tokens":64,"stream":false,"messages":[{"role":"user","content":[{"type":"text","text":"读一下 report.docx"},{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERg=="}}]}]}`,
	},
}

func newRequestFeatureRoutingAccount(id int64, unsupported ...any) service.Account {
	account := service.Account{
		ID:          id,
		Name:        fmt.Sprintf("request-feature-account-%d", id),
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Priority:    int(id),
		Credentials: map[string]any{"access_token": fmt.Sprintf("token-%d", id)},
	}
	if len(unsupported) > 0 {
		account.Extra = map[string]any{service.AccountExtraUnsupportedRequestFeatures: unsupported}
	}
	return account
}

// serveRequestFeatureRoutingRequest 把请求交给入口，返回上游按顺序收到请求的账号。
// 上游对每次尝试都报错，入口会把可选的账号挨个换一遍。
func serveRequestFeatureRoutingRequest(t *testing.T, path string, serve func(*OpenAIGatewayHandler, *gin.Context), body string, accounts ...service.Account) (calls []int64, rec *httptest.ResponseRecorder, c *gin.Context) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	upstream := &openAIImagesFailoverHTTPUpstream{}
	handler := newOpenAIImagesSizeRoutingTestHandler(t, accounts, upstream)

	groupID := int64(3170)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	c.Request = req
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		ID:      99,
		GroupID: &groupID,
		Group:   &service.Group{ID: groupID, Platform: service.PlatformOpenAI, AllowMessagesDispatch: true},
		User:    &service.User{ID: 100},
	})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 100, Concurrency: 0})
	serve(handler, c)
	return upstream.calls(), rec, c
}

// 优先级最高的账号声明读不了 Office 文档：带文档的请求从不落到它上面，其余请求照常先用它。
func TestOpenAIGatewayHandler_RequestFeatureRouting(t *testing.T) {
	for _, entry := range requestFeatureRoutingEntries {
		t.Run(entry.name, func(t *testing.T) {
			accounts := func() []service.Account {
				return []service.Account{
					newRequestFeatureRoutingAccount(1, service.RequestFeatureOfficeDocument),
					newRequestFeatureRoutingAccount(2),
					newRequestFeatureRoutingAccount(3),
				}
			}

			t.Run("office document skips the declared account", func(t *testing.T) {
				calls, _, c := serveRequestFeatureRoutingRequest(t, entry.path, entry.serve, entry.office, accounts()...)
				require.NotEmpty(t, calls, "请求应当被转发")
				require.Equal(t, int64(2), calls[0], "优先级次之的账号先承接")
				require.NotContains(t, calls, int64(1), "换号也不会换到声明承接不了的账号")
				require.Equal(t, []string{service.RequestFeatureOfficeDocument}, service.RequestFeaturesFromContext(c.Request.Context()))
			})

			t.Run("other attachments still use it first", func(t *testing.T) {
				calls, _, c := serveRequestFeatureRoutingRequest(t, entry.path, entry.serve, entry.plain, accounts()...)
				require.NotEmpty(t, calls)
				require.Equal(t, int64(1), calls[0], "不带 Office 文档的请求不受声明影响")
				require.Empty(t, service.RequestFeaturesFromContext(c.Request.Context()))
			})

			t.Run("office document finds no account when only the declared one exists", func(t *testing.T) {
				calls, rec, _ := serveRequestFeatureRoutingRequest(t, entry.path, entry.serve, entry.office,
					newRequestFeatureRoutingAccount(1, service.RequestFeatureOfficeDocument))
				require.Empty(t, calls, "宁可没有可用账号，也不交给读不了文档的账号")
				require.GreaterOrEqual(t, rec.Code, http.StatusBadRequest)

				calls, _, _ = serveRequestFeatureRoutingRequest(t, entry.path, entry.serve, entry.plain,
					newRequestFeatureRoutingAccount(1, service.RequestFeatureOfficeDocument))
				require.Equal(t, int64(1), calls[0], "同一个分组里不带文档的请求照常转发")
			})
		})
	}
}
