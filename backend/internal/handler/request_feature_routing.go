package handler

import (
	"fmt"
	"runtime"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// detectRequestFeatures 是识别请求特征用的函数。测试里把它换成会 panic 的，验证识别出错
// 不影响请求。
var detectRequestFeatures = service.DetectRequestFeatures

// applyRequestFeatureRouting 识别请求体里影响选号的特征（如内联的 Office 文档）并记入请求
// 上下文，之后的选号、粘性会话与换号都据此跳过声明承接不了的账号。须在选号前调用。
func applyRequestFeatureRouting(c *gin.Context, reqLog *zap.Logger, body []byte) {
	features := detectRequestFeaturesSafely(reqLog, body)
	if len(features) == 0 {
		return
	}
	c.Request = c.Request.WithContext(service.WithRequestFeatures(c.Request.Context(), features))
	if reqLog != nil {
		reqLog.Info("gateway.request_features_detected", zap.Strings("features", features))
	}
}

// detectRequestFeaturesSafely 调用识别函数。识别只是给选号的提示，它自己出错不该让请求
// 失败：识别过程 panic 时按没有任何特征继续，请求照常选号、转发。没有这一层的话，panic 会
// 被入口或全局的 recover 接住，这个请求以 500 结束，同样的请求体重试多少次都一样。
func detectRequestFeaturesSafely(reqLog *zap.Logger, body []byte) (features []string) {
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}
		features = nil
		if reqLog == nil {
			return
		}
		// panic 的值可能带着请求体的片段，只记它的类型。运行时错误（越界、空指针）的文字里
		// 只有下标和长度，一并记下；调用栈只有函数名和行号。
		fields := []zap.Field{
			zap.String("panic_type", fmt.Sprintf("%T", recovered)),
			zap.Int("body_bytes", len(body)),
			zap.Stack("stack"),
		}
		if runtimeErr, ok := recovered.(runtime.Error); ok {
			fields = append(fields, zap.String("panic", runtimeErr.Error()))
		}
		reqLog.Warn("gateway.request_features_detection_panicked", fields...)
	}()
	return detectRequestFeatures(body)
}
