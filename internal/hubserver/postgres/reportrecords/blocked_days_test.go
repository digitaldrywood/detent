package reportrecords_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/reportrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type blockedFixtureTransition struct {
	seq  int64
	at   time.Time
	from string
	to   string
}

type blockedFixtureIssue struct {
	project     tracker.ProjectID
	workItemID  string
	number      int
	createdAt   time.Time
	state       string
	principal   string
	transitions []blockedFixtureTransition
}

func seedBlockedOrgFixture(t *testing.T, admin *sql.DB, org tracker.OrganizationID, projects []tracker.ProjectID, issues []blockedFixtureIssue, now time.Time) {
	t.Helper()
	ctx := t.Context()
	if _, err := admin.ExecContext(ctx, `INSERT INTO organizations(organization_id,name,local,created_at) VALUES($1,$2,false,$3)`, org, "Example Org "+string(org), now); err != nil {
		t.Fatalf("insert organization %s: %v", org, err)
	}
	for _, project := range projects {
		if _, err := admin.ExecContext(ctx, `INSERT INTO projects(organization_id,id,name,profile) VALUES($1,$2,$3,'native')`, org, project, "Example Project "+string(project)); err != nil {
			t.Fatalf("insert project %s: %v", project, err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO project_workflow_states(organization_id,project_id,name,terminal,dispatchable,operator_only,board_rank)
			VALUES($1,$2,'Todo',false,true,false,1),($1,$2,'In Progress',false,true,false,2),($1,$2,'Blocked',false,false,false,3),($1,$2,'Done',true,false,false,4)`, org, project); err != nil {
			t.Fatalf("insert workflow states %s: %v", project, err)
		}
	}
	evCounter := 0
	for _, issue := range issues {
		principal := issue.principal
		if principal == "" {
			principal = "usr_default"
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,workflow_state_name,actor_principal_id,created_at,native_updated_at,archived)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$8,false)`,
			org, issue.workItemID, issue.project, issue.number, "Issue "+issue.workItemID, issue.state, principal, issue.createdAt.UTC()); err != nil {
			t.Fatalf("insert issue %s: %v", issue.workItemID, err)
		}
		for _, tr := range issue.transitions {
			evCounter++
			evID := fmt.Sprintf("ev_%s_%d", org, evCounter)
			hexHash := fmt.Sprintf("%064x", evCounter)
			if _, err := admin.ExecContext(ctx, `INSERT INTO collaboration_events(organization_id,project_id,work_item_id,id,sequence,type,schema_version,actor_kind,actor_principal_id,from_state,to_state,recorded_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes,payload_format_version)
				VALUES($1,$2,$3,$4,$5,'workflow.transitioned',1,'user',$6,$7,$8,$9,'orgs/'||$1||'/blobs/sha256/'||substr($10,1,2)||'/'||$10,$10,2,2,1)`,
				org, issue.project, issue.workItemID, evID, tr.seq, principal, tr.from, tr.to, tr.at.UTC(), hexHash); err != nil {
				t.Fatalf("insert transition %s: %v", evID, err)
			}
		}
	}
}

func TestReadBlockedDaysMultiTenantAndBoundaries(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repo, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()

	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	orgA := tracker.OrganizationID("org_blocked_a")
	orgB := tracker.OrganizationID("org_blocked_b")
	prjA1 := tracker.ProjectID("prj_a1")
	prjA2 := tracker.ProjectID("prj_a2")
	prjB1 := tracker.ProjectID("prj_b1")

	seedBlockedOrgFixture(t, admin, orgA, []tracker.ProjectID{prjA1, prjA2}, []blockedFixtureIssue{
		{
			// Blocked across midnight: 12-01 22:00 -> 12-02 03:00 (counted on 12-01 and 12-02).
			project:    prjA1,
			workItemID: "wi_midnight",
			number:     1,
			createdAt:  time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
			state:      "In Progress",
			principal:  "usr_alpha",
			transitions: []blockedFixtureTransition{
				{seq: 1, at: time.Date(2026, 12, 1, 22, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked"},
				{seq: 2, at: time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC), from: "Blocked", to: "In Progress"},
			},
		},
		{
			// Blocked before window and still blocked (no exit): counted on 12-01, 12-02, 12-03.
			project:    prjA1,
			workItemID: "wi_pre_still_blocked",
			number:     2,
			createdAt:  time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC),
			state:      "Blocked",
			principal:  "usr_beta",
			transitions: []blockedFixtureTransition{
				{seq: 1, at: time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked"},
			},
		},
		{
			// Blocked before window and unblocked AFTER window (post-window exit): counted on 12-01, 12-02, 12-03.
			project:    prjA1,
			workItemID: "wi_pre_post_exit",
			number:     3,
			createdAt:  time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC),
			state:      "Todo",
			principal:  "usr_alpha",
			transitions: []blockedFixtureTransition{
				{seq: 1, at: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked"},
				{seq: 2, at: time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC), from: "Blocked", to: "Todo"},
			},
		},
		{
			// Blocked and unblocked within a single day: 12-02 10:00 -> 12-02 11:30 (counted once on 12-02).
			project:    prjA1,
			workItemID: "wi_same_day",
			number:     4,
			createdAt:  time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
			state:      "In Progress",
			principal:  "usr_alpha",
			transitions: []blockedFixtureTransition{
				{seq: 1, at: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked"},
				{seq: 2, at: time.Date(2026, 12, 2, 11, 30, 0, 0, time.UTC), from: "Blocked", to: "In Progress"},
			},
		},
		{
			// Blocked twice on the same UTC date (12-03): counted ONCE on 12-03.
			project:    prjA1,
			workItemID: "wi_twice_same_day",
			number:     5,
			createdAt:  time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
			state:      "Todo",
			principal:  "usr_beta",
			transitions: []blockedFixtureTransition{
				{seq: 1, at: time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked"},
				{seq: 2, at: time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC), from: "Blocked", to: "In Progress"},
				{seq: 3, at: time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC), from: "In Progress", to: "Blocked"},
				{seq: 4, at: time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC), from: "Blocked", to: "Todo"},
			},
		},
		{
			// Exits Blocked at exact midnight 12-02 00:00:00Z -> counted ONLY on 12-01.
			project:    prjA1,
			workItemID: "wi_exact_midnight_exit",
			number:     6,
			createdAt:  time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
			state:      "Todo",
			principal:  "usr_beta",
			transitions: []blockedFixtureTransition{
				{seq: 1, at: time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked"},
				{seq: 2, at: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), from: "Blocked", to: "Todo"},
			},
		},
		{
			// Blocked and unblocked before window -> counted on 0 dates.
			project:    prjA1,
			workItemID: "wi_before_window",
			number:     7,
			createdAt:  time.Date(2026, 11, 25, 8, 0, 0, 0, time.UTC),
			state:      "Done",
			principal:  "usr_alpha",
			transitions: []blockedFixtureTransition{
				{seq: 1, at: time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked"},
				{seq: 2, at: time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC), from: "Blocked", to: "Done"},
			},
		},
		{
			// Created directly in Blocked inside window (12-02 08:00) on prjA2 -> counted on 12-02 and 12-03 only.
			project:    prjA2,
			workItemID: "wi_created_blocked",
			number:     1,
			createdAt:  time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC),
			state:      "Blocked",
			principal:  "usr_alpha",
		},
		{
			// Clock-skewed transitions across window From boundary:
			// seq 1 enters Blocked at From+1s (12-01 00:00:01), seq 2 exits Blocked at From-1s (11-30 23:59:59).
			// prev_ev sees seq 2 (In Progress), so seq 1 must NOT be replayed after seq 2.
			project:    prjA2,
			workItemID: "wi_clock_skew_boundary",
			number:     3,
			createdAt:  time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC),
			state:      "In Progress",
			principal:  "usr_alpha",
			transitions: []blockedFixtureTransition{
				{seq: 1, at: time.Date(2026, 12, 1, 0, 0, 1, 0, time.UTC), from: "Todo", to: "Blocked"},
				{seq: 2, at: time.Date(2026, 11, 30, 23, 59, 59, 0, time.UTC), from: "Blocked", to: "In Progress"},
			},
		},
	}, now)

	// Second organization in the same PostgreSQL database with its own blocked issues.
	seedBlockedOrgFixture(t, admin, orgB, []tracker.ProjectID{prjB1}, []blockedFixtureIssue{
		{
			project:    prjB1,
			workItemID: "wi_org_b_1",
			number:     1,
			createdAt:  time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
			state:      "Blocked",
			transitions: []blockedFixtureTransition{
				{seq: 1, at: time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked"},
			},
		},
		{
			project:    prjB1,
			workItemID: "wi_org_b_2",
			number:     2,
			createdAt:  time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
			state:      "Blocked",
		},
	}, now)

	cases := []struct {
		name      string
		org       tracker.OrganizationID
		projects  []tracker.ProjectID
		principal string
		want      map[tracker.ProjectID][]reportstore.BlockedDayCount
	}{
		{
			name:     "org_a_both_projects",
			org:      orgA,
			projects: []tracker.ProjectID{prjA1, prjA2},
			want: map[tracker.ProjectID][]reportstore.BlockedDayCount{
				prjA1: {
					{Date: "2026-12-01", Issues: 4}, // midnight, pre_still_blocked, pre_post_exit, exact_midnight_exit
					{Date: "2026-12-02", Issues: 4}, // midnight, pre_still_blocked, pre_post_exit, same_day
					{Date: "2026-12-03", Issues: 3}, // pre_still_blocked, pre_post_exit, twice_same_day
				},
				prjA2: {
					{Date: "2026-12-01", Issues: 0},
					{Date: "2026-12-02", Issues: 1}, // created_blocked
					{Date: "2026-12-03", Issues: 1}, // created_blocked
				},
			},
		},
		{
			name:     "org_a_single_project_grant_isolation",
			org:      orgA,
			projects: []tracker.ProjectID{prjA2},
			want: map[tracker.ProjectID][]reportstore.BlockedDayCount{
				prjA2: {
					{Date: "2026-12-01", Issues: 0},
					{Date: "2026-12-02", Issues: 1},
					{Date: "2026-12-03", Issues: 1},
				},
			},
		},
		{
			name:      "org_a_principal_scoped",
			org:       orgA,
			projects:  []tracker.ProjectID{prjA1},
			principal: "usr_alpha",
			want: map[tracker.ProjectID][]reportstore.BlockedDayCount{
				prjA1: {
					{Date: "2026-12-01", Issues: 2}, // midnight, pre_post_exit
					{Date: "2026-12-02", Issues: 3}, // midnight, pre_post_exit, same_day
					{Date: "2026-12-03", Issues: 1}, // pre_post_exit
				},
			},
		},
		{
			name:     "org_b_isolated_from_org_a",
			org:      orgB,
			projects: []tracker.ProjectID{prjB1},
			want: map[tracker.ProjectID][]reportstore.BlockedDayCount{
				prjB1: {
					{Date: "2026-12-01", Issues: 1},
					{Date: "2026-12-02", Issues: 2},
					{Date: "2026-12-03", Issues: 2},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []reportstore.ProjectBlockedDays
			err := repo.ReadTenant(ctx, tc.org, corestore.Serving, func(reader tenantstore.Reader) error {
				blockedReader, ok := reader.(reportstore.BlockedDaysReader)
				if !ok {
					t.Fatal("reader does not implement reportstore.BlockedDaysReader")
				}
				var err error
				got, err = blockedReader.ReadBlockedDays(ctx, reportstore.BlockedDaysQuery{
					Projects:  tc.projects,
					Principal: tc.principal,
					From:      from,
					To:        to,
					Limit:     reportstore.MaxBlockedDaysIssueLimit,
				})
				return err
			})
			if err != nil {
				t.Fatalf("ReadBlockedDays: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %d projects, want %d", len(got), len(tc.want))
			}
			for _, proj := range got {
				wantDays, ok := tc.want[proj.ProjectID]
				if !ok {
					t.Fatalf("unexpected project %s", proj.ProjectID)
				}
				if len(proj.Days) != len(wantDays) {
					t.Fatalf("project %s: got %d days, want %d", proj.ProjectID, len(proj.Days), len(wantDays))
				}
				for i, wantDay := range wantDays {
					if proj.Days[i] != wantDay {
						t.Fatalf("project %s day %d: got %+v, want %+v", proj.ProjectID, i, proj.Days[i], wantDay)
					}
				}
			}
		})
	}
}

type countingDB struct {
	inner      pgquery.DBTX
	statements []string
}

func (c *countingDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	c.statements = append(c.statements, sql)
	return c.inner.Exec(ctx, sql, args...)
}

func (c *countingDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.statements = append(c.statements, sql)
	return c.inner.Query(ctx, sql, args...)
}

func (c *countingDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.statements = append(c.statements, sql)
	return c.inner.QueryRow(ctx, sql, args...)
}

func TestReadBlockedDaysStatementRowBudgetAndIndexPlan(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	ctx := t.Context()

	org := tracker.OrganizationID("org_blocked_budget")
	prj1 := tracker.ProjectID("prj_budget_1")
	prj2 := tracker.ProjectID("prj_budget_2")
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)

	issues := make([]blockedFixtureIssue, 0, 12)
	for i := range 6 {
		issues = append(issues, blockedFixtureIssue{
			project:    prj1,
			workItemID: fmt.Sprintf("wi_p1_%02d", i),
			number:     i + 1,
			createdAt:  from.Add(-24 * time.Hour),
			state:      "In Progress",
			transitions: []blockedFixtureTransition{
				{seq: 1, at: from.Add(time.Duration(i+1) * time.Hour), from: "Todo", to: "Blocked"},
				{seq: 2, at: from.Add(time.Duration(i+2) * time.Hour), from: "Blocked", to: "In Progress"},
			},
		})
		issues = append(issues, blockedFixtureIssue{
			project:    prj2,
			workItemID: fmt.Sprintf("wi_p2_%02d", i),
			number:     i + 1,
			createdAt:  from.Add(-24 * time.Hour),
			state:      "Blocked",
			transitions: []blockedFixtureTransition{
				{seq: 1, at: from.Add(-2 * time.Hour), from: "Todo", to: "Blocked"},
			},
		})
	}
	seedBlockedOrgFixture(t, admin, org, []tracker.ProjectID{prj1, prj2}, issues, now)

	// Open a pool under detent_runtime_v2 to assert statement count, row budget, and EXPLAIN plan.
	_, pool := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())

	runWithCounter := func(t *testing.T, query reportstore.BlockedDaysQuery) ([]reportstore.ProjectBlockedDays, []string, error) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE detent_runtime_v2`); err != nil {
			t.Fatalf("set role: %v", err)
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(org)); err != nil {
			t.Fatalf("set org: %v", err)
		}
		counter := &countingDB{inner: tx}
		res, err := reportrecords.ReadBlockedDays(ctx, pgcore.Transaction{DB: counter, Organization: org}, query)
		return res, counter.statements, err
	}

	// 1. Fixed statement budget: at most 2 statements across multiple projects and many issues.
	res, stmts, err := runWithCounter(t, reportstore.BlockedDaysQuery{
		Projects: []tracker.ProjectID{prj1, prj2},
		From:     from,
		To:       to,
		Limit:    reportstore.MaxBlockedDaysIssueLimit,
	})
	if err != nil {
		t.Fatalf("ReadBlockedDays: %v", err)
	}
	if len(stmts) > reportrecords.BlockedDaysMaxStatements {
		t.Fatalf("executed %d SQL statements, want <= %d", len(stmts), reportrecords.BlockedDaysMaxStatements)
	}
	if len(res) != 2 || res[0].Days[0].Issues != 6 || res[1].Days[0].Issues != 6 {
		t.Fatalf("unexpected counts: %+v", res)
	}

	// 2. Row budget: exceeding Limit fails closed with ErrPopulationExceeded.
	_, _, err = runWithCounter(t, reportstore.BlockedDaysQuery{
		Projects: []tracker.ProjectID{prj1, prj2},
		From:     from,
		To:       to,
		Limit:    3,
	})
	if !errors.Is(err, reportstore.ErrPopulationExceeded) {
		t.Fatalf("over-budget error = %v, want %v", err, reportstore.ErrPopulationExceeded)
	}

	// 3. Index plan guard: candidates query uses the blocked transitions partial index under planner bias.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin plan tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE detent_runtime_v2`); err != nil {
		t.Fatalf("set role: %v", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(org)); err != nil {
		t.Fatalf("set org: %v", err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatalf("disable seqscan: %v", err)
	}
	var rawPlan string
	if err := tx.QueryRow(ctx, `EXPLAIN (FORMAT JSON) `+stmts[0],
		string(org), []string{string(prj1), string(prj2)}, "", from, to,
		[]string(nil), []int(nil), []string(nil), []string(nil), []string(nil),
		101, []string(nil), []string(nil), 1001,
	).Scan(&rawPlan); err != nil {
		t.Fatalf("EXPLAIN candidates SQL: %v", err)
	}
	var plans []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(rawPlan), &plans); err != nil {
		t.Fatalf("unmarshal plan: %v", err)
	}
	foundBlockedIdx := false
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		if idx, ok := node["Index Name"].(string); ok && idx == "collaboration_events_report_blocked_transitions_idx" {
			foundBlockedIdx = true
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
	if !foundBlockedIdx {
		t.Fatalf("expected plan to use collaboration_events_report_blocked_transitions_idx:\n%s", rawPlan)
	}

	// 4. Streaming row budget guard on Statement 2: EXPLAIN ANALYZE confirms no global Sort above Limit and bounded actual rows.
	if len(stmts) < 2 {
		t.Fatalf("expected 2 statements, got %d", len(stmts))
	}
	itemProjects := make([]string, 0, len(issues))
	itemIDs := make([]string, 0, len(issues))
	itemPrevSeqs := make([]int64, 0, len(issues))
	for _, iss := range issues {
		itemProjects = append(itemProjects, string(iss.project))
		itemIDs = append(itemIDs, iss.workItemID)
		itemPrevSeqs = append(itemPrevSeqs, 0)
	}
	var transPlan string
	if err := tx.QueryRow(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+stmts[1],
		string(org), itemProjects, itemIDs, itemPrevSeqs, from, to, 5,
	).Scan(&transPlan); err != nil {
		t.Fatalf("EXPLAIN ANALYZE transitions SQL: %v", err)
	}
	var transPlans []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(transPlan), &transPlans); err != nil {
		t.Fatalf("unmarshal transitions plan: %v", err)
	}
	root := transPlans[0].Plan
	if nodeType, _ := root["Node Type"].(string); nodeType != "Limit" {
		t.Fatalf("expected root Limit node on transitions query, got %q:\n%s", nodeType, transPlan)
	}
	if actualRows, _ := root["Actual Rows"].(float64); actualRows > 5 {
		t.Fatalf("transitions query scanned %v rows at root Limit, want <= 5", actualRows)
	}
	if children, ok := root["Plans"].([]any); ok && len(children) > 0 {
		if child, ok := children[0].(map[string]any); ok {
			if childType, _ := child["Node Type"].(string); childType == "Sort" {
				t.Fatalf("unexpected global Sort directly below Limit in transitions query:\n%s", transPlan)
			}
		}
	}
}
