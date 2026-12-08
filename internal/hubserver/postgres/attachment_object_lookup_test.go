package postgres_test

import (
	"encoding/json"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
)

func TestAttachmentReferenceLookupPredicatesUseIndexes(t *testing.T) {
	t.Parallel()
	db := pgstoretest.Template.Database(t)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(t.Context(), `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		query string
		args  []any
	}{
		{
			name: "external_attachment_object_referenced",
			query: `EXPLAIN (FORMAT JSON) SELECT
				EXISTS (SELECT 1 FROM organizations WHERE organization_id=$1 AND model_selection_object_key=c.key) OR
				EXISTS (SELECT 1 FROM runner_project_configurations WHERE organization_id=$1 AND payload_object_key=c.key) OR
				EXISTS (SELECT 1 FROM runner_project_configurations WHERE organization_id=$1 AND request_payload_object_key=c.key) OR
				EXISTS (SELECT 1 FROM runner_project_configurations WHERE organization_id=$1 AND observation_payload_object_key=c.key) OR
				EXISTS (SELECT 1 FROM runner_configuration_snapshots WHERE organization_id=$1 AND defaults_object_key=c.key) OR
				EXISTS (SELECT 1 FROM change_versions WHERE organization_id=$1 AND landed_object_key=c.key) OR
				EXISTS (SELECT 1 FROM project_action_runs WHERE organization_id=$1 AND command_object_key=c.key) OR
				EXISTS (SELECT 1 FROM project_action_runs WHERE organization_id=$1 AND output_object_key=c.key) OR
				EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND registration_object_key=c.key) OR
				EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND reap_object_key=c.key) OR
				EXISTS (SELECT 1 FROM github_cutovers WHERE organization_id=$1 AND receipt_object_key=c.key) OR
				EXISTS (SELECT 1 FROM github_outbound WHERE organization_id=$1 AND payload_object_key=c.key) OR
				EXISTS (SELECT 1 FROM github_webhook_receipts WHERE organization_id=$1 AND payload_object_key=c.key) OR
				EXISTS (SELECT 1 FROM neutral_import_records WHERE organization_id=$1 AND payload_object_key=c.key) OR
				EXISTS (SELECT 1 FROM hosted_runtime_revisions WHERE organization_id=$1 AND object_key=c.key) OR
				EXISTS (SELECT 1 FROM organization_sprite_pools WHERE organization_id=$1 AND bootstrap_object_key=c.key) OR
				EXISTS (SELECT 1 FROM sprite_lifecycle_operations WHERE organization_id=$1 AND receipt_object_key=c.key) OR
				EXISTS (SELECT 1 FROM scheduler_event_heads WHERE organization_id=$1 AND payload_object_key=c.key) OR
				EXISTS (SELECT 1 FROM workspace_terminal_recordings WHERE organization_id=$1 AND cast_object_key=c.key)
				FROM (VALUES ($2::text)) AS c(key)`,
			args: []any{"org_example", "org_example/archive/0000000000000000000000000000000000000000000000000000000000000000"},
		},
		{
			name: "conversation_content_referenced",
			query: `EXPLAIN (FORMAT JSON) SELECT
				EXISTS(SELECT 1 FROM conversation_attachments WHERE organization_id=$1 AND content_attachment_id=$2 AND id<>$3) OR
				EXISTS(SELECT 1 FROM conversations WHERE organization_id=$1 AND content_attachment_id=$2) OR
				EXISTS(SELECT 1 FROM conversation_messages WHERE organization_id=$1 AND content_attachment_id=$2) OR
				EXISTS(SELECT 1 FROM conversation_questions WHERE organization_id=$1 AND content_attachment_id=$2) OR
				EXISTS(SELECT 1 FROM conversation_commands WHERE organization_id=$1 AND content_attachment_id=$2) OR
				EXISTS(SELECT 1 FROM conversation_events WHERE organization_id=$1 AND content_attachment_id=$2) OR
				EXISTS(SELECT 1 FROM conversation_tool_revisions WHERE organization_id=$1 AND content_attachment_id=$2) OR
				EXISTS(SELECT 1 FROM issue_archive_message_payloads WHERE organization_id=$1 AND content_id=$2)`,
			args: []any{"org_example", "att_example", "att_excluded"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var raw string
			if err := tx.QueryRowContext(t.Context(), tc.query, tc.args...).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var plans []struct {
				Plan explainPlanNode `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(raw), &plans); err != nil {
				t.Fatalf("decode explain plan: %v", err)
			}
			if len(plans) == 0 {
				t.Fatal("empty explain plan")
			}
			var seqScans []string
			collectSeqScans(plans[0].Plan, &seqScans)
			if len(seqScans) > 0 {
				t.Fatalf("sequential scans in %s (missing tenant+key index): %v", tc.name, seqScans)
			}
		})
	}
}

type explainPlanNode struct {
	NodeType     string            `json:"Node Type"`
	RelationName string            `json:"Relation Name"`
	Plans        []explainPlanNode `json:"Plans"`
}

func collectSeqScans(node explainPlanNode, out *[]string) {
	if node.NodeType == "Seq Scan" {
		*out = append(*out, node.RelationName)
	}
	for _, child := range node.Plans {
		collectSeqScans(child, out)
	}
}
