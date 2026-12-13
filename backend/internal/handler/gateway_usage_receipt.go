package handler

import (
	"errors"
	"net/http"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

const opsReceiptLookupMissKey = "ops_receipt_lookup_miss"

// KeyUsageReceipt reads one already-recorded request. It never starts generation,
// changes a balance, or accepts a caller-supplied owner/key ID.
func (h *GatewayHandler) KeyUsageReceipt(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	key, ok := middleware2.GetAPIKeyFromContext(c)
	if !ok || key == nil {
		h.errorResponse(c, http.StatusUnauthorized, "authentication_error", "Invalid API key")
		return
	}
	id := c.Param("request_id")
	if !service.ValidUsageReceiptID(id) {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Invalid receipt request ID")
		return
	}
	if h.usageService == nil {
		h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "Usage receipt is unavailable")
		return
	}
	lookup := h.usageService.GetAPIKeyUsageReceipt
	if c.GetHeader("X-Sub2API-Receipt-Version") == "4" {
		lookup = h.usageService.GetAPIKeyResponsesLedgerReceipt
	}
	receipt, err := lookup(c.Request.Context(), key.ID, id)
	if errors.Is(err, service.ErrUsageReceiptPending) {
		c.Header("Retry-After", "60")
		c.JSON(http.StatusAccepted, service.PendingUsageReceipt{
			Object:    "sub2api.usage_receipt",
			Version:   2,
			RequestID: id,
			State:     "pending",
		})
		return
	}
	if errors.Is(err, service.ErrUsageLogNotFound) {
		// A key-scoped lookup miss carries no usage evidence. Keep the 404 for
		// reconciliation, without counting each poll as a failed model request.
		c.Set(opsReceiptLookupMissKey, true)
		h.errorResponseWithCode(c, http.StatusNotFound, "not_found_error", "usage_receipt_not_found", "No recorded final usage receipt for this request")
		return
	}
	if err != nil {
		h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "Usage receipt is unavailable")
		return
	}
	if receipt != nil && receipt.Version == 4 && receipt.FastCharged {
		c.Header("X-Sub2API-Fast-Charged", "1")
	}
	if receipt != nil && receipt.Version == 4 && receipt.UseReturnedTier && !receipt.FastCharged {
		c.Header("X-Sub2API-Unpriced-Tier", "use-returned")
	}
	c.JSON(http.StatusOK, receipt)
}
