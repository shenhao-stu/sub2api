package repository

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	_ "github.com/lib/pq"
)

func TestCodexCommittedUsageOnly(t *testing.T) {
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("isolated PG required")
	}
	u, err := url.Parse(dsn)
	if err != nil || u.Path != "/relay_status_test" {
		t.Fatal("isolated database required")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	id := "9db043ef-6254-4253-adb2-7a2392f34262"
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`SET search_path=pg_temp;
 CREATE TEMP TABLE usage_logs AS SELECT 1 id,12 api_key_id,23 group_id,34 account_id,'client:` + id + `'::text request_id,'gpt-6.2-sol'::text model,'gpt-6.2-sol'::text requested_model,'gpt-6.2-sol'::text upstream_model,
 '/v1/chat/completions'::text inbound_endpoint,'/v1/responses'::text upstream_endpoint,'token'::text billing_mode,false openai_ws_mode,
 0 cache_creation_tokens,0 cache_creation_5m_tokens,0 cache_creation_1h_tokens,0 cache_creation_30m_tokens,0 cache_creation_12h_tokens,0 image_input_tokens,0 image_output_tokens,0 image_count,0 video_count,
 0 input_tokens,0 output_tokens,0 cache_read_tokens,0 input_cost,0 output_cost,0 cache_read_cost,0 cache_creation_cost,0 actual_cost,0 total_cost,NULL::text service_tier,NULL::text billing_tier,now() created_at;
 CREATE TEMP TABLE usage_billing_dedup(api_key_id int,request_id text);
 CREATE TEMP TABLE usage_billing_dedup_archive(LIKE usage_billing_dedup);
 CREATE TEMP TABLE provider_usage_receipts(api_key_id int,request_id uuid);
 CREATE TEMP TABLE ops_error_logs(client_request_id text,api_key_id int,group_id int,account_id int,model text,status_code int);`)
	repo := &usageLogRepository{sql: db, db: db}
	check := func(key int64, want int) {
		t.Helper()
		r, err := repo.GetResponsesLedgerReceipt(context.Background(), key, id)
		if want < 0 {
			if r != nil || !errors.Is(err, service.ErrUsageLogNotFound) {
				t.Fatalf("wanted unresolved, got %+v %v", r, err)
			}
			return
		}
		if err != nil || r == nil || r.OutputTokens != want || r.TerminalState != "ledger_committed" || r.InboundEndpoint != "/v1/chat/completions" || r.Version != 4 {
			t.Fatalf("invalid receipt %+v %v", r, err)
		}
	}
	check(12, -1)
	exec("INSERT INTO usage_billing_dedup SELECT api_key_id,request_id FROM usage_logs")
	check(12, -1)
	exec("INSERT INTO ops_error_logs SELECT substr(request_id,8),api_key_id,group_id,account_id,model,400 FROM usage_logs")
	check(12, 0)
	check(13, -1)
	old := unpricedCodexRoutes
	t.Cleanup(func() { unpricedCodexRoutes = old })
	unpricedCodexRoutes = "23/34,24/34"
	policy := func(want bool) {
		t.Helper()
		r, err := repo.GetResponsesLedgerReceipt(t.Context(), 12, id)
		if err != nil || r == nil || r.UseReturnedTier != want {
			t.Fatalf("policy mismatch: %+v %v", r, err)
		}
	}
	policy(false)
	checkFast := func(want bool) {
		t.Helper()
		r, err := repo.GetResponsesLedgerReceipt(context.Background(), 12, id)
		if err != nil || r == nil || r.FastCharged != want {
			t.Fatalf("Fast evidence: %+v %v", r, err)
		}
	}
	exec("UPDATE usage_logs SET service_tier='priority',billing_tier='codex_fast_charged'")
	checkFast(false)
	exec("UPDATE usage_logs SET billing_tier=NULL")
	exec("UPDATE ops_error_logs SET status_code=502")
	check(12, 0)
	exec("UPDATE usage_logs SET output_tokens=8")
	check(12, -1)
	exec("UPDATE usage_logs SET actual_cost=1,total_cost=1,output_cost=1")
	check(12, 8)
	policy(true)
	exec("UPDATE usage_logs SET service_tier=NULL")
	policy(true)
	exec("UPDATE usage_logs SET account_id=340")
	policy(false)
	exec("UPDATE usage_logs SET group_id=22,account_id=34")
	policy(false)
	exec("UPDATE usage_logs SET group_id=23,service_tier='priority'")
	exec("INSERT INTO usage_billing_dedup_archive SELECT * FROM usage_billing_dedup; DELETE FROM usage_billing_dedup")
	check(12, 8)
	checkFast(false)
	exec("UPDATE usage_logs SET billing_tier='codex_fast_charged'")
	checkFast(true)
	policy(false)
	exec("UPDATE usage_logs SET service_tier='default'")
	checkFast(false)
	exec("UPDATE usage_logs SET upstream_model='other'")
	check(12, -1)
	exec("UPDATE usage_logs SET upstream_model=model; INSERT INTO usage_logs SELECT * FROM usage_logs; UPDATE usage_logs SET id=2 WHERE ctid=(SELECT max(ctid) FROM usage_logs)")
	check(12, -1)
}
