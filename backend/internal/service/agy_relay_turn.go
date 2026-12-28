package service

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// A client-supplied turn identifier cannot identify a relay response.
func agyOpsID(c *gin.Context, a *Account, h http.Header) string {
	if c == nil || c.Request == nil {
		return ""
	}
	for name := range c.Request.Header {
		if strings.EqualFold(name, agyReceiptHeader) {
			return ""
		}
	}
	return agyReceiptTurn(a, h)
}
