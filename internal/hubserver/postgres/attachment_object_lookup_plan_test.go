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

func TestAttachmentObjectLookupPlanGuard(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()

	expectedIndexes := []struct {
		table     string
		column    string
		indexName string
	}{
		{table: "runner_project_configurations", column: "payload_object_key", indexName: "runner_project_configs_payload_object_key_idx"},
		{table: "runner_project_configurations", column: "request_payload_object_key", indexName: "runner_project_configs_request_object_key_idx"},
		{table: "runner_project_configurations", column: "observation_payload_object_key", indexName: "runner_project_configs_observation_object_key_idx"},
		{table: "runner_configuration_snapshots", column: "defaults_object_key", indexName: "runner_config_snapshots_defaults_object_key_idx"},
		{table: "change_versions", column: "landed_object_key", indexName: "change_versions_landed_object_key_idx"},
		{table: "project_action_runs", column: "command_object_key", indexName: "project_action_runs_command_object_key_idx"},
		{table: "project_action_runs", column: "output_object_key", indexName: "project_action_runs_output_object_key_idx"},
		{table: "runner_process_receipts", column: "registration_object_key", indexName: "runner_process_receipts_registration_object_key_idx"},
		{table: "runner_process_receipts", column: "reap_object_key", indexName: "runner_process_receipts_reap_object_key_idx"},
		{table: "github_cutovers", column: "receipt_object_key", indexName: "github_cutovers_receipt_object_key_idx"},
		{table: "github_outbound", column: "payload_object_key", indexName: "github_outbound_payload_object_key_idx"},
		{table: "github_webhook_receipts", column: "payload_object_key", indexName: "github_webhook_receipts_payload_object_key_idx"},
		{table: "neutral_import_records", column: "payload_object_key", indexName: "neutral_import_records_payload_object_key_idx"},
		{table: "hosted_runtime_revisions", column: "object_key", indexName: "hosted_runtime_revisions_object_key_idx"},
		{table: "sprite_lifecycle_operations", column: "receipt_object_key", indexName: "sprite_lifecycle_ops_receipt_object_key_idx"},
		{table: "scheduler_event_heads", column: "payload_object_key", indexName: "scheduler_event_heads_payload_object_key_idx"},
		{table: "workspace_terminal_recordings", column: "cast_object_key", indexName: "workspace_terminal_recordings_cast_object_key_idx"},
		{table: "conversation_attachments", column: "content_attachment_id", indexName: "conversation_attachments_content_id_idx"},
		{table: "conversation_tool_revisions", column: "content_attachment_id", indexName: "conversation_tool_revisions_content_id_idx"},
		{table: "issue_archive_message_payloads", column: "content_id", indexName: "issue_archive_message_payloads_content_id_idx"},
	}

	for _, tc := range expectedIndexes {
		t.Run("index_"+tc.indexName, func(t *testing.T) {
			var valid, ready, partial bool
			var leading string
			err := admin.QueryRowContext(ctx, `
				SELECT i.indisvalid, i.indisready, i.indpred IS NOT NULL,
				       (SELECT string_agg(a.attname, ',' ORDER BY k.ord)
				          FROM unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord)
				          JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
				         WHERE k.ord <= 2)
				  FROM pg_index i
				  JOIN pg_class idx ON idx.oid = i.indexrelid
				  JOIN pg_class tbl ON tbl.oid = i.indrelid
				 WHERE idx.relnamespace = 'public'::regnamespace
				   AND tbl.relname = $1
				   AND idx.relname = $2`, tc.table, tc.indexName).Scan(&valid, &ready, &partial, &leading)
			if err != nil {
				t.Fatalf("lookup index %s on %s: %v", tc.indexName, tc.table, err)
			}
			wantLeading := "organization_id," + tc.column
			if !valid || !ready || partial || leading != wantLeading {
				t.Fatalf("index %s on %s = (valid=%v ready=%v partial=%v leading=%q), want (true true false %q)", tc.indexName, tc.table, valid, ready, partial, leading, wantLeading)
			}
		})
	}

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	objects := eventstore.NewContent(pgstoretest.NewHistoryObjects())
	for _, org := range []tracker.OrganizationID{"org_lookup_plan_a", "org_lookup_plan_b"} {
		pgstoretest.SeedLeaseFamily(t, repository, org)
		lease := pgstoretest.ClaimLease(t, repository, org, pgstoretest.LeaseClaim(1))
		payload, err := objects.PreparePayload(ctx, org, []byte(`{"attempt_id":"attempt_`+string(org)+`"}`))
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
		runnerID := "runner_" + string(org)
		enrollmentID := "enrollment_" + runnerID
		pgstoretest.SeedRunnerIdentity(t, repository, org, runnerID, lease.MachineID, now, false)

		if _, err := admin.ExecContext(ctx, `
			WITH inserted_sessions AS (
				INSERT INTO runner_sessions(
					organization_id,project_id,issue_id,attempt_id,start_key,started_at,completed_at,
					backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,worker_reaped_at,
					payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
				SELECT $1,$2,'wi_1',$3,'sk_'||n,$4,$4,'host','host','host_validation','','p1','completed',101,$4,'obj_'||n,repeat('a',64),10,10
				  FROM generate_series(1,500) n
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
				reap_class,reaped_at,reap_object_key,updated_at)
			SELECT $1,$2,s.id,'host_validation',$5,$6,$7,$8,$9,repeat('c',64),101,101,$4,1000,'/tmp','/tmp/work',1,
			       'orgs/'||$1||'/archive/reg_'||s.start_key,repeat('d',64),10,10,
			       'committed',$4,'orgs/'||$1||'/archive/reap_'||s.start_key,$4
			  FROM inserted_sessions s
			  JOIN inserted_history h ON h.session_id = s.id`,
			org, lease.ProjectID, event.ID, now, runnerID, enrollmentID, lease.MachineID, lease.LeaseID, lease.FencingToken,
		); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE runner_process_receipts`); err != nil {
		t.Fatal(err)
	}

	planCases := []struct {
		name      string
		query     string
		column    string
		wantIndex string
	}{
		{
			name:      "runner_process_receipts_registration",
			query:     `SELECT EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND registration_object_key=$2)`,
			column:    "registration_object_key",
			wantIndex: "runner_process_receipts_registration_object_key_idx",
		},
		{
			name:      "runner_process_receipts_reap",
			query:     `SELECT EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND reap_object_key=$2)`,
			column:    "reap_object_key",
			wantIndex: "runner_process_receipts_reap_object_key_idx",
		},
	}

	tx, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE detent_runtime_v2`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id', $1, true)`, "org_lookup_plan_a"); err != nil {
		t.Fatal(err)
	}

	for _, tc := range planCases {
		t.Run("plan_"+tc.name, func(t *testing.T) {
			var raw string
			if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) `+tc.query, "org_lookup_plan_a", "orgs/org_lookup_plan_a/archive/missing").Scan(&raw); err != nil {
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
					filter, _ := node["Filter"].(string)
					if nodeType == "Seq Scan" {
						t.Fatalf("unexpected Seq Scan on runner_process_receipts:\n%s", raw)
					}
					if strings.Contains(filter, tc.column) {
						t.Fatalf("unexpected unindexed Filter on runner_process_receipts.%s:\n%s", tc.column, raw)
					}
					if indexName == tc.wantIndex && (nodeType == "Index Only Scan" || nodeType == "Index Scan") {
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
			if !foundIndex {
				t.Fatalf("expected index lookup %s on runner_process_receipts:\n%s", tc.wantIndex, raw)
			}
		})
	}
}
