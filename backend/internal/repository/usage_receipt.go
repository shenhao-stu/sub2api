package repository

import (
	"context"
	"errors"
	"log/slog"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (r *usageLogRepository) GetUsageReceipt(ctx context.Context, apiKeyID int64, requestID string) (*service.UsageReceipt, error) {
	if apiKeyID <= 0 || !service.ValidUsageReceiptID(requestID) {
		return nil, service.ErrUsageLogNotFound
	}
	// Existing PG evidence remains authoritative when the new journal has a
	// filesystem failure. Do not make healthy v1/v2 reads depend on local disk.
	receipt, readErr := r.readUsageReceipt(ctx, apiKeyID, requestID)
	// A pending v2 envelope is still durable evidence that belongs to the
	// journal-recovery path. Treat it like a missing final receipt here so an
	// immutable journal final can be reconciled, while preserving the pending
	// sentinel when no final evidence exists. Database/I/O errors remain fatal.
	if readErr != nil &&
		!errors.Is(readErr, service.ErrUsageLogNotFound) &&
		!errors.Is(readErr, service.ErrUsageReceiptPending) {
		return nil, readErr
	}
	// This runs only behind the existing authenticated key-scoped endpoint.
	// Recovery performs the original immutable CAS; it never dispatches a model,
	// creates a claim, changes prices or invokes the usage billing pipeline.
	if r.chatJournal != nil {
		final, err := r.chatJournal.load(apiKeyID, requestID)
		if err != nil {
			if receipt != nil && !errors.Is(err, service.ErrChatReceiptConflict) {
				slog.Error("provider_chat_usage_receipt_journal_read_failed_pg_available", "api_key_id", apiKeyID, "request_id", requestID)
				return receipt, nil
			}
			return nil, err
		}
		if final != nil {
			if final.Receipt.Version != 2 {
				return nil, service.ErrChatReceiptConflict
			}
			if receipt != nil {
				err = r.confirmChatReceiptEnvelope(ctx, *final)
			} else {
				err = r.completeChatReceiptEnvelope(ctx, *final)
			}
			if err != nil {
				return nil, err
			}
			r.removeConfirmedChatJournal(*final)
			return final.Receipt, nil
		}
		if receipt == nil {
			// Another authenticated reader may have committed and removed the
			// journal after our first pending snapshot. Read once more; never
			// recreate the claim or reuse the stale not-found observation.
			receipt, readErr = r.readUsageReceipt(ctx, apiKeyID, requestID)
			if readErr != nil && !errors.Is(readErr, service.ErrUsageLogNotFound) && !errors.Is(readErr, service.ErrUsageReceiptPending) {
				return nil, readErr
			}
		}
	}
	receipt, readErr = r.recoverAnthropicReceipt(ctx, apiKeyID, requestID, receipt, readErr)
	// A Gemini disk failure cannot shadow another protocol's receipt or claim.
	if r.agyJournal == nil || (readErr != nil && !errors.Is(readErr, service.ErrUsageLogNotFound)) || (receipt != nil && receipt.InboundEndpoint != service.AGYNativeReceiptEndpoint) {
		return receipt, readErr
	}
	e, err := r.agyJournal.load(apiKeyID, requestID)
	if err != nil {
		if receipt != nil && !errors.Is(err, service.ErrChatReceiptConflict) {
			return receipt, nil
		}
		return nil, err
	}
	if e == nil {
		return receipt, readErr
	}
	if !validWireFinalEnvelope(*e) || !service.ValidateAGYNativeReceipt(e.Receipt) {
		return nil, service.ErrChatReceiptConflict
	}
	if err := r.saveWireFinal(ctx, *e); err != nil {
		return nil, err
	}
	removeWireFinalJournal(r.agyJournal, *e)
	return e.Receipt, nil
}

func (r *usageLogRepository) readUsageReceipt(ctx context.Context, apiKeyID int64, requestID string) (*service.UsageReceipt, error) {
	var payload []byte
	rows, err := r.sql.QueryContext(ctx, `SELECT payload FROM provider_usage_receipts WHERE api_key_id=$1 AND request_id=$2`, apiKeyID, requestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, service.ErrUsageLogNotFound
	}
	if err = rows.Scan(&payload); err != nil {
		return nil, err
	}
	return decodeProviderReceipt(payload, apiKeyID, requestID)
}

func (r *usageLogRepository) SaveUsageReceipt(ctx context.Context, apiKeyID int64, receipt *service.UsageReceipt) error {
	return r.persistWireReceipt(ctx, apiKeyID, receipt)
}
