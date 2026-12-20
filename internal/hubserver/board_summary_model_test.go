package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/internal/hubdeps"
	"github.com/digitaldrywood/detent/internal/hubserver/searchstore"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestBoardSummaryProjectionReplaysAndExpiresWindowsPerTenant(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 6, 18, 0, 0, 0, time.UTC)
	details := &memoryRunDetails{}
	service := newPostgresNativeService(t, Config{RunDetails: details, Clock: func() time.Time { return now }})
	repository := service.config.TenantRepository
	projects := map[tracker.OrganizationID]tracker.ProjectID{}
	candidates := map[tracker.OrganizationID][]viewstore.BoardCandidate{}
	for _, org := range []tracker.OrganizationID{"org_first", "org_first_second"} {
		fixture := newNativeFixture(t, service, org, "Example summary")
		projects[org] = fixture.project.ID
		if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
			project, err := w.ProjectRecord(t.Context(), fixture.project.ID)
			if err != nil {
				return err
			}
			project.States = append(project.States, tracker.NativeState{Name: "Cancelled", Terminal: true}, tracker.NativeState{Name: "Backlog"})
			_, err = w.UpdateProjectRecord(t.Context(), project)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for index, state := range []string{"Todo", "Done", "Cancelled"} {
			id := tracker.NativeWorkItemID(fmt.Sprintf("wi_summary_%d", index))
			issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: fixture.project.ID, WorkItemID: id, Number: index + 1, Revision: 1, Profile: "native"}, Title: "Example " + state, Body: "Example body", State: state, Terminal: state != "Todo", Actor: tracker.Actor{Kind: "human", PrincipalID: "owner"}, CreatedAt: now.Add(-4 * time.Hour), UpdatedAt: now}
			issue.Type = "change_request"
			if state == "Todo" {
				issue.Type, issue.Labels, issue.Assignees, issue.Priority = "bug", []string{"selected"}, []string{"selected"}, new(1)
			}
			if state == "Done" {
				issue.ClosedAt = new(now.Add(-30 * time.Minute))
			}
			if state == "Cancelled" {
				issue.ClosedAt = new(now.Add(-45 * time.Minute))
			}
			raw, err := json.Marshal(issue)
			if err != nil {
				t.Fatal(err)
			}
			version, err := eventstore.NewContent(details).PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{OrganizationID: org, ProjectID: fixture.project.ID, WorkItemID: id, RecordID: string(id), Revision: 1}, raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
				if _, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: org, ProjectID: fixture.project.ID, NativeID: id, Number: int64(index + 1), Title: issue.Title, WorkflowStateName: &issue.State, ActorKind: &issue.Actor.Kind, ActorPrincipalID: &issue.Actor.PrincipalID}); err != nil {
					return err
				}
				_, err := w.CreateCollaborationVersion(t.Context(), version)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if state == "Done" {
				productivitySeedLanding(t.Context(), t, repository, eventstore.NewContent(details), org, fixture.project.ID, id, now.Add(-30*time.Minute))
			}
			candidate := viewstore.BoardCandidate{ProjectID: fixture.project.ID, WorkItemID: id}
			candidates[org] = append(candidates[org], candidate)
			if err := service.refreshBoardRecord(t.Context(), org, candidate, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	read := func(org tracker.OrganizationID) map[string]viewstore.BoardSummaryRecord {
		t.Helper()
		details.beforeRead = func(context.Context) error { return errors.New("counts request accessed an object") }
		defer func() { details.beforeRead = nil }()
		result := map[string]viewstore.BoardSummaryRecord{}
		if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
			model, ok := r.(interface {
				BoardSummaryModel(context.Context, viewstore.BoardSelection) ([]viewstore.BoardSummaryRecord, error)
			})
			if !ok {
				return errors.New("missing typed summary reader")
			}
			rows, err := model.BoardSummaryModel(t.Context(), viewstore.BoardSelection{ProjectID: projects[org], WindowAsOf: &now, Archived: new(false), ExcludeWorkspace: true})
			for _, row := range rows {
				key := row.State
				if row.Kind == "total" {
					key = "*"
				} else if row.Kind != "lane" {
					key = "@" + row.Kind
				}
				result[key] = row
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	initial := map[tracker.OrganizationID]map[string]viewstore.BoardSummaryRecord{}
	for _, org := range []tracker.OrganizationID{"org_first", "org_first_second"} {
		rows := read(org)
		initial[org] = rows
		for state, total := range map[string]int64{"*": 3, "@open": 1, "@closed": 2, "Todo": 1, "Done": 1, "Cancelled": 1} {
			if rows[state].Total != total || rows[state].Running != 0 {
				t.Errorf("%s/%s count=%+v, want total=%d running=0", org, state, rows[state], total)
			}
		}
		all, done, cancelled := rows["*"], rows["Done"], rows["Cancelled"]
		scope := hubscope.NativeScope{Organization: org, Project: projects[org], Credential: hubapi.APICredential{ID: "test_hub_admin", Hash: apikey.HashToken(testHubAdminToken), Scope: hubapi.APIScopeAdmin}}
		legacy, err := service.readBoardRecordsFor(t.Context(), scope, url.Values{"include": {"board"}, "open": {"true"}, "state": {"Todo"}, "limit": {"200"}, "completed_window": {"24h"}}, true)
		if err != nil {
			t.Fatal(err)
		}
		if legacy.Work == nil || legacy.Work.Completed != 1 || legacy.Work.Cancelled != 1 || len(legacy.Work.Lanes) != 3 || len(legacy.Work.ShippedWindows) != 3 || legacy.Work.ShippedWindows[0].Shipped != 1 || legacy.Work.ShippedWindows[0].Cancelled != 1 {
			t.Errorf("%s legacy windows=%+v", org, legacy.Work)
		}

		for _, test := range []struct {
			name  string
			state savedWorkState
			want  tracker.NativeWorkItemID
		}{
			{"label", savedWorkState{Label: []string{"selected"}}, "wi_summary_0"},
			{"type", savedWorkState{Type: []string{"bug"}}, "wi_summary_0"},
			{"assignee", savedWorkState{Assignee: []string{"selected"}}, "wi_summary_0"},
			{"priority", savedWorkState{Priority: []string{"1"}}, "wi_summary_0"},
			{"created_by", savedWorkState{CreatedBy: "owner"}, "wi_summary_0"},
			{"completed_from", savedWorkState{CompletedFrom: now.Add(-30 * time.Minute).Format(time.RFC3339Nano)}, "wi_summary_1"},
			{"completed_to", savedWorkState{CompletedTo: now.Add(-30 * time.Minute).Format(time.RFC3339Nano)}, "wi_summary_2"},
			{"completed_range", savedWorkState{CompletedFrom: now.Add(-30 * time.Minute).Format(time.RFC3339Nano), CompletedTo: now.Format(time.RFC3339Nano)}, "wi_summary_1"},
			{"label_no_match", savedWorkState{Label: []string{"missing"}}, ""},
			{"type_no_match", savedWorkState{Type: []string{"change_request"}}, ""},
			{"assignee_no_match", savedWorkState{Assignee: []string{"missing"}}, ""},
			{"priority_no_match", savedWorkState{Priority: []string{"3"}}, ""},
			{"created_by_no_match", savedWorkState{CreatedBy: "other"}, ""},
			{"completed_range_no_match", savedWorkState{CompletedFrom: now.Add(-2 * time.Hour).Format(time.RFC3339Nano), CompletedTo: now.Add(-time.Hour).Format(time.RFC3339Nano)}, ""},
		} {
			t.Run(string(org)+"/legacy/"+test.name, func(t *testing.T) {
				state := test.state
				params := url.Values{"include": {"board"}, "state": {"Todo"}, "type": state.Type, "label": state.Label, "assignee": state.Assignee, "priority": state.Priority}
				if state.CreatedBy != "" {
					params.Set("created_by", state.CreatedBy)
				}
				if state.CompletedFrom != "" || state.CompletedTo != "" {
					params.Del("state")
					params.Set("open", "false")
					params.Set("completed_from", state.CompletedFrom)
					params.Set("completed_to", state.CompletedTo)
				}
				wantCount := 0
				if test.want != "" {
					wantCount = 1
				}
				page, err := service.readBoardRecordsFor(t.Context(), scope, params, true)
				if err != nil {
					t.Fatal(err)
				}
				if page.Total != -1 || page.Work != nil || len(page.Cards) != wantCount {
					t.Errorf("filtered page total=%d work=%+v cards=%d want=%d", page.Total, page.Work, len(page.Cards), wantCount)
				}
			})
		}

		if all.Shipped1h != 1 || all.Shipped24h != 1 || all.Shipped7d != 1 || all.Done1h != 1 || all.Done24h != 1 || all.Done7d != 1 || all.Cancelled1h != 1 || all.Cancelled24h != 1 || all.Cancelled7d != 1 {
			t.Errorf("%s summary windows=%+v", org, all)
		}
		if done.Shipped1h != 1 || done.Shipped24h != 1 || done.Done1h != 1 || done.Done24h != 1 || cancelled.Cancelled1h != 1 || cancelled.Cancelled24h != 1 {
			t.Errorf("%s lane windows done=%+v cancelled=%+v", org, done, cancelled)
		}
		if !all.ProjectedAt.Equal(now) || all.Sequence == 0 {
			t.Errorf("%s missing checkpoint: %+v", org, all)
		}
		for _, candidate := range candidates[org] {
			if err := service.refreshBoardRecord(t.Context(), org, candidate, now); err != nil {
				t.Fatal(err)
			}
		}
		if replay := read(org); !reflect.DeepEqual(replay, rows) {
			t.Errorf("%s replay changed counts or sequence: before=%+v after=%+v", org, rows, replay)
		}
		if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
			model := r.(interface {
				BoardSummaryModel(context.Context, viewstore.BoardSelection) ([]viewstore.BoardSummaryRecord, error)
			})
			_, err := model.BoardSummaryModel(t.Context(), viewstore.BoardSelection{ProjectID: projects[org], Types: []string{"bug"}})
			if !errors.Is(err, corestore.ErrInvalidPage) {
				t.Errorf("unsupported exact count filter error=%v", err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name               string
		age                time.Duration
		shipped, cancelled [3]int
	}{
		{"inclusive cancelled one-hour boundary", 15 * time.Minute, [3]int{1, 1, 1}, [3]int{1, 1, 1}},
		{"inclusive one-hour boundary", 30 * time.Minute, [3]int{1, 1, 1}, [3]int{0, 1, 1}},
		{"after one hour", 30*time.Minute + time.Microsecond, [3]int{0, 1, 1}, [3]int{0, 1, 1}},
		{"after 24 hours", 24 * time.Hour, [3]int{0, 0, 1}, [3]int{0, 0, 1}},
		{"after seven days", 7 * 24 * time.Hour, [3]int{}, [3]int{}},
	} {
		for org, project := range projects {
			t.Run(string(org)+"/"+test.name, func(t *testing.T) {
				now = initial[org]["*"].ProjectedAt.Add(test.age)
				credential := hubapi.APICredential{ID: "test_hub_admin", Hash: apikey.HashToken(testHubAdminToken), Scope: hubapi.APIScopeAdmin}
				scope := hubscope.NativeScope{Organization: org, Project: project, Credential: credential}
				params := url.Values{"include": {"board"}, "open": {"true"}, "state": {"Todo"}, "completed_window": {"1h"}}
				legacy, err := service.readBoardRecordsFor(t.Context(), scope, params, true)
				if err != nil {
					t.Fatal(err)
				}
				request, err := parseWorkBoardRequest(boardViewParams(t, savedWorkState{View: "board", CompletedWindow: "1h"}, []tracker.ProjectID{project}))
				if err != nil {
					t.Fatal(err)
				}
				scope.Project = ""
				view, err := readWorkBoardScope(t.Context(), service, scope, request)
				if err != nil {
					t.Fatal(err)
				}
				for name, work := range map[string]*tracker.NativeWorkSummary{"legacy": legacy.Work, "board": testBoardWork(view)} {
					want := []tracker.NativeShippedWindow{
						{Window: "1h", Shipped: test.shipped[0], Done: test.shipped[0], Cancelled: test.cancelled[0]},
						{Window: "24h", Shipped: test.shipped[1], Done: test.shipped[1], Cancelled: test.cancelled[1]},
						{Window: "7d", Shipped: test.shipped[2], Done: test.shipped[2], Cancelled: test.cancelled[2]},
					}
					if work == nil || !reflect.DeepEqual(work.ShippedWindows, want) || work.Completed != test.shipped[0] || work.Done != test.shipped[0] || work.Cancelled != test.cancelled[0] || !work.AsOf.Equal(initial[org]["*"].ProjectedAt) {
						t.Errorf("%s summary=%+v, want windows=%+v", name, work, want)
					}
				}
			})
		}
	}
}

func TestBoardCountsFenceOwnershipUntilProjection(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 6, 18, 0, 0, 0, time.UTC)
	service := newPostgresNativeService(t, Config{RunDetails: &memoryRunDetails{}, Clock: func() time.Time { return now }})
	repository := service.config.TenantRepository
	for _, org := range []tracker.OrganizationID{"org_first", "org_first_second"} {
		t.Run(string(org), func(t *testing.T) {
			fixture := newNativeFixture(t, service, org, "Example counts")
			credential, _, err := service.authenticateTenantAPIHash(t.Context(), org, apikey.HashToken(fixture.token), "", "")
			if err != nil {
				t.Fatal(err)
			}
			credential.HostedRole, credential.HostedPrincipal = "reporter", "owner"
			scope := hubscope.NativeScope{Organization: org, Project: fixture.project.ID, Credential: credential}
			issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: fixture.project.ID, WorkItemID: "wi_counts", Number: 1, Revision: 1, Profile: "native"}, Title: "Example", State: "Done", Terminal: true, Actor: tracker.Actor{Kind: "human", PrincipalID: "owner"}, CreatedAt: now, UpdatedAt: now, ClosedAt: new(now)}
			publish := func(create bool) {
				t.Helper()
				payload, err := viewstore.NewContent(service.RunDetailStore()).PrepareBoard(t.Context(), tracker.NativeBoardCard{Issue: issue})
				if err != nil {
					t.Fatal(err)
				}
				err = repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
					var item corestore.WorkItem
					var err error
					if create {
						item, err = w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: org, ProjectID: fixture.project.ID, NativeID: issue.WorkItemID, Number: 1, Title: issue.Title, WorkflowStateName: new(issue.State), ActorKind: new("human"), ActorPrincipalID: new(issue.Actor.PrincipalID)})
					} else {
						item, err = w.WorkItem(t.Context(), fixture.project.ID, issue.WorkItemID)
					}
					if err != nil {
						return err
					}
					project, err := w.Project(t.Context(), fixture.project.ID)
					if err != nil {
						return err
					}
					issue.Revision = tracker.Revision(item.Revision)
					row := viewstore.BoardRecord{OrganizationID: org, ProjectID: fixture.project.ID, WorkItemID: issue.WorkItemID, SourceRevision: item.Revision, SourceEventSequence: item.EventSequence, SourceProjectRevision: project.ContentSettingsRevision, Position: viewstore.BoardPosition{State: issue.State, Identifier: "example#1"}, ActorPrincipalID: issue.Actor.PrincipalID, Terminal: true, Running: true, ClosedAt: issue.ClosedAt, ReporterRelations: &viewstore.BoardReporterRelations{}, Payload: payload, PageIssue: &issue, ListIssue: &issue, ListBytes: 1000, ProjectedAt: now, CreatedAt: now, UpdatedAt: now}
					return w.ReplaceBoardItem(t.Context(), viewstore.BoardUpdate{ProjectID: fixture.project.ID, WorkItemID: issue.WorkItemID, ExpectedRevision: item.Revision, ExpectedEventSequence: item.EventSequence, ExpectedProjectRevision: project.ContentSettingsRevision, Current: &row})
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			read := func(owner string, pending bool, total int64) {
				t.Helper()
				err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
					model := r.(interface {
						BoardSummaryModel(context.Context, viewstore.BoardSelection) ([]viewstore.BoardSummaryRecord, error)
					})
					rows, err := model.BoardSummaryModel(t.Context(), viewstore.BoardSelection{ProjectID: fixture.project.ID, Reporter: true, ReporterPrincipalID: owner, WindowAsOf: &now, Archived: new(false), ExcludeWorkspace: true})
					if pending {
						if !errors.Is(err, searchstore.ErrIndexPending) || len(rows) != 0 {
							t.Errorf("%s stale counts=%+v error=%v", owner, rows, err)
						}
						return nil
					}
					if err != nil {
						return err
					}
					var got int64
					for _, row := range rows {
						if row.Kind == "total" {
							got = row.Total
							if row.Running != 0 || row.Done1h != total || row.Shipped1h != 0 {
								t.Errorf("summary facts=%+v", row)
							}
						}
					}
					if got != total {
						t.Errorf("%s total=%d want %d", owner, got, total)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			httpRead := func(want int) {
				t.Helper()
				recorder := httptest.NewRecorder()
				c := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/board/counts", nil), recorder)
				c.Set("native_scope", scope)
				if err := service.boardModelCounts(c); err != nil {
					t.Fatal(err)
				}
				if recorder.Code != want {
					t.Errorf("HTTP counts status=%d want=%d body=%s", recorder.Code, want, recorder.Body.String())
				}
			}
			publish(true)
			sub := &dashboardSubscription{initial: true, sequence: 1, params: map[string][]string{}, frames: make(chan dashboardFrame, 1), done: make(chan struct{})}
			delivery := &dashboardDelivery{config: hubdeps.DashboardDelivery{PageSize: 10}}
			if _, err := service.dashboardBoardRecordPage(t.Context(), delivery, sub, scope); err != nil {
				t.Fatal(err)
			}
			select {
			case frame := <-sub.frames:
				var body map[string]json.RawMessage
				if err := json.Unmarshal([]byte(frame.data), &body); err != nil {
					t.Fatal(err)
				}
				if string(body["counts_independent"]) != "true" {
					t.Errorf("live frame does not preserve independently loaded counts: %s", frame.data)
				}
			default:
				t.Fatal("missing initial board frame")
			}
			read("owner", false, 1)
			httpRead(http.StatusOK)
			if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
				item, err := w.WorkItem(t.Context(), fixture.project.ID, issue.WorkItemID)
				if err != nil {
					return err
				}
				item.ActorPrincipalID = new("other")
				_, err = w.UpdateWorkItem(t.Context(), item)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			read("owner", true, 0)
			read("other", true, 0)
			pending := httptest.NewRecorder()
			pendingContext := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/board/counts", nil), pending)
			pendingContext.Set("native_scope", scope)
			if err := service.boardModelCounts(pendingContext); err != nil {
				t.Fatal(err)
			}
			if body := pending.Body.String(); pending.Code != http.StatusOK || !strings.Contains(body, `"projection_pending":true`) || !strings.Contains(body, `"rows":[]`) {
				t.Errorf("pending counts status=%d body=%s", pending.Code, body)
			}
			issue.Actor.PrincipalID = "other"
			publish(false)
			read("owner", false, 0)
			read("other", false, 1)
			if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
				return w.DeleteAccessTokenGrant(t.Context(), credential.ID, fixture.project.ID)
			}); err != nil {
				t.Fatal(err)
			}
			httpRead(http.StatusNotFound)
		})
	}
}

