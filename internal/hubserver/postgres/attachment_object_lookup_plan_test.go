package postgres

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestAttachmentObjectLookupIndexesAndPlan(t *testing.T) {
	t.Parallel()
	migrations, err := MigrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	admin := migratedTemplate(t, migrations, nil).Database(t)
	ctx := t.Context()

	singleRowPerTenant := map[string]bool{
		"organizations":             true,
		"organization_sprite_pools": true,
	}

	hasTenantKeyIndex := func(t *testing.T, table, column string, allowColumnOnly bool) bool {
		t.Helper()
		rows, err := admin.QueryContext(ctx, `
			SELECT
				array_to_string(ARRAY(
					SELECT a.attname
					FROM unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
					JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = k.attnum
					WHERE k.ord <= i.indnkeyatts
					ORDER BY k.ord
				), ',') AS cols,
				COALESCE(pg_get_expr(i.indpred, i.indrelid), '') AS pred
			FROM pg_index i
			JOIN pg_class t ON t.oid = i.indrelid
			JOIN pg_am am ON am.oid = (SELECT relam FROM pg_class WHERE oid = i.indexrelid)
			WHERE t.relnamespace = 'public'::regnamespace
			  AND t.relname = $1
			  AND i.indisvalid
			  AND i.indisready
			  AND am.amname = 'btree'`, table)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var colsCSV string
			var pred string
			if err := rows.Scan(&colsCSV, &pred); err != nil {
				t.Fatal(err)
			}
			cols := strings.Split(colsCSV, ",")
			if pred != "" && pred != "("+column+" IS NOT NULL)" {
				continue
			}
			if len(cols) >= 2 && cols[0] == "organization_id" && cols[1] == column {
				return true
			}
			if allowColumnOnly && len(cols) >= 1 && cols[0] == column {
				return true
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return false
	}

	t.Run("external_attachment_object_referenced_indexes", func(t *testing.T) {
		predRE := regexp.MustCompile(`FROM\s+(\w+)\s+WHERE\s+organization_id=\$1\s+AND\s+(\w+)=c\.key`)
		matches := predRE.FindAllStringSubmatch(attachmentReferenced, -1)
		if len(matches) == 0 {
			t.Fatal("failed to parse attachmentReferenced predicates")
		}
		var missing []string
		for _, m := range matches {
			table, col := m[1], m[2]
			if singleRowPerTenant[table] {
				continue
			}
			if !hasTenantKeyIndex(t, table, col, false) {
				missing = append(missing, table+"."+col)
			}
		}
		if len(missing) > 0 {
			t.Fatalf("missing valid btree (organization_id, <key>) indexes for: %s", strings.Join(missing, ", "))
		}
	})

	t.Run("conversation_content_referenced_indexes", func(t *testing.T) {
		targets := []struct {
			table           string
			column          string
			allowColumnOnly bool
		}{
			{"conversation_attachments", "content_attachment_id", false},
			{"conversations", "content_attachment_id", true},
			{"conversation_messages", "content_attachment_id", true},
			{"conversation_questions", "content_attachment_id", true},
			{"conversation_commands", "content_attachment_id", true},
			{"conversation_events", "content_attachment_id", true},
			{"conversation_tool_revisions", "content_attachment_id", false},
			{"issue_archive_message_payloads", "content_id", false},
		}
		var missing []string
		for _, target := range targets {
			if !hasTenantKeyIndex(t, target.table, target.column, target.allowColumnOnly) {
				missing = append(missing, target.table+"."+target.column)
			}
		}
		if len(missing) > 0 {
			t.Fatalf("missing valid btree lookup indexes for: %s", strings.Join(missing, ", "))
		}
	})

	t.Run("runner_process_receipts_plan_uses_key_indexes", func(t *testing.T) {
		org := "org_receipt_plan"
		project := "prj_receipt_plan"
		now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
		if _, err := admin.ExecContext(ctx, `INSERT INTO organizations(organization_id,name,local,created_at) VALUES($1,'Example Plan',false,$2)`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO projects(organization_id,id,name,profile) VALUES($1,$2,'Example Project','native')`, org, project); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO machines(organization_id,id,hostname,capacity,version,last_heartbeat_at,registered_at,updated_at) VALUES($1,'machine_1','example.local',1,'0.0.0',$2,$2,$2)`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO api_tokens(organization_id,id,name,token_hash,token_fingerprint,scope,native_only,created_at,updated_at) VALUES($1,'tok_1','Example Token',repeat('a',64),'fp_1','worker',false,$2,$2)`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO runner_enrollments(organization_id,id,runner_id,machine_id,token_hash,scope,operations,created_at,expires_at,created_by) VALUES($1,'enroll_1','runner_1','machine_1',repeat('b',64),'organization',ARRAY['code'],$2,$3,'tok_1')`, org, now, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO runner_identities(organization_id,runner_id,machine_id,token_id,enrollment_id,scope,operations,capacity_limit,reported_capacity,created_at,expires_at,last_heartbeat_at) VALUES($1,'runner_1','machine_1','tok_1','enroll_1','organization',ARRAY['code'],1,1,$2,$3,$2)`, org, now, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		var issueID int64
		if err := admin.QueryRowContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,archived) VALUES($1,'wi_1',$2,1,'Example',false) RETURNING id`, org, project).Scan(&issueID); err != nil {
			t.Fatal(err)
		}
		var fencingToken int64
		if err := admin.QueryRowContext(ctx, `INSERT INTO leases(organization_id,lease_id,issue_id,machine_id,session_id,work_item_revision,acquired_at,renewed_at,expires_at) VALUES($1,'lease_1',$2,'machine_1','sess_lease',1,$3,$3,$4) RETURNING fencing_token`, org, issueID, now, now.Add(time.Hour)).Scan(&fencingToken); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO native_attempt_runs(organization_id,run_id,issue_id) VALUES($1,'run_1',$2)`, org, issueID); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO native_attempts(organization_id,project_id,id,issue_id,lease_id,fencing_token,run_id,sequence,status,work_item_revision,dispatch_generation,payload_object_key,started_at,updated_at) VALUES($1,$2,'att_1',$3,'lease_1',$4,'run_1',1,'succeeded',1,1,'orgs/'||$1||'/blobs/sha256/aa/'||repeat('a',64),$5,$5)`, org, project, issueID, fencingToken, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO runner_sessions(
			organization_id,project_id,issue_id,attempt_id,start_key,started_at,
			backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,
			payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			SELECT $1,$2,'wi_1','att_1','start_'||n,$3,'codex','codex','agent','','p1','completed',1000+n,
			'orgs/'||$1||'/blobs/sha256/00/'||lpad(n::text,64,'0'),lpad(n::text,64,'0'),10,10
			FROM generate_series(1,500) n`, org, project, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO runner_session_history(
			organization_id,session_id,revision,mutation_key,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			SELECT $1,id,1,'mut_'||id,'orgs/'||$1||'/blobs/sha256/01/'||lpad(id::text,64,'0'),lpad(id::text,64,'0'),10,10
			FROM runner_sessions WHERE organization_id=$1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO runner_process_receipts(
			organization_id,project_id,session_id,role,runner_id,enrollment_id,machine_id,lease_id,fencing_token,
			authority_hash,pid,group_id,started_at,started_at_ns,cleanup_root,cleanup_path,history_revision,
			registration_object_key,registration_sha256,registration_bytes,registration_content_bytes,
			reap_class,reaped_at,reap_object_key,updated_at)
			SELECT $1,$2,id,'agent','runner_1','enroll_1','machine_1','lease_1',$4,
			repeat('c',64),1000+id,1000+id,$3,1000,'/tmp','/tmp/work',1,
			'orgs/'||$1||'/blobs/sha256/02/'||lpad(id::text,64,'0'),lpad(id::text,64,'0'),10,10,
			'committed',$3,'orgs/'||$1||'/blobs/sha256/03/'||lpad(id::text,64,'0'),$3
			FROM runner_sessions WHERE organization_id=$1`, org, project, now, fencingToken); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE runner_process_receipts`); err != nil {
			t.Fatal(err)
		}

		tx, err := admin.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE detent_runtime_v2`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id', $1, true)`, org); err != nil {
			t.Fatal(err)
		}
		missingKey := "orgs/" + org + "/blobs/sha256/ff/" + strings.Repeat("f", 64)
		var raw string
		if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) SELECT
			EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND registration_object_key=c.key) OR
			EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND reap_object_key=c.key)
			FROM (VALUES ($2::text)) AS c(key)`, org, missingKey).Scan(&raw); err != nil {
			t.Fatal(err)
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
				indexCond, _ := node["Index Cond"].(string)
				if nodeType == "Seq Scan" {
					t.Fatalf("unexpected Seq Scan on runner_process_receipts:\n%s", raw)
				}
				if !strings.Contains(indexCond, "registration_object_key") && !strings.Contains(indexCond, "reap_object_key") {
					t.Fatalf("runner_process_receipts scan did not index object key (%s %s, Index Cond=%s):\n%s", nodeType, indexName, indexCond, raw)
				}
				seenIndexes[indexName] = true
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
		if !seenIndexes["runner_process_receipts_registration_object_key_lookup"] || !seenIndexes["runner_process_receipts_reap_object_key_lookup"] {
			t.Fatalf("expected both runner_process_receipts lookup indexes, got %v:\n%s", seenIndexes, raw)
		}
	})
}
