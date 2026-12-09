package postgres_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestCandidatePageQueueEntryLookupPlanGuard(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	ctx := t.Context()
	org := tracker.OrganizationID("org_queue_plan")
	project := tracker.ProjectID("prj_queue_plan")
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	if _, err := admin.ExecContext(ctx, `INSERT INTO organizations(organization_id,name,local,created_at) VALUES($1,'Example Queue Plan',false,$2)`, org, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO projects(organization_id,id,name,profile) VALUES($1,$2,'Example Project','native')`, org, project); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,archived)
		SELECT $1,'wi_'||n,$2,n,'Example issue',false FROM generate_series(1,2000) n`, org, project); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO queue_entries(organization_id,project_id,work_item_id,scope,state,rank,priority_override,created_at,updated_at)
		SELECT $1,$2,'wi_'||n,$2,'Todo',lpad(n::text,6,'0'),n%4,$3,$3 FROM generate_series(1,2000) n`, org, project, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE queue_entries`); err != nil {
		t.Fatal(err)
	}

	const lookupSQL = `SELECT e.scope,e.rank,e.priority_override
		FROM queue_entries e
		WHERE e.organization_id=$1 AND e.project_id=$2 AND e.work_item_id=$3 AND ($4='' OR e.scope=$4)
		ORDER BY CASE WHEN e.scope=$4 THEN 0 ELSE 1 END,e.scope
		LIMIT 1`

	for _, tc := range []struct {
		name         string
		forceGeneric bool
		scope        string
	}{
		{name: "generic_plan", forceGeneric: true, scope: string(project)},
		{name: "unscoped_plan", scope: ""},
		{name: "scoped_plan", scope: string(project)},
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
			if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(org)); err != nil {
				t.Fatal(err)
			}
			var raw string
			if tc.forceGeneric {
				if _, err := tx.ExecContext(ctx, `SET LOCAL plan_cache_mode = force_generic_plan`); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(ctx, `PREPARE queue_entry_lookup(text,text,text,text) AS `+lookupSQL); err != nil {
					t.Fatal(err)
				}
				defer func() { _, _ = tx.ExecContext(ctx, `DEALLOCATE queue_entry_lookup`) }()
				if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) EXECUTE queue_entry_lookup('org_queue_plan','prj_queue_plan','wi_1000','prj_queue_plan')`).Scan(&raw); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) `+lookupSQL, string(org), string(project), "wi_1000", tc.scope).Scan(&raw); err != nil {
					t.Fatal(err)
				}
			}
			var plans []struct {
				Plan map[string]any `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(raw), &plans); err != nil {
				t.Fatal(err)
			}
			var foundLookup bool
			var walk func(map[string]any)
			walk = func(node map[string]any) {
				if node["Relation Name"] == "queue_entries" {
					nodeType, _ := node["Node Type"].(string)
					indexName, _ := node["Index Name"].(string)
					if nodeType == "Seq Scan" {
						t.Fatalf("unexpected Seq Scan on queue_entries:\n%s", raw)
					}
					if indexName == "queue_entries_list_keys_seek" {
						t.Fatalf("unexpected scan of queue_entries_list_keys_seek:\n%s", raw)
					}
					if indexName == "queue_entries_work_item_lookup_idx" && nodeType == "Index Only Scan" {
						foundLookup = true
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
			if !foundLookup || !strings.Contains(raw, "queue_entries_work_item_lookup_idx") {
				t.Fatalf("expected Index Only Scan on queue_entries_work_item_lookup_idx:\n%s", raw)
			}
		})
	}
}
