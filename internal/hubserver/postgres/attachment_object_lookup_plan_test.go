package postgres_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAttachmentObjectLookupPlanGuard(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()
	now := time.Date(2026, 12, 9, 5, 0, 0, 0, time.UTC)

	expectedIndexes := []string{
		"runner_project_cfg_payload_object_key_idx",
		"runner_project_cfg_req_payload_object_key_idx",
		"runner_project_cfg_obs_payload_object_key_idx",
		"runner_cfg_snapshots_defaults_object_key_idx",
		"change_versions_landed_object_key_idx",
		"project_action_runs_command_object_key_idx",
		"project_action_runs_output_object_key_idx",
		"runner_process_receipts_reg_object_key_idx",
		"runner_process_receipts_reap_object_key_idx",
		"github_cutovers_receipt_object_key_idx",
		"github_outbound_payload_object_key_idx",
		"github_webhook_receipts_payload_object_key_idx",
		"neutral_import_records_payload_object_key_idx",
		"hosted_runtime_revisions_object_key_idx",
		"org_sprite_pools_bootstrap_object_key_idx",
		"sprite_lifecycle_ops_receipt_object_key_idx",
		"scheduler_event_heads_payload_object_key_idx",
		"workspace_term_recordings_cast_object_key_idx",
		"conversation_attachments_content_id_idx",
		"conversation_tool_revisions_content_id_idx",
		"issue_archive_msg_payloads_content_id_idx",
	}
	var validCount int
	if err := admin.QueryRowContext(ctx, `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid WHERE c.relnamespace='public'::regnamespace AND c.relname=ANY($1) AND i.indisvalid AND i.indisready`, expectedIndexes).Scan(&validCount); err != nil {
		t.Fatal(err)
	}
	if validCount != len(expectedIndexes) {
		t.Fatalf("valid attachment reference lookup indexes = %d, want %d", validCount, len(expectedIndexes))
	}

	orgs := []tracker.OrganizationID{"org_attach_plan_a", "org_attach_plan_b"}
	for i, org := range orgs {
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
		runnerID := "runner_plan_" + string(org)
		enrollmentID := "enrollment_" + runnerID
		if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			_, _, err := w.RecordAttemptEvent(ctx, event)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		pgstoretest.SeedRunnerIdentity(t, repository, org, runnerID, lease.MachineID, now, false)

		count := 2000
		if i == 1 {
			count = 10
		}
		if _, err := admin.ExecContext(ctx, `WITH inserted AS (
			INSERT INTO runner_sessions(
				organization_id,project_id,issue_id,attempt_id,start_key,started_at,completed_at,
				backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,worker_reaped_at,
				payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			SELECT $1,$2,'wi_1',$3,'sk_'||n,$4,$4,'host','host','agent','','p1','completed',101,$4,'sobj_'||$1||'_'||n,repeat('a',64),10,10
			FROM generate_series(1,$5) n
			RETURNING id, start_key
		), hist AS (
			INSERT INTO runner_session_history(
				organization_id,session_id,revision,mutation_key,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			SELECT $1,id,1,'mut_'||start_key,'hobj_'||$1||'_'||start_key,repeat('b',64),10,10
			FROM inserted
			RETURNING session_id
		)
		INSERT INTO runner_process_receipts(
			organization_id,project_id,session_id,role,runner_id,enrollment_id,machine_id,lease_id,fencing_token,
			authority_hash,pid,group_id,started_at,started_at_ns,cleanup_root,cleanup_path,history_revision,
			registration_object_key,registration_sha256,registration_bytes,registration_content_bytes,
			reap_class,reaped_at,reap_object_key,reap_sha256,reap_bytes,reap_content_bytes,updated_at)
		SELECT $1,$2,i.id,'agent',$6,$7,$8,$9,$10,repeat('c',64),101,101,$4,1000,'/tmp','/tmp/work',1,
			'reg_'||$1||'_'||i.start_key,repeat('d',64),10,10,
			'committed',$4,'reap_'||$1||'_'||i.start_key,repeat('e',64),10,10,$4
		FROM inserted i JOIN hist h ON h.session_id=i.id`,
			org, lease.ProjectID, event.ID, now, count, runnerID, enrollmentID, lease.MachineID, lease.LeaseID, lease.FencingToken,
		); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE runner_process_receipts`); err != nil {
		t.Fatal(err)
	}

	tx, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE detent_runtime_v2`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(orgs[0])); err != nil {
		t.Fatal(err)
	}
	var raw string
	const explainQuery = `EXPLAIN (FORMAT JSON) SELECT
		EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND registration_object_key=c.key) OR
		EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND reap_object_key=c.key)
		FROM (VALUES ($2::text)) AS c(key)`
	if err := tx.QueryRowContext(ctx, explainQuery, string(orgs[0]), "missing_object_key").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plans []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(raw), &plans); err != nil {
		t.Fatal(err)
	}
	usedIndexes := map[string]bool{}
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		if node["Relation Name"] == "runner_process_receipts" {
			nodeType, _ := node["Node Type"].(string)
			indexName, _ := node["Index Name"].(string)
			if nodeType == "Seq Scan" {
				t.Fatalf("unexpected Seq Scan on runner_process_receipts:\n%s", raw)
			}
			if indexName != "" {
				usedIndexes[indexName] = true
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
	for _, wantIdx := range []string{"runner_process_receipts_reg_object_key_idx", "runner_process_receipts_reap_object_key_idx"} {
		if !usedIndexes[wantIdx] {
			t.Fatalf("expected index scan using %s on runner_process_receipts, used=%v:\n%s", wantIdx, usedIndexes, raw)
		}
	}

	for _, tc := range []struct {
		name string
		org  tracker.OrganizationID
		key  string
		want bool
	}{
		{name: "registration_key_hit", org: orgs[0], key: "reg_org_attach_plan_a_sk_1000", want: true},
		{name: "reap_key_hit", org: orgs[0], key: "reap_org_attach_plan_a_sk_1000", want: true},
		{name: "cross_tenant_isolation", org: orgs[1], key: "reg_org_attach_plan_a_sk_1000", want: false},
		{name: "missing_key", org: orgs[0], key: "missing_object_key", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []bool
			if err := repository.ReadTenant(ctx, tc.org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				got, err = r.ReferencedAttachmentObjects(ctx, []string{tc.key})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("ReferencedAttachmentObjects(%s, %s) = %v, want [%v]", tc.org, tc.key, got, tc.want)
			}
		})
	}
}
