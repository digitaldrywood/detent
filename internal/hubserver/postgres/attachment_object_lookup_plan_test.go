package postgres_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAttachmentObjectLookupIndexesPlanGuard(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()

	cases := []struct {
		table     string
		column    string
		wantIndex string
	}{
		{"runner_project_configurations", "payload_object_key", "runner_project_configs_payload_key_lookup"},
		{"runner_project_configurations", "request_payload_object_key", "runner_project_configs_request_key_lookup"},
		{"runner_project_configurations", "observation_payload_object_key", "runner_project_configs_observation_key_lookup"},
		{"runner_configuration_snapshots", "defaults_object_key", "runner_config_snapshots_defaults_key_lookup"},
		{"change_versions", "landed_object_key", "change_versions_landed_object_key_lookup"},
		{"project_action_runs", "command_object_key", "project_action_runs_command_key_lookup"},
		{"project_action_runs", "output_object_key", "project_action_runs_output_key_lookup"},
		{"runner_process_receipts", "registration_object_key", "runner_process_receipts_registration_key_lookup"},
		{"runner_process_receipts", "reap_object_key", "runner_process_receipts_reap_key_lookup"},
		{"github_cutovers", "receipt_object_key", "github_cutovers_receipt_object_key_lookup"},
		{"github_outbound", "payload_object_key", "github_outbound_payload_object_key_lookup"},
		{"github_webhook_receipts", "payload_object_key", "github_webhook_receipts_payload_key_lookup"},
		{"neutral_import_records", "payload_object_key", "neutral_import_records_payload_key_lookup"},
		{"hosted_runtime_revisions", "object_key", "hosted_runtime_revisions_object_key_lookup"},
		{"sprite_lifecycle_operations", "receipt_object_key", "sprite_lifecycle_ops_receipt_key_lookup"},
		{"scheduler_event_heads", "payload_object_key", "scheduler_event_heads_payload_key_lookup"},
		{"workspace_terminal_recordings", "cast_object_key", "workspace_terminal_recordings_cast_key_lookup"},
		{"conversation_attachments", "content_attachment_id", "conversation_attachments_content_lookup"},
		{"conversation_tool_revisions", "content_attachment_id", "conversation_tool_revisions_content_lookup"},
		{"issue_archive_message_payloads", "content_id", "issue_archive_message_payloads_content_lookup"},
	}

	for _, tc := range cases {
		t.Run(tc.table+"_"+tc.column, func(t *testing.T) {
			var valid bool
			var def string
			if err := admin.QueryRowContext(ctx,
				`SELECT i.indisvalid AND i.indisready, pg_get_indexdef(i.indexrelid)
				 FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
				 WHERE c.relnamespace='public'::regnamespace AND c.relname=$1`,
				tc.wantIndex,
			).Scan(&valid, &def); err != nil || !valid {
				t.Fatalf("index %s valid/ready = %v, err = %v", tc.wantIndex, valid, err)
			}
			wantPrefix := fmt.Sprintf("ON public.%s USING btree (organization_id, %s", tc.table, tc.column)
			if !strings.Contains(def, wantPrefix) {
				t.Fatalf("index %s definition = %q, want prefix %q", tc.wantIndex, def, wantPrefix)
			}
		})
	}

	t.Run("runner_process_receipts_natural_index_scan", func(t *testing.T) {
		now := pgstoretest.HistoryAt()
		orgs := []tracker.OrganizationID{"org_receipt_plan_a", "org_receipt_plan_b"}
		for i, org := range orgs {
			pgstoretest.SeedLeaseFamily(t, repository, org)
			lease := pgstoretest.ClaimLease(t, repository, org, pgstoretest.LeaseClaim(1))
			objects := eventstore.NewContent(pgstoretest.NewHistoryObjects())
			payload, err := objects.PreparePayload(ctx, org, []byte(fmt.Sprintf(`{"attempt_id":"att_%d"}`, i)))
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
			runnerID := fmt.Sprintf("runner_%d", i)
			enrollmentID := "enrollment_" + runnerID
			pgstoretest.SeedRunnerIdentity(t, repository, org, runnerID, lease.MachineID, now, false)

			if _, err := admin.ExecContext(ctx, `
				WITH inserted_sessions AS (
					INSERT INTO runner_sessions(
						organization_id,project_id,issue_id,attempt_id,start_key,started_at,completed_at,
						backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,worker_reaped_at,
						payload_object_key,payload_sha256,payload_bytes,payload_content_bytes
					)
					SELECT $1,$2,'wi_1',$3,'start_'||n,$4,$4,'host','host','agent','','p1','completed',1000+n,$4,
						'orgs/'||$1||'/blobs/sha256/aa/'||lpad(to_hex(n),64,'0'),repeat('a',64),10,10
					FROM generate_series(1,250) AS n
					RETURNING id, start_key
				),
				inserted_history AS (
					INSERT INTO runner_session_history(
						organization_id,session_id,revision,mutation_key,
						payload_object_key,payload_sha256,payload_bytes,payload_content_bytes
					)
					SELECT $1,s.id,1,'mut_'||s.start_key,
						'orgs/'||$1||'/blobs/sha256/bb/'||lpad(to_hex(s.id),64,'0'),repeat('b',64),10,10
					FROM inserted_sessions s
					RETURNING session_id
				)
				INSERT INTO runner_process_receipts(
					organization_id,project_id,session_id,role,runner_id,enrollment_id,machine_id,lease_id,fencing_token,
					authority_hash,pid,group_id,started_at,started_at_ns,cleanup_root,cleanup_path,history_revision,
					registration_object_key,registration_sha256,registration_bytes,registration_content_bytes,
					reap_class,reaped_at,reap_object_key,reap_sha256,reap_bytes,reap_content_bytes,updated_at
				)
				SELECT $1,$2,h.session_id,'agent',$5,$6,$7,$8,$9,repeat('c',64),2000+h.session_id,2000+h.session_id,$4,1000,'/tmp','/tmp/work',1,
					'orgs/'||$1||'/blobs/sha256/cc/'||lpad(to_hex(h.session_id),64,'0'),repeat('c',64),10,10,
					'committed',$4,'orgs/'||$1||'/blobs/sha256/dd/'||lpad(to_hex(h.session_id),64,'0'),repeat('d',64),10,10,$4
				FROM inserted_history h`,
				org, lease.ProjectID, event.ID, now, runnerID, enrollmentID, lease.MachineID, lease.LeaseID, lease.FencingToken,
			); err != nil {
				t.Fatalf("seed runner_process_receipts for %s: %v", org, err)
			}
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE runner_process_receipts`); err != nil {
			t.Fatal(err)
		}

		for _, org := range orgs {
			for _, col := range []struct {
				name, index string
			}{
				{"registration_object_key", "runner_process_receipts_registration_key_lookup"},
				{"reap_object_key", "runner_process_receipts_reap_key_lookup"},
			} {
				tx, err := admin.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE detent_runtime_v2`); err != nil {
					_ = tx.Rollback()
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(org)); err != nil {
					_ = tx.Rollback()
					t.Fatal(err)
				}
				var raw string
				query := fmt.Sprintf(`EXPLAIN (FORMAT JSON) SELECT EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND %s=c.key) FROM (VALUES ($2::text)) AS c(key)`, col.name)
				missingKey := fmt.Sprintf("orgs/%s/blobs/sha256/ff/%s", org, strings.Repeat("f", 64))
				if err := tx.QueryRowContext(ctx, query, string(org), missingKey).Scan(&raw); err != nil {
					_ = tx.Rollback()
					t.Fatal(err)
				}
				_ = tx.Rollback()
				var plans []map[string]any
				if err := json.Unmarshal([]byte(raw), &plans); err != nil {
					t.Fatalf("parse explain JSON: %v", err)
				}
				if !planUsesIndexedKey(plans, col.index, col.name) {
					t.Fatalf("natural plan for %s runner_process_receipts.%s did not use indexed key lookup %s:\n%s", org, col.name, col.index, raw)
				}
			}
		}
	})
}

func planUsesIndexedKey(plans []map[string]any, indexName, column string) bool {
	var walk func(any) bool
	walk = func(node any) bool {
		switch v := node.(type) {
		case map[string]any:
			if name, ok := v["Index Name"].(string); ok && name == indexName {
				cond, _ := v["Index Cond"].(string)
				if strings.Contains(cond, "organization_id") && strings.Contains(cond, column) {
					return true
				}
			}
			for _, child := range v {
				if walk(child) {
					return true
				}
			}
		case []any:
			for _, child := range v {
				if walk(child) {
					return true
				}
			}
		}
		return false
	}
	for _, p := range plans {
		if walk(p) {
			return true
		}
	}
	return false
}
