package postgres_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAttachmentReferenceLookupPlanGuard(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()
	now := pgstoretest.HistoryAt()

	expectedIndexes := []string{
		"runner_project_configs_payload_key_lookup",
		"runner_project_configs_request_payload_key_lookup",
		"runner_project_configs_observation_payload_key_lookup",
		"runner_config_snapshots_defaults_key_lookup",
		"change_versions_landed_object_key_lookup",
		"project_action_runs_command_object_key_lookup",
		"project_action_runs_output_object_key_lookup",
		"runner_process_receipts_registration_key_lookup",
		"runner_process_receipts_reap_key_lookup",
		"github_cutovers_receipt_object_key_lookup",
		"github_outbound_payload_object_key_lookup",
		"github_webhook_receipts_payload_key_lookup",
		"neutral_import_records_payload_key_lookup",
		"hosted_runtime_revisions_object_key_lookup",
		"org_sprite_pools_bootstrap_key_lookup",
		"sprite_lifecycle_ops_receipt_key_lookup",
		"scheduler_event_heads_payload_key_lookup",
		"workspace_terminal_recordings_cast_key_lookup",
		"conversation_attachments_content_id_lookup",
		"conversations_content_attachment_id_lookup",
		"conversation_messages_content_id_lookup",
		"conversation_questions_content_id_lookup",
		"conversation_commands_content_id_lookup",
		"conversation_events_content_id_lookup",
		"conversation_tool_revisions_content_id_lookup",
		"issue_archive_message_payloads_content_id_lookup",
	}
	var validCount int
	if err := admin.QueryRowContext(ctx, `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid WHERE c.relnamespace='public'::regnamespace AND c.relname=ANY($1) AND i.indisvalid AND i.indisready`, expectedIndexes).Scan(&validCount); err != nil {
		t.Fatal(err)
	}
	if validCount != len(expectedIndexes) {
		t.Fatalf("valid lookup indexes = %d, want %d", validCount, len(expectedIndexes))
	}

	seedTenant := func(org tracker.OrganizationID, suffix string, count int) {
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

		if _, err := admin.ExecContext(ctx, `
			WITH inserted_sessions AS (
				INSERT INTO runner_sessions(
					organization_id,project_id,issue_id,attempt_id,start_key,started_at,completed_at,
					backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,worker_reaped_at,
					payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
				SELECT $1,$2,'wi_1',$3,$4||'_'||n,$5,$5,'host','host','agent','','p1','completed',101,$5,
					'obj_'||$4||'_'||n,repeat('a',64),10,10
				FROM generate_series(1,$6) n
				RETURNING id, start_key
			),
			inserted_history AS (
				INSERT INTO runner_session_history(
					organization_id,session_id,revision,mutation_key,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
				SELECT $1,id,1,'mut_'||start_key,'hobj_'||start_key,repeat('b',64),10,10
				FROM inserted_sessions
				RETURNING session_id
			)
			INSERT INTO runner_process_receipts(
				organization_id,project_id,session_id,role,runner_id,enrollment_id,machine_id,lease_id,fencing_token,
				authority_hash,pid,group_id,started_at,started_at_ns,cleanup_root,cleanup_path,history_revision,
				registration_object_key,registration_sha256,registration_bytes,registration_content_bytes,
				reap_class,reaped_at,reap_object_key,reap_sha256,reap_bytes,reap_content_bytes,updated_at)
			SELECT $1,$2,s.id,'agent',$7,$8,$9,$10,$11,repeat('c',64),101,101,$5,1000,'/tmp','/tmp/work',1,
				'reg_'||s.start_key,repeat('d',64),10,10,
				'committed',$5,'reap_'||s.start_key,repeat('e',64),10,10,$5
			FROM inserted_sessions s JOIN inserted_history h ON h.session_id=s.id`,
			org, lease.ProjectID, event.ID, suffix, now, count,
			runnerID, enrollmentID, lease.MachineID, lease.LeaseID, lease.FencingToken,
		); err != nil {
			t.Fatal(err)
		}
	}

	orgA := tracker.OrganizationID("org_lookup_plan_a")
	orgB := tracker.OrganizationID("org_lookup_plan_b")
	seedTenant(orgA, "a", 2000)
	seedTenant(orgB, "b", 100)

	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE runner_process_receipts`); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		org       tracker.OrganizationID
		key       string
		wantFound bool
	}{
		{name: "orgA_registration_hit", org: orgA, key: "reg_a_1000", wantFound: true},
		{name: "orgA_reap_hit", org: orgA, key: "reap_a_1000", wantFound: true},
		{name: "orgA_miss", org: orgA, key: "missing_key", wantFound: false},
		{name: "orgA_isolated_from_orgB", org: orgA, key: "reg_b_1", wantFound: false},
		{name: "orgB_registration_hit", org: orgB, key: "reg_b_1", wantFound: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var found bool
			if err := repository.ReadTenant(ctx, tc.org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				found, err = r.(conversationstore.AttachmentReader).ExternalAttachmentObjectReferenced(ctx, tc.key)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if found != tc.wantFound {
				t.Fatalf("ExternalAttachmentObjectReferenced(%s, %s) = %v, want %v", tc.org, tc.key, found, tc.wantFound)
			}
		})
	}

	for _, tc := range []struct {
		name      string
		column    string
		wantIndex string
	}{
		{name: "registration_object_key", column: "registration_object_key", wantIndex: "runner_process_receipts_registration_key_lookup"},
		{name: "reap_object_key", column: "reap_object_key", wantIndex: "runner_process_receipts_reap_key_lookup"},
	} {
		t.Run("plan_"+tc.name, func(t *testing.T) {
			tx, err := admin.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE detent_runtime_v2`); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(orgA)); err != nil {
				t.Fatal(err)
			}
			query := fmt.Sprintf(`EXPLAIN (FORMAT JSON) SELECT EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND %s=c.key) FROM (VALUES ($2::text)) AS c(key)`, tc.column)
			var raw string
			if err := tx.QueryRowContext(ctx, query, string(orgA), "missing_key").Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var plans []struct {
				Plan map[string]any `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(raw), &plans); err != nil {
				t.Fatal(err)
			}
			var foundIndex bool
			var walk func(map[string]any)
			walk = func(node map[string]any) {
				if node["Relation Name"] == "runner_process_receipts" {
					nodeType, _ := node["Node Type"].(string)
					indexName, _ := node["Index Name"].(string)
					if nodeType == "Seq Scan" {
						t.Fatalf("unexpected Seq Scan on runner_process_receipts:\n%s", raw)
					}
					if indexName == tc.wantIndex && (nodeType == "Index Only Scan" || nodeType == "Index Scan" || nodeType == "Bitmap Index Scan") {
						foundIndex = true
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
			if !foundIndex || !strings.Contains(raw, tc.wantIndex) {
				t.Fatalf("expected indexed lookup on %s:\n%s", tc.wantIndex, raw)
			}
		})
	}
}
