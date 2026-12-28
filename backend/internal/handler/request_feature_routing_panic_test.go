//go:build unit

package handler

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// useRequestFeatureDetector 在一个测试期间换掉识别函数。换的是包级变量，用它的测试不能并行。
func useRequestFeatureDetector(t *testing.T, detect func([]byte) []string) {
	t.Helper()
	original := detectRequestFeatures
	detectRequestFeatures = detect
	t.Cleanup(func() { detectRequestFeatures = original })
}

// 识别过程 panic 时请求按没有任何特征继续，日志里不带请求内容。
func TestApplyRequestFeatureRouting_DetectionPanicIsContained(t *testing.T) {
	const secret = "TOP-SECRET-REQUEST-TEXT"
	body := []byte(`{"contents":[{"parts":[{"text":"` + secret + `"}]}]}`)

	for _, tc := range []struct {
		name      string
		detect    func([]byte) []string
		wantPanic string
	}{
		{
			name:      "index out of range",
			detect:    func(body []byte) []string { return []string{string(body[len(body):][len(body)])} },
			wantPanic: "index out of range",
		},
		{
			name:   "panic value quoting the body",
			detect: func(body []byte) []string { panic("cannot read " + string(body)) },
		},
		{
			name:   "error value quoting the body",
			detect: func(body []byte) []string { panic(fmt.Errorf("cannot read %s", body)) },
		},
		{
			name:   "error value",
			detect: func([]byte) []string { panic(errors.New("boom")) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useRequestFeatureDetector(t, tc.detect)
			core, logs := observer.New(zapcore.DebugLevel)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			request := c.Request

			require.NotPanics(t, func() { applyRequestFeatureRouting(c, zap.New(core), body) })

			require.Same(t, request, c.Request, "请求上下文不动")
			require.Empty(t, service.RequestFeaturesFromContext(c.Request.Context()))
			require.Len(t, logs.All(), 1)
			entry := logs.All()[0]
			require.Equal(t, zapcore.WarnLevel, entry.Level)
			require.Equal(t, "gateway.request_features_detection_panicked", entry.Message)
			fields := entry.ContextMap()
			require.EqualValues(t, len(body), fields["body_bytes"])
			require.NotEmpty(t, fields["panic_type"])
			require.Contains(t, fields["stack"], "detectRequestFeaturesSafely")
			if tc.wantPanic == "" {
				require.NotContains(t, fields, "panic")
			} else {
				require.Contains(t, fields["panic"], tc.wantPanic)
			}
			require.NotContains(t, fmt.Sprint(entry.Message, fields), secret, "日志里不能有请求内容")
		})
	}

	t.Run("without a logger", func(t *testing.T) {
		useRequestFeatureDetector(t, func([]byte) []string { panic("boom") })
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		require.NotPanics(t, func() { applyRequestFeatureRouting(c, nil, body) })
		require.Empty(t, service.RequestFeaturesFromContext(c.Request.Context()))
	})

	t.Run("the real detector is used by default", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		applyRequestFeatureRouting(c, nil, []byte(`{"input":[{"content":[{"type":"input_file","filename":"a.docx"}]}]}`))
		require.Equal(t, []string{service.RequestFeatureOfficeDocument}, service.RequestFeaturesFromContext(c.Request.Context()))
	})
}

// 入口层面：识别 panic 时请求照常选号、转发，和不带任何特征的请求走一样的路。
func TestGatewayEntries_RequestFeatureDetectionPanicDoesNotFailTheRequest(t *testing.T) {
	detect := func(body []byte) []string { return []string{string(body[len(body):][len(body)])} }

	for _, entry := range requestFeatureGenericEntries {
		t.Run("gemini group "+entry.name, func(t *testing.T) {
			useRequestFeatureDetector(t, detect)
			calls, rec, c := serveRequestFeatureGenericRequest(t, entry.path, entry.serve, entry.office, requestFeatureGenericDeclared, requestFeatureGenericUndeclared)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, []int64{requestFeatureGenericDeclared}, calls, "没有识别结果时按优先级选号")
			require.Empty(t, service.RequestFeaturesFromContext(c.Request.Context()))
		})
	}
	for _, entry := range requestFeatureRoutingEntries {
		t.Run("openai group "+entry.name, func(t *testing.T) {
			useRequestFeatureDetector(t, detect)
			calls, rec, c := serveRequestFeatureRoutingRequest(t, entry.path, entry.serve, entry.office,
				newRequestFeatureRoutingAccount(1, service.RequestFeatureOfficeDocument), newRequestFeatureRoutingAccount(2))
			require.NotEmpty(t, calls, "请求应当被转发：%s", rec.Body.String())
			require.Equal(t, int64(1), calls[0], "没有识别结果时按优先级选号")
			require.Empty(t, service.RequestFeaturesFromContext(c.Request.Context()))
			require.False(t, strings.Contains(rec.Body.String(), "Internal server error"), rec.Body.String())
		})
	}
}
