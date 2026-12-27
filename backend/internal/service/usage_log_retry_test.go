//go:build unit

package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type directUsageRetryStub struct {
	openAIRecordUsageBestEffortLogRepoStub
	primary   context.Context
	retry     context.Context
	calls     int
	cause     error
	remaining time.Duration
}

func (s *directUsageRetryStub) CreateBestEffort(ctx context.Context, log *UsageLog) error {
	s.primary = ctx
	return s.openAIRecordUsageBestEffortLogRepoStub.CreateBestEffort(ctx, log)
}

func (s *directUsageRetryStub) RetryUsageLog(ctx context.Context, cause error) error {
	s.calls++
	s.retry = ctx
	s.cause = cause
	deadline, _ := ctx.Deadline()
	s.remaining = time.Until(deadline)
	return context.DeadlineExceeded
}

func TestUsageLogRetryFreshBoundedAndNeverRebills(t *testing.T) {
	repo := &directUsageRetryStub{}
	repo.bestEffortErr = MarkUsageLogCreateDropped(context.DeadlineExceeded)
	billing := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: true}}
	svc := newGatewayRecordUsageServiceWithBillingRepoForTest(repo, billing, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := svc.RecordUsage(ctx, &RecordUsageInput{
		Result: &ForwardResult{RequestID: "client:abc", Usage: ClaudeUsage{InputTokens: 10, OutputTokens: 6}, Model: "claude-sonnet-4", Duration: time.Second},
		APIKey: &APIKey{ID: 508}, User: &User{ID: 608}, Account: &Account{ID: 708},
	})
	require.NoError(t, err)
	require.Equal(t, 1, billing.calls)
	require.Equal(t, 1, repo.bestEffortCalls)
	require.Equal(t, 1, repo.calls)
	require.Equal(t, 0, repo.createCalls)
	require.Same(t, repo.bestEffortErr, repo.cause)
	require.NotSame(t, repo.primary, repo.retry)
	require.Positive(t, repo.remaining)
	require.LessOrEqual(t, repo.remaining, 2*time.Second)
}

func TestUsageLogRetrySkipsInvalidKeysAndSuccessfulBatch(t *testing.T) {
	repo := &directUsageRetryStub{}
	repo.bestEffortErr = context.DeadlineExceeded
	for _, row := range []UsageLog{{RequestID: " ", APIKeyID: 1}, {RequestID: "ok", APIKeyID: -1}, {RequestID: "ok"}, {RequestID: strings.Repeat("a", 65), APIKeyID: 1}, {RequestID: "a\x00b", APIKeyID: 1}, {RequestID: "x\xff", APIKeyID: 1}} {
		writeUsageLogBestEffort(context.Background(), repo, &row, "test")
	}
	repo.bestEffortErr = nil
	writeUsageLogBestEffort(context.Background(), repo, &UsageLog{APIKeyID: 1, RequestID: "ok"}, "test")
	require.Equal(t, 7, repo.bestEffortCalls)
	require.Zero(t, repo.calls)
	require.Zero(t, repo.createCalls)
}
