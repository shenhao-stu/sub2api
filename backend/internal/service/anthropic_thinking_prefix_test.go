//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestClaudePrefixMismatchNeedsOriginalConversation(t *testing.T) {
	const msg = "messages.3.content.0: Invalid `signature` in `thinking` block: thinking block is bound to the preceding conversation prefix"
	body := `{"type":"error","request_id":"synthetic_req","error":{"type":"invalid_request_error","message":"` + msg + `"}}`
	r := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(r)
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	svc := &GatewayService{}
	result, err := svc.handleErrorResponse(context.Background(), &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, c, &Account{Platform: PlatformAnthropic, Type: AccountTypeAPIKey}, "claude-opus-5-5")
	require.Nil(t, result)
	require.Error(t, err)
	require.Equal(t, 400, r.Code)
	require.Equal(t, "thinking_prefix_mismatch", gjson.Get(r.Body.String(), "error.code").String())
	require.Equal(t, "synthetic_req", gjson.Get(r.Body.String(), "request_id").String())
	require.Contains(t, gjson.Get(r.Body.String(), "error.message").String(), "original")
	require.False(t, svc.shouldRectifySignatureError(context.Background(), &Account{Type: AccountTypeAPIKey}, []byte(body), "claude-opus-5-5"))
}
