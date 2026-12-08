package postgres_test

import (
	"encoding/json"
	"fmt"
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
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	var seededKeys [2]struct {
		org  tracker.OrganizationID
		reg  string
		reap string
	}
	for i, org := range []tracker.OrganizationID{"org_lookup_plan_a", "org_lookup_plan_b"} {
		pgstoretest.SeedLeaseFamily(t, repository, org)
		lease := pgstoretest.ClaimLease(t, repository, org, pgstoretest.LeaseClaim(1))
		objects := eventstore.NewContent(pgstoretest.NewHistoryObjects())
		payload, err := objects.PreparePayload(ctx, org, []byte(fmt.Sprintf(`{"attempt_id":"attempt_plan_%d"}`, i)))
		if err != nil {
			t.Fatal(err)
		}
		event := pgstoretest.AttemptEvent(lease)
		event.PayloadObjectKey = payload.Key
		event.PayloadReference = payload
		runnerID := fmt.Sprintf("runner_plan_%d", i)
		enrollmentID := "enrollment_" + runnerID
		if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			_, _, err := w.RecordAttemptEvent(ctx, event)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		pgstoretest.SeedRunnerIdentity(t, repository, org, runnerID, lease.MachineID, now, false)

		if _, err := admin.ExecContext(ctx, `WITH inserted_sessions AS (
			INSERT INTO runner_sessions(
				organization_id,project_id,issue_id,attempt_id,start_key,started_at,completed_at,
				backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,worker_reaped_at,
				payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			SELECT $1,$2,'wi_1',$3,'plan_'||n,$4,$4,'host','host','agent','','p1','completed',101,$4,
				'orgs/'||$1||'/blobs/sha256/aa/'||lpad(to_hex(n),64,'0'),lpad(to_hex(n),64,'0'),10,10
			FROM generate_series(1,300) AS n
			RETURNING id, start_key
		), inserted_history AS (
			INSERT INTO runner_session_history(
				organization_id,session_id,revision,mutation_key,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			SELECT $1,id,1,'mut_'||start_key,'orgs/'||$1||'/blobs/sha256/bb/'||lpad(to_hex(id),64,'0'),lpad(to_hex(id),64,'0'),10,10
			FROM inserted_sessions
			RETURNING session_id
		)
		INSERT INTO runner_process_receipts(
			organization_id,project_id,session_id,role,runner_id,enrollment_id,machine_id,lease_id,fencing_token,
			authority_hash,pid,group_id,started_at,started_at_ns,cleanup_root,cleanup_path,history_revision,
			registration_object_key,registration_sha256,registration_bytes,registration_content_bytes,
			reap_class,reaped_at,reap_object_key,reap_sha256,reap_bytes,reap_content_bytes,updated_at)
		SELECT $1,$2,h.session_id,'agent',$5,$6,$7,$8,$9,repeat('c',64),101,101,$4,1000,'/tmp','/tmp/work',1,
			'orgs/'||$1||'/blobs/sha256/cc/'||lpad(to_hex(h.session_id),64,'0'),lpad(to_hex(h.session_id),64,'0'),10,10,
			'committed',$4,'orgs/'||$1||'/blobs/sha256/dd/'||lpad(to_hex(h.session_id),64,'0'),lpad(to_hex(h.session_id),64,'0'),10,10,$4
		FROM inserted_history h`,
			org, lease.ProjectID, event.ID, now, runnerID, enrollmentID, lease.MachineID, lease.LeaseID, lease.FencingToken,
		); err != nil {
			t.Fatal(err)
		}
		var regKey, reapKey string
		if err := admin.QueryRowContext(ctx, `SELECT registration_object_key, reap_object_key FROM runner_process_receipts WHERE organization_id=$1 ORDER BY session_id LIMIT 1`, org).Scan(&regKey, &reapKey); err != nil {
			t.Fatal(err)
		}
		seededKeys[i] = struct {
			org  tracker.OrganizationID
			reg  string
			reap string
		}{org: org, reg: regKey, reap: reapKey}
	}
	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE runner_process_receipts`); err != nil {
		t.Fatal(err)
	}

	assertIndexPlan := func(t *testing.T, org tracker.OrganizationID, disableSeqScan bool, query string, args []any, wantIndex string) {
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
		if disableSeqScan {
			if _, err := tx.ExecContext(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
				t.Fatal(err)
			}
		}
		var raw string
		if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) `+query, args...).Scan(&raw); err != nil {
			t.Fatalf("explain failed: %v\nquery: %s", err, query)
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
			nodeType, _ := node["Node Type"].(string)
			indexName, _ := node["Index Name"].(string)
			if nodeType == "Seq Scan" {
				t.Fatalf("unexpected Seq Scan for %s:\n%s", wantIndex, raw)
			}
			if indexName == wantIndex {
				foundIndex = true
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
			t.Fatalf("expected index %s in plan:\n%s", wantIndex, raw)
		}
	}

	missingKey := "orgs/org_lookup_plan_a/blobs/sha256/ff/" + strings.Repeat("f", 64)
	t.Run("runner_process_receipts_default_planner", func(t *testing.T) {
		assertIndexPlan(t, seededKeys[0].org, false,
			`SELECT EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND registration_object_key=c.key) FROM (VALUES ($2::text)) AS c(key)`,
			[]any{string(seededKeys[0].org), missingKey},
			"runner_process_receipts_registration_key_idx",
		)
		assertIndexPlan(t, seededKeys[0].org, false,
			`SELECT EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND reap_object_key=c.key) FROM (VALUES ($2::text)) AS c(key)`,
			[]any{string(seededKeys[0].org), missingKey},
			"runner_process_receipts_reap_key_idx",
		)
	})

	for _, tc := range []struct {
		name      string
		query     string
		args      []any
		wantIndex string
	}{
		{
			name:      "runner_project_configurations_payload",
			query:     `SELECT EXISTS (SELECT 1 FROM runner_project_configurations WHERE organization_id=$1 AND payload_object_key=c.key) FROM (VALUES ($2::text)) AS c(key)`,
			args:      []any{string(seededKeys[0].org), missingKey},
			wantIndex: "runner_project_configs_payload_key_idx",
		},
		{
			name:      "runner_project_configurations_request_payload",
			query:     `SELECT EXISTS (SELECT 1 FROM runner_project_configurations WHERE organization_id=$1 AND request_payload_object_key=c.key AND request_payload_object_key<>'') FROM (VALUES ($2::text)) AS c(key)`,
			args:      []any{string(seededKeys[0].org), missingKey},
			wantIndex: "runner_project_configs_request_key_idx",
		},
		{
			name:      "runner_project_configurations_observation_payload",
			query:     `SELECT EXISTS (SELECT 1 FROM runner_project_configurations WHERE organization_id=$1 AND observation_payload_object_key=c.key AND observation_payload_object_key<>'') FROM (VALUES ($2::text)) AS c(key)`,
			args:      []any{string(seededKeys[0].org), missingKey},
			wantIndex: "runner_project_configs_observation_key_idx",
		},
		{
			name:      "runner_configuration_snapshots_defaults",
			query:     `SELECT EXISTS (SELECT 1 FROM runner_configuration_snapshots WHERE organization_id=$1 AND defaults_object_key=c.key) FROM (VALUES ($2::text)) AS c(key)`,
			args:      []any{string(seededKeys[0].org), missingKey},
			wantIndex: "runner_config_snapshots_defaults_key_idx",
		},
		{
			name:      "change_versions_landed",
			query:     `SELECT EXISTS (SELECT 1 FROM change_versions WHERE organization_id=$1 AND landed_object_key=c.key AND landed_object_key<>'') FROM (VALUES ($2::text)) AS c(key)`,
			args:      []any{string(seededKeys[0].org), missingKey},
			wantIndex: "change_versions_landed_key_idx",
		},
		{
			name:      "project_action_runs_command",
			query:     `SELECT EXISTS (SELECT 1 FROM project_action_runs WHERE organization_id=$1 AND command_object_key=c.key) FROM (VALUES ($2::text)) AS c(key)`,
			args:      []any{string(seededKeys[0].org), missingKey},
			wantIndex: "project_action_runs_command_key_idx",
		},
		{
			name:      "project_action_runs_output",
			query:     `SELECT EXISTS (SELECT 1 FROM project_action_runs WHERE organization_id=$1 AND output_object_key=c.key) FROM (VALUES ($2::text)) AS c(key)`,
			args:      []any{string(seededKeys[0].org), missingKey},
			wantIndex: "project_action_runs_output_key_idx",
		},
		{
			name:      "github_cutovers_receipt",
			query:     `SELECT EXISTS (SELECT 1 FROM github_cutovers WHERE organization_id=$1 AND receipt_object_key=c.key AND receipt_object_key<>'') FROM (VALUES ($2::text)) AS c(key)`,
			args:      []any{string(seededKeys[0].org), missingKey},
			wantIndex: "github_cutovers_receipt_key_idx",
		},
		{
			name:      "github_outbound_payload",
			query:     `SELECT EXISTS (SELECT 1 FROM github_outbound WHERE organization_id=$1 AND payload_object_key=c.key) FROM (VALUES ($2::text)) AS c(key)`,
			args:      []any{string(seededKeys[0].org), missingKey},
			wantIndex: "github_outbound_payload_key_idx",
		},
		{
			name:      "github_webhook_receipts_payload",
			query:     `SELECT EXISTS (SELECT 1 FROM github_webhook_receipts WHERE organization_id=$1 AND payload_object_key=c.key) FROM (VALUES ($2::text)) AS c(key)`,
			args:      []any{string(seededKeys[0].org), missingKey},
			wantIndex: "github_webhook_receipts_payload_key_idx",
		},
		{
			name:      "neutral_import_records_payload",
			query:     `SELECT EXISTS (SELECT 1 FROM neutral_import_records WHERE organization_id=$1 AND payload_object_key=c.key) FROM (VALUES ($2::text)) AS c(key)`,
			args:      []any{string(seededKeys[0].org), missingKey},
			wantIndex: "neutral_import_records_payload_key_idx",
		},
		{
			name:      "hosted_runtime_revisions_object_key",
			query:     `SELECT EXISTS (SELECT 1 FROM hosted_runtime_revisions WHERE organization_id=$1 AND object_key=c.key) FROM (VALUES ($2::text)) AS c(key)`,
			args:      []any{string(seededKeys[0].org), missingKey},
			wantIndex: "hosted_runtime_revisions_object_key_idx",
		},
		{
			name:      "sprite_lifecycle_operations_receipt",
			query:     `SELECT EXISTS (SELECT 1 FROM sprite_lifecycle_operations WHERE organization_id=$1 AND receipt_object_key=c.key) FROM (VALUES ($2::text)) AS c(key)`,
			args:      []any{string(seededKeys[0].org), missingKey},
			wantIndex: "sprite_lifecycle_ops_receipt_key_idx",
		},
		{
			name:      "scheduler_event_heads_payload",
			query:     `SELECT EXISTS (SELECT 1 FROM scheduler_event_heads WHERE organization_id=$1 AND payload_object_key=c.key) FROM (VALUES ($2::text)) AS c(key)`,
			args:      []any{string(seededKeys[0].org), missingKey},
			wantIndex: "scheduler_event_heads_payload_key_idx",
		},
		{
			name:      "workspace_terminal_recordings_cast",
			query:     `SELECT EXISTS (SELECT 1 FROM workspace_terminal_recordings WHERE organization_id=$1 AND cast_object_key=c.key) FROM (VALUES ($2::text)) AS c(key)`,
			args:      []any{string(seededKeys[0].org), missingKey},
			wantIndex: "workspace_terminal_recordings_cast_key_idx",
		},
		{
			name:      "conversation_attachments_content_id",
			query:     `SELECT EXISTS (SELECT 1 FROM conversation_attachments WHERE organization_id=$1 AND content_attachment_id=$2 AND id<>$3)`,
			args:      []any{string(seededKeys[0].org), "att_missing", "att_self"},
			wantIndex: "conversation_attachments_content_id_idx",
		},
		{
			name:      "conversation_tool_revisions_content_id",
			query:     `SELECT EXISTS (SELECT 1 FROM conversation_tool_revisions WHERE organization_id=$1 AND content_attachment_id=$2)`,
			args:      []any{string(seededKeys[0].org), "att_missing"},
			wantIndex: "conversation_tool_revisions_content_id_idx",
		},
		{
			name:      "issue_archive_message_payloads_content_id",
			query:     `SELECT EXISTS (SELECT 1 FROM issue_archive_message_payloads WHERE organization_id=$1 AND content_id=$2)`,
			args:      []any{string(seededKeys[0].org), "att_missing"},
			wantIndex: "issue_archive_message_payloads_content_id_idx",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertIndexPlan(t, seededKeys[0].org, true, tc.query, tc.args, tc.wantIndex)
		})
	}

	t.Run("tenant_scoped_receipt_lookup", func(t *testing.T) {
		for i, tenant := range seededKeys {
			other := seededKeys[1-i]
			if err := repository.ReadTenant(ctx, tenant.org, corestore.Serving, func(r tenantstore.Reader) error {
				for _, tc := range []struct {
					label string
					key   string
					want  bool
				}{
					{label: "own_registration", key: tenant.reg, want: true},
					{label: "own_reap", key: tenant.reap, want: true},
					{label: "other_registration", key: other.reg, want: false},
					{label: "other_reap", key: other.reap, want: false},
				} {
					exists, err := r.AttachmentObjectExists(ctx, "", tc.key)
					if err != nil {
						return err
					}
					if exists != tc.want {
						t.Errorf("%s %s: exists=%v, want %v", tenant.org, tc.label, exists, tc.want)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
}
