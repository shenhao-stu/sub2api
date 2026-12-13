package repository

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Optional build configuration, comma-separated group/account pairs. No
// account identifier or cost is returned to the receipt consumer. Empty by
// default. Remove a route here when its supplier provides settlement evidence.
var unpricedCodexRoutes string

func useReturnedTier(group, account int64) bool {
	if group <= 0 || account <= 0 || unpricedCodexRoutes == "" {
		return false
	}
	pair := strconv.FormatInt(group, 10) + "/" + strconv.FormatInt(account, 10)
	for _, tag := range strings.Split(unpricedCodexRoutes, ",") {
		if tag == pair {
			return true
		}
	}
	return false
}

// The usage row and the billing transaction are written separately. Require both
// for this exact key and server-generated request id. A zero-cost estimate, an
// absent row, or a pending wire receipt alone cannot close a reservation.
func (r *usageLogRepository) GetResponsesLedgerReceipt(ctx context.Context, key int64, id string) (*service.UsageReceipt, error) {
	const query = `SELECT u.model, u.input_tokens, u.output_tokens, u.cache_read_tokens,
     COALESCE(u.service_tier,''),u.created_at,u.inbound_endpoint,COALESCE(u.billing_tier,''),COALESCE(u.group_id,0),COALESCE(u.account_id,0)
 FROM usage_logs u WHERE u.api_key_id=$1 AND u.request_id='client:'||$2
 AND NOT EXISTS (SELECT 1 FROM usage_logs other WHERE other.api_key_id=u.api_key_id AND other.request_id=u.request_id AND other.id<>u.id)
 AND u.model ~ '^gpt-[0-9]+([.][0-9]+)?-(sol|astra|terra|luna)$' AND u.requested_model=u.model AND u.upstream_model=u.model
 AND ((u.inbound_endpoint='/v1/responses' AND u.upstream_endpoint=u.inbound_endpoint)
   OR (u.inbound_endpoint='/v1/chat/completions' AND u.upstream_endpoint IN ('/v1/chat/completions','/v1/responses')))
 AND u.billing_mode='token' AND NOT u.openai_ws_mode
 AND u.cache_creation_tokens=0 AND u.cache_creation_5m_tokens=0 AND u.cache_creation_1h_tokens=0
 AND u.cache_creation_30m_tokens=0 AND u.cache_creation_12h_tokens=0
 AND u.image_input_tokens=0 AND u.image_output_tokens=0 AND u.image_count=0 AND u.video_count=0
 AND u.input_tokens>=0 AND u.output_tokens>=0 AND u.cache_read_tokens>=0
 AND (EXISTS (SELECT 1 FROM usage_billing_dedup d WHERE d.api_key_id=u.api_key_id AND d.request_id=u.request_id)
  OR EXISTS (SELECT 1 FROM usage_billing_dedup_archive d WHERE d.api_key_id=u.api_key_id AND d.request_id=u.request_id))
 AND ((u.actual_cost>0 AND u.total_cost>0 AND GREATEST(u.input_tokens,u.output_tokens,u.cache_read_tokens)>0)
   OR (u.actual_cost=0 AND u.total_cost=0 AND u.input_cost=0 AND u.output_cost=0 AND u.cache_read_cost=0 AND u.cache_creation_cost=0
    AND u.input_tokens=0 AND u.output_tokens=0 AND u.cache_read_tokens=0
    AND EXISTS (SELECT 1 FROM ops_error_logs e WHERE e.client_request_id=$2 AND e.api_key_id=u.api_key_id AND e.group_id=u.group_id
      AND e.account_id=u.account_id AND e.model=u.model AND (e.status_code=400 OR e.status_code BETWEEN 500 AND 599))))
 AND NOT EXISTS (SELECT 1 FROM provider_usage_receipts p WHERE p.api_key_id=u.api_key_id AND p.request_id=$2::text::uuid)`
	receipt := service.UsageReceipt{Version: 4, Object: "sub2api.usage_receipt", Source: service.ChatLedgerReceiptSource, RequestID: id, BillingMode: "token", TerminalState: "ledger_committed"}
	var priceTier string
	var group, account int64
	err := scanSingleRow(ctx, r.sql, query, []any{key, id}, &receipt.Model, &receipt.InputTokens, &receipt.OutputTokens, &receipt.CacheReadTokens, &receipt.ServiceTier, &receipt.RecordedAt, &receipt.InboundEndpoint, &priceTier, &group, &account)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrUsageLogNotFound
	}
	if err != nil {
		return nil, err
	}
	if receipt.ServiceTier == "fast" {
		receipt.ServiceTier = "priority"
	}
	receipt.FastCharged = priceTier == service.CodexFastChargedTier && receipt.ServiceTier == "priority" && (receipt.InputTokens > 0 || receipt.OutputTokens > 0 || receipt.CacheReadTokens > 0)
	// Only a positive, committed, identity-bound token meter can inherit
	// the serving tier. The forwarding service still requires a terminal tier.
	receipt.UseReturnedTier = !receipt.FastCharged && useReturnedTier(group, account) && (receipt.InputTokens > 0 || receipt.OutputTokens > 0 || receipt.CacheReadTokens > 0)
	return &receipt, nil
}