func TestBoardShippedCountsVerifiedLandingsAndTenantIsolation(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 6, 18, 0, 0, 0, time.UTC)
	details := &memoryRunDetails{}
	service := newPostgresNativeService(t, Config{RunDetails: details, Clock: func() time.Time { return now }})
	repository := service.config.TenantRepository
	content := eventstore.NewContent(details)

	orgA := tracker.OrganizationID("org_first")
	orgB := tracker.OrganizationID("org_first_second")
	fixA1 := newNativeFixture(t, service, orgA, "Alpha one")
	fixA2 := newNativeFixture(t, service, orgA, "Alpha two")
	fixB1 := newNativeFixture(t, service, orgB, "Beta one")

	seedDone := func(org tracker.OrganizationID, project tracker.ProjectID, id tracker.NativeWorkItemID, number int, closedAt time.Time, landed bool) {
		t.Helper()
		issue := tracker.NativeIssue{
			NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: project, WorkItemID: id, Number: number, Revision: 1, Profile: "native"},
			Title:           string(id),
			Body:            "Example body",
			State:           "Done",
			Terminal:        true,
			Actor:           tracker.Actor{Kind: "human", PrincipalID: "owner"},
			CreatedAt:       now.Add(-96 * time.Hour),
			UpdatedAt:       now,
			ClosedAt:        &closedAt,
		}
		raw, err := json.Marshal(issue)
		if err != nil {
			t.Fatal(err)
		}
		version, err := content.PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{OrganizationID: org, ProjectID: project, WorkItemID: id, RecordID: string(id), Revision: 1}, raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
			if _, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: org, ProjectID: project, NativeID: id, Number: int64(number), Title: issue.Title, WorkflowStateName: &issue.State, ActorKind: &issue.Actor.Kind, ActorPrincipalID: &issue.Actor.PrincipalID}); err != nil {
				return err
			}
			_, err := w.CreateCollaborationVersion(t.Context(), version)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if landed {
			productivitySeedLanding(t.Context(), t, repository, content, org, project, id, closedAt)
		}
		if err := service.refreshBoardRecord(t.Context(), org, viewstore.BoardCandidate{ProjectID: project, WorkItemID: id}, now); err != nil {
			t.Fatal(err)
		}
	}

	seedDone(orgA, fixA1.project.ID, "wi_a1_manual_1h", 1, now.Add(-15*time.Minute), false)
	seedDone(orgA, fixA1.project.ID, "wi_a1_manual_24h", 2, now.Add(-6*time.Hour), false)
	seedDone(orgA, fixA1.project.ID, "wi_a1_landed_1h", 3, now.Add(-20*time.Minute), true)
	seedDone(orgA, fixA1.project.ID, "wi_a1_landed_7d", 4, now.Add(-48*time.Hour), true)
	seedDone(orgA, fixA2.project.ID, "wi_a2_manual_1h", 1, now.Add(-10*time.Minute), false)
	seedDone(orgB, fixB1.project.ID, "wi_b1_manual_1h", 1, now.Add(-10*time.Minute), false)
	seedDone(orgB, fixB1.project.ID, "wi_b1_manual_24h", 2, now.Add(-3*time.Hour), false)

	check := func(org tracker.OrganizationID, project tracker.ProjectID, wantShipped, wantDone [3]int) {
		t.Helper()
		var summary viewstore.BoardSummaryRecord
		if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
			model := r.(interface {
				BoardSummaryModel(context.Context, viewstore.BoardSelection) ([]viewstore.BoardSummaryRecord, error)
			})
			rows, err := model.BoardSummaryModel(t.Context(), viewstore.BoardSelection{ProjectID: project, WindowAsOf: &now, Archived: new(false), ExcludeWorkspace: true})
			if err != nil {
				return err
			}
			for _, row := range rows {
				if row.Kind == "total" {
					summary = row
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		gotShipped := [3]int{int(summary.Shipped1h), int(summary.Shipped24h), int(summary.Shipped7d)}
		gotDone := [3]int{int(summary.Done1h), int(summary.Done24h), int(summary.Done7d)}
		if gotShipped != wantShipped || gotDone != wantDone {
			t.Fatalf("%s/%s summary shipped=%v done=%v, want shipped=%v done=%v", org, project, gotShipped, gotDone, wantShipped, wantDone)
		}
		credential := hubapi.APICredential{ID: "test_hub_admin", Hash: apikey.HashToken(testHubAdminToken), Scope: hubapi.APIScopeAdmin}
		scope := hubscope.NativeScope{Organization: org, Credential: credential}
		request, err := parseWorkBoardRequest(boardViewParams(t, savedWorkState{View: "board", CompletedWindow: "24h"}, []tracker.ProjectID{project}))
		if err != nil {
			t.Fatal(err)
		}
		view, err := readWorkBoardScope(t.Context(), service, scope, request)
		if err != nil {
			t.Fatal(err)
		}
		work := testBoardWork(view)
		wantWindows := []tracker.NativeShippedWindow{
			{Window: "1h", Shipped: wantShipped[0], Done: wantDone[0]},
			{Window: "24h", Shipped: wantShipped[1], Done: wantDone[1]},
			{Window: "7d", Shipped: wantShipped[2], Done: wantDone[2]},
		}
		if work == nil || !reflect.DeepEqual(work.ShippedWindows, wantWindows) || work.Completed != wantShipped[1] || work.Done != wantDone[1] {
			t.Fatalf("%s/%s work_board=%+v, want windows=%+v", org, project, work, wantWindows)
		}
	}

	check(orgA, fixA1.project.ID, [3]int{1, 1, 2}, [3]int{2, 3, 4})
	check(orgA, fixA2.project.ID, [3]int{0, 0, 0}, [3]int{1, 1, 1})
	check(orgB, fixB1.project.ID, [3]int{0, 0, 0}, [3]int{1, 2, 2})
}
