package postgres_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAttachmentReferenceLookupIndexesAndProcessReceiptPlans(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()

	t.Run("all_added_lookup_indexes_valid", func(t *testing.T) {
		indexes := []struct {
			table   string
			index   string
			columns string
		}{
			{table: "runner_project_configurations", index: "runner_project_configs_payload_obj_key_idx", columns: "(organization_id, payload_object_key)"},
			{table: "runner_project_configurations", index: "runner_project_configs_req_payload_obj_key_idx", columns: "(organization_id, request_payload_object_key)"},
			{table: "runner_project_configurations", index: "runner_project_configs_obs_payload_obj_key_idx", columns: "(organization_id, observation_payload_object_key)"},
			{table: "runner_configuration_snapshots", index: "runner_config_snapshots_defaults_obj_key_idx", columns: "(organization_id, defaults_object_key)"},
			{table: "change_versions", index: "change_versions_landed_object_key_lookup", columns: "(organization_id, landed_object_key)"},
			{table: "project_action_runs", index: "project_action_runs_command_object_key_lookup", columns: "(organization_id, command_object_key)"},
			{table: "project_action_runs", index: "project_action_runs_output_object_key_lookup", columns: "(organization_id, output_object_key)"},
			{table: "runner_process_receipts", index: "runner_process_receipts_reg_obj_key_lookup", columns: "(organization_id, registration_object_key)"},
			{table: "runner_process_receipts", index: "runner_process_receipts_reap_obj_key_lookup", columns: "(organization_id, reap_object_key)"},
			{table: "github_cutovers", index: "github_cutovers_receipt_object_key_lookup", columns: "(organization_id, receipt_object_key)"},
			{table: "github_outbound", index: "github_outbound_payload_object_key_lookup", columns: "(organization_id, payload_object_key)"},
			{table: "github_webhook_receipts", index: "github_webhook_receipts_payload_obj_key_lookup", columns: "(organization_id, payload_object_key)"},
			{table: "neutral_import_records", index: "neutral_import_records_payload_obj_key_lookup", columns: "(organization_id, payload_object_key)"},
			{table: "hosted_runtime_revisions", index: "hosted_runtime_revisions_object_key_lookup", columns: "(organization_id, object_key)"},
			{table: "organization_sprite_pools", index: "org_sprite_pools_bootstrap_object_key_lookup", columns: "(organization_id, bootstrap_object_key)"},
			{table: "sprite_lifecycle_operations", index: "sprite_lifecycle_ops_receipt_obj_key_lookup", columns: "(organization_id, receipt_object_key)"},
			{table: "scheduler_event_heads", index: "scheduler_event_heads_payload_obj_key_lookup", columns: "(organization_id, payload_object_key)"},
			{table: "workspace_terminal_recordings", index: "workspace_term_recordings_cast_obj_key_lookup", columns: "(organization_id, cast_object_key)"},
			{table: "conversation_attachments", index: "conversation_attachments_content_id_lookup", columns: "(organization_id, content_attachment_id, id)"},
			{table: "conversation_tool_revisions", index: "conversation_tool_revs_content_id_lookup", columns: "(organization_id, content_attachment_id)"},
			{table: "issue_archive_message_payloads", index: "issue_archive_msg_payloads_content_id_lookup", columns: "(organization_id, content_id)"},
		}
		for _, want := range indexes {
			var valid, ready bool
			var def string
			err := admin.QueryRowContext(ctx, `SELECT i.indisvalid, i.indisready, pg_get_indexdef(i.indexrelid)
				FROM pg_index i
				JOIN pg_class c ON c.oid=i.indexrelid
				JOIN pg_class t ON t.oid=i.indrelid
				WHERE c.relnamespace='public'::regnamespace AND t.relname=$1 AND c.relname=$2`,
				want.table, want.index).Scan(&valid, &ready, &def)
			if err != nil {
				t.Fatalf("lookup index %s on %s: %v", want.index, want.table, err)
			}
			if !valid || !ready {
				t.Fatalf("index %s on %s valid=%v ready=%v", want.index, want.table, valid, ready)
			}
			if !strings.Contains(def, want.columns) {
				t.Fatalf("index %s def %q missing %q", want.index, def, want.columns)
			}
		}
	})

	t.Run("runner_process_receipts_key_absence_plans", func(t *testing.T) {
		org := tracker.OrganizationID("org_receipt_plan")
		now := pgstoretest.HistoryAt()
		pgstoretest.SeedLeaseFamily(t, repository, org)
		lease := pgstoretest.ClaimLease(t, repository, org, pgstoretest.LeaseClaim(1))
		objects := eventstore.NewContent(pgstoretest.NewHistoryObjects())
		payload, err := objects.PreparePayload(ctx, org, []byte(`{"attempt_id":"attempt_receipt_plan"}`))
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
		runnerID := "runner_receipt_plan"
		enrollmentID := "enrollment_" + runnerID
		pgstoretest.SeedRunnerIdentity(t, repository, org, runnerID, lease.MachineID, now, false)

		if _, err := admin.ExecContext(ctx, `WITH inserted AS (
			INSERT INTO runner_sessions(
				organization_id,project_id,issue_id,attempt_id,start_key,started_at,completed_at,
				backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,worker_reaped_at,
				payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			SELECT $1,$2,'wi_1',$3,'start_'||n,$4,$5,'host','host','host_validation','','p1','completed',101,$5,
				'obj_s_'||n,repeat('a',64),10,10
			FROM generate_series(1,2000) n
			RETURNING id, start_key
		), history AS (
			INSERT INTO runner_session_history(
				organization_id,session_id,revision,mutation_key,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			SELECT $1,id,1,'mut_'||start_key,'obj_h_'||start_key,repeat('b',64),10,10
			FROM inserted
			RETURNING session_id
		)
		INSERT INTO runner_process_receipts(
			organization_id,project_id,session_id,role,runner_id,enrollment_id,machine_id,lease_id,fencing_token,
			authority_hash,pid,group_id,started_at,started_at_ns,cleanup_root,cleanup_path,history_revision,
			registration_object_key,registration_sha256,registration_bytes,registration_content_bytes,
			reap_class,reaped_at,reap_object_key,reap_sha256,reap_bytes,reap_content_bytes,updated_at)
		SELECT $1,$2,i.id,'host_validation',$6,$7,$8,$9,$10,repeat('c',64),101,101,$4,1000,'/tmp','/tmp/work',1,
			'org_receipt_plan/reg/'||i.start_key,repeat('d',64),10,10,
			'committed',$5,'org_receipt_plan/reap/'||i.start_key,repeat('e',64),10,10,$5
		FROM inserted i JOIN history h ON h.session_id=i.id`,
			org, lease.ProjectID, event.ID, now.Add(-2*time.Hour), now.Add(-time.Hour),
			runnerID, enrollmentID, lease.MachineID, lease.LeaseID, lease.FencingToken,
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
			{name: "registration_object_key", column: "registration_object_key", wantIndex: "runner_process_receipts_reg_obj_key_lookup"},
			{name: "reap_object_key", column: "reap_object_key", wantIndex: "runner_process_receipts_reap_obj_key_lookup"},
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
				if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(org)); err != nil {
					t.Fatal(err)
				}
				query := `EXPLAIN (FORMAT JSON) SELECT EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND ` + tc.column + `=c.key) FROM (VALUES ($2::text)) AS c(key)`
				var raw string
				if err := tx.QueryRowContext(ctx, query, string(org), "org_receipt_plan/missing-object-key").Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var plans []struct {
					Plan map[string]any `json:"Plan"`
				}
				if err := json.Unmarshal([]byte(raw), &plans); err != nil {
					t.Fatal(err)
				}
				var found bool
				var walk func(map[string]any)
				walk = func(node map[string]any) {
					if node["Relation Name"] == "runner_process_receipts" {
						nodeType, _ := node["Node Type"].(string)
						indexName, _ := node["Index Name"].(string)
						indexCond, _ := node["Index Cond"].(string)
						if nodeType == "Seq Scan" {
							t.Fatalf("unexpected Seq Scan on runner_process_receipts:\n%s", raw)
						}
						if indexName == tc.wantIndex && (nodeType == "Index Only Scan" || nodeType == "Index Scan") && strings.Contains(indexCond, tc.column) {
							found = true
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
				if !found {
					t.Fatalf("expected indexed lookup on %s (%s):\n%s", tc.wantIndex, tc.column, raw)
				}
			})
		}
	})
}
