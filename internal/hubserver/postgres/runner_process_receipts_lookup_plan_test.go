package postgres_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestRunnerProcessReceiptsAttachmentLookupPlanGuard(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()
	now := pgstoretest.HistoryAt()

	org1 := tracker.OrganizationID("org_receipt_plan_1")
	org2 := tracker.OrganizationID("org_receipt_plan_2")

	pgstoretest.SeedLeaseFamily(t, repository, org1)
	lease1 := pgstoretest.ClaimLease(t, repository, org1, pgstoretest.LeaseClaim(1))
	objects := eventstore.NewContent(pgstoretest.NewHistoryObjects())
	payload, err := objects.PreparePayload(ctx, org1, []byte(`{"attempt_id":"attempt_plan_1"}`))
	if err != nil {
		t.Fatal(err)
	}
	event := pgstoretest.AttemptEvent(lease1)
	event.PayloadObjectKey = payload.Key
	event.PayloadReference = payload
	if err := repository.WriteTenant(ctx, org1, corestore.Serving, func(w tenantstore.Writer) error {
		_, _, err := w.RecordAttemptEvent(ctx, event)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	runnerID := "runner_plan_1"
	enrollmentID := "enrollment_" + runnerID
	pgstoretest.SeedRunnerIdentity(t, repository, org1, runnerID, lease1.MachineID, now, false)

	pgstoretest.SeedLeaseFamily(t, repository, org2)

	reapedAt := now.Add(-time.Hour)
	if _, err := admin.ExecContext(ctx, `
		WITH inserted_sessions AS (
			INSERT INTO runner_sessions(
				organization_id,project_id,issue_id,attempt_id,start_key,started_at,completed_at,
				backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,worker_reaped_at,
				payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			SELECT $1,$2,'wi_1',$3,'start_'||n,$4,$4,'host','host','agent','','p1','completed',100+n,$4,
				'sess_obj_'||n,repeat('a',64),10,10
			FROM generate_series(1,500) n
			RETURNING id, start_key
		),
		inserted_history AS (
			INSERT INTO runner_session_history(
				organization_id,session_id,revision,mutation_key,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			SELECT $1,s.id,1,'mut_'||s.start_key,'hist_obj_'||s.start_key,repeat('b',64),10,10
			FROM inserted_sessions s
			RETURNING session_id
		)
		INSERT INTO runner_process_receipts(
			organization_id,project_id,session_id,role,runner_id,enrollment_id,machine_id,lease_id,fencing_token,
			authority_hash,pid,group_id,started_at,started_at_ns,cleanup_root,cleanup_path,history_revision,
			registration_object_key,registration_sha256,registration_bytes,registration_content_bytes,
			reap_class,reaped_at,reap_object_key,reap_sha256,reap_bytes,reap_content_bytes,updated_at)
		SELECT $1,$2,s.id,'agent',$5,$6,$7,$8,$9,repeat('c',64),1000,1000,$4,1000,'/tmp','/tmp/work',1,
			'org_receipt_plan_1/reg_'||s.start_key,repeat('d',64),10,10,
			'committed',$10,'org_receipt_plan_1/reap_'||s.start_key,repeat('e',64),10,10,$4
		FROM inserted_sessions s
		JOIN inserted_history h ON h.session_id=s.id`,
		org1, lease1.ProjectID, event.ID, now, runnerID, enrollmentID,
		lease1.MachineID, lease1.LeaseID, lease1.FencingToken, reapedAt,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE runner_process_receipts`); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		column    string
		wantIndex string
	}{
		{
			name:      "registration_object_key",
			column:    "registration_object_key",
			wantIndex: "runner_process_receipts_registration_object_key_lookup",
		},
		{
			name:      "reap_object_key",
			column:    "reap_object_key",
			wantIndex: "runner_process_receipts_reap_object_key_lookup",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := admin.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE detent_runtime_v2`); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(org1)); err != nil {
				t.Fatal(err)
			}
			query := fmt.Sprintf(`EXPLAIN (FORMAT JSON) SELECT EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND %s=c.key) FROM (VALUES ($2::text)) AS c(key)`, tc.column)
			var raw string
			if err := tx.QueryRowContext(ctx, query, string(org1), "org_receipt_plan_1/missing_key").Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var plans []struct {
				Plan map[string]any `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(raw), &plans); err != nil {
				t.Fatal(err)
			}
			var usedWanted bool
			var walk func(map[string]any)
			walk = func(node map[string]any) {
				if node["Relation Name"] == "runner_process_receipts" {
					nodeType, _ := node["Node Type"].(string)
					indexName, _ := node["Index Name"].(string)
					if nodeType == "Seq Scan" {
						t.Fatalf("unexpected Seq Scan on runner_process_receipts:\n%s", raw)
					}
					if indexName == tc.wantIndex {
						usedWanted = true
					}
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
			if !usedWanted {
				t.Fatalf("expected index %s in plan:\n%s", tc.wantIndex, raw)
			}
		})
	}

	keys := []string{
		"org_receipt_plan_1/reg_start_250",
		"org_receipt_plan_1/reap_start_250",
		"org_receipt_plan_1/missing_key",
	}
	var got1, got2 []bool
	if err := repository.ReadTenant(ctx, org1, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		got1, err = r.ReferencedAttachmentObjects(ctx, keys)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(got1) != 3 || !got1[0] || !got1[1] || got1[2] {
		t.Fatalf("org1 ReferencedAttachmentObjects = %v, want [true true false]", got1)
	}
	if err := repository.ReadTenant(ctx, org2, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		got2, err = r.ReferencedAttachmentObjects(ctx, keys)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(got2) != 3 || got2[0] || got2[1] || got2[2] {
		t.Fatalf("org2 ReferencedAttachmentObjects = %v, want [false false false]", got2)
	}
}
