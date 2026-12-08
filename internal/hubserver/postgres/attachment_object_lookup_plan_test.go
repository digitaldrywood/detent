package postgres_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAttachmentReferenceLookupPlanGuard(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 8, 22, 0, 0, 0, time.UTC)

	orgs := []tracker.OrganizationID{"org_lookup_plan_a", "org_lookup_plan_b"}
	for i, org := range orgs {
		project := tracker.ProjectID(fmt.Sprintf("prj_lookup_plan_%d", i))
		convID := fmt.Sprintf("conv_lookup_plan_%d", i)
		if _, err := admin.ExecContext(ctx, `INSERT INTO organizations(organization_id,name,local,created_at) VALUES($1,'Example Lookup Plan',false,$2)`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO projects(organization_id,id,name,profile) VALUES($1,$2,'Example Project','native')`, org, project); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO api_tokens(organization_id,id,name,token_hash,token_fingerprint,scope,native_only,created_at,updated_at) VALUES($1,'principal_1','owner',$2,$2,'operator',true,$3,$3)`, org, fmt.Sprintf("hash_%d", i), now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO conversations(organization_id,project_id,id,owner_principal_id,origin,title,visibility,status,revision,execution_status,execution_updated_at,created_at,updated_at) VALUES($1,$2,$3,'principal_1','user','Example','private','active',1,'idle',$4,$4,$4)`, org, project, convID, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO archive_objects(organization_id,id,object_key,sha256,compressed_size,uncompressed_size,codec,schema_version,kind,retention,created_at)
			SELECT $1,'att_content_'||n,'archive/'||$1||'/obj_'||n,lpad(to_hex(n),64,'0'),16,16,'zstd',1,'conversation_content','ephemeral',$2
			FROM generate_series(1,200) n`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO conversation_content_objects(organization_id,id,archive_id,object_key,sha256,compressed_size,uncompressed_size,codec,schema_version,kind,retention,created_at)
			SELECT $1,'att_content_'||n,'att_content_'||n,'archive/'||$1||'/obj_'||n,lpad(to_hex(n),64,'0'),16,16,'zstd',1,'conversation_content','ephemeral',$2
			FROM generate_series(1,200) n`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO conversation_attachments(organization_id,project_id,conversation_id,id,principal_id,name,mime,size,artifact_ref,content_attachment_id,created_at,collaboration_bytes)
			SELECT $1,$2,$3,'att_'||n,'principal_1','file.txt','text/plain',16,'ref_'||n,'att_content_'||n,$4,0
			FROM generate_series(1,200) n`, org, project, convID, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE conversation_attachments`); err != nil {
		t.Fatal(err)
	}

	indexes := []struct {
		table     string
		column    string
		index     string
		where     string
		checkPlan bool
	}{
		{"runner_project_configurations", "payload_object_key", "runner_project_configs_payload_object_key_lookup", "", false},
		{"runner_project_configurations", "request_payload_object_key", "runner_project_configs_request_payload_object_key_lookup", "", false},
		{"runner_project_configurations", "observation_payload_object_key", "runner_project_configs_observation_payload_object_key_lookup", "", true},
		{"runner_configuration_snapshots", "defaults_object_key", "runner_config_snapshots_defaults_object_key_lookup", "defaults_object_key IS NOT NULL", true},
		{"change_versions", "landed_object_key", "change_versions_landed_object_key_lookup", "landed_object_key IS NOT NULL", true},
		{"project_action_runs", "command_object_key", "project_action_runs_command_object_key_lookup", "", true},
		{"project_action_runs", "output_object_key", "project_action_runs_output_object_key_lookup", "output_object_key IS NOT NULL", true},
		{"runner_process_receipts", "registration_object_key", "runner_process_receipts_registration_object_key_lookup", "", true},
		{"runner_process_receipts", "reap_object_key", "runner_process_receipts_reap_object_key_lookup", "reap_object_key IS NOT NULL", true},
		{"github_cutovers", "receipt_object_key", "github_cutovers_receipt_object_key_lookup", "", true},
		{"github_outbound", "payload_object_key", "github_outbound_payload_object_key_lookup", "", true},
		{"github_webhook_receipts", "payload_object_key", "github_webhook_receipts_payload_object_key_lookup", "", true},
		{"neutral_import_records", "payload_object_key", "neutral_import_records_payload_object_key_lookup", "", true},
		{"hosted_runtime_revisions", "object_key", "hosted_runtime_revisions_object_key_lookup", "", true},
		{"sprite_lifecycle_operations", "receipt_object_key", "sprite_lifecycle_ops_receipt_object_key_lookup", "receipt_object_key IS NOT NULL", true},
		{"scheduler_event_heads", "payload_object_key", "scheduler_event_heads_payload_object_key_lookup", "", true},
		{"workspace_terminal_recordings", "cast_object_key", "workspace_terminal_recordings_cast_object_key_lookup", "", true},
		{"conversation_attachments", "content_attachment_id", "conversation_attachments_content_attachment_id_lookup", "content_attachment_id IS NOT NULL", false},
		{"conversation_tool_revisions", "content_attachment_id", "conversation_tool_revisions_content_attachment_id_lookup", "", true},
		{"issue_archive_message_payloads", "content_id", "issue_archive_message_payloads_content_id_lookup", "", true},
	}

	t.Run("index_definitions_valid_and_ready", func(t *testing.T) {
		for _, tc := range indexes {
			var valid, ready bool
			var def string
			err := admin.QueryRowContext(ctx, `SELECT i.indisvalid, i.indisready, pg_get_indexdef(i.indexrelid)
				FROM pg_index i
				JOIN pg_class c ON c.oid=i.indexrelid
				JOIN pg_class r ON r.oid=i.indrelid
				WHERE c.relnamespace='public'::regnamespace AND r.relname=$1 AND c.relname=$2`, tc.table, tc.index).Scan(&valid, &ready, &def)
			if err != nil {
				t.Fatalf("index %s on %s missing: %v", tc.index, tc.table, err)
			}
			if !valid || !ready {
				t.Fatalf("index %s on %s valid=%v ready=%v", tc.index, tc.table, valid, ready)
			}
			wantCols := "(organization_id, " + tc.column
			if !strings.Contains(def, wantCols) {
				t.Fatalf("index %s definition %q does not start with %q", tc.index, def, wantCols)
			}
			if tc.where != "" && !strings.Contains(def, tc.where) {
				t.Fatalf("index %s definition %q missing partial predicate %q", tc.index, def, tc.where)
			}
		}
	})

	assertIndexedLookup := func(t *testing.T, org tracker.OrganizationID, table, column, wantIndex, sqlQuery string, disableSeqScan bool, args ...any) {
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
		if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) `+sqlQuery, args...).Scan(&raw); err != nil {
			t.Fatalf("%s.%s explain: %v", table, column, err)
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
			if node["Relation Name"] == table {
				nodeType, _ := node["Node Type"].(string)
				indexName, _ := node["Index Name"].(string)
				indexCond, _ := node["Index Cond"].(string)
				if nodeType == "Seq Scan" {
					t.Fatalf("%s.%s used Seq Scan:\n%s", table, column, raw)
				}
				if (nodeType == "Index Scan" || nodeType == "Index Only Scan") && indexName == wantIndex && strings.Contains(indexCond, column) {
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
			t.Fatalf("%s.%s did not use index %s with Index Cond on %s:\n%s", table, column, wantIndex, column, raw)
		}
	}

	t.Run("conversation_attachments_populated_default_planner", func(t *testing.T) {
		query := `SELECT EXISTS(SELECT 1 FROM conversation_attachments WHERE organization_id=$1 AND content_attachment_id=$2 AND id<>$3)`
		for _, org := range orgs {
			assertIndexedLookup(t, org, "conversation_attachments", "content_attachment_id", "conversation_attachments_content_attachment_id_lookup", query, false, string(org), "att_content_missing", "att_self")
		}
	})

	for _, tc := range indexes {
		if !tc.checkPlan {
			continue
		}
		t.Run(tc.table+"_"+tc.column, func(t *testing.T) {
			query := `SELECT EXISTS (SELECT 1 FROM ` + tc.table + ` WHERE organization_id=$1 AND ` + tc.column + `=c.key) FROM (VALUES ($2::text)) AS c(key)`
			for _, org := range orgs {
				assertIndexedLookup(t, org, tc.table, tc.column, tc.index, query, true, string(org), "archive/"+string(org)+"/missing")
			}
		})
	}
}
