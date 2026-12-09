package runnerevents_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestSnapshotEventLookupUsesPrimaryKeyUnderGenericPlan(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	ctx := t.Context()
	org := tracker.OrganizationID("org_ev_pk_plan")
	project := tracker.ProjectID("prj_ev_pk_plan")
	otherProject := tracker.ProjectID("prj_ev_pk_other")
	now := time.Date(2026, 12, 8, 4, 0, 0, 0, time.UTC)

	if _, err := admin.ExecContext(ctx, `INSERT INTO organizations(organization_id,name,local,created_at) VALUES($1,'Example Event PK',false,$2)`, org, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO projects(organization_id,id,name,profile) VALUES($1,$2,'Example Primary','native'),($1,$3,'Example Other','native')`, org, project, otherProject); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,archived) VALUES($1,'wi_1',$2,1,'Example',false),($1,'wi_same_proj',$2,2,'SameProj',false),($1,'wi_2',$3,1,'Other',false)`, org, project, otherProject); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO collaboration_events(organization_id,project_id,work_item_id,id,sequence,type,schema_version,actor_kind,actor_principal_id,recorded_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes,payload_format_version)
		SELECT $1,$2,'wi_1','ev_'||n,n,'run.observed',1,'runner','run_1',$3,
		       'orgs/'||$1||'/blobs/sha256/'||substr(lpad(to_hex(n),64,'0'),1,2)||'/'||lpad(to_hex(n),64,'0'),lpad(to_hex(n),64,'0'),2,2,1
		FROM generate_series(1,500) n`, org, project, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO collaboration_events(organization_id,project_id,work_item_id,id,sequence,type,schema_version,actor_kind,actor_principal_id,recorded_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes,payload_format_version)
		VALUES($1,$2,'wi_same_proj','ev_same_proj',1,'run.observed',1,'runner','run_1',$4,'orgs/'||$1||'/blobs/sha256/fe/'||repeat('fe',32),repeat('fe',32),2,2,1),
		      ($1,$3,'wi_2','ev_other',1,'run.observed',1,'runner','run_1',$4,'orgs/'||$1||'/blobs/sha256/ff/'||repeat('f',64),repeat('f',64),2,2,1)`, org, project, otherProject, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `ANALYZE collaboration_events`); err != nil {
		t.Fatal(err)
	}

	const lookupSQL = `SELECT e.* FROM (SELECT DISTINCT req.id FROM unnest($4::text[]) AS req(id)) req CROSS JOIN LATERAL (SELECT * FROM collaboration_events e WHERE e.organization_id=$1 AND e.id=req.id LIMIT 1) e WHERE e.project_id=$2 AND e.work_item_id=$3`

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
	if _, err := tx.ExecContext(ctx, `PREPARE snapshot_ev_lookup(text,text,text,text[]) AS `+lookupSQL); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = tx.ExecContext(ctx, `DEALLOCATE snapshot_ev_lookup`) }()

	var raw string
	if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) EXECUTE snapshot_ev_lookup('org_ev_pk_plan','prj_ev_pk_plan','wi_1',ARRAY['ev_42','ev_other','ev_missing']::text[])`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plans []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(raw), &plans); err != nil {
		t.Fatal(err)
	}
	var foundPK bool
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		if node["Relation Name"] == "collaboration_events" {
			nodeType, _ := node["Node Type"].(string)
			indexName, _ := node["Index Name"].(string)
			if nodeType == "Seq Scan" || indexName != "collaboration_events_pkey" {
				t.Fatalf("expected collaboration_events_pkey, got %s on %s:\n%s", nodeType, indexName, raw)
			}
			foundPK = true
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
	if !foundPK || !strings.Contains(raw, "collaboration_events_pkey") {
		t.Fatalf("expected collaboration_events_pkey scan:\n%s", raw)
	}

	var gotIDs []string
	rows, err := tx.QueryContext(ctx, `SELECT id FROM (`+lookupSQL+`) sub`, string(org), string(project), "wi_1", []string{"ev_42", "ev_42", "ev_same_proj", "ev_other", "ev_missing"})
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		gotIDs = append(gotIDs, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(gotIDs) != 1 || gotIDs[0] != "ev_42" {
		t.Fatalf("gotIDs = %v, want [ev_42]", gotIDs)
	}
}
