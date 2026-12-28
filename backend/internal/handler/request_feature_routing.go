package handler

import (
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// applyRequestFeatureRouting 识别请求体里影响选号的特征（如内联的 Office 文档）并记入请求
// 上下文，之后的选号、粘性会话与换号都据此跳过声明承接不了的账号。须在选号前调用。
func applyRequestFeatureRouting(c *gin.Context, reqLog *zap.Logger, body []byte) {
	features := service.DetectRequestFeatures(body)
	if len(features) == 0 {
		return
	}
	c.Request = c.Request.WithContext(service.WithRequestFeatures(c.Request.Context(), features))
	if reqLog != nil {
		reqLog.Info("gateway.request_features_detected", zap.Strings("features", features))
	}
}
