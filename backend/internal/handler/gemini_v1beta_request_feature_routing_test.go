//go:build unit

package handler

import (
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Gemini 原生入口（POST /v1beta/models/{model}:generateContent）自己读请求体、自己选号，不经过
// 通用入口。这里的测试守着它对 applyRequestFeatureRouting 的那一次调用：去掉那一行，带 Office
// 文档的请求就会落到声明读不了它的账号上。

const (
	requestFeatureNativeGeminiModel = "gemini-2.5-pro"
	requestFeatureNativeGeminiPath  = "/v1beta/models/" + requestFeatureNativeGeminiModel + ":generateContent"

	requestFeatureNativeGeminiOffice = `{"contents":[{"role":"user","parts":[{"text":"读一下"},{"inlineData":{"mimeType":"` + requestFeatureRoutingDocx + `","data":"UEsDBA=="}}]}]}`
	requestFeatureNativeGeminiPlain  = `{"contents":[{"role":"user","parts":[{"text":"读一下 report.docx"},{"inlineData":{"mimeType":"application/pdf","data":"JVBERg=="}}]}]}`
)

func serveRequestFeatureNativeGemini(h *GatewayHandler, c *gin.Context) {
	c.Params = gin.Params{{Key: "modelAction", Value: "/" + requestFeatureNativeGeminiModel + ":generateContent"}}
	h.GeminiV1BetaModels(c)
}

// 优先级最高的账号声明读不了 Office 文档：带文档的请求不落到它上面，其余请求照常先用它。
func TestGeminiV1BetaModels_RequestFeatureRouting(t *testing.T) {
	serve := func(t *testing.T, body string, accountIDs ...int64) ([]int64, int, string, []string) {
		t.Helper()
		calls, rec, c := serveRequestFeatureGenericRequest(t, requestFeatureNativeGeminiPath, serveRequestFeatureNativeGemini, body, accountIDs...)
		return calls, rec.Code, rec.Body.String(), service.RequestFeaturesFromContext(c.Request.Context())
	}

	t.Run("office document skips the declared account", func(t *testing.T) {
		calls, status, response, features := serve(t, requestFeatureNativeGeminiOffice, requestFeatureGenericDeclared, requestFeatureGenericUndeclared)
		require.Equal(t, []int64{requestFeatureGenericUndeclared}, calls, response)
		require.Equal(t, http.StatusOK, status, response)
		require.Equal(t, []string{service.RequestFeatureOfficeDocument}, features)
	})

	// 类型写成 application/octet-stream、也没有文件名的文档，靠数据开头的 OLE 签名认出来。
	t.Run("office document without a type or a name skips it too", func(t *testing.T) {
		const untyped = `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"application/octet-stream","data":"0M8R4KGxGuEAAAAA"}}]}]}`
		calls, status, response, features := serve(t, untyped, requestFeatureGenericDeclared, requestFeatureGenericUndeclared)
		require.Equal(t, []int64{requestFeatureGenericUndeclared}, calls, response)
		require.Equal(t, http.StatusOK, status, response)
		require.Equal(t, []string{service.RequestFeatureOfficeDocument}, features)
	})

	t.Run("other attachments still use it first", func(t *testing.T) {
		calls, status, response, features := serve(t, requestFeatureNativeGeminiPlain, requestFeatureGenericDeclared, requestFeatureGenericUndeclared)
		require.Equal(t, []int64{requestFeatureGenericDeclared}, calls, response)
		require.Equal(t, http.StatusOK, status, response)
		require.Empty(t, features)
	})

	t.Run("office document finds no account when only the declared one exists", func(t *testing.T) {
		calls, status, response, _ := serve(t, requestFeatureNativeGeminiOffice, requestFeatureGenericDeclared)
		require.Empty(t, calls, "宁可没有可用账号，也不交给读不了文档的账号")
		require.GreaterOrEqual(t, status, http.StatusBadRequest, response)

		calls, _, response, _ = serve(t, requestFeatureNativeGeminiPlain, requestFeatureGenericDeclared)
		require.Equal(t, []int64{requestFeatureGenericDeclared}, calls, response)
	})

	// 入口把读到的请求体原样交给识别函数，只交一次，选号听它的：识别函数说有 Office 文档，
	// 哪怕请求体里其实没有，声明读不了的账号也不会被选中。
	t.Run("selection follows whatever the detector reports", func(t *testing.T) {
		var seen []string
		useRequestFeatureDetector(t, func(body []byte) []string {
			seen = append(seen, string(body))
			return []string{service.RequestFeatureOfficeDocument}
		})
		calls, status, response, features := serve(t, requestFeatureNativeGeminiPlain, requestFeatureGenericDeclared, requestFeatureGenericUndeclared)
		require.Equal(t, []string{requestFeatureNativeGeminiPlain}, seen)
		require.Equal(t, []int64{requestFeatureGenericUndeclared}, calls, response)
		require.Equal(t, http.StatusOK, status, response)
		require.Equal(t, []string{service.RequestFeatureOfficeDocument}, features)
	})

	// 识别 panic 时请求照常选号、转发，和不带任何特征的请求走一样的路。
	t.Run("a panicking detector does not fail the request", func(t *testing.T) {
		useRequestFeatureDetector(t, func(body []byte) []string { return []string{string(body[len(body):][len(body)])} })
		calls, status, response, features := serve(t, requestFeatureNativeGeminiOffice, requestFeatureGenericDeclared, requestFeatureGenericUndeclared)
		require.Equal(t, []int64{requestFeatureGenericDeclared}, calls, "没有识别结果时按优先级选号：%s", response)
		require.Equal(t, http.StatusOK, status, response)
		require.Empty(t, features)
	})
}
