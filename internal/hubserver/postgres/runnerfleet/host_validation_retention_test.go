package runnerfleet_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestPruneHostValidationSessions(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()
	now := pgstoretest.HistoryAt()
	cutoff := now.Add(-7 * 24 * time.Hour)

	type seededTenant struct {
		org          tracker.OrganizationID
		lease        leasestore.Lease
		attemptID    string
		runnerID     string
		enrollmentID string
	}
	seedTenant := func(org tracker.OrganizationID, suffix string) seededTenant {
		t.Helper()
		pgstoretest.SeedLeaseFamily(t, repository, org)
		lease := pgstoretest.ClaimLease(t, repository, org, pgstoretest.LeaseClaim(1))
		objects := eventstore.NewContent(pgstoretest.NewHistoryObjects())
		payload, err := objects.PreparePayload(ctx, org, []byte(`{"attempt_id":"attempt_`+suffix+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		event := pgstoretest.AttemptEvent(lease)
		event.PayloadObjectKey = payload.Key
		event.PayloadReference = payload
		runnerID := "runner_" + suffix
		enrollmentID := "enrollment_" + runnerID
		if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			_, _, err := w.RecordAttemptEvent(ctx, event)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		pgstoretest.SeedRunnerIdentity(t, repository, org, runnerID, lease.MachineID, now, false)
		return seededTenant{org: org, lease: lease, attemptID: event.ID, runnerID: runnerID, enrollmentID: enrollmentID}
	}

	insertSession := func(tenant seededTenant, key, role string, completedAt, reapedAt *time.Time, receiptClass string) int64 {
		t.Helper()
		var id int64
		if err := admin.QueryRowContext(ctx, `INSERT INTO runner_sessions(
			organization_id,project_id,issue_id,attempt_id,start_key,started_at,completed_at,
			backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,worker_reaped_at,
			payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			VALUES($1,$2,'wi_1',$3,$4,$5,$6,'host','host',$7,'','p1','completed',101,$8,'obj_'||$4,repeat('a',64),10,10)
			RETURNING id`,
			tenant.org, tenant.lease.ProjectID, tenant.attemptID, key,
			now.Add(-10*24*time.Hour), completedAt, role, reapedAt,
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO runner_session_history(
			organization_id,session_id,revision,mutation_key,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			VALUES($1,$2,1,'mut_'||$3,'hobj_'||$3,repeat('b',64),10,10)`,
			tenant.org, id, key,
		); err != nil {
			t.Fatal(err)
		}
		if receiptClass != "" {
			var receiptReapedAt *time.Time
			if receiptClass == "committed" {
				tVal := now.Add(-8 * 24 * time.Hour)
				receiptReapedAt = &tVal
			}
			if _, err := admin.ExecContext(ctx, `INSERT INTO runner_process_receipts(
				organization_id,project_id,session_id,role,runner_id,enrollment_id,machine_id,lease_id,fencing_token,
				authority_hash,pid,group_id,started_at,started_at_ns,cleanup_root,cleanup_path,history_revision,
				registration_object_key,registration_sha256,registration_bytes,registration_content_bytes,
				reap_class,reaped_at,updated_at)
				VALUES($1,$2,$3,'host_validation',$4,$5,$6,$7,$8,repeat('c',64),101,101,$9,1000,'/tmp','/tmp/work',1,
				'robj_'||$10,repeat('d',64),10,10,$11,$12,$9)`,
				tenant.org, tenant.lease.ProjectID, id, tenant.runnerID, tenant.enrollmentID,
				tenant.lease.MachineID, tenant.lease.LeaseID, tenant.lease.FencingToken,
				now.Add(-10*24*time.Hour), key, receiptClass, receiptReapedAt,
			); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}

	first := seedTenant("org_first", "a1")
	second := seedTenant("org_second", "b2")

	old1 := cutoff.Add(-48 * time.Hour)
	old2 := cutoff.Add(-24 * time.Hour)
	old3 := cutoff.Add(-1 * time.Hour)
	atCutoff := cutoff
	recent := cutoff.Add(1 * time.Hour)

	eligible1 := insertSession(first, "elig_1", "host_validation", &old1, &old1, "committed")
	eligible2 := insertSession(first, "elig_2", "host_validation", &old2, &old2, "registered")
	eligible3 := insertSession(first, "elig_3", "host_validation", &old3, &old3, "")

	keepCode := insertSession(first, "keep_code", "code", &old1, &old1, "")
	keepUnreaped := insertSession(first, "keep_unreaped", "host_validation", &old1, nil, "registered")
	keepAtCutoff := insertSession(first, "keep_at_cutoff", "host_validation", &atCutoff, &atCutoff, "committed")
	keepRecent := insertSession(first, "keep_recent", "host_validation", &recent, &recent, "committed")
	keepRejectedReceipt := insertSession(first, "keep_rejected_rcpt", "host_validation", &old1, &old1, "rejected")
	keepUncertainReceipt := insertSession(first, "keep_uncertain_rcpt", "host_validation", &old1, &old1, "uncertain")

	otherTenantEligible := insertSession(second, "other_elig", "host_validation", &old1, &old1, "committed")

	for _, tc := range []struct {
		name   string
		cutoff time.Time
		limit  int
	}{
		{"zero cutoff", time.Time{}, 10},
		{"zero limit", cutoff, 0},
		{"over max limit", cutoff, runnerstore.MaxHostValidationSessionPruneBatch + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := repository.WriteTenant(ctx, first.org, corestore.Background, func(w tenantstore.Writer) error {
				_, err := w.PruneHostValidationSessions(ctx, tc.cutoff, tc.limit)
				return err
			})
			if !errors.Is(err, corestore.ErrInvalidPage) {
				t.Fatalf("PruneHostValidationSessions(%v, %d) = %v, want %v", tc.cutoff, tc.limit, err, corestore.ErrInvalidPage)
			}
		})
	}

	assertSessionExists := func(org tracker.OrganizationID, id int64, wantSession, wantHistory, wantReceipt bool) {
		t.Helper()
		check := func(table, col string, want bool) {
			t.Helper()
			var count int
			if err := admin.QueryRowContext(ctx, fmt.Sprintf(`SELECT count(*) FROM %s WHERE organization_id=$1 AND %s=$2`, table, col), org, id).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if (count > 0) != want {
				t.Fatalf("%s(%s, %d) exists=%v, want %v", table, org, id, count > 0, want)
			}
		}
		check("runner_sessions", "id", wantSession)
		check("runner_session_history", "session_id", wantHistory)
		check("runner_process_receipts", "session_id", wantReceipt)
	}

	var deleted int
	if err := repository.WriteTenant(ctx, first.org, corestore.Background, func(w tenantstore.Writer) error {
		var err error
		deleted, err = w.PruneHostValidationSessions(ctx, cutoff, 2)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if deleted != 2 {
		t.Fatalf("first bounded prune deleted = %d, want 2", deleted)
	}
	assertSessionExists(first.org, eligible1, false, false, false)
	assertSessionExists(first.org, eligible2, false, false, false)
	assertSessionExists(first.org, eligible3, true, true, false)

	if err := repository.WriteTenant(ctx, first.org, corestore.Background, func(w tenantstore.Writer) error {
		var err error
		deleted, err = w.PruneHostValidationSessions(ctx, cutoff, 10)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("second prune deleted = %d, want 1", deleted)
	}
	assertSessionExists(first.org, eligible3, false, false, false)

	assertSessionExists(first.org, keepCode, true, true, false)
	assertSessionExists(first.org, keepUnreaped, true, true, true)
	assertSessionExists(first.org, keepAtCutoff, true, true, true)
	assertSessionExists(first.org, keepRecent, true, true, true)
	assertSessionExists(first.org, keepRejectedReceipt, true, true, true)
	assertSessionExists(first.org, keepUncertainReceipt, true, true, true)

	assertSessionExists(second.org, otherTenantEligible, true, true, true)

	if err := repository.WriteTenant(ctx, second.org, corestore.Background, func(w tenantstore.Writer) error {
		var err error
		deleted, err = w.PruneHostValidationSessions(ctx, cutoff, 10)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("second tenant prune deleted = %d, want 1", deleted)
	}
	assertSessionExists(second.org, otherTenantEligible, false, false, false)
}

func TestPruneHostValidationSessionsUsesRetentionIndex(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()
	org := tracker.OrganizationID("org_hv_plan")
	now := pgstoretest.HistoryAt()
	cutoff := now.Add(-7 * 24 * time.Hour)

	pgstoretest.SeedLeaseFamily(t, repository, org)
	lease := pgstoretest.ClaimLease(t, repository, org, pgstoretest.LeaseClaim(1))
	objects := eventstore.NewContent(pgstoretest.NewHistoryObjects())
	payload, err := objects.PreparePayload(ctx, org, []byte(`{"attempt_id":"attempt_hv_plan"}`))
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
	runnerID := "runner_hv_plan"
	enrollmentID := "enrollment_" + runnerID
	pgstoretest.SeedRunnerIdentity(t, repository, org, runnerID, lease.MachineID, now, false)
	if _, err := admin.ExecContext(ctx, `WITH inserted AS (
		INSERT INTO runner_sessions(
			organization_id,project_id,issue_id,attempt_id,start_key,started_at,completed_at,
			backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,worker_reaped_at,
			payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
		SELECT $1,$2,'wi_1',$3,'hv_'||n,$4,$4::timestamptz - (n || ' minutes')::interval,
			'host','host',CASE WHEN n%5=0 THEN 'code' ELSE 'host_validation' END,'','p1','completed',n,
			CASE WHEN n%7=0 THEN NULL ELSE $4::timestamptz - (n || ' minutes')::interval END,
			'k_'||n,repeat('a',64),10,10
		FROM generate_series(1,3000) n
		RETURNING id, start_key
	), history AS (
		INSERT INTO runner_session_history(
			organization_id,session_id,revision,mutation_key,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
		SELECT $1, id, 1, 'mut_'||start_key, 'hobj_'||start_key, repeat('b',64), 10, 10
		FROM inserted
		RETURNING session_id
	)
	INSERT INTO runner_process_receipts(
		organization_id,project_id,session_id,role,runner_id,enrollment_id,machine_id,lease_id,fencing_token,
		authority_hash,pid,group_id,started_at,started_at_ns,cleanup_root,cleanup_path,history_revision,
		registration_object_key,registration_sha256,registration_bytes,registration_content_bytes,
		reap_class,updated_at)
	SELECT $1,$2,i.id,'host_validation',$5,$6,$7,$8,$9,repeat('c',64),101,101,$4,1000,'/tmp','/tmp/work',1,
		'robj_'||i.start_key,repeat('d',64),10,10,'registered',$4
	FROM inserted i
	JOIN history h ON h.session_id = i.id`,
		org, lease.ProjectID, event.ID, now,
		runnerID, enrollmentID, lease.MachineID, lease.LeaseID, lease.FencingToken,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `ANALYZE runner_sessions, runner_process_receipts`); err != nil {
		t.Fatal(err)
	}

	assertRetentionPlan(t, admin, org, runnerfleet.PruneHostValidationSessionsSQL, cutoff, 100)
}

func assertRetentionPlan(t *testing.T, admin *sql.DB, org tracker.OrganizationID, query string, cutoff time.Time, limit int) {
	t.Helper()
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		t.Run(mode, func(t *testing.T) {
			conn, err := admin.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			stmtName := "prune_plan_stmt_" + mode
			defer func() {
				_, _ = conn.ExecContext(context.WithoutCancel(t.Context()), "DEALLOCATE "+stmtName)
			}()
			tx, err := conn.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(t.Context(), `SET LOCAL ROLE detent_runtime_v2`); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(t.Context(), `SELECT set_config('detent.organization_id',$1,true)`, string(org)); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(t.Context(), `SET LOCAL plan_cache_mode = `+mode); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(t.Context(), `PREPARE `+stmtName+`(text, timestamptz, int) AS `+query); err != nil {
				t.Fatal(err)
			}
			var raw string
			execSQL := fmt.Sprintf(`EXPLAIN (FORMAT JSON) EXECUTE %s('%s', '%s', %d)`,
				stmtName, string(org), cutoff.UTC().Format(time.RFC3339Nano), limit)
			if err := tx.QueryRowContext(t.Context(), execSQL).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var plans []struct {
				Plan map[string]any `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(raw), &plans); err != nil {
				t.Fatal(err)
			}
			var sawSessionsIndex, sawReceiptsIndex bool
			var walk func(map[string]any)
			walk = func(node map[string]any) {
				nodeType, _ := node["Node Type"].(string)
				relation, _ := node["Relation Name"].(string)
				indexName, _ := node["Index Name"].(string)
				if nodeType == "Seq Scan" && (relation == "runner_sessions" || relation == "runner_process_receipts") {
					t.Fatalf("%s: unexpected Seq Scan on %s:\n%s", mode, relation, raw)
				}
				if relation == "runner_sessions" && indexName == "runner_sessions_host_validation_retention_idx" {
					sawSessionsIndex = true
				}
				if relation == "runner_process_receipts" && indexName == "runner_process_receipts_pkey" {
					sawReceiptsIndex = true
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
			if !sawSessionsIndex {
				t.Fatalf("%s: expected runner_sessions_host_validation_retention_idx on runner_sessions:\n%s", mode, raw)
			}
			if !sawReceiptsIndex {
				t.Fatalf("%s: expected runner_process_receipts_pkey on runner_process_receipts:\n%s", mode, raw)
			}
		})
	}
}
