package repository

import (
	"context"
	"database/sql/driver"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

const directUsageLogSQL = `^INSERT INTO usage_logs .* VALUES .* ON CONFLICT \(request_id, api_key_id\) DO NOTHING$`

func TestUsageLogRetryOneSnapshotPerFailedKey(t *testing.T) {
	db, mock := newSQLMock(t)
	repo := newUsageLogRepositoryWithSQL(nil, db)
	prepare := func(apiKey int64, cost float64) usageLogBestEffortRequest {
		row := service.UsageLog{RequestID: "client:abc", APIKeyID: apiKey, ActualCost: cost, Model: "gemini-4-carbon"}
		return usageLogBestEffortRequest{prepared: prepareUsageLogInsert(&row), apiKeyID: apiKey, resultCh: make(chan error, 1)}
	}
	first, duplicate, other := prepare(11, 0.25), prepare(11, 1), prepare(12, 0.5)
	mock.ExpectExec("WITH input").WillReturnError(context.DeadlineExceeded)
	repo.flushBestEffortBatch(db, []usageLogBestEffortRequest{first, duplicate, other})
	a, b, c := <-first.resultCh, <-duplicate.resultCh, <-other.resultCh
	require.ErrorIs(t, a, context.DeadlineExceeded)
	require.Same(t, a, b)
	require.NotSame(t, a, c)
	for i, req := range []usageLogBestEffortRequest{first, other} {
		args := make([]driver.Value, len(req.prepared.args))
		for j, arg := range req.prepared.args {
			args[j] = arg
		}
		// One late conflict (0 rows affected) and one fresh insert. No UPDATE or SELECT.
		mock.ExpectExec(directUsageLogSQL).WithArgs(args...).WillReturnResult(sqlmock.NewResult(0, int64(i)))
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, cause := range []error{a, b} {
		wg.Add(1)
		go func(err error) { defer wg.Done(); errs <- repo.RetryUsageLog(ctx, err) }(cause)
	}
	wg.Wait()
	require.NoError(t, <-errs)
	require.NoError(t, <-errs)
	require.NoError(t, repo.RetryUsageLog(ctx, c))
	require.Nil(t, repo.createBatchCh)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUsageLogRetryDroppedBoundedAndNoRequeue(t *testing.T) {
	db, mock := newSQLMock(t)
	repo := newUsageLogRepositoryWithSQL(nil, db)
	repo.bestEffortBatchCh = make(chan usageLogBestEffortRequest)
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	row := &service.UsageLog{RequestID: "client:timeout", APIKeyID: 7}
	cause := repo.CreateBestEffort(expired, row)
	require.True(t, service.IsUsageLogCreateDropped(cause))
	require.ErrorIs(t, cause, context.Canceled)
	mock.ExpectExec(directUsageLogSQL).WillReturnError(context.DeadlineExceeded)
	for range 2 {
		require.ErrorIs(t, repo.RetryUsageLog(context.Background(), cause), context.DeadlineExceeded)
	}
	require.Empty(t, repo.logRetrySlots)
	require.Equal(t, 2, cap(repo.logRetrySlots))
	for range cap(repo.logRetrySlots) {
		repo.logRetrySlots <- struct{}{}
	}
	cause = repo.CreateBestEffort(expired, row)
	ctx, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	require.ErrorIs(t, repo.RetryUsageLog(ctx, cause), context.DeadlineExceeded)
	require.Nil(t, repo.createBatchCh)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUsageLogRetryRejectsUnkeyedOrUnrelatedFailure(t *testing.T) {
	db, mock := newSQLMock(t)
	repo := newUsageLogRepositoryWithSQL(nil, db)
	ctx := context.Background()
	other := errors.New("non-batch failure")
	require.ErrorIs(t, repo.RetryUsageLog(ctx, other), other)
	for _, row := range []service.UsageLog{{RequestID: " ", APIKeyID: 1}, {RequestID: "ok", APIKeyID: 0}, {RequestID: "ok", APIKeyID: 1}} {
		cause := &usageLogBatchFailure{repo: repo, cause: other, prepared: prepareUsageLogInsert(&row), apiKeyID: row.APIKeyID}
		if row.RequestID == "ok" && row.APIKeyID > 0 {
			ctx = dbent.NewTxContext(ctx, &dbent.Tx{})
		}
		require.Same(t, cause, repo.RetryUsageLog(ctx, cause))
	}
	require.NoError(t, mock.ExpectationsWereMet())
}
