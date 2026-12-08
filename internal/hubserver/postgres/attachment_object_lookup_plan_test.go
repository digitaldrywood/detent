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
	org := tracker.OrganizationID("org_attach_plan")
	otherOrg := tracker.OrganizationID("org_attach_plan_other")
	now := time.Date(2026, 12, 8, 20, 0, 0, 0, time.UTC)
	digest := strings.Repeat("a", 64)

	pgstoretest.SeedLeaseFamily(t, repository, org)
	pgstoretest.SeedLeaseFamily(t, repository, otherOrg)
	lease := pgstoretest.ClaimLease(t, repository, org, pgstoretest.LeaseClaim(1))
	objects := eventstore.NewContent(pgstoretest.NewHistoryObjects())
	payload, err := objects.PreparePayload(ctx, org, []byte(`{"attempt_id":"attempt_plan"}`))
	if err != nil {
		t.Fatal(err)
	}
	event := pgstoretest.AttemptEvent(lease)
	event.PayloadObjectKey = payload.Key
	event.PayloadReference = payload
	runnerID := "runner_plan"
	enrollmentID := "enrollment_" + runnerID
	if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
		_, _, err := w.RecordAttemptEvent(ctx, event)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	pgstoretest.SeedRunnerIdentity(t, repository, org, runnerID, lease.MachineID, now, false)

	if _, err := admin.ExecContext(ctx, `WITH inserted AS (
		INSERT INTO runner_sessions(
			organization_id,project_id,issue_id,attempt_id,start_key,started_at,completed_at,
			backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,worker_reaped_at,
			payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
		SELECT $1,$2,'wi_1',$3,'start_'||n,$4,$4,'host','host','agent','','p1','completed',n,$4,'org_attach_plan/session/'||n,$5,10,10
		FROM generate_series(1,2000) n
		RETURNING id
	), hist AS (
		INSERT INTO runner_session_history(
			organization_id,session_id,revision,mutation_key,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
		SELECT $1,id,1,'mut_'||id,'org_attach_plan/history/'||id,$5,10,10
		FROM inserted
		RETURNING session_id
	)
	INSERT INTO runner_process_receipts(
		organization_id,project_id,session_id,role,runner_id,enrollment_id,machine_id,lease_id,fencing_token,
		authority_hash,pid,group_id,started_at,started_at_ns,cleanup_root,cleanup_path,history_revision,
		registration_object_key,registration_sha256,registration_bytes,registration_content_bytes,
		reap_class,reaped_at,reap_object_key,updated_at)
	SELECT $1,$2,session_id,'agent',$6,$7,$8,$9,$10,$5,session_id::integer,session_id::integer,$4,session_id,'/tmp','/tmp/work',1,
		'org_attach_plan/reg/'||session_id,$5,10,10,'committed',$4,'org_attach_plan/reap/'||session_id,$4
	FROM hist`,
		org, lease.ProjectID, event.ID, now, digest, runnerID, enrollmentID, lease.MachineID, lease.LeaseID, lease.FencingToken,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE runner_process_receipts`); err != nil {
		t.Fatal(err)
	}

	assertIndexPlan := func(t *testing.T, forceNoSeqScan bool, query string, args []any, table, wantIndex string) {
		t.Helper()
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
		if forceNoSeqScan {
			if _, err := tx.ExecContext(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
				t.Fatal(err)
			}
		}
		var raw string
		if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) `+query, args...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var plans []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(raw), &plans); err != nil {
			t.Fatal(err)
		}
		var sawIndex bool
		var walk func(map[string]any)
		walk = func(node map[string]any) {
			if node["Relation Name"] == table {
				nodeType, _ := node["Node Type"].(string)
				indexName, _ := node["Index Name"].(string)
				if nodeType == "Seq Scan" {
					t.Fatalf("unexpected Seq Scan on %s:\n%s", table, raw)
				}
				if indexName == wantIndex && (nodeType == "Index Scan" || nodeType == "Index Only Scan" || nodeType == "Bitmap Index Scan") {
					sawIndex = true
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
		if !sawIndex {
			t.Fatalf("expected index scan using %s on %s:\n%s", wantIndex, table, raw)
		}
	}

	t.Run("runner_process_receipts_natural_plan", func(t *testing.T) {
		assertIndexPlan(t, false,
			`SELECT EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND registration_object_key=c.key) FROM (VALUES ($2::text)) AS c(key)`,
			[]any{string(org), "org_attach_plan/reg/missing"},
			"runner_process_receipts", "runner_process_receipts_registration_object_key_lookup")
		assertIndexPlan(t, false,
			`SELECT EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND reap_object_key=c.key) FROM (VALUES ($2::text)) AS c(key)`,
			[]any{string(org), "org_attach_plan/reap/missing"},
			"runner_process_receipts", "runner_process_receipts_reap_object_key_lookup")
	})

	for _, tc := range []struct {
		table     string
		column    string
		wantIndex string
		query     string
		args      []any
	}{
		{table: "runner_project_configurations", column: "payload_object_key", wantIndex: "runner_project_configurations_payload_key_lookup"},
		{table: "runner_project_configurations", column: "request_payload_object_key", wantIndex: "runner_project_configurations_request_payload_key_lookup"},
		{table: "runner_project_configurations", column: "observation_payload_object_key", wantIndex: "runner_project_configurations_observation_payload_key_lookup"},
		{table: "runner_configuration_snapshots", column: "defaults_object_key", wantIndex: "runner_configuration_snapshots_defaults_object_key_lookup"},
		{table: "change_versions", column: "landed_object_key", wantIndex: "change_versions_landed_object_key_lookup"},
		{table: "project_action_runs", column: "command_object_key", wantIndex: "project_action_runs_command_object_key_lookup"},
		{table: "project_action_runs", column: "output_object_key", wantIndex: "project_action_runs_output_object_key_lookup"},
		{table: "runner_process_receipts", column: "registration_object_key", wantIndex: "runner_process_receipts_registration_object_key_lookup"},
		{table: "runner_process_receipts", column: "reap_object_key", wantIndex: "runner_process_receipts_reap_object_key_lookup"},
		{table: "github_cutovers", column: "receipt_object_key", wantIndex: "github_cutovers_receipt_object_key_lookup"},
		{table: "github_outbound", column: "payload_object_key", wantIndex: "github_outbound_payload_object_key_lookup"},
		{table: "github_webhook_receipts", column: "payload_object_key", wantIndex: "github_webhook_receipts_payload_object_key_lookup"},
		{table: "neutral_import_records", column: "payload_object_key", wantIndex: "neutral_import_records_payload_object_key_lookup"},
		{table: "hosted_runtime_revisions", column: "object_key", wantIndex: "hosted_runtime_revisions_object_key_lookup"},
		{table: "sprite_lifecycle_operations", column: "receipt_object_key", wantIndex: "sprite_lifecycle_operations_receipt_object_key_lookup"},
		{table: "scheduler_event_heads", column: "payload_object_key", wantIndex: "scheduler_event_heads_payload_object_key_lookup"},
		{table: "workspace_terminal_recordings", column: "cast_object_key", wantIndex: "workspace_terminal_recordings_cast_object_key_lookup"},
		{
			table:     "conversation_attachments",
			column:    "content_attachment_id",
			wantIndex: "conversation_attachments_content_attachment_id_lookup",
			query:     `SELECT EXISTS (SELECT 1 FROM conversation_attachments WHERE organization_id=$1 AND content_attachment_id=$2 AND id<>$3)`,
			args:      []any{string(org), "content_missing", "att_exclude"},
		},
		{
			table:     "conversation_tool_revisions",
			column:    "content_attachment_id",
			wantIndex: "conversation_tool_revisions_content_attachment_id_lookup",
			query:     `SELECT EXISTS (SELECT 1 FROM conversation_tool_revisions WHERE organization_id=$1 AND content_attachment_id=$2)`,
			args:      []any{string(org), "content_missing"},
		},
		{
			table:     "issue_archive_message_payloads",
			column:    "content_id",
			wantIndex: "issue_archive_message_payloads_content_id_lookup",
			query:     `SELECT EXISTS (SELECT 1 FROM issue_archive_message_payloads WHERE organization_id=$1 AND content_id=$2)`,
			args:      []any{string(org), "content_missing"},
		},
	} {
		t.Run(tc.table+"_"+tc.column, func(t *testing.T) {
			query := tc.query
			args := tc.args
			if query == "" {
				query = `SELECT EXISTS (SELECT 1 FROM ` + tc.table + ` WHERE organization_id=$1 AND ` + tc.column + `=c.key) FROM (VALUES ($2::text)) AS c(key)`
				args = []any{string(org), "org_attach_plan/missing"}
			}
			assertIndexPlan(t, true, query, args, tc.table, tc.wantIndex)
		})
	}

	t.Run("runner_process_receipts_tenant_isolation", func(t *testing.T) {
		var regKey, reapKey string
		if err := admin.QueryRowContext(ctx, `SELECT registration_object_key, reap_object_key FROM runner_process_receipts WHERE organization_id=$1 LIMIT 1`, org).Scan(&regKey, &reapKey); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			org  tracker.OrganizationID
			key  string
			want bool
		}{
			{org: org, key: regKey, want: true},
			{org: org, key: reapKey, want: true},
			{org: org, key: "org_attach_plan/reg/missing", want: false},
			{org: otherOrg, key: regKey, want: false},
			{org: otherOrg, key: reapKey, want: false},
		} {
			if err := repository.ReadTenant(ctx, tc.org, corestore.Serving, func(r tenantstore.Reader) error {
				exists, err := r.AttachmentObjectExists(ctx, "", tc.key)
				if err != nil {
					return err
				}
				if exists != tc.want {
					t.Errorf("org=%s key=%s exists=%v, want %v", tc.org, tc.key, exists, tc.want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
}
