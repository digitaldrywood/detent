package postgres

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

func TestAttachmentObjectLookupUsesTenantIndexes(t *testing.T) {
	t.Parallel()
	admin := migratedTemplate(t, os.DirFS("migrations"), nil).Database(t)
	ctx := t.Context()

	expectedIndexes := []string{
		"runner_project_configurations_payload_object_key_lookup",
		"runner_project_configurations_request_payload_key_lookup",
		"runner_project_configurations_observation_payload_key_lookup",
		"runner_configuration_snapshots_defaults_object_key_lookup",
		"change_versions_landed_object_key_lookup",
		"project_action_runs_command_object_key_lookup",
		"project_action_runs_output_object_key_lookup",
		"runner_process_receipts_registration_object_key_lookup",
		"runner_process_receipts_reap_object_key_lookup",
		"github_cutovers_receipt_object_key_lookup",
		"github_outbound_payload_object_key_lookup",
		"github_webhook_receipts_payload_object_key_lookup",
		"neutral_import_records_payload_object_key_lookup",
		"hosted_runtime_revisions_object_key_lookup",
		"sprite_lifecycle_operations_receipt_object_key_lookup",
		"scheduler_event_heads_payload_object_key_lookup",
		"workspace_terminal_recordings_cast_object_key_lookup",
		"conversation_attachments_content_attachment_id_lookup",
		"conversation_tool_revisions_content_attachment_id_lookup",
		"issue_archive_message_payloads_content_id_lookup",
	}

	for _, name := range expectedIndexes {
		var valid bool
		err := admin.QueryRowContext(ctx, `SELECT i.indisvalid AND i.indisready FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid WHERE c.relnamespace='public'::regnamespace AND c.relname=$1`, name).Scan(&valid)
		if err != nil {
			t.Fatalf("lookup index %s: %v", name, err)
		}
		if !valid {
			t.Fatalf("index %s is not valid and ready", name)
		}
	}

	cases := []struct {
		name            string
		query           string
		args            []any
		requiredIndexes []string
	}{
		{
			name:  "external_attachment_object_referenced",
			query: `SELECT ` + externalAttachmentObjectReferenced + ` FROM (VALUES ($2::text)) AS c(key)`,
			args:  []any{"org_plan_check", "org_plan_check/missing-object-key"},
		},
		{
			name: "conversation_content_referenced",
			query: `SELECT
				EXISTS(SELECT 1 FROM conversation_attachments WHERE organization_id=$1 AND content_attachment_id=$2 AND id<>$3) OR
				EXISTS(SELECT 1 FROM conversations WHERE organization_id=$1 AND content_attachment_id=$2) OR
				EXISTS(SELECT 1 FROM conversation_messages WHERE organization_id=$1 AND content_attachment_id=$2) OR
				EXISTS(SELECT 1 FROM conversation_questions WHERE organization_id=$1 AND content_attachment_id=$2) OR
				EXISTS(SELECT 1 FROM conversation_commands WHERE organization_id=$1 AND content_attachment_id=$2) OR
				EXISTS(SELECT 1 FROM conversation_events WHERE organization_id=$1 AND content_attachment_id=$2) OR
				EXISTS(SELECT 1 FROM conversation_tool_revisions WHERE organization_id=$1 AND content_attachment_id=$2) OR
				EXISTS(SELECT 1 FROM issue_archive_message_payloads WHERE organization_id=$1 AND content_id=$2)`,
			args: []any{"org_plan_check", "cnt_missing", "att_self"},
			requiredIndexes: []string{
				"conversation_attachments_content_attachment_id_lookup",
				"conversation_tool_revisions_content_attachment_id_lookup",
				"issue_archive_message_payloads_content_id_lookup",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := admin.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE detent_runtime_v2`); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id', $1, true)`, "org_plan_check"); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
				t.Fatal(err)
			}
			var raw string
			if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) `+tc.query, tc.args...).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var plans []struct {
				Plan map[string]any `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(raw), &plans); err != nil {
				t.Fatal(err)
			}
			var seqScans []string
			usedIndexes := map[string]bool{}
			var walk func(map[string]any)
			walk = func(node map[string]any) {
				nodeType, _ := node["Node Type"].(string)
				relation, _ := node["Relation Name"].(string)
				indexName, _ := node["Index Name"].(string)
				if nodeType == "Seq Scan" && relation != "" {
					seqScans = append(seqScans, relation)
				}
				if indexName != "" {
					usedIndexes[indexName] = true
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
			if len(seqScans) > 0 {
				slices.Sort(seqScans)
				t.Fatalf("unexpected Seq Scan on tables %v:\n%s", seqScans, raw)
			}
			for _, required := range tc.requiredIndexes {
				if !usedIndexes[required] {
					t.Fatalf("expected index %s in plan:\n%s", required, raw)
				}
			}
		})
	}
}
