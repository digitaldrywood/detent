package postgres_test

import (
	"encoding/json"
	"os"
	"regexp"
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

	lookupSrc, err := os.ReadFile("attachment_object_lookup.go")
	if err != nil {
		t.Fatal(err)
	}
	attachmentsSrc, err := os.ReadFile("conversationrecords/attachments.go")
	if err != nil {
		t.Fatal(err)
	}

	type predicate struct {
		table  string
		column string
	}
	var predicates []predicate
	reObjectKey := regexp.MustCompile(`EXISTS \(SELECT 1 FROM (\w+) WHERE organization_id=\$1 AND (\w+)=c\.key`)
	for _, m := range reObjectKey.FindAllStringSubmatch(string(lookupSrc), -1) {
		predicates = append(predicates, predicate{table: m[1], column: m[2]})
	}
	ccStart := strings.Index(string(attachmentsSrc), "func ConversationContentReferenced(")
	if ccStart < 0 {
		t.Fatal("ConversationContentReferenced not found")
	}
	ccEnd := strings.Index(string(attachmentsSrc)[ccStart:], "\n}\n")
	if ccEnd < 0 {
		t.Fatal("ConversationContentReferenced end not found")
	}
	ccBody := string(attachmentsSrc)[ccStart : ccStart+ccEnd]
	reContent := regexp.MustCompile(`EXISTS\(SELECT 1 FROM (\w+) WHERE organization_id=\$1 AND (\w+)=\$2`)
	for _, m := range reContent.FindAllStringSubmatch(ccBody, -1) {
		predicates = append(predicates, predicate{table: m[1], column: m[2]})
	}
	if len(predicates) < 70 {
		t.Fatalf("parsed only %d predicates", len(predicates))
	}

	singleRowPerOrg := map[string]bool{
		"organizations":             true,
		"organization_sprite_pools": true,
	}

	t.Run("catalog_leading_indexes", func(t *testing.T) {
		for _, pred := range predicates {
			if singleRowPerOrg[pred.table] {
				var pkCols string
				err := admin.QueryRowContext(ctx, `
					SELECT string_agg(a.attname, ',' ORDER BY k.ord)
					FROM pg_index i
					JOIN pg_class tbl ON tbl.oid = i.indrelid
					JOIN unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord) ON true
					JOIN pg_attribute a ON a.attrelid = tbl.oid AND a.attnum = k.attnum
					WHERE tbl.relnamespace = 'public'::regnamespace
						AND tbl.relname = $1
						AND i.indisprimary`, pred.table).Scan(&pkCols)
				if err != nil {
					t.Fatalf("%s primary key lookup failed: %v", pred.table, err)
				}
				if pkCols != "organization_id" {
					t.Errorf("%s expected single-row-per-org primary key (organization_id), got %q", pred.table, pkCols)
				}
				continue
			}

			var indexName string
			err := admin.QueryRowContext(ctx, `
				SELECT idx.relname
				FROM pg_index i
				JOIN pg_class tbl ON tbl.oid = i.indrelid
				JOIN pg_class idx ON idx.oid = i.indexrelid
				JOIN pg_attribute a1 ON a1.attrelid = tbl.oid AND a1.attnum = i.indkey[0]
				JOIN pg_attribute a2 ON a2.attrelid = tbl.oid AND a2.attnum = i.indkey[1]
				WHERE tbl.relnamespace = 'public'::regnamespace
					AND tbl.relname = $1
					AND i.indisvalid
					AND i.indisready
					AND i.indnkeyatts >= 2
					AND a1.attname = 'organization_id'
					AND a2.attname = $2
					AND (
						i.indpred IS NULL
						OR pg_get_expr(i.indpred, i.indrelid) = '(' || $2 || ' IS NOT NULL)'
					)
				LIMIT 1`, pred.table, pred.column).Scan(&indexName)
			if err != nil {
				t.Errorf("%s.%s lacks a valid leading (organization_id, %s) lookup index: %v", pred.table, pred.column, pred.column, err)
			}
		}
	})

	t.Run("conversation_attachments_content_lookup_plan", func(t *testing.T) {
		org := tracker.OrganizationID("org_att_plan")
		project := tracker.ProjectID("prj_att_plan")
		now := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)

		if _, err := admin.ExecContext(ctx, `INSERT INTO organizations(organization_id,name,local,created_at) VALUES($1,'Example Attachment Plan',false,$2)`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO projects(organization_id,id,name,profile) VALUES($1,$2,'Example Project','native')`, org, project); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO api_tokens(organization_id,id,name,token_hash,token_fingerprint,scope,native_only,created_at,updated_at) VALUES($1,'cred_plan','owner','hash','fingerprint','operator',true,$2,$2)`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO conversations(organization_id,project_id,id,owner_principal_id,origin,title,visibility,status,revision,created_at,updated_at) VALUES($1,$2,'conv_plan','cred_plan','user','Example','private','active',1,$3,$3)`, org, project, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO archive_objects(organization_id,id,object_key,sha256,compressed_size,uncompressed_size,codec,schema_version,kind,retention,binding_id,customer_owned,created_at)
			SELECT $1,'cnt_'||n,'orgs/'||$1||'/blobs/sha256/00/'||lpad(to_hex(n),64,'0'),lpad(to_hex(n),64,'0'),16,16,'zstd',1,'conversation','retained','',false,$2
			FROM generate_series(1,2000) n`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO conversation_content_objects(organization_id,id,archive_id,object_key,sha256,compressed_size,uncompressed_size,codec,schema_version,kind,retention,binding_id,customer_owned,created_at)
			SELECT $1,'cnt_'||n,'cnt_'||n,'orgs/'||$1||'/blobs/sha256/00/'||lpad(to_hex(n),64,'0'),lpad(to_hex(n),64,'0'),16,16,'zstd',1,'conversation','retained','',false,$2
			FROM generate_series(1,2000) n`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO conversation_attachments(organization_id,project_id,conversation_id,id,principal_id,name,mime,size,artifact_ref,content_attachment_id,created_at,collaboration_bytes)
			SELECT $1,$2,'conv_plan','att_'||n,'cred_plan','file.txt','text/plain',16,'ref_'||n,'cnt_'||n,$3,0
			FROM generate_series(1,2000) n`, org, project, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE conversation_attachments`); err != nil {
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
		if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(org)); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `SET LOCAL plan_cache_mode = force_generic_plan`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `PREPARE att_content_lookup(text,text,text) AS SELECT EXISTS(SELECT 1 FROM conversation_attachments WHERE organization_id=$1 AND content_attachment_id=$2 AND id<>$3)`); err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = tx.ExecContext(ctx, `DEALLOCATE att_content_lookup`) }()
		var raw string
		if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) EXECUTE att_content_lookup('org_att_plan','cnt_missing','att_exclude')`).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var plans []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(raw), &plans); err != nil {
			t.Fatal(err)
		}
		found := false
		var walk func(map[string]any)
		walk = func(node map[string]any) {
			if node["Relation Name"] == "conversation_attachments" {
				nodeType, _ := node["Node Type"].(string)
				indexName, _ := node["Index Name"].(string)
				if nodeType == "Seq Scan" {
					t.Fatalf("unexpected Seq Scan on conversation_attachments:\n%s", raw)
				}
				if indexName == "conversation_attachments_content_id_lookup" && (nodeType == "Index Only Scan" || nodeType == "Index Scan") {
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
			t.Fatalf("expected index lookup on conversation_attachments_content_id_lookup:\n%s", raw)
		}
	})
}
