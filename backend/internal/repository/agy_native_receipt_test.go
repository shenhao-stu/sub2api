package repository

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func agyV1Fixture() *service.UsageReceipt {
	return &service.UsageReceipt{Object: "sub2api.usage_receipt", Version: 1, Source: "wire_final", RequestID: uuid.NewString(), Model: "gemini-4-carbon", InputTokens: 820, CacheReadTokens: 80, OutputTokens: 39, ReasoningTokens: 2, BillingMode: "token", InboundEndpoint: service.AGYNativeReceiptEndpoint, RecordedAt: time.Now().UTC().Truncate(time.Microsecond)}
}

func TestAGYNativeRejectsOtherMeterAndEndpoint(t *testing.T) {
	v := agyV1Fixture()
	_, err := anthropicReceiptEnvelope(11, v)
	require.ErrorIs(t, err, service.ErrChatReceiptConflict)
	good, err := wireFinalEnvelope(11, v)
	require.NoError(t, err)
	require.True(t, validJournalEnvelope(good))
	good.Claim.Endpoint = "/v1/messages"
	require.False(t, validJournalEnvelope(good))
	for _, fn := range []func(*service.UsageReceipt){
		func(v *service.UsageReceipt) { v.CacheCreationTokens = 1 },
		func(v *service.UsageReceipt) { v.WebSearchCalls = 1 },
		func(v *service.UsageReceipt) { v.ReasoningTokens = v.OutputTokens },
		func(v *service.UsageReceipt) { v.CacheReadTokens = -1 },
		func(v *service.UsageReceipt) { v.ServiceTier = "priority" },
		func(v *service.UsageReceipt) { v.Model = "gemini-4-neon" },
		func(v *service.UsageReceipt) { v.Source = "usage_log" },
		func(v *service.UsageReceipt) { v.TerminalState = "incomplete" },
		func(v *service.UsageReceipt) { v.HTTPStatus = 502 },
		func(v *service.UsageReceipt) { v.Version = 2 },
		func(v *service.UsageReceipt) { v.RecordedAt = time.Time{} },
	} {
		r := agyV1Fixture()
		fn(r)
		_, err := wireFinalEnvelope(11, r)
		require.ErrorIs(t, err, service.ErrChatReceiptConflict)
		b, err := json.Marshal(r)
		require.NoError(t, err)
		_, err = decodeProviderReceipt(b, 11, r.RequestID)
		require.ErrorIs(t, err, service.ErrChatReceiptConflict)
	}
}

func TestAGYNativeJournalRecoveryAndImmutableCAS(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	cfg := &config.Config{}
	cfg.Gateway.ChatUsageReceiptJournalDir = filepath.Join(parent, "receipt")
	repo := ProvideUsageLogRepository(nil, nil, cfg).(*usageLogRepository)
	require.NoError(t, repo.agyJournalErr)
	require.NotNil(t, repo.agyJournal)
	require.Equal(t, cfg.Gateway.ChatUsageReceiptJournalDir+".gemini-v1", repo.agyJournal.dir)
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	r := newUsageLogRepositoryWithSQL(nil, db)
	r.agyJournal = repo.agyJournal
	ctx := context.Background()
	v := agyV1Fixture()
	mock.ExpectExec("INSERT INTO provider_usage_receipts").WillReturnError(errors.New("synthetic outage"))
	require.Error(t, r.SaveUsageReceipt(ctx, 11, v))
	for _, j := range []*chatReceiptJournal{repo.chatJournal, repo.anthropicJournal} {
		prior, err := j.load(11, v.RequestID)
		require.NoError(t, err)
		require.Nil(t, prior)
	}
	r.agyJournal, err = newChatReceiptJournal(repo.agyJournal.dir)
	require.NoError(t, err)
	prior, err := r.agyJournal.load(11, v.RequestID)
	require.NoError(t, err)
	require.NotNil(t, prior)
	require.Equal(t, v, prior.Receipt)
	other, err := r.agyJournal.load(12, v.RequestID)
	require.NoError(t, err)
	require.Nil(t, other)
	changed := *v
	changed.OutputTokens++
	require.ErrorIs(t, r.SaveUsageReceipt(ctx, 11, &changed), service.ErrChatReceiptConflict)
	mock.ExpectQuery("SELECT payload FROM provider_usage_receipts").WithArgs(11, v.RequestID).WillReturnRows(sqlmock.NewRows([]string{"payload"}))
	mock.ExpectExec("INSERT INTO provider_usage_receipts .*ON CONFLICT .*DO NOTHING").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery("SELECT .*recorded_at").WillReturnRows(sqlmock.NewRows([]string{"equal"}).AddRow(true))
	recovered, err := r.GetUsageReceipt(ctx, 11, v.RequestID)
	require.NoError(t, err)
	require.Equal(t, v, recovered)
	prior, err = r.agyJournal.load(11, v.RequestID)
	require.NoError(t, err)
	require.Nil(t, prior)
	mock.ExpectExec("INSERT INTO provider_usage_receipts .*ON CONFLICT .*DO NOTHING").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT .*recorded_at").WillReturnRows(sqlmock.NewRows([]string{"equal"}).AddRow(false))
	require.ErrorIs(t, r.SaveUsageReceipt(ctx, 11, &changed), service.ErrChatReceiptConflict)
	require.NoError(t, mock.ExpectationsWereMet())
}
