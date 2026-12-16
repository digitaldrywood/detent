package postgres_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/testenv"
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

func TestRankedCandidateShortlistPlanGuard(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	ctx := t.Context()
	org := tracker.OrganizationID("org_shortlist_plan")
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	if _, err := admin.ExecContext(ctx, `INSERT INTO organizations(organization_id,name,local,created_at) VALUES($1,'Example Shortlist Plan',false,$2)`, org, now); err != nil {
		t.Fatal(err)
	}
	repo, pool := pgstoretest.CoreWorkEventRepository(t, admin, pgstoretest.Template)
	if err := repo.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateAccessCredential(ctx, accessstore.Credential{
			OrganizationID: org, ID: "tok_plan", Name: "Plan Runner", Hash: apikey.HashToken("tok_plan_secret"),
			Scope: "worker", NativeOnly: true, CreatedAt: now, UpdatedAt: now,
			ExpiresAt: pgstoretest.TimePointer(now.Add(24 * time.Hour)), ProjectAccess: "all", Kind: "service",
		}); err != nil {
			return err
		}
		return w.RegisterMachine(ctx, leasestore.Machine{
			OrganizationID: org, ID: "mac_plan", Hostname: "host-plan", DisplayName: "Host Plan",
			Capacity: 4, Version: "1.0.0",
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateRunnerEnrollment(ctx, runnerstore.Enrollment{
			OrganizationID: org, ID: "enr_plan", RunnerID: "run_plan", MachineID: "mac_plan",
			TokenHash: apikey.HashToken("enr_plan_secret"), Scope: "organization",
			Operations: []string{"read", "claim", "heartbeat"}, CreatedAt: now, ExpiresAt: now.Add(time.Hour), CreatedBy: "admin",
		}); err != nil {
			return err
		}
		if err := w.RedeemRunnerEnrollment(ctx, "enr_plan", "run_plan", "mac_plan", now); err != nil {
			return err
		}
		return w.CreateRunnerIdentity(ctx, runnerstore.Identity{
			OrganizationID: org, RunnerID: "run_plan", MachineID: "mac_plan", TokenID: "tok_plan",
			EnrollmentID: "enr_plan", Scope: "organization", Operations: []string{"read", "claim", "heartbeat"},
			DisplayName: "Plan Runner", CapacityLimit: 4, ReportedCapacity: 4, OS: "linux", Architecture: "amd64",
			CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour), LastHeartbeatAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	var encoder attachment.ArchiveEncoder
	polRef, _, err := encoder.Prepare(string(org), 1, bytes.NewReader([]byte(`{"schema":1}`)))
	if err != nil {
		t.Fatal(err)
	}
	for p := 1; p <= 40; p++ {
		pid := tracker.ProjectID(fmt.Sprintf("prj_plan_%02d", p))
		polID := fmt.Sprintf("pol_plan_%02d", p)
		if _, err := admin.ExecContext(ctx, `INSERT INTO projects(organization_id,id,name,profile,scheduling_rank) VALUES($1,$2,$3,'native',$4)`, org, pid, string(pid), p); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO project_settings(organization_id,project_id) VALUES($1,$2)`, org, pid); err != nil {
			t.Fatal(err)
		}
		if err := repo.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			ghPR := false
			return w.ApproveProjectPolicy(ctx, policystore.Revision{
				OrganizationID: org, ProjectID: pid, PolicyID: polID, ApprovedBy: "admin", ApprovedAt: now,
				PayloadObjectKey: polRef.Key, PayloadSHA256: polRef.SHA256, PayloadBytes: polRef.CompressedSize, PayloadContentBytes: polRef.UncompressedSize, GitHubPullRequest: &ghPR,
			}, "")
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO project_workflow_states(organization_id,project_id,name,board_rank,dispatchable,terminal) VALUES($1,$2,'Todo',0,true,false)`, org, pid); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,workflow_state_name,archived,native_created_at)
			SELECT $1,'wi_'||$2||'_'||n,$2,n,'Example','Todo',false,$3 FROM generate_series(1,200) n`, org, pid, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issue_claim_facts(organization_id,project_id,work_item_id,author_login,repository,assignees)
			SELECT $1,$2,'wi_'||$2||'_'||n,'','',ARRAY[]::text[] FROM generate_series(1,200) n`, org, pid); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO queue_entries(organization_id,project_id,work_item_id,scope,state,rank,priority_override,created_at,updated_at)
			SELECT $1,$2,'wi_'||$2||'_'||n,$2,'Todo',lpad(n::text,6,'0'),2,$3,$3 FROM generate_series(1,200) n`, org, pid, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE projects, project_settings, project_policies, issues, queue_entries, issue_claim_facts, runner_identities`); err != nil {
		t.Fatal(err)
	}

	runPlanCheck := func(t *testing.T, query claimstore.RankedShortlistQuery, maxIssueRows, maxQueueRows, maxBuffers float64) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(org)); err != nil {
			t.Fatal(err)
		}
		var raw string
		if err := tx.QueryRow(ctx, `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) `+postgres.RankedCandidateShortlistSQL, postgres.RankedCandidateShortlistNamedArgs(org, query)).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var plans []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(raw), &plans); err != nil {
			t.Fatal(err)
		}
		var issueRows, queueRows, sharedHit, sharedRead float64
		var walk func(map[string]any)
		walk = func(node map[string]any) {
			rows, _ := node["Actual Rows"].(float64)
			removed, _ := node["Rows Removed by Filter"].(float64)
			loops, _ := node["Actual Loops"].(float64)
			examined := (rows + removed) * max(1, loops)
			switch node["Relation Name"] {
			case "issues":
				issueRows += examined
			case "queue_entries":
				queueRows += examined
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
			sharedHit, _ = p.Plan["Shared Hit Blocks"].(float64)
			sharedRead, _ = p.Plan["Shared Read Blocks"].(float64)
		}
		if issueRows > maxIssueRows {
			t.Fatalf("RankedCandidateShortlistSQL examined %.0f issue rows (max %.0f)\n%s", issueRows, maxIssueRows, raw)
		}
		if queueRows > maxQueueRows {
			t.Fatalf("RankedCandidateShortlistSQL examined %.0f queue_entries rows (max %.0f)\n%s", queueRows, maxQueueRows, raw)
		}
		if sharedHit+sharedRead > maxBuffers {
			t.Fatalf("RankedCandidateShortlistSQL buffer work too high: hit=%.0f read=%.0f (max %.0f)\n%s", sharedHit, sharedRead, maxBuffers, raw)
		}
	}

	t.Run("distinct_ranks_high_target", func(t *testing.T) {
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_03", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_03_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			AvailableAt:          now,
			After: claimstore.RankedShortlistCursor{
				ProjectRank:   1,
				PreferredRank: 1,
				LaneRank:      3,
				Priority:      3,
				Created:       now,
				Rank:          "000010",
				ProjectID:     "prj_plan_01",
				WorkItemID:    "wi_prj_plan_01_10",
			},
			Limit: 32,
		}, 200, 200, 5000)
	})

	t.Run("distinct_ranks_low_target", func(t *testing.T) {
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			AvailableAt:          now,
			Limit:                32,
		}, 200, 200, 5000)
	})

	t.Run("tied_ranks_40_projects_low_target", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `UPDATE projects SET scheduling_rank = 1 WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE projects, issues, queue_entries`); err != nil {
			t.Fatal(err)
		}
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			AvailableAt:          now,
			Limit:                32,
		}, 200, 200, 5000)
	})

	t.Run("tied_ranks_with_state_priority", func(t *testing.T) {
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			StatePriority:        []string{"Todo"},
			AvailableAt:          now,
			Limit:                32,
		}, 200, 200, 5000)
	})

	t.Run("tied_ranks_with_sparse_state_priority", func(t *testing.T) {
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			StatePriority:        []string{"Rework"},
			AvailableAt:          now,
			Limit:                32,
		}, 200, 200, 5000)
	})

	t.Run("tied_ranks_with_sparse_label_and_unblocker_priority", func(t *testing.T) {
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			LabelPriority:        []string{"urgent"},
			PrioritizeUnblockers: true,
			AvailableAt:          now,
			Limit:                32,
		}, 200, 200, 5000)
	})

	t.Run("state_priority_one_row_pagination", func(t *testing.T) {
		var seen []tracker.NativeWorkItemID
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var cursor claimstore.RankedShortlistCursor
			for range 3 {
				page, err := r.RankedCandidateShortlist(ctx, claimstore.RankedShortlistQuery{
					RunnerID:             "run_plan",
					TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
					ExcludeTargetProject: true,
					RankCutoffOnly:       true,
					StatePriority:        []string{"Todo"},
					AvailableAt:          now,
					After:                cursor,
					Limit:                1,
				})
				if err != nil {
					return err
				}
				if len(page.Items) != 1 {
					return fmt.Errorf("expected 1 item, got %d after %+v", len(page.Items), cursor)
				}
				seen = append(seen, page.Items[0].WorkItemID)
				cursor = page.Next
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if seen[0] == seen[1] || seen[1] == seen[2] || seen[0] == seen[2] {
			t.Fatalf("duplicate items across 1-row state-priority pages: %v", seen)
		}
	})

	t.Run("aged_item_wins_one_row_page_and_paginates", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `UPDATE issue_claim_facts SET dispatch_wait_since = $1 WHERE organization_id = $2 AND project_id = 'prj_plan_01' AND work_item_id = 'wi_prj_plan_01_49'`, now.Add(-96*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issues SET native_created_at = $1 WHERE organization_id = $2 AND project_id = 'prj_plan_01' AND native_id = 'wi_prj_plan_01_49'`, now.Add(-2*time.Minute), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET created_at = $1, dispatch_wait_since = $2 WHERE organization_id = $3 AND project_id = 'prj_plan_01' AND work_item_id = 'wi_prj_plan_01_49'`, now.Add(-2*time.Minute), now.Add(-96*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issue_claim_facts SET dispatch_wait_since = $1 WHERE organization_id = $2 AND project_id = 'prj_plan_01' AND work_item_id = 'wi_prj_plan_01_50'`, now.Add(-120*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issues SET native_created_at = $1 WHERE organization_id = $2 AND project_id = 'prj_plan_01' AND native_id = 'wi_prj_plan_01_50'`, now.Add(-1*time.Minute), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET created_at = $1, dispatch_wait_since = $2 WHERE organization_id = $3 AND project_id = 'prj_plan_01' AND work_item_id = 'wi_prj_plan_01_50'`, now.Add(-1*time.Minute), now.Add(-120*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE issue_claim_facts, issues`); err != nil {
			t.Fatal(err)
		}
		var page1, page2, page3 claimstore.RankedShortlistPage
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			baseQuery := claimstore.RankedShortlistQuery{
				RunnerID:             "run_plan",
				TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
				ExcludeTargetProject: true,
				RankCutoffOnly:       true,
				AvailableAt:          now,
				Limit:                1,
			}
			if page1, err = r.RankedCandidateShortlist(ctx, baseQuery); err != nil {
				return err
			}
			baseQuery.After = page1.Next
			if page2, err = r.RankedCandidateShortlist(ctx, baseQuery); err != nil {
				return err
			}
			baseQuery.After = page2.Next
			page3, err = r.RankedCandidateShortlist(ctx, baseQuery)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(page1.Items) != 1 || page1.Items[0].WorkItemID != "wi_prj_plan_01_49" {
			t.Fatalf("page1 = %+v, want capped-tier earlier-created wi_prj_plan_01_49 first", page1.Items)
		}
		if len(page2.Items) != 1 || page2.Items[0].WorkItemID != "wi_prj_plan_01_50" {
			t.Fatalf("page2 = %+v, want capped-tier later-created wi_prj_plan_01_50 second", page2.Items)
		}
		if len(page3.Items) != 1 || page3.Items[0].WorkItemID != "wi_prj_plan_01_1" {
			t.Fatalf("page3 = %+v, want fresh wi_prj_plan_01_1 third", page3.Items)
		}
	})

	t.Run("organization_board_watermark_bounded", func(t *testing.T) {
		var before, after int64
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			before, err = r.OrganizationBoardWatermark(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE projects SET content_settings_revision = 50 WHERE organization_id = $1 AND id = 'prj_plan_02'`, org); err != nil {
			t.Fatal(err)
		}
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			before, err = r.OrganizationBoardWatermark(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE projects SET scheduling_rank = 0 WHERE organization_id = $1 AND id = 'prj_plan_03'`, org); err != nil {
			t.Fatal(err)
		}
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			after, err = r.OrganizationBoardWatermark(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if after <= before {
			t.Fatalf("OrganizationBoardWatermark did not advance on lower-revision project edit: before=%d after=%d", before, after)
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(org)); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		var raw string
		if err := tx.QueryRow(ctx, `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) `+postgres.OrganizationBoardWatermarkSQL, string(org)).Scan(&raw); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		_ = tx.Rollback(ctx)
		var plans []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(raw), &plans); err != nil {
			t.Fatal(err)
		}
		var totalExamined float64
		var walk func(map[string]any)
		walk = func(node map[string]any) {
			if _, hasRel := node["Relation Name"]; hasRel {
				rows, _ := node["Actual Rows"].(float64)
				removed, _ := node["Rows Removed by Filter"].(float64)
				loops, _ := node["Actual Loops"].(float64)
				totalExamined += (rows + removed) * max(1, loops)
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
		if totalExamined > 5 {
			t.Fatalf("OrganizationBoardWatermarkSQL examined %.0f rows across 40 projects (max 5)\n%s", totalExamined, raw)
		}
		var beforeQueue, afterQueue int64
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			beforeQueue, err = r.OrganizationBoardWatermark(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET priority_override = 0 WHERE organization_id = $1 AND project_id = 'prj_plan_03' AND work_item_id = 'wi_prj_plan_03_1'`, org); err != nil {
			t.Fatal(err)
		}
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			afterQueue, err = r.OrganizationBoardWatermark(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if afterQueue <= beforeQueue {
			t.Fatalf("OrganizationBoardWatermark did not advance on queue priority promotion: before=%d after=%d", beforeQueue, afterQueue)
		}
		tx0, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx0.Exec(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(org)); err != nil {
			_ = tx0.Rollback(ctx)
			t.Fatal(err)
		}
		var lockedWatermark int64
		if err := tx0.QueryRow(ctx, `SELECT watermark FROM organization_claim_watermarks WHERE organization_id = $1 FOR UPDATE`, org).Scan(&lockedWatermark); err != nil {
			_ = tx0.Rollback(ctx)
			t.Fatal(err)
		}
		tx1, err := pool.Begin(ctx)
		if err != nil {
			_ = tx0.Rollback(ctx)
			t.Fatal(err)
		}
		if _, err := tx1.Exec(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(org)); err != nil {
			_ = tx0.Rollback(ctx)
			_ = tx1.Rollback(ctx)
			t.Fatal(err)
		}
		var tx1PID int32
		if err := tx1.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&tx1PID); err != nil {
			_ = tx0.Rollback(ctx)
			_ = tx1.Rollback(ctx)
			t.Fatal(err)
		}
		tx1Done := make(chan error, 1)
		tx1Joined := false
		defer func() {
			_ = tx0.Rollback(ctx)
			if !tx1Joined {
				<-tx1Done
			}
			_ = tx1.Rollback(ctx)
		}()
		go func() {
			_, err := tx1.Exec(ctx, `UPDATE projects SET scheduling_rank = 1 WHERE organization_id = $1 AND id = 'prj_plan_03'`, org)
			tx1Done <- err
		}()
		testenv.WaitUntil(t, ctx, func() error {
			select {
			case err := <-tx1Done:
				tx1Joined = true
				return fmt.Errorf("tx1 finished before blocking on watermark lock: %v", err)
			default:
			}
			var waitEventType string
			if err := admin.QueryRowContext(ctx, `SELECT coalesce(wait_event_type,'') FROM pg_stat_activity WHERE pid = $1`, tx1PID).Scan(&waitEventType); err != nil {
				return err
			}
			if waitEventType != "Lock" {
				return fmt.Errorf("tx1 wait_event_type = %q, want Lock", waitEventType)
			}
			return nil
		})
		if _, err := tx0.Exec(ctx, `UPDATE projects SET scheduling_rank = 1 WHERE organization_id = $1 AND id = 'prj_plan_04'`, org); err != nil {
			t.Fatal(err)
		}
		if err := tx0.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		var afterTx0 int64
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			afterTx0, err = r.OrganizationBoardWatermark(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		err = <-tx1Done
		tx1Joined = true
		if err != nil {
			t.Fatal(err)
		}
		if err := tx1.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		var afterTx1 int64
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			afterTx1, err = r.OrganizationBoardWatermark(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if afterTx1 <= afterTx0 {
			t.Fatalf("concurrent commit did not advance watermark: afterTx0=%d afterTx1=%d", afterTx0, afterTx1)
		}
	})

	t.Run("deep_cursor_state_priority_bounded", func(t *testing.T) {
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			StatePriority:        []string{"Todo"},
			AvailableAt:          now,
			After: claimstore.RankedShortlistCursor{
				ProjectRank:   1,
				PreferredRank: 1,
				LaneRank:      3,
				Priority:      3,
				Created:       now,
				StateRank:     1,
				Rank:          "000040",
				ProjectID:     "prj_plan_38",
				WorkItemID:    "wi_prj_plan_38_40",
			},
			Limit: 1,
		}, 200, 200, 5000)
	})

	t.Run("positive_sparse_labels_bounded", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `INSERT INTO issue_labels(organization_id,project_id,work_item_id,label)
			SELECT $1,'prj_plan_'||lpad(p::text,2,'0'),'wi_prj_plan_'||lpad(p::text,2,'0')||'_'||n,'urgent'
			FROM generate_series(1,39) p, generate_series(1,2) n`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE issue_labels`); err != nil {
			t.Fatal(err)
		}
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			LabelPriority:        []string{"urgent"},
			AvailableAt:          now,
			Limit:                32,
		}, 200, 200, 5000)
	})

	t.Run("populated_aged_queue_bounded", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `UPDATE issue_claim_facts SET dispatch_wait_since = $1 WHERE organization_id = $2`, now.Add(-96*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET dispatch_wait_since = $1 WHERE organization_id = $2`, now.Add(-96*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE issue_claim_facts, queue_entries`); err != nil {
			t.Fatal(err)
		}
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			AvailableAt:          now,
			Limit:                32,
		}, 200, 200, 5000)
	})

	t.Run("state_and_creation_page_size_invariance", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `INSERT INTO project_workflow_states(organization_id,project_id,name,board_rank,dispatchable,terminal)
			VALUES($1,'prj_plan_01','Ready',1,true,false),($1,'prj_plan_01','Selected',2,true,false)`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issues SET workflow_state_name='Ready',native_created_at=$2 WHERE organization_id=$1 AND project_id='prj_plan_01' AND native_id='wi_prj_plan_01_10'`, org, now.Add(-10*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET state='Ready',priority_override=2 WHERE organization_id=$1 AND project_id='prj_plan_01' AND work_item_id='wi_prj_plan_01_10'`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issues SET workflow_state_name='Selected' WHERE organization_id=$1 AND project_id='prj_plan_01' AND native_id='wi_prj_plan_01_20'`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET state='Selected',priority_override=0 WHERE organization_id=$1 AND project_id='prj_plan_01' AND work_item_id='wi_prj_plan_01_20'`, org); err != nil {
			t.Fatal(err)
		}
		var page1, page50 claimstore.RankedShortlistPage
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			q := claimstore.RankedShortlistQuery{
				RunnerID:             "run_plan",
				TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
				ExcludeTargetProject: true,
				RankCutoffOnly:       true,
				StatePriority:        []string{"Ready", "Selected", "Todo"},
				AvailableAt:          now,
				Limit:                1,
			}
			if page1, err = r.RankedCandidateShortlist(ctx, q); err != nil {
				return err
			}
			q.Limit = 50
			page50, err = r.RankedCandidateShortlist(ctx, q)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(page1.Items) != 1 || len(page50.Items) == 0 || page1.Items[0].WorkItemID != page50.Items[0].WorkItemID {
			t.Fatalf("page-size invariance broken: limit=1 got %+v, limit=50[0] got %+v", page1.Items, page50.Items[:min(1, len(page50.Items))])
		}
	})

	t.Run("mixed_age_tier_bounded", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `UPDATE projects SET scheduling_rank = 1 WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issue_claim_facts SET dispatch_wait_since = $1 WHERE organization_id = $2`, now.Add(-96*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET dispatch_wait_since = $1 WHERE organization_id = $2`, now.Add(-96*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issue_claim_facts SET dispatch_wait_since = $1 WHERE organization_id = $2 AND project_id = 'prj_plan_39' AND work_item_id = 'wi_prj_plan_39_200'`, now.Add(-30*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET dispatch_wait_since = $1 WHERE organization_id = $2 AND project_id = 'prj_plan_39' AND work_item_id = 'wi_prj_plan_39_200'`, now.Add(-30*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE projects, issue_claim_facts, queue_entries, issues`); err != nil {
			t.Fatal(err)
		}
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			AvailableAt:          now,
			Limit:                32,
		}, 200, 200, 5000)
	})

	t.Run("all_younger_tier_aged_bounded", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `UPDATE projects SET scheduling_rank = 1 WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issue_claim_facts SET dispatch_wait_since = $1 WHERE organization_id = $2`, now.Add(-30*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET dispatch_wait_since = $1 WHERE organization_id = $2`, now.Add(-30*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE issue_claim_facts, queue_entries`); err != nil {
			t.Fatal(err)
		}
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			AvailableAt:          now,
			Limit:                32,
		}, 200, 200, 5000)
	})

	t.Run("late_clustered_age_tier_bounded", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `UPDATE projects SET scheduling_rank = 1 WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO project_workflow_states(organization_id,project_id,name,board_rank,dispatchable,terminal)
			SELECT $1,'prj_plan_01','Ready',1,true,false
			WHERE NOT EXISTS (SELECT 1 FROM project_workflow_states WHERE organization_id=$1 AND project_id='prj_plan_01' AND name='Ready')`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET state = 'Todo', priority_override = 2, created_at = $2, updated_at = $2 WHERE organization_id = $1`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issues SET workflow_state_name = 'Todo', native_created_at = $2 WHERE organization_id = $1`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issue_claim_facts f SET dispatch_wait_since = CASE WHEN i.number BETWEEN 101 AND 200 THEN $1::timestamptz ELSE $2::timestamptz END FROM issues i
			WHERE f.organization_id = $3 AND i.organization_id = f.organization_id AND i.project_id = f.project_id AND i.native_id = f.work_item_id`, now.Add(-30*time.Hour), now.Add(-18*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries q SET dispatch_wait_since = CASE WHEN i.number BETWEEN 101 AND 200 THEN $1::timestamptz ELSE $2::timestamptz END FROM issues i
			WHERE q.organization_id = $3 AND i.organization_id = q.organization_id AND i.project_id = q.project_id AND i.native_id = q.work_item_id`, now.Add(-30*time.Hour), now.Add(-18*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE issue_claim_facts, queue_entries`); err != nil {
			t.Fatal(err)
		}
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			AvailableAt:          now,
			Limit:                32,
		}, 200, 200, 5000)
		if _, err := admin.ExecContext(ctx, `UPDATE issues SET workflow_state_name = 'Ready' WHERE organization_id = $1 AND project_id = 'prj_plan_01' AND native_id IN ('wi_prj_plan_01_1','wi_prj_plan_01_200')`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET state = 'Ready' WHERE organization_id = $1 AND project_id = 'prj_plan_01' AND work_item_id IN ('wi_prj_plan_01_1','wi_prj_plan_01_200')`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `ANALYZE queue_entries`); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, _ = admin.ExecContext(ctx, `UPDATE issues SET workflow_state_name = 'Todo' WHERE organization_id = $1 AND project_id = 'prj_plan_01' AND native_id IN ('wi_prj_plan_01_1','wi_prj_plan_01_200')`, org)
			_, _ = admin.ExecContext(ctx, `UPDATE queue_entries SET state = 'Todo' WHERE organization_id = $1 AND project_id = 'prj_plan_01' AND work_item_id IN ('wi_prj_plan_01_1','wi_prj_plan_01_200')`, org)
		}()
		ageStateQuery := claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			StatePriority:        []string{"Ready"},
			AvailableAt:          now,
			Limit:                1,
		}
		runPlanCheck(t, ageStateQuery, 200, 200, 5000)
		var ageStatePage claimstore.RankedShortlistPage
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			ageStatePage, err = r.RankedCandidateShortlist(ctx, ageStateQuery)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(ageStatePage.Items) != 1 || ageStatePage.Items[0].WorkItemID != "wi_prj_plan_01_200" {
			t.Fatalf("aged+state winner = %+v, want wi_prj_plan_01_200", ageStatePage.Items)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issues SET workflow_state_name = 'Todo' WHERE organization_id = $1 AND project_id = 'prj_plan_01' AND native_id IN ('wi_prj_plan_01_1','wi_prj_plan_01_200')`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET state = 'Todo' WHERE organization_id = $1 AND project_id = 'prj_plan_01' AND work_item_id IN ('wi_prj_plan_01_1','wi_prj_plan_01_200')`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issue_labels(organization_id,project_id,work_item_id,label) VALUES($1,'prj_plan_01','wi_prj_plan_01_1','aged_urgent'),($1,'prj_plan_01','wi_prj_plan_01_200','aged_urgent') ON CONFLICT DO NOTHING`, org); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, _ = admin.ExecContext(ctx, `DELETE FROM issue_labels WHERE organization_id = $1 AND label = 'aged_urgent'`, org)
		}()
		var agedLabelPage claimstore.RankedShortlistPage
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			agedLabelPage, err = r.RankedCandidateShortlist(ctx, claimstore.RankedShortlistQuery{
				RunnerID:             "run_plan",
				TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
				ExcludeTargetProject: true,
				RankCutoffOnly:       true,
				LabelPriority:        []string{"aged_urgent"},
				AvailableAt:          now,
				Limit:                1,
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(agedLabelPage.Items) != 1 || agedLabelPage.Items[0].WorkItemID != "wi_prj_plan_01_200" {
			t.Fatalf("aged+label winner = %+v, want wi_prj_plan_01_200", agedLabelPage.Items)
		}
		cutoff := now.Add(30 * time.Minute)
		if _, err := admin.ExecContext(ctx, `UPDATE issue_claim_facts f SET dispatch_wait_since = CASE WHEN i.number BETWEEN 101 AND 200 THEN $1::timestamptz ELSE $2::timestamptz END FROM issues i
			WHERE f.organization_id = $3 AND i.organization_id = f.organization_id AND i.project_id = f.project_id AND i.native_id = f.work_item_id`, cutoff.Add(-24*time.Hour-15*time.Minute), cutoff.Add(-23*time.Hour-45*time.Minute), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries q SET dispatch_wait_since = CASE WHEN i.number BETWEEN 101 AND 200 THEN $1::timestamptz ELSE $2::timestamptz END FROM issues i
			WHERE q.organization_id = $3 AND i.organization_id = q.organization_id AND i.project_id = q.project_id AND i.native_id = q.work_item_id`, cutoff.Add(-24*time.Hour-15*time.Minute), cutoff.Add(-23*time.Hour-45*time.Minute), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE issue_claim_facts, queue_entries`); err != nil {
			t.Fatal(err)
		}
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			AvailableAt:          cutoff,
			Limit:                32,
		}, 200, 200, 5000)
		if _, err := admin.ExecContext(ctx, `UPDATE issue_claim_facts f SET dispatch_wait_since = CASE WHEN i.number BETWEEN 101 AND 200 THEN $1::timestamptz ELSE $2::timestamptz END FROM issues i
			WHERE f.organization_id = $3 AND i.organization_id = f.organization_id AND i.project_id = f.project_id AND i.native_id = f.work_item_id`, now.Add(-78*time.Hour), now.Add(-18*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries q SET dispatch_wait_since = CASE WHEN i.number BETWEEN 101 AND 200 THEN $1::timestamptz ELSE $2::timestamptz END FROM issues i
			WHERE q.organization_id = $3 AND i.organization_id = q.organization_id AND i.project_id = q.project_id AND i.native_id = q.work_item_id`, now.Add(-78*time.Hour), now.Add(-18*time.Hour), org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE issue_claim_facts, queue_entries`); err != nil {
			t.Fatal(err)
		}
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			AvailableAt:          now,
			Limit:                32,
		}, 200, 200, 5000)
	})

	t.Run("cutover_aged_item_selected_ahead_of_unaged", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `UPDATE projects SET scheduling_rank = CASE WHEN id='prj_plan_01' THEN 1 ELSE 2 END WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET state = 'Todo', priority_override = 2, created_at = $2, updated_at = $2, dispatch_wait_since = NULL WHERE organization_id = $1`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issues SET workflow_state_name = 'Todo', native_created_at = $2 WHERE organization_id = $1`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issue_claim_facts SET dispatch_wait_since = NULL WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		waitAt := now.Add(-30 * time.Hour)
		if err := repo.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			facts, err := w.WorkItemFacts(ctx, "prj_plan_01", "wi_prj_plan_01_101")
			if err != nil {
				return err
			}
			facts.DispatchWaitSince = &waitAt
			if err := w.PutWorkItemFacts(ctx, facts); err != nil {
				return err
			}
			entry, err := w.QueueEntry(ctx, "prj_plan_01", "wi_prj_plan_01_101", "prj_plan_01")
			if err != nil {
				return err
			}
			entry.DispatchWaitSince = &waitAt
			return w.PutQueueEntry(ctx, entry)
		}); err != nil {
			t.Fatal(err)
		}
		var page claimstore.RankedShortlistPage
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			page, err = r.RankedCandidateShortlist(ctx, claimstore.RankedShortlistQuery{
				RunnerID:             "run_plan",
				TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
				ExcludeTargetProject: true,
				RankCutoffOnly:       true,
				AvailableAt:          now,
				Limit:                1,
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 1 || page.Items[0].WorkItemID != "wi_prj_plan_01_101" {
			t.Fatalf("aged cutover winner = %+v, want wi_prj_plan_01_101", page.Items)
		}
	})

	t.Run("dense_label_priority_bounded", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `UPDATE projects SET scheduling_rank = 1 WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issue_claim_facts SET dispatch_wait_since = NULL WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET dispatch_wait_since = NULL WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issue_labels(organization_id,project_id,work_item_id,label)
			SELECT organization_id,project_id,native_id,'common_urgent' FROM issues WHERE organization_id = $1 AND archived = false
			ON CONFLICT DO NOTHING`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE issue_labels, issue_claim_facts, queue_entries`); err != nil {
			t.Fatal(err)
		}
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			LabelPriority:        []string{"common_urgent"},
			AvailableAt:          now,
			Limit:                32,
		}, 200, 200, 5000)
	})

	t.Run("late_clustered_label_priority_bounded", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `UPDATE projects SET scheduling_rank = 1 WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issue_claim_facts SET dispatch_wait_since = NULL WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET dispatch_wait_since = NULL WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issue_labels(organization_id,project_id,work_item_id,label)
			SELECT organization_id,project_id,native_id,'late_urgent' FROM issues WHERE organization_id = $1 AND archived = false AND number BETWEEN 198 AND 200
			ON CONFLICT DO NOTHING`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE issue_labels`); err != nil {
			t.Fatal(err)
		}
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			LabelPriority:        []string{"late_urgent"},
			AvailableAt:          now,
			Limit:                32,
		}, 200, 200, 5000)
	})

	t.Run("dense_unblocker_priority_bounded", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `UPDATE projects SET scheduling_rank = 1 WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET state = 'Todo', priority_override = 2, created_at = $2, updated_at = $2, dispatch_wait_since = NULL WHERE organization_id = $1`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issues SET workflow_state_name = 'Todo', native_created_at = $2 WHERE organization_id = $1`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issue_claim_facts SET dispatch_wait_since = NULL WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,workflow_state_name,archived,native_created_at)
			SELECT $1,'wi_'||p.id||'_dep',p.id,5000,'Dependent','Todo',false,$2 FROM projects p WHERE p.organization_id=$1
			ON CONFLICT DO NOTHING`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,workflow_state_name,archived,native_created_at)
			VALUES($1,'wi_prj_plan_01_dep2','prj_plan_01',5001,'Dependent 2','Todo',false,$2)
			ON CONFLICT DO NOTHING`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,workflow_state_name,archived,native_created_at)
			SELECT $1,'wi_'||p.id||'_arch_dep_'||n,p.id,5002+n,'Archived Dependent','Todo',true,$2
			FROM projects p, generate_series(1,2) n WHERE p.organization_id=$1
			ON CONFLICT DO NOTHING`, org, now); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, _ = admin.ExecContext(ctx, `DELETE FROM issue_dependencies WHERE organization_id = $1`, org)
			_, _ = admin.ExecContext(ctx, `DELETE FROM issues WHERE organization_id = $1 AND number IN (5000, 5001, 5003, 5004)`, org)
		}()
		if _, err := admin.ExecContext(ctx, `INSERT INTO issue_dependencies(organization_id,dependent_project_id,dependent_issue_id,blocker_project_id,blocker_issue_id)
			SELECT b.organization_id,dep.project_id,dep.id,b.project_id,b.id
			FROM issues b
			JOIN issues dep ON dep.organization_id=b.organization_id AND dep.project_id=b.project_id AND dep.number=5000
			WHERE b.organization_id=$1 AND b.archived=false AND b.number BETWEEN 1 AND 200
			ON CONFLICT DO NOTHING`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issue_dependencies(organization_id,dependent_project_id,dependent_issue_id,blocker_project_id,blocker_issue_id)
			SELECT b.organization_id,dep.project_id,dep.id,b.project_id,b.id
			FROM issues b
			JOIN issues dep ON dep.organization_id=b.organization_id AND dep.project_id=b.project_id AND dep.number IN (5003,5004)
			WHERE b.organization_id=$1 AND b.archived=false AND b.number BETWEEN 1 AND 100
			ON CONFLICT DO NOTHING`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issue_dependencies(organization_id,dependent_project_id,dependent_issue_id,blocker_project_id,blocker_issue_id)
			SELECT $1,'prj_plan_01',dep.id,'prj_plan_01',b.id
			FROM issues b
			JOIN issues dep ON dep.organization_id=$1 AND dep.project_id='prj_plan_01' AND dep.number=5001
			WHERE b.organization_id=$1 AND b.project_id='prj_plan_01' AND b.native_id='wi_prj_plan_01_200'
			ON CONFLICT DO NOTHING`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE issue_dependencies, issues, queue_entries, issue_claim_facts`); err != nil {
			t.Fatal(err)
		}
		q := claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			PrioritizeUnblockers: true,
			AvailableAt:          now,
			Limit:                32,
		}
		var page claimstore.RankedShortlistPage
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			page, err = r.RankedCandidateShortlist(ctx, q)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(page.Items) == 0 || page.Items[0].WorkItemID != "wi_prj_plan_01_200" || page.Items[0].Unblockers != 2 {
			t.Fatalf("dense unblocker winner = %+v, want wi_prj_plan_01_200 with 2 live dependents", page.Items[:min(1, len(page.Items))])
		}
	})

	t.Run("late_clustered_unblocker_priority_bounded", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `UPDATE projects SET scheduling_rank = 1 WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issue_claim_facts SET dispatch_wait_since = NULL WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET dispatch_wait_since = NULL WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,workflow_state_name,archived,native_created_at)
			SELECT $1,'wi_'||p.id||'_dep_late',p.id,5002,'Dependent Late','Todo',false,$2 FROM projects p WHERE p.organization_id=$1
			ON CONFLICT DO NOTHING`, org, now); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, _ = admin.ExecContext(ctx, `DELETE FROM issue_dependencies WHERE organization_id = $1`, org)
			_, _ = admin.ExecContext(ctx, `DELETE FROM issues WHERE organization_id = $1 AND number = 5002`, org)
		}()
		if _, err := admin.ExecContext(ctx, `INSERT INTO issue_dependencies(organization_id,dependent_project_id,dependent_issue_id,blocker_project_id,blocker_issue_id)
			SELECT b.organization_id,dep.project_id,dep.id,b.project_id,b.id
			FROM issues b
			JOIN issues dep ON dep.organization_id=b.organization_id AND dep.project_id=b.project_id AND dep.number=5002
			WHERE b.organization_id=$1 AND b.archived=false AND b.number BETWEEN 199 AND 200
			ON CONFLICT DO NOTHING`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE issue_dependencies, issues, queue_entries, issue_claim_facts`); err != nil {
			t.Fatal(err)
		}
		runPlanCheck(t, claimstore.RankedShortlistQuery{
			RunnerID:             "run_plan",
			TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
			ExcludeTargetProject: true,
			RankCutoffOnly:       true,
			PrioritizeUnblockers: true,
			AvailableAt:          now,
			Limit:                32,
		}, 200, 200, 5000)
	})

	t.Run("preferred_to_unlisted_state_suffix_pagination", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `INSERT INTO project_workflow_states(organization_id,project_id,name,board_rank,dispatchable,terminal)
			SELECT $1,'prj_plan_01','Ready',1,true,false
			WHERE NOT EXISTS (SELECT 1 FROM project_workflow_states WHERE organization_id=$1 AND project_id='prj_plan_01' AND name='Ready')`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issue_claim_facts SET dispatch_wait_since = NULL WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET state='Todo',priority_override=2,created_at=$2,updated_at=$2 WHERE organization_id=$1 AND project_id='prj_plan_01'`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issues SET workflow_state_name='Todo',native_created_at=$2 WHERE organization_id=$1 AND project_id='prj_plan_01'`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issues SET workflow_state_name='Ready' WHERE organization_id=$1 AND project_id='prj_plan_01' AND native_id IN ('wi_prj_plan_01_25','wi_prj_plan_01_40')`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET state='Ready' WHERE organization_id=$1 AND project_id='prj_plan_01' AND work_item_id IN ('wi_prj_plan_01_25','wi_prj_plan_01_40')`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE projects SET scheduling_rank = CASE WHEN id='prj_plan_01' THEN 1 ELSE 2 END WHERE organization_id=$1`, org); err != nil {
			t.Fatal(err)
		}
		var wide claimstore.RankedShortlistPage
		var mixed []tracker.NativeWorkItemID
		var oneByOne []tracker.NativeWorkItemID
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			q := claimstore.RankedShortlistQuery{
				RunnerID:             "run_plan",
				TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
				ExcludeTargetProject: true,
				RankCutoffOnly:       true,
				StatePriority:        []string{"Ready"},
				AvailableAt:          now,
				Limit:                5,
			}
			if wide, err = r.RankedCandidateShortlist(ctx, q); err != nil {
				return err
			}
			qMixed := q
			qMixed.Limit = 1
			firstPage, err := r.RankedCandidateShortlist(ctx, qMixed)
			if err != nil {
				return err
			}
			for _, item := range firstPage.Items {
				mixed = append(mixed, item.WorkItemID)
			}
			qMixed.Limit = 4
			qMixed.After = firstPage.Next
			secondPage, err := r.RankedCandidateShortlist(ctx, qMixed)
			if err != nil {
				return err
			}
			for _, item := range secondPage.Items {
				mixed = append(mixed, item.WorkItemID)
			}
			q.Limit = 1
			for range 5 {
				p, err := r.RankedCandidateShortlist(ctx, q)
				if err != nil {
					return err
				}
				if len(p.Items) != 1 {
					return fmt.Errorf("expected 1 item, got %d after %+v", len(p.Items), q.After)
				}
				oneByOne = append(oneByOne, p.Items[0].WorkItemID)
				q.After = p.Next
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(wide.Items) != 5 || wide.Items[0].WorkItemID != "wi_prj_plan_01_25" || wide.Items[1].WorkItemID != "wi_prj_plan_01_40" || wide.Items[2].WorkItemID != "wi_prj_plan_01_1" {
			t.Fatalf("wide page = %+v, want [25, 40, 1, 2, 3]", wide.Items)
		}
		if len(mixed) != 5 {
			t.Fatalf("mixed 1+4 pagination got %d items: %v", len(mixed), mixed)
		}
		for i := range 5 {
			if mixed[i] != wide.Items[i].WorkItemID {
				t.Fatalf("mixed 1+4 pagination[%d] = %s, want %s (all=%v)", i, mixed[i], wide.Items[i].WorkItemID, mixed)
			}
			if oneByOne[i] != wide.Items[i].WorkItemID {
				t.Fatalf("1-row pagination[%d] = %s, want %s (all=%v)", i, oneByOne[i], wide.Items[i].WorkItemID, oneByOne)
			}
		}
		later := now.Add(time.Hour)
		if _, err := admin.ExecContext(ctx, `UPDATE issues SET native_created_at=$2 WHERE organization_id=$1 AND project_id='prj_plan_01' AND native_id='wi_prj_plan_01_40'`, org, later); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET created_at=$2,updated_at=$2 WHERE organization_id=$1 AND project_id='prj_plan_01' AND work_item_id='wi_prj_plan_01_40'`, org, later); err != nil {
			t.Fatal(err)
		}
		var wideUnequal claimstore.RankedShortlistPage
		var oneByOneUnequal []tracker.NativeWorkItemID
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			q := claimstore.RankedShortlistQuery{
				RunnerID:             "run_plan",
				TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
				ExcludeTargetProject: true,
				RankCutoffOnly:       true,
				StatePriority:        []string{"Ready"},
				AvailableAt:          now,
				Limit:                5,
			}
			if wideUnequal, err = r.RankedCandidateShortlist(ctx, q); err != nil {
				return err
			}
			q.Limit = 1
			for range 5 {
				p, err := r.RankedCandidateShortlist(ctx, q)
				if err != nil {
					return err
				}
				if len(p.Items) != 1 {
					return fmt.Errorf("expected 1 item (unequal created_at), got %d after %+v", len(p.Items), q.After)
				}
				oneByOneUnequal = append(oneByOneUnequal, p.Items[0].WorkItemID)
				q.After = p.Next
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(wideUnequal.Items) != 5 || wideUnequal.Items[0].WorkItemID != "wi_prj_plan_01_25" || wideUnequal.Items[1].WorkItemID != "wi_prj_plan_01_1" || wideUnequal.Items[2].WorkItemID != "wi_prj_plan_01_2" {
			t.Fatalf("unequal created_at wide page = %+v, want [25, 1, 2, 3, 4]", wideUnequal.Items)
		}
		for i := range 5 {
			if oneByOneUnequal[i] != wideUnequal.Items[i].WorkItemID {
				t.Fatalf("unequal created_at 1-row pagination[%d] = %s, want %s (all=%v)", i, oneByOneUnequal[i], wideUnequal.Items[i].WorkItemID, oneByOneUnequal)
			}
		}
	})

	t.Run("label_priority_past_128_archived_matches", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,native_id,project_id,number,title,workflow_state_name,archived,native_created_at)
			SELECT $1,'wi_arch_'||n,'prj_plan_01',1000+n,'Archived','Todo',true,$2 FROM generate_series(1,150) n`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issue_claim_facts(organization_id,project_id,work_item_id,author_login,repository,assignees)
			SELECT $1,'prj_plan_01','wi_arch_'||n,'','',ARRAY[]::text[] FROM generate_series(1,150) n`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO queue_entries(organization_id,project_id,work_item_id,scope,state,rank,priority_override,created_at,updated_at)
			SELECT $1,'prj_plan_01','wi_arch_'||n,'prj_plan_01','Todo',lpad((1000+n)::text,6,'0'),2,$2,$2 FROM generate_series(1,150) n`, org, now); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issue_labels(organization_id,project_id,work_item_id,label)
			SELECT $1,'prj_plan_01','wi_arch_'||n,'deep_label' FROM generate_series(1,150) n`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO issue_labels(organization_id,project_id,work_item_id,label)
			VALUES($1,'prj_plan_01','wi_prj_plan_01_190','deep_label')`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE issues SET workflow_state_name='Todo' WHERE organization_id=$1 AND project_id='prj_plan_01'`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `UPDATE queue_entries SET state='Todo' WHERE organization_id=$1 AND project_id='prj_plan_01'`, org); err != nil {
			t.Fatal(err)
		}
		var page1, page50 claimstore.RankedShortlistPage
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			q := claimstore.RankedShortlistQuery{
				RunnerID:             "run_plan",
				TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
				ExcludeTargetProject: true,
				RankCutoffOnly:       true,
				LabelPriority:        []string{"deep_label"},
				AvailableAt:          now,
				Limit:                1,
			}
			if page1, err = r.RankedCandidateShortlist(ctx, q); err != nil {
				return err
			}
			q.Limit = 50
			page50, err = r.RankedCandidateShortlist(ctx, q)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(page1.Items) != 1 || page1.Items[0].WorkItemID != "wi_prj_plan_01_190" || len(page50.Items) == 0 || page50.Items[0].WorkItemID != "wi_prj_plan_01_190" {
			t.Fatalf("deep label match missed: limit=1 got %+v, limit=50[0] got %+v", page1.Items, page50.Items[:min(1, len(page50.Items))])
		}
	})

	t.Run("blocker_priority_past_128_archived_matches", func(t *testing.T) {
		if _, err := admin.ExecContext(ctx, `INSERT INTO issue_dependencies(organization_id,dependent_project_id,dependent_issue_id,blocker_project_id,blocker_issue_id)
			SELECT $1,'prj_plan_01',dep.id,'prj_plan_01',blk.id
			FROM issues blk
			JOIN issues dep ON dep.organization_id=$1 AND dep.project_id='prj_plan_01' AND dep.native_id='wi_prj_plan_01_1'
			WHERE blk.organization_id=$1 AND blk.project_id='prj_plan_01' AND (blk.native_id LIKE 'wi_arch_%' OR blk.native_id='wi_prj_plan_01_195')
			ON CONFLICT DO NOTHING`, org); err != nil {
			t.Fatal(err)
		}
		var page1, page50 claimstore.RankedShortlistPage
		if err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			q := claimstore.RankedShortlistQuery{
				RunnerID:             "run_plan",
				TargetCandidate:      &claimstore.Candidate{ProjectID: "prj_plan_40", LaneRank: 3, Priority: 3, CreatedAt: now, WorkItemID: "wi_prj_plan_40_1"},
				ExcludeTargetProject: true,
				RankCutoffOnly:       true,
				PrioritizeUnblockers: true,
				AvailableAt:          now,
				Limit:                1,
			}
			if page1, err = r.RankedCandidateShortlist(ctx, q); err != nil {
				return err
			}
			q.Limit = 50
			page50, err = r.RankedCandidateShortlist(ctx, q)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(page1.Items) != 1 || page1.Items[0].WorkItemID != "wi_prj_plan_01_195" || len(page50.Items) == 0 || page50.Items[0].WorkItemID != "wi_prj_plan_01_195" {
			t.Fatalf("deep blocker match missed: limit=1 got %+v, limit=50[0] got %+v", page1.Items, page50.Items[:min(1, len(page50.Items))])
		}
	})
}
