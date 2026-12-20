package searchrecords_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/boardviewsql"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestBoardViewReturnsTenantLinksInOrder(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	content := viewstore.NewContent(pgstoretest.NewHistoryObjects())
	now := time.Date(2026, 11, 18, 6, 0, 0, 0, time.UTC)
	const cards = 40
	const links = cards * (cards - 1)
	title := strings.Repeat("Linked example issue ", 4)
	id := func(index int) tracker.NativeWorkItemID {
		return tracker.NativeWorkItemID(fmt.Sprintf("wi_linked_%03d", index))
	}
	url := func(org tracker.OrganizationID, index int) string {
		return fmt.Sprintf("/%s/example/issues/%d", org, index+1)
	}
	for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
		pgstoretest.SeedTenantAccess(t, repository, org)
		if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
			if _, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: org, ID: "prj_example", Name: "Example", Profile: "native"}, States: []tracker.NativeState{{Name: "Todo", Dispatchable: true}, {Name: "Done", Terminal: true}}}); err != nil {
				return err
			}
			for index := range cards {
				if _, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: org, ProjectID: "prj_example", NativeID: id(index), Number: int64(index + 1), Title: title, ActorKind: new("human"), ActorPrincipalID: new("first"), WorkflowStateName: new("Todo")}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for index := range cards {
			related := make([]tracker.NativeDependency, 0, cards-1)
			for other := range cards {
				if other != index {
					related = append(related, tracker.NativeDependency{ID: id(other), ProjectID: "prj_example", Number: other + 1, Title: title, State: "Todo", Dispatchable: true, Identifier: fmt.Sprintf("Example#%d", other+1), WebURL: url(org, other)})
				}
			}
			issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: "prj_example", WorkItemID: id(index), Number: index + 1, Revision: 1}, Title: title, State: "Todo", Actor: tracker.Actor{Kind: "human", PrincipalID: "first"}, Related: related, DependencyReady: true, CreatedAt: now, UpdatedAt: now, LastActivityAt: now}
			payload, err := content.PrepareBoard(t.Context(), tracker.NativeBoardCard{Issue: issue})
			if err != nil {
				t.Fatal(err)
			}
			record := viewstore.BoardRecord{OrganizationID: org, ProjectID: "prj_example", WorkItemID: id(index), SourceRevision: 1, Position: viewstore.BoardPosition{Lane: 1, State: "Todo", Activity: &now, Identifier: fmt.Sprintf("Example#%d", index+1)}, Dispatchable: true, ActorPrincipalID: "first", CreatedAt: now, UpdatedAt: now, Payload: payload,
				PageIssue: &issue, ListIssue: &issue, ListBytes: 1024, ProjectedAt: now, ReporterRelations: &viewstore.BoardReporterRelations{Related: related, DependencyReady: true}, Display: viewstore.BoardDisplay{Ready: true, Exact: true, Title: title, Number: index + 1, Actor: issue.Actor}}
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				return w.ReplaceBoardItem(t.Context(), viewstore.BoardUpdate{ProjectID: "prj_example", WorkItemID: id(index), ExpectedRevision: 1, Current: &record})
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
		for _, read := range []struct {
			name      string
			selection viewstore.BoardViewSelection
		}{
			{name: "another member", selection: viewstore.BoardViewSelection{PrincipalID: "second", UserID: "second", CredentialID: "second"}},
			{name: "reporter", selection: viewstore.BoardViewSelection{Reporter: "first", PrincipalID: "first", UserID: "first", CredentialID: "first"}},
		} {
			t.Run(string(org)+"/"+read.name, func(t *testing.T) {
				selection := read.selection
				selection.Projects, selection.Allowed, selection.ClosedPage, selection.LanePreset = []tracker.ProjectID{"prj_example"}, []tracker.ProjectID{"prj_example"}, 1, viewstore.LanesOpen
				var rows viewstore.BoardViewRows
				if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
					model, ok := r.(interface {
						BoardView(context.Context, viewstore.BoardViewSelection) (viewstore.BoardViewRows, error)
					})
					if !ok {
						t.Fatal("tenant reader has no board view")
					}
					var err error
					rows, err = model.BoardView(t.Context(), selection)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				counts := map[string]int{}
				seen := map[string]bool{}
				for _, row := range rows.Rows {
					counts[row.Kind]++
					if row.Kind == "link" {
						seen[fmt.Sprintf("%s>%s#%d@%s", *row.ID, *row.Text[1], *row.Int[1], *row.Text[5])] = true
					}
				}
				if counts["card"] != cards || counts["link"] != links || counts["reason"] != cards {
					t.Fatalf("board read cards=%d links=%d reasons=%d, want %d, %d and %d", counts["card"], counts["link"], counts["reason"], cards, links, cards)
				}
				for index := range cards {
					ordinal := 0
					for other := range cards {
						if other == index {
							continue
						}
						ordinal++
						if link := fmt.Sprintf("%s>%s#%d@%s", id(index), id(other), ordinal, url(org, other)); !seen[link] {
							t.Fatalf("board read is missing link %s", link)
						}
					}
				}
			})
		}
	}
}

