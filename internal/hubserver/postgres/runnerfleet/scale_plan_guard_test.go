package runnerfleet_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/billingrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestPostgresHotRetentionAndSessionPlans(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()
	org := tracker.OrganizationID("org_plan_guard")
	now := pgstoretest.HistoryAt()

	pgstoretest.SeedLeaseFamily(t, repository, org)
	lease := pgstoretest.ClaimLease(t, repository, org, pgstoretest.LeaseClaim(1))
	objects := eventstore.NewContent(pgstoretest.NewHistoryObjects())
	payload, err := objects.PreparePayload(ctx, org, []byte(`{"attempt_id":"attempt_plan"}`))
	if err != nil {
		t.Fatal(err)
	}
	event := pgstoretest.AttemptEvent(lease)
	event.PayloadObjectKey = payload.Key
	event.PayloadReference = payload
	if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
		_, _, err := w.RecordAttemptEvent(ctx, event)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO runner_sessions(organization_id,project_id,issue_id,attempt_id,start_key,started_at,completed_at,backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,worker_reaped_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
		SELECT $1,$2,'wi_plan',$3,'sk_'||n,$4,$4,'host','host','host_validation','','p1','completed',n,$4,'k_'||n,repeat('a',64),10,10
		FROM generate_series(1,2000) n`, org, lease.ProjectID, event.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO runner_sessions(organization_id,project_id,issue_id,attempt_id,start_key,started_at,backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
		VALUES($1,$2,'wi_plan',$3,'sk_live',$4,'host','host','code','m','p1','running',42,'k_live',repeat('b',64),10,10)`,
		org, lease.ProjectID, event.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO hosted_usage_receipts(organization_id,receipt_id,window_start,metric,amount)
		SELECT $1,'rcpt_'||n,$2::timestamptz - (n || ' minutes')::interval,CASE WHEN n%2=0 THEN 'http_requests' ELSE 'heartbeats' END,1
		FROM generate_series(1,20000) n`, org, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO hosted_usage_windows(organization_id,window_start,metric,amount)
		SELECT $1,$2::timestamptz - (n || ' minutes')::interval,CASE WHEN n%2=0 THEN 'http_requests' ELSE 'heartbeats' END,1
		FROM generate_series(1,20000) n`, org, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `ANALYZE runner_sessions, hosted_usage_receipts, hosted_usage_windows`); err != nil {
		t.Fatal(err)
	}

	assertNoSeqScan := func(t *testing.T, table, wantIndex, query string, args ...any) {
		t.Helper()
		tx, err := admin.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE detent_runtime_v2`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id',$1,true)`, string(org)); err != nil {
			t.Fatal(err)
		}
		var raw string
		if err := tx.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var plans []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(raw), &plans); err != nil {
			t.Fatal(err)
		}
		var walk func(map[string]any)
		walk = func(node map[string]any) {
			if node["Node Type"] == "Seq Scan" && node["Relation Name"] == table {
				t.Fatalf("unexpected Seq Scan on %s:\n%s", table, raw)
			}
			if children, ok := node["Plans"].([]any); ok {
				for _, child := range children {
					if m, ok := child.(map[string]any); ok {
						walk(m)
					}
				}
			}
		}
		for _, p := range plans {
			walk(p.Plan)
		}
		if !strings.Contains(raw, wantIndex) {
			t.Fatalf("expected index %q on %s:\n%s", wantIndex, table, raw)
		}
	}

	t.Run("runner_session_processes", func(t *testing.T) {
		assertNoSeqScan(t, "runner_sessions", "runner_sessions_unreaped_workers_idx",
			runnerfleet.RunnerSessionProcessesSQL, org, lease.ProjectID, lease.MachineID, "", 100)
	})
	t.Run("billing_receipts_retention", func(t *testing.T) {
		assertNoSeqScan(t, "hosted_usage_receipts", "hosted_http_usage_receipts_retention_idx",
			billingrecords.PruneHostedUsageReceiptsSQL, org, now.Add(-10*time.Hour), 64)
	})
	t.Run("billing_windows_retention", func(t *testing.T) {
		assertNoSeqScan(t, "hosted_usage_windows", "hosted_http_usage_windows_retention_idx",
			billingrecords.PruneHostedUsageWindowsSQL, org, now.Add(-10*time.Hour), 64)
	})
}
