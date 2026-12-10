package runnerevents_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerevents"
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

func TestSnapshotLatestAttemptUsesBackwardIndexScanUnderGenericPlan(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 9, 17, 0, 0, 0, time.UTC)

	type seededOrg struct {
		org          tracker.OrganizationID
		project      tracker.ProjectID
		otherProject tracker.ProjectID
		sessionID    int64
		wantLatestID string
	}
	orgs := []seededOrg{
		{org: "org_la_plan_first", project: "prj_la_first", otherProject: "prj_la_first_other"},
		{org: "org_la_plan_second", project: "prj_la_second", otherProject: "prj_la_second_other"},
	}
	for idx := range orgs {
		tc := &orgs[idx]
		if _, err := admin.ExecContext(ctx, `INSERT INTO organizations(organization_id,name,local,created_at) VALUES($1,$2,false,$3)`, tc.org, fmt.Sprintf("Example Latest %d", idx), now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO projects(organization_id,id,name,profile) VALUES($1,$2,'Example Primary','native'),($1,$3,'Example Other','native')`, tc.org, tc.project, tc.otherProject); err != nil {
			t.Fatal(err)
		}
		var issueID, newerIssueID int64
		if err := admin.QueryRowContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,archived) VALUES($1,'wi_1',$2,1,'Example',false) RETURNING id`, tc.org, tc.project).Scan(&issueID); err != nil {
			t.Fatal(err)
		}
		if err := admin.QueryRowContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,archived) VALUES($1,'wi_newer',$2,2,'Newer Same Project',false) RETURNING id`, tc.org, tc.project).Scan(&newerIssueID); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,archived) VALUES($1,'wi_other',$2,1,'Other',false)`, tc.org, tc.otherProject); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO machines(organization_id,id,hostname,capacity,version,last_heartbeat_at,registered_at,updated_at) VALUES($1,'mach_1','example',1,'example',$2,$2,$2)`, tc.org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `WITH seeded_leases AS (
			INSERT INTO leases(organization_id,lease_id,issue_id,machine_id,session_id,work_item_revision,acquired_at,renewed_at,expires_at,released_at,project_id)
			SELECT $1,'lease_'||n,$3,'mach_1','sess_'||n,1,$4::timestamptz,$4::timestamptz,$4::timestamptz + interval '5 minutes',$4::timestamptz + interval '1 minute',$2
			FROM generate_series(1,120) n
			RETURNING lease_id, fencing_token
		), seeded_runs AS (
			INSERT INTO native_attempt_runs(organization_id,run_id,issue_id)
			SELECT $1,'run_'||fencing_token,$3 FROM seeded_leases
			RETURNING run_id
		)
		INSERT INTO native_attempts(organization_id,id,project_id,issue_id,lease_id,fencing_token,run_id,sequence,status,work_item_revision,dispatch_generation,payload_object_key,started_at,updated_at)
		SELECT $1,'att_'||l.fencing_token,$2,$3,l.lease_id,l.fencing_token,r.run_id,1,'succeeded',1,1,'orgs/'||$1||'/blobs/sha256/00/'||lpad(to_hex(l.fencing_token),64,'0'),$4,$4
		FROM seeded_leases l
		JOIN seeded_runs r ON r.run_id = 'run_'||l.fencing_token`, tc.org, tc.project, issueID, now); err != nil {
			t.Fatal(err)
		}
		if err := admin.QueryRowContext(ctx, `SELECT id FROM native_attempts WHERE organization_id=$1 AND issue_id=$2 ORDER BY fencing_token DESC LIMIT 1`, tc.org, issueID).Scan(&tc.wantLatestID); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `WITH newer_lease AS (
			INSERT INTO leases(organization_id,lease_id,issue_id,machine_id,session_id,work_item_revision,acquired_at,renewed_at,expires_at,released_at,project_id)
			VALUES($1,'lease_newer',$3,'mach_1','sess_newer',1,$4::timestamptz,$4::timestamptz,$4::timestamptz + interval '5 minutes',$4::timestamptz + interval '1 minute',$2)
			RETURNING lease_id, fencing_token
		), newer_run AS (
			INSERT INTO native_attempt_runs(organization_id,run_id,issue_id)
			SELECT $1,'run_'||fencing_token,$3 FROM newer_lease
			RETURNING run_id
		)
		INSERT INTO native_attempts(organization_id,id,project_id,issue_id,lease_id,fencing_token,run_id,sequence,status,work_item_revision,dispatch_generation,payload_object_key,started_at,updated_at)
		SELECT $1,'att_newer',$2,$3,l.lease_id,l.fencing_token,r.run_id,1,'succeeded',1,1,'orgs/'||$1||'/blobs/sha256/ff/'||repeat('ff',32),$4,$4
		FROM newer_lease l
		CROSS JOIN newer_run r`, tc.org, tc.project, newerIssueID, now); err != nil {
			t.Fatal(err)
		}
		if err := admin.QueryRowContext(ctx, `INSERT INTO runner_sessions(organization_id,project_id,issue_id,attempt_id,start_key,started_at,backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			VALUES($1,$2,'wi_1',$3,'sk_1',$4,'host','host','code','','p1','completed',101,'orgs/'||$1||'/blobs/sha256/11/'||repeat('11',32),repeat('11',32),10,10)
			RETURNING id`, tc.org, tc.project, tc.wantLatestID, now).Scan(&tc.sessionID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := admin.ExecContext(ctx, `ANALYZE issues, native_attempts, leases, runner_sessions`); err != nil {
		t.Fatal(err)
	}

	query := `SELECT a.id ` + runnerevents.SnapshotLatestAttemptFromSQL
	for idx, tc := range orgs {
		otherOrg := orgs[1-idx]
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			t.Run(string(tc.org)+"/"+mode, func(t *testing.T) {
				conn, err := admin.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				stmtName := fmt.Sprintf("snapshot_latest_attempt_%s_%s", tc.org, mode)
				defer func() {
					_, _ = conn.ExecContext(context.WithoutCancel(ctx), "DEALLOCATE "+stmtName)
				}()
				tx, err := conn.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE detent_runtime_v2`); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(tc.org)); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(ctx, `SET LOCAL plan_cache_mode = `+mode); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(ctx, `PREPARE `+stmtName+`(text,text,text,bigint,text) AS `+query); err != nil {
					t.Fatal(err)
				}
				var raw string
				execSQL := fmt.Sprintf(`EXPLAIN (FORMAT JSON) EXECUTE %s('%s','%s','wi_1',0,'')`, stmtName, tc.org, tc.project)
				if err := tx.QueryRowContext(ctx, execSQL).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var plans []struct {
					Plan map[string]any `json:"Plan"`
				}
				if err := json.Unmarshal([]byte(raw), &plans); err != nil {
					t.Fatal(err)
				}
				var foundBackward bool
				var walk func(map[string]any)
				walk = func(node map[string]any) {
					nodeType, _ := node["Node Type"].(string)
					if nodeType == "Sort" {
						t.Fatalf("%s: unexpected Sort node:\n%s", mode, raw)
					}
					if node["Relation Name"] == "native_attempts" {
						indexName, _ := node["Index Name"].(string)
						scanDir, _ := node["Scan Direction"].(string)
						if nodeType != "Index Scan" && nodeType != "Index Only Scan" {
							t.Fatalf("%s: expected Index Scan on native_attempts, got %s:\n%s", mode, nodeType, raw)
						}
						if indexName != "native_attempts_item_idx" || scanDir != "Backward" {
							t.Fatalf("%s: expected Backward scan on native_attempts_item_idx, got %s %s:\n%s", mode, scanDir, indexName, raw)
						}
						foundBackward = true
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
				if !foundBackward {
					t.Fatalf("%s: expected backward index scan on native_attempts_item_idx:\n%s", mode, raw)
				}

				cases := []struct {
					name      string
					org       tracker.OrganizationID
					project   tracker.ProjectID
					workItem  string
					sessionID int64
					leaseID   string
					wantID    string
					wantErr   error
				}{
					{name: "direct_work_item", org: tc.org, project: tc.project, workItem: "wi_1", wantID: tc.wantLatestID},
					{name: "session_fallback", org: tc.org, project: tc.project, sessionID: tc.sessionID, wantID: tc.wantLatestID},
					{name: "lease_fallback", org: tc.org, project: tc.project, leaseID: "lease_1", wantID: tc.wantLatestID},
					{name: "missing_identifiers", org: tc.org, project: tc.project, wantErr: sql.ErrNoRows},
					{name: "wrong_project", org: tc.org, project: tc.otherProject, workItem: "wi_1", wantErr: sql.ErrNoRows},
					{name: "cross_tenant_rls", org: otherOrg.org, project: otherOrg.project, workItem: "wi_1", wantErr: sql.ErrNoRows},
				}
				for _, c := range cases {
					var gotID string
					err := tx.QueryRowContext(ctx, query, string(c.org), string(c.project), c.workItem, c.sessionID, c.leaseID).Scan(&gotID)
					if c.wantErr != nil {
						if !errors.Is(err, c.wantErr) {
							t.Fatalf("%s: err = %v (id=%q), want %v", c.name, err, gotID, c.wantErr)
						}
						continue
					}
					if err != nil {
						t.Fatalf("%s: unexpected err = %v", c.name, err)
					}
					if gotID != c.wantID {
						t.Fatalf("%s: gotID = %q, want %q", c.name, gotID, c.wantID)
					}
				}
			})
		}
	}
}
