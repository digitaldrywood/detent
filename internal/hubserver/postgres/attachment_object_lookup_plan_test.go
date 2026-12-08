package postgres_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAttachmentObjectLookupIndexesAndRunnerProcessPlanGuard(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()
	now := pgstoretest.HistoryAt()

	expectedIndexes := []struct {
		indexName string
		tableName string
		column    string
	}{
		{"runner_project_configs_payload_key_lookup", "runner_project_configurations", "payload_object_key"},
		{"runner_project_configs_request_payload_key_lookup", "runner_project_configurations", "request_payload_object_key"},
		{"runner_project_configs_obs_payload_key_lookup", "runner_project_configurations", "observation_payload_object_key"},
		{"runner_config_snapshots_defaults_key_lookup", "runner_configuration_snapshots", "defaults_object_key"},
		{"change_versions_landed_object_key_lookup", "change_versions", "landed_object_key"},
		{"project_action_runs_command_object_key_lookup", "project_action_runs", "command_object_key"},
		{"project_action_runs_output_object_key_lookup", "project_action_runs", "output_object_key"},
		{"runner_process_receipts_reg_object_key_lookup", "runner_process_receipts", "registration_object_key"},
		{"runner_process_receipts_reap_object_key_lookup", "runner_process_receipts", "reap_object_key"},
		{"github_cutovers_receipt_object_key_lookup", "github_cutovers", "receipt_object_key"},
		{"github_outbound_payload_object_key_lookup", "github_outbound", "payload_object_key"},
		{"github_webhook_receipts_payload_object_key_lookup", "github_webhook_receipts", "payload_object_key"},
		{"neutral_import_records_payload_object_key_lookup", "neutral_import_records", "payload_object_key"},
		{"hosted_runtime_revisions_object_key_lookup", "hosted_runtime_revisions", "object_key"},
		{"org_sprite_pools_bootstrap_object_key_lookup", "organization_sprite_pools", "bootstrap_object_key"},
		{"sprite_lifecycle_ops_receipt_object_key_lookup", "sprite_lifecycle_operations", "receipt_object_key"},
		{"scheduler_event_heads_payload_object_key_lookup", "scheduler_event_heads", "payload_object_key"},
		{"workspace_terminal_rec_cast_object_key_lookup", "workspace_terminal_recordings", "cast_object_key"},
		{"conversation_attachments_content_id_lookup", "conversation_attachments", "content_attachment_id"},
		{"conversation_tool_revisions_content_id_lookup", "conversation_tool_revisions", "content_attachment_id"},
		{"issue_archive_message_payloads_content_id_lookup", "issue_archive_message_payloads", "content_id"},
	}

	for _, tc := range expectedIndexes {
		var tableName, col0, col1 string
		var valid, ready, hasPredicate bool
		err := admin.QueryRowContext(ctx, `
			SELECT t.relname,
			       a0.attname,
			       a1.attname,
			       i.indisvalid,
			       i.indisready,
			       i.indpred IS NOT NULL
			  FROM pg_index i
			  JOIN pg_class c ON c.oid = i.indexrelid
			  JOIN pg_class t ON t.oid = i.indrelid
			  JOIN pg_attribute a0 ON a0.attrelid = t.oid AND a0.attnum = i.indkey[0]
			  JOIN pg_attribute a1 ON a1.attrelid = t.oid AND a1.attnum = i.indkey[1]
			 WHERE c.relnamespace = 'public'::regnamespace
			   AND c.relname = $1`, tc.indexName).Scan(&tableName, &col0, &col1, &valid, &ready, &hasPredicate)
		if err != nil {
			t.Fatalf("lookup index %s missing: %v", tc.indexName, err)
		}
		if tableName != tc.tableName || col0 != "organization_id" || col1 != tc.column || !valid || !ready || hasPredicate {
			t.Fatalf("lookup index %s = (%s, %s, %s, valid=%t, ready=%t, partial=%t); want (%s, organization_id, %s, valid=true, ready=true, partial=false)",
				tc.indexName, tableName, col0, col1, valid, ready, hasPredicate, tc.tableName, tc.column)
		}
	}

	type seededTenant struct {
		org tracker.OrganizationID
	}
	seedReceipts := func(org tracker.OrganizationID, suffix string, count int) seededTenant {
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
			WITH inserted AS (
				INSERT INTO runner_sessions(
					organization_id,project_id,issue_id,attempt_id,start_key,started_at,completed_at,
					backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,worker_reaped_at,
					payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
				SELECT $1,$2,'wi_1',$3,'start_'||$4||'_'||n,$5,$5,'host','host','host_validation','','p1','completed',101,$5,
				       'sobj_'||$4||'_'||n,repeat('a',64),10,10
				  FROM generate_series(1,$6) n
				RETURNING id, start_key
			), hist AS (
				INSERT INTO runner_session_history(
					organization_id,session_id,revision,mutation_key,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
				SELECT $1,id,1,'mut_'||start_key,'hobj_'||start_key,repeat('b',64),10,10
				  FROM inserted
				RETURNING session_id
			)
			INSERT INTO runner_process_receipts(
				organization_id,project_id,session_id,role,runner_id,enrollment_id,machine_id,lease_id,fencing_token,
				authority_hash,pid,group_id,started_at,started_at_ns,cleanup_root,cleanup_path,history_revision,
				registration_object_key,registration_sha256,registration_bytes,registration_content_bytes,
				reap_class,reaped_at,reap_object_key,reap_sha256,reap_bytes,reap_content_bytes,updated_at)
			SELECT $1,$2,i.id,'host_validation',$7,$8,$9,$10,$11,repeat('c',64),101,101,$5,1000,'/tmp','/tmp/work',1,
			       'reg_'||i.start_key,repeat('d',64),10,10,
			       'committed',$5,'reap_'||i.start_key,repeat('e',64),10,10,$5
			  FROM inserted i
			  JOIN hist h ON h.session_id = i.id`,
			org, lease.ProjectID, event.ID, suffix, now, count,
			runnerID, enrollmentID, lease.MachineID, lease.LeaseID, lease.FencingToken,
		); err != nil {
			t.Fatal(err)
		}
		return seededTenant{org: org}
	}

	first := seedReceipts("org_proc_plan_a", "a", 1500)
	second := seedReceipts("org_proc_plan_b", "b", 1500)

	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE runner_process_receipts`); err != nil {
		t.Fatal(err)
	}

	// Verify tenant-scoped functional lookups for registration_object_key and reap_object_key.
	for _, tc := range []struct {
		name string
		org  tracker.OrganizationID
		key  string
		want bool
	}{
		{name: "org_a_reg_hit", org: first.org, key: "reg_start_a_750", want: true},
		{name: "org_a_reap_hit", org: first.org, key: "reap_start_a_750", want: true},
		{name: "org_a_miss", org: first.org, key: "missing_object_key", want: false},
		{name: "org_a_cross_tenant_reg_isolated", org: first.org, key: "reg_start_b_750", want: false},
		{name: "org_b_reap_hit", org: second.org, key: "reap_start_b_750", want: true},
		{name: "org_b_cross_tenant_reap_isolated", org: second.org, key: "reap_start_a_750", want: false},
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
				t.Fatalf("ReferencedAttachmentObjects(%s, %s) = %v, want [%t]", tc.org, tc.key, got, tc.want)
			}
		})
	}

	const checkSQL = `SELECT
		EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND registration_object_key=c.key) OR
		EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND reap_object_key=c.key)
		FROM (VALUES ($2::text)) AS c(key)`

	for _, tc := range []struct {
		name         string
		forceGeneric bool
	}{
		{name: "custom_plan"},
		{name: "generic_plan", forceGeneric: true},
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
			if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(first.org)); err != nil {
				t.Fatal(err)
			}
			var raw string
			if tc.forceGeneric {
				if _, err := tx.ExecContext(ctx, `SET LOCAL plan_cache_mode = force_generic_plan`); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(ctx, `PREPARE proc_receipt_key_lookup(text,text) AS `+checkSQL); err != nil {
					t.Fatal(err)
				}
				defer func() { _, _ = tx.ExecContext(ctx, `DEALLOCATE proc_receipt_key_lookup`) }()
				if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) EXECUTE proc_receipt_key_lookup('org_proc_plan_a','missing_object_key')`).Scan(&raw); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) `+checkSQL, string(first.org), "missing_object_key").Scan(&raw); err != nil {
					t.Fatal(err)
				}
			}
			var plans []struct {
				Plan map[string]any `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(raw), &plans); err != nil {
				t.Fatal(err)
			}
			seenIndexes := map[string]bool{}
			var walk func(map[string]any)
			walk = func(node map[string]any) {
				if node["Relation Name"] == "runner_process_receipts" {
					nodeType, _ := node["Node Type"].(string)
					indexName, _ := node["Index Name"].(string)
					if nodeType == "Seq Scan" {
						t.Fatalf("unexpected Seq Scan on runner_process_receipts:\n%s", raw)
					}
					if strings.Contains(nodeType, "Index") && indexName != "" {
						seenIndexes[indexName] = true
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
			for _, wantIdx := range []string{
				"runner_process_receipts_reg_object_key_lookup",
				"runner_process_receipts_reap_object_key_lookup",
			} {
				if !seenIndexes[wantIdx] {
					t.Fatalf("expected index scan using %s, saw %v:\n%s", wantIdx, seenIndexes, raw)
				}
			}
		})
	}
}
