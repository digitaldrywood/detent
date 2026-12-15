package runnerfleet_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/billingrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type captureQueryRow struct {
	query string
	args  []any
}

func (c *captureQueryRow) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (c *captureQueryRow) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, nil
}

func (c *captureQueryRow) QueryRow(_ context.Context, query string, args ...any) pgx.Row {
	c.query, c.args = query, args
	return noopRow{}
}

type noopRow struct{}

func (noopRow) Scan(...any) error { return nil }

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
	if _, err := admin.ExecContext(ctx, `INSERT INTO api_tokens(organization_id,id,name,token_hash,token_fingerprint,scope,native_only,created_at,updated_at,expires_at,operator_project_access,key_kind)
		SELECT $1,'runner_'||n,'runner_'||n,lpad(to_hex(n),64,'0'),'fp_'||n,'worker',true,$2,$2,$2::timestamptz + interval '1 day','all','service'
		FROM generate_series(1,2000) n`, org, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO runner_enrollments(organization_id,id,runner_id,machine_id,token_hash,scope,operations,created_at,expires_at,created_by,redeemed_at)
		SELECT $1,'enr_'||n,'runner_'||n,$2,lpad(to_hex(n+100000),64,'0'),'organization',ARRAY['read','claim'],$3,$3::timestamptz + interval '1 day','admin',$3
		FROM generate_series(1,2000) n`, org, lease.MachineID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO runner_identities(organization_id,runner_id,machine_id,token_id,enrollment_id,scope,operations,capacity_limit,reported_capacity,created_at,expires_at,last_heartbeat_at)
		SELECT $1,'runner_'||n,$2,'runner_'||n,'enr_'||n,'organization',ARRAY['read','claim'],1,1,$3,$3::timestamptz + interval '1 day',$3
		FROM generate_series(1,2000) n`, org, lease.MachineID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO runner_project_skill_reports(organization_id,project_id,runner_id,reported_at,has_skills)
		SELECT $1,$2,'runner_'||n,$3::timestamptz - (n || ' seconds')::interval,n<=20
		FROM generate_series(1,2000) n`, org, lease.ProjectID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO request_minutes(organization_id,minute,route,caller_kind,caller_id,status_class,count,sum_ms,max_ms,histogram)
		SELECT $1,$2::timestamptz - (n || ' minutes')::interval,'GET /api/v1/work','runner','runner_1',2,1,5,5,array_fill(0::bigint,ARRAY[64])
		FROM generate_series(1,20000) n`, org, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO leases(organization_id,lease_id,issue_id,project_id,runner_id,machine_id,session_id,work_item_revision,acquired_at,renewed_at,expires_at,released_at,release_reason)
		SELECT $1,'lease_hist_r1_'||n,$2,$3,'runner_1',$4,'sess_'||n,1,$5::timestamptz - ((n+10) || ' minutes')::interval,$5::timestamptz - ((n+10) || ' minutes')::interval,$5::timestamptz - (n || ' minutes')::interval,$5::timestamptz - (n || ' minutes')::interval,'completed'
		FROM generate_series(1,2000) n`, org, lease.IssueID, lease.ProjectID, lease.MachineID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO leases(organization_id,lease_id,issue_id,project_id,runner_id,machine_id,session_id,work_item_revision,acquired_at,renewed_at,expires_at,released_at,release_reason)
		SELECT $1,'lease_hist_r2_'||n,$2,$3,'runner_2',$4,'sess_r2_'||n,1,$5::timestamptz - ((n+10) || ' minutes')::interval,$5::timestamptz - ((n+10) || ' minutes')::interval,$5::timestamptz - (n || ' minutes')::interval,$5::timestamptz - (n || ' minutes')::interval,'completed'
		FROM generate_series(1,2000) n`, org, lease.IssueID, lease.ProjectID, lease.MachineID, now); err != nil {
		t.Fatal(err)
	}
	wantLatestExpired := now.Add(-5 * time.Minute).UTC()
	if _, err := admin.ExecContext(ctx, `INSERT INTO leases(organization_id,lease_id,issue_id,project_id,runner_id,machine_id,session_id,work_item_revision,acquired_at,renewed_at,expires_at,released_at,release_reason)
		VALUES
		 ($1,'lease_exp_old',$2,$3,'runner_1',$4,'sess_exp_1',1,$5,$5,$6,$6,'expired'),
		 ($1,'lease_exp_latest',$2,$3,'runner_1',$4,'sess_exp_2',1,$5,$5,$7,$7,'expired')`,
		org, lease.IssueID, lease.ProjectID, lease.MachineID, now.Add(-30*time.Minute), now.Add(-20*time.Minute), wantLatestExpired); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `ANALYZE runner_sessions, hosted_usage_receipts, hosted_usage_windows, api_tokens, runner_identities, runner_project_skill_reports, request_minutes, leases, runner_lease_assignments`); err != nil {
		t.Fatal(err)
	}

	assertNoSeqScan := func(t *testing.T, table, wantIndex, query string, args ...any) (string, map[string]any) {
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
		var matchedNode map[string]any
		var walk func(map[string]any)
		walk = func(node map[string]any) {
			if node["Node Type"] == "Seq Scan" && node["Relation Name"] == table {
				t.Fatalf("unexpected Seq Scan on %s:\n%s", table, raw)
			}
			if node["Index Name"] == wantIndex {
				matchedNode = node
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
		if matchedNode == nil {
			t.Fatalf("expected index %q on %s:\n%s", wantIndex, table, raw)
		}
		return raw, matchedNode
	}

	t.Run("runner_session_processes", func(t *testing.T) {
		assertNoSeqScan(t, "runner_sessions", "runner_sessions_unreaped_attempt_idx",
			runnerfleet.RunnerSessionProcessesSQL, org, lease.ProjectID, lease.MachineID, 100)
	})
	t.Run("runner_session_processes_by_attempt", func(t *testing.T) {
		raw, node := assertNoSeqScan(t, "runner_sessions", "runner_sessions_unreaped_attempt_idx",
			runnerfleet.RunnerSessionProcessesByAttemptSQL, org, lease.ProjectID, lease.MachineID, "att_0", 100)
		indexCond, _ := node["Index Cond"].(string)
		if !strings.Contains(indexCond, "attempt_id =") {
			t.Fatalf("expected attempt_id pushed into runner_sessions Index Cond, got %q:\n%s", indexCond, raw)
		}
		if strings.Contains(raw, `"Node Type": "Sort"`) {
			t.Fatalf("unexpected Sort on attempt-scoped runner_session_processes:\n%s", raw)
		}
		var oldCount int
		if err := admin.QueryRowContext(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'runner_sessions_unreaped_workers_idx'`).Scan(&oldCount); err != nil {
			t.Fatal(err)
		}
		if oldCount != 0 {
			t.Fatalf("expected superseded index runner_sessions_unreaped_workers_idx to be dropped, found %d", oldCount)
		}
	})
	t.Run("billing_receipts_retention", func(t *testing.T) {
		assertNoSeqScan(t, "hosted_usage_receipts", "hosted_http_usage_receipts_retention_idx",
			billingrecords.PruneHostedUsageReceiptsSQL, org, now.Add(-10*time.Hour), 64)
	})
	t.Run("billing_windows_retention", func(t *testing.T) {
		assertNoSeqScan(t, "hosted_usage_windows", "hosted_http_usage_windows_retention_idx",
			billingrecords.PruneHostedUsageWindowsSQL, org, now.Add(-10*time.Hour), 64)
	})
	t.Run("runner_project_skills", func(t *testing.T) {
		assertNoSeqScan(t, "runner_project_skill_reports", "runner_project_skill_reports_freshness_idx",
			runnerfleet.RunnerProjectSkillsSQL, org, lease.ProjectID, "", now, 100)
	})
	t.Run("request_minutes_expiry", func(t *testing.T) {
		var capture captureQueryRow
		if _, err := pgquery.New(&capture).ExpireAndRollupRequestMinutes(ctx, pgquery.ExpireAndRollupRequestMinutesParams{
			OrganizationID: org,
			MinuteCutoff:   now.Add(-10 * time.Hour),
			RowLimit:       200,
			DayCutoff:      now.Add(-48 * time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		assertNoSeqScan(t, "request_minutes", "request_minutes_pkey", capture.query, capture.args...)
	})
	t.Run("runner_wait_records_expired_lease", func(t *testing.T) {
		raw, _ := assertNoSeqScan(t, "leases", "leases_runner_expired_latest_idx",
			runnerfleet.RunnerWaitRecordsSQL, org, []string{"runner_1", "runner_2"}, now)
		if strings.Contains(raw, `"Relation Name": "runner_lease_assignments"`) {
			t.Fatalf("unexpected runner_lease_assignments scan in RunnerWaitRecords:\n%s", raw)
		}
		var records []runnerstore.WaitRunnerRecord
		if err := repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			reader := r.(runnerstore.RunnerChangeReader)
			var err error
			records, err = reader.RunnerWaitRecords(ctx, []string{"runner_1", "runner_2"}, now)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(records) != 2 {
			t.Fatalf("RunnerWaitRecords len = %d, want 2", len(records))
		}
		if !records[0].LatestExpiredLeaseAt.Equal(wantLatestExpired) {
			t.Fatalf("runner_1 LatestExpiredLeaseAt = %v, want %v", records[0].LatestExpiredLeaseAt, wantLatestExpired)
		}
		if !records[1].LatestExpiredLeaseAt.IsZero() {
			t.Fatalf("runner_2 LatestExpiredLeaseAt = %v, want zero", records[1].LatestExpiredLeaseAt)
		}
	})
}