func TestBoardCompletionCountsOnlyRecentClosures(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	admin := pgstoretest.Template.Database(t)
	pgstoretest.SeedCore(t, admin)
	asOf := time.Date(2026, 11, 19, 20, 0, 0, 0, time.UTC)
	_, err := admin.ExecContext(ctx, `INSERT INTO native_board_items(
 organization_id,project_id,work_item_id,source_revision,source_event_sequence,source_project_revision,
 state,archived,terminal,running,dispatchable,lane_rank,priority_rank,activity_missing,identifier,closed_at,
 execution_fence,actor_principal_id,issue_type,verification_state,created_at,updated_at,payload_object_key,
 payload_sha256,payload_bytes,payload_content_bytes,page_ready,list_ready)
SELECT p.organization_id,p.id,p.id||'_'||n,1,1,1,
 CASE WHEN n%2=0 THEN 'Cancelled' ELSE 'Done' END,false,true,false,false,1,1,true,p.id||'_'||n,
 CASE n
  WHEN 1 THEN $1::timestamptz-interval '5 minutes'
  WHEN 2 THEN $1::timestamptz-interval '1 hour'
  WHEN 3 THEN $1::timestamptz-interval '6 hours'
  WHEN 4 THEN $1::timestamptz-interval '24 hours'
  WHEN 5 THEN $1::timestamptz-interval '168 hours'
  WHEN 6 THEN $1::timestamptz+interval '1 microsecond'
  WHEN 7 THEN NULL
  ELSE $1::timestamptz-n*interval '7 days'
 END,
 0,'example','change_request','',$1,$1,'example','example',1,1,true,true
FROM projects p CROSS JOIN generate_series(1,8) n
WHERE p.organization_id IN ('org_first','org_second') AND p.id IN ('prj_shared','prj_other')`, asOf)
	if err != nil {
		t.Fatal(err)
	}

	query := `SELECT shipped_1h,shipped_24h,shipped_7d,done_1h,done_24h,done_7d,cancelled_1h,cancelled_24h,cancelled_7d
FROM (` + boardviewsql.CompletionCountsSQL("$2", "$3", "$4", "$5") + `) windows
WHERE kind='total' AND archive_scope='all'`
	pool := pgstoretest.RolePool(t, admin, "detent_runtime_v2", "NOSUPERUSER NOBYPASSRLS")
	runtime := pgstoretest.RuntimeFor(t, pool, pool)
	tx := pgstoretest.TenantTx(t, runtime, pool, "org_first")
	var got [9]int
	if err := tx.QueryRow(ctx, query, "org_first", "prj_shared", "", true, asOf).Scan(&got[0], &got[1], &got[2], &got[3], &got[4], &got[5], &got[6], &got[7], &got[8]); err != nil {
		t.Fatal(err)
	}
	if want := [9]int{0, 0, 0, 1, 2, 3, 1, 2, 2}; got != want {
		t.Errorf("shipped, done and cancelled windows = %v, want %v", got, want)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err := admin.ExecContext(ctx, `INSERT INTO native_board_items (
 organization_id,project_id,work_item_id,source_revision,source_event_sequence,source_project_revision,
 state,archived,terminal,running,dispatchable,lane_rank,priority_rank,activity_missing,identifier,closed_at,
 execution_fence,actor_principal_id,issue_type,verification_state,created_at,updated_at,
 payload_object_key,payload_sha256,payload_bytes,payload_content_bytes,page_ready,list_ready,page_labels
)
SELECT 'org_first','prj_shared','wi_ws_'||n,1,1,1,
 'Done',false,true,false,false,1,1,false,'EX-WS-'||n,$1::timestamptz-interval '10 minutes',
 0,'example','change_request','',$1,$1,'example','example',1,1,true,true,
 CASE WHEN n=1 THEN ARRAY['detent:workspace']::text[] ELSE ARRAY['normal']::text[] END
FROM generate_series(1,2) n`, asOf); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO native_board_items (
 organization_id,project_id,work_item_id,source_revision,source_event_sequence,source_project_revision,
 state,archived,terminal,running,dispatchable,lane_rank,priority_rank,activity_missing,identifier,closed_at,
 execution_fence,actor_principal_id,issue_type,verification_state,created_at,updated_at,
 payload_object_key,payload_sha256,payload_bytes,payload_content_bytes,page_ready,list_ready
)
SELECT 'org_first','prj_shared','wi_bulk_'||n,1,1,1,
 'Todo',false,false,false,true,1,1,false,'EX-BK-'||n,NULL,
 0,'example','change_request','',$1,$1,'example','example',1,1,true,true
FROM generate_series(1,400) n`, asOf); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE native_board_items`); err != nil {
		t.Fatal(err)
	}

	boardQuery := `SELECT shipped_1h,shipped_24h,shipped_7d,done_1h,done_24h,done_7d,cancelled_1h,cancelled_24h,cancelled_7d
FROM (` + boardviewsql.CompletionCountsSQL("$2", "$3", "true", "$4") + `) windows
WHERE kind='total' AND archive_scope='all'`
	tx2 := pgstoretest.TenantTx(t, runtime, pool, "org_first")
	if err := tx2.QueryRow(ctx, boardQuery, "org_first", "prj_shared", "", asOf).Scan(&got[0], &got[1], &got[2], &got[3], &got[4], &got[5], &got[6], &got[7], &got[8]); err != nil {
		t.Fatal(err)
	}
	if want := [9]int{0, 0, 0, 2, 3, 4, 1, 2, 2}; got != want {
		t.Errorf("board completion windows (excluding workspace) = %v, want %v", got, want)
	}
	for _, audience := range []string{"", "example"} {
		var plan string
		if err := tx2.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+boardQuery, "org_first", "prj_shared", audience, asOf).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		var plans []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(plan), &plans); err != nil {
			t.Fatal(err)
		}
		foundIndexOnly := false
		var walk func(map[string]any)
		walk = func(node map[string]any) {
			if node["Node Type"] == "Index Only Scan" && node["Index Name"] == "native_board_items_completion_window_idx" {
				foundIndexOnly = true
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
		if !foundIndexOnly {
			t.Fatalf("audience=%q: expected Index Only Scan on native_board_items_completion_window_idx:\n%s", audience, plan)
		}
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
