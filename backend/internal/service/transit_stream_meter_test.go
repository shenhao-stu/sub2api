//go:build unit

package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

type transitMeterRepo struct {
	openAIRecordUsageLogRepoStub
	receipts []UsageReceipt
}

func (repo *transitMeterRepo) SaveUsageReceipt(_ context.Context, _ int64, r *UsageReceipt) error {
	repo.receipts = append(repo.receipts, *r)
	return nil
}

// Anonymous counter fixtures only. A cache write is distinct from both a
// prompt and a read, even when the provider supplies a large 1h cache.
func TestTransitStreamMeterLedger(t *testing.T) {
	for _, tc := range []struct{ writes, output, reads int }{{204561, 764, 0}, {108247, 29311, 0}, {122865, 25198, 0}, {348, 152, 3289}} {
		t.Run(fmt.Sprint(tc.writes), func(t *testing.T) {
			repo := &transitMeterRepo{}
			bill := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: true}}
			svc := newGatewayRecordUsageServiceWithBillingRepoForTest(repo, bill, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{})
			var u ClaudeUsage
			parseSSEUsagePassthrough(fmt.Sprintf(`{"type":"message_start","message":{"usage":{"input_tokens":2,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d,"cache_creation":{"ephemeral_1h_input_tokens":%d}}}}`, tc.reads, tc.writes, tc.writes), &u)
			require.Nil(t, u.receiptMeasured)
			delta := fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":%d}}`, tc.output)
			parseSSEUsagePassthrough(delta, &u)
			parseSSEUsagePassthrough(delta, &u)
			parseSSEUsagePassthrough(`{"type":"message_stop"}`, &u)
			const rid = "2c4e888b-836b-4992-9ff1-dc1699488902"
			ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, rid)
			err := svc.RecordUsage(ctx, &RecordUsageInput{Result: &ForwardResult{Usage: u, Stream: true, Model: "claude-fable-5-2", Duration: time.Second}, APIKey: &APIKey{ID: 501, Quota: 100}, User: &User{ID: 601}, Account: &Account{ID: 701, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Extra: map[string]any{"anthropic_passthrough": true}}, ForceCacheBilling: false})
			require.NoError(t, err)
			require.Len(t, repo.receipts, 1)
			r := repo.receipts[0]
			require.Equal(t, rid, r.RequestID)
			require.Equal(t, []int{2, tc.reads, tc.writes, tc.writes, tc.output}, []int{r.InputTokens, r.CacheReadTokens, r.CacheCreationTokens, r.CacheCreation1hTokens, r.OutputTokens})
			require.Equal(t, 1, bill.calls)
			require.NotNil(t, bill.lastCmd)
			require.Equal(t, "client:"+rid, bill.lastCmd.RequestID)
			require.Equal(t, r.InputTokens, bill.lastCmd.InputTokens)
			require.Equal(t, r.CacheReadTokens, bill.lastCmd.CacheReadTokens)
			require.Equal(t, r.CacheCreationTokens, bill.lastCmd.CacheCreationTokens)
			require.Equal(t, 1, repo.calls)
			require.Equal(t, r.InputTokens, repo.lastLog.InputTokens)
			require.Equal(t, r.CacheReadTokens, repo.lastLog.CacheReadTokens)
			require.Equal(t, r.CacheCreation1hTokens, repo.lastLog.CacheCreation1hTokens)
			require.Equal(t, r.OutputTokens, repo.lastLog.OutputTokens)
		})
	}
}
