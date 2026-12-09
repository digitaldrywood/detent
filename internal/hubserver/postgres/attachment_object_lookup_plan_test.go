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

func TestAttachmentReferenceLookupPlanGuard(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()
	org := tracker.OrganizationID("org_attach_lookup_plan")
	now := pgstoretest.HistoryAt()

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
	if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
		_, _, err := w.RecordAttemptEvent(ctx, event)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	runnerID := "runner_plan"
	enrollmentID := "enrollment_" + runnerID
	pgstoretest.SeedRunnerIdentity(t, repository, org, runnerID, lease.MachineID, now, false)

	if _, err := admin.ExecContext(ctx, `WITH inserted AS (
		INSERT INTO runner_sessions(
			organization_id,project_id,issue_id,attempt_id,start_key,started_at,completed_at,
			backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,worker_reaped_at,
			payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
		SELECT $1,$2,'wi_1',$3,'sk_'||n,$4,$4,'host','host','agent','','p1','completed',101,$4,
			'orgs/'||$1||'/blobs/sha256/ss/'||lpad(n::text,64,'0'),repeat('a',64),10,10
		FROM generate_series(1,500) n
		RETURNING id, start_key
	), hist AS (
		INSERT INTO runner_session_history(
			organization_id,session_id,revision,mutation_key,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
		SELECT $1,id,1,'mut_'||start_key,'orgs/'||$1||'/blobs/sha256/sh/'||start_key,repeat('b',64),10,10
		FROM inserted
		RETURNING session_id
	)
	INSERT INTO runner_process_receipts(
		organization_id,project_id,session_id,role,runner_id,enrollment_id,machine_id,lease_id,fencing_token,
		authority_hash,pid,group_id,started_at,started_at_ns,cleanup_root,cleanup_path,history_revision,
		registration_object_key,registration_sha256,registration_bytes,registration_content_bytes,
		reap_class,reaped_at,reap_object_key,reap_sha256,reap_bytes,reap_content_bytes,updated_at)
	SELECT $1,$2,session_id,'agent',$5,$6,$7,$8,$9,repeat('c',64),101,101,$4,1000,'/tmp','/tmp/work',1,
		'orgs/'||$1||'/blobs/sha256/rg/'||session_id,repeat('d',64),10,10,
		'committed',$4,'orgs/'||$1||'/blobs/sha256/rp/'||session_id,repeat('e',64),10,10,$4
	FROM hist`,
		org, lease.ProjectID, event.ID, now.Add(-time.Hour),
		runnerID, enrollmentID, lease.MachineID, lease.LeaseID, lease.FencingToken,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE runner_process_receipts`); err != nil {
		t.Fatal(err)
	}

	probeKey := "orgs/" + string(org) + "/blobs/sha256/00/" + strings.Repeat("0", 64)

	const addedExternalLookup = `EXISTS (SELECT 1 FROM runner_project_configurations WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM runner_project_configurations WHERE organization_id=$1 AND request_payload_object_key=c.key AND request_payload_object_key<>'') OR
EXISTS (SELECT 1 FROM runner_project_configurations WHERE organization_id=$1 AND observation_payload_object_key=c.key AND observation_payload_object_key<>'') OR
EXISTS (SELECT 1 FROM runner_configuration_snapshots WHERE organization_id=$1 AND defaults_object_key=c.key) OR
EXISTS (SELECT 1 FROM change_versions WHERE organization_id=$1 AND landed_object_key=c.key AND landed_object_key<>'') OR
EXISTS (SELECT 1 FROM project_action_runs WHERE organization_id=$1 AND command_object_key=c.key) OR
EXISTS (SELECT 1 FROM project_action_runs WHERE organization_id=$1 AND output_object_key=c.key) OR
EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND registration_object_key=c.key) OR
EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND reap_object_key=c.key) OR
EXISTS (SELECT 1 FROM github_cutovers WHERE organization_id=$1 AND receipt_object_key=c.key) OR
EXISTS (SELECT 1 FROM github_outbound WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM github_webhook_receipts WHERE organization_id=$1 AND payload_object_key=c.key AND payload_object_key<>'') OR
EXISTS (SELECT 1 FROM neutral_import_records WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM hosted_runtime_revisions WHERE organization_id=$1 AND object_key=c.key) OR
EXISTS (SELECT 1 FROM sprite_lifecycle_operations WHERE organization_id=$1 AND receipt_object_key=c.key) OR
EXISTS (SELECT 1 FROM scheduler_event_heads WHERE organization_id=$1 AND payload_object_key=c.key) OR
EXISTS (SELECT 1 FROM workspace_terminal_recordings WHERE organization_id=$1 AND cast_object_key=c.key)`

	t.Run("external_lookup_all_indexed", func(t *testing.T) {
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
		if _, err := tx.ExecContext(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
			t.Fatal(err)
		}
		var raw string
		query := `EXPLAIN (FORMAT JSON) SELECT ` + addedExternalLookup + ` FROM (VALUES ($2::text)) AS c(key)`
		if err := tx.QueryRowContext(ctx, query, string(org), probeKey).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		assertPlanUsesKeyIndexes(t, raw)
	})

	t.Run("runner_process_receipts_default_planner", func(t *testing.T) {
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
		var raw string
		query := `EXPLAIN (FORMAT JSON) SELECT ` + addedExternalLookup + ` FROM (VALUES ($2::text)) AS c(key)`
		if err := tx.QueryRowContext(ctx, query, string(org), probeKey).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var plans []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(raw), &plans); err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		walkPlanNodes(plans[0].Plan, func(node map[string]any) {
			if node["Relation Name"] != "runner_process_receipts" {
				return
			}
			nodeType, _ := node["Node Type"].(string)
			indexName, _ := node["Index Name"].(string)
			if nodeType == "Seq Scan" {
				t.Fatalf("unexpected Seq Scan on runner_process_receipts:\n%s", raw)
			}
			seen[indexName] = true
		})
		for _, want := range []string{
			"runner_process_receipts_registration_object_key_lookup",
			"runner_process_receipts_reap_object_key_lookup",
		} {
			if !seen[want] {
				t.Fatalf("expected index %s in plan, got %v:\n%s", want, seen, raw)
			}
		}
	})

	t.Run("conversation_content_referenced_all_indexed", func(t *testing.T) {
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
		if _, err := tx.ExecContext(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
			t.Fatal(err)
		}
		var raw string
		const query = `EXPLAIN (FORMAT JSON) SELECT
			EXISTS(SELECT 1 FROM conversation_attachments WHERE organization_id=$1 AND content_attachment_id=$2 AND id<>$3) OR
			EXISTS(SELECT 1 FROM conversations WHERE organization_id=$1 AND content_attachment_id=$2 AND content_attachment_id<>'') OR
			EXISTS(SELECT 1 FROM conversation_messages WHERE organization_id=$1 AND content_attachment_id=$2 AND content_attachment_id<>'') OR
			EXISTS(SELECT 1 FROM conversation_questions WHERE organization_id=$1 AND content_attachment_id=$2 AND content_attachment_id<>'') OR
			EXISTS(SELECT 1 FROM conversation_commands WHERE organization_id=$1 AND content_attachment_id=$2 AND content_attachment_id<>'') OR
			EXISTS(SELECT 1 FROM conversation_events WHERE organization_id=$1 AND content_attachment_id=$2 AND content_attachment_id<>'') OR
			EXISTS(SELECT 1 FROM conversation_tool_revisions WHERE organization_id=$1 AND content_attachment_id=$2 AND content_attachment_id<>'') OR
			EXISTS(SELECT 1 FROM issue_archive_message_payloads WHERE organization_id=$1 AND content_id=$2)`
		if err := tx.QueryRowContext(ctx, query, string(org), "cnt_missing", "att_exclude").Scan(&raw); err != nil {
			t.Fatal(err)
		}
		assertPlanUsesKeyIndexes(t, raw)
	})
}

func assertPlanUsesKeyIndexes(t *testing.T, raw string) {
	t.Helper()
	var plans []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(raw), &plans); err != nil {
		t.Fatal(err)
	}
	walkPlanNodes(plans[0].Plan, func(node map[string]any) {
		rel, _ := node["Relation Name"].(string)
		if rel == "" {
			return
		}
		nodeType, _ := node["Node Type"].(string)
		if nodeType == "Seq Scan" {
			t.Errorf("unexpected Seq Scan on %s", rel)
			return
		}
		if nodeType != "Index Scan" && nodeType != "Index Only Scan" && nodeType != "Bitmap Index Scan" {
			return
		}
		indexCond, _ := node["Index Cond"].(string)
		if !strings.Contains(indexCond, "object_key") &&
			!strings.Contains(indexCond, "content_attachment_id") &&
			!strings.Contains(indexCond, "content_id") {
			t.Errorf("table %s (%s via %v) missing key predicate in Index Cond: %q", rel, nodeType, node["Index Name"], indexCond)
		}
	})
}

func walkPlanNodes(node map[string]any, visit func(map[string]any)) {
	visit(node)
	if children, ok := node["Plans"].([]any); ok {
		for _, child := range children {
			if m, ok := child.(map[string]any); ok {
				walkPlanNodes(m, visit)
			}
		}
	}
}
