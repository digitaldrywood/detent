package board_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/issueorigin"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestBoardSearchFallbackScopesResults(t *testing.T) {
	t.Parallel()
	const size = 2
	for _, org := range []tracker.OrganizationID{hubfixture.Primary, hubfixture.Secondary} {
		t.Run(string(org), func(t *testing.T) {
			details := newGuardedDetails()
			h := openHostedForOrg(t, org, details)
			otherOrg := hubfixture.Secondary
			if org == hubfixture.Secondary {
				otherOrg = hubfixture.Primary
			}
			fixture := hubfixture.NewNative(t, h.Hub, org, "Example search")
			otherFixture := hubfixture.NewNative(t, h.Hub, otherOrg, "Example search")
			operator := h.User(t, "operator", "admin", "operator@example.test", "", "")
			h.Grant(t, operator, fixture.Project.ID, true, false)
			reporter := h.User(t, "reporter", "reporter", "reporter@example.test", "", "")
			h.Grant(t, reporter, fixture.Project.ID, false, false)
			owner := memberPrincipalID(t, h, reporter)
			now := h.Now().UTC().Truncate(time.Microsecond)
			seedOrg := func(targetOrg tracker.OrganizationID, projectID tracker.ProjectID, ownerPrincipal string) {
				t.Helper()
				for seeded := 1; seeded <= size; seeded++ {
					id := tracker.NativeWorkItemID(fmt.Sprintf("wi_search_%04d", seeded))
					issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: targetOrg, ProjectID: projectID, WorkItemID: id, Number: seeded, Revision: 1}, Title: "Release audit credential", State: "Todo", Actor: tracker.Actor{Kind: "human", PrincipalID: ownerPrincipal}, CreatedAt: now, UpdatedAt: now}
					payload, err := viewstore.NewContent(details).PrepareBoard(t.Context(), tracker.NativeBoardCard{Issue: issue})
					if err != nil {
						t.Fatal(err)
					}
					if err := h.Repository.WriteTenant(t.Context(), targetOrg, corestore.Background, func(w tenantstore.Writer) error {
						principal := ownerPrincipal
						if seeded == 1 {
							principal = "another-owner"
						}
						item, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: targetOrg, ProjectID: projectID, NativeID: id, Number: int64(seeded), Title: issue.Title, WorkflowStateName: new("Todo"), ActorKind: new("human"), ActorPrincipalID: &principal})
						if err != nil {
							return err
						}
						row := viewstore.BoardRecord{OrganizationID: targetOrg, ProjectID: projectID, WorkItemID: id, SourceRevision: item.Revision, Position: viewstore.BoardPosition{State: "Todo", Identifier: fmt.Sprintf("%s#%04d", projectID, seeded)}, CreatedAt: now, UpdatedAt: now, Payload: payload, ActorPrincipalID: ownerPrincipal, PageIssue: &issue, ListIssue: &issue, ListBytes: 1024, ProjectedAt: now, ReporterRelations: &viewstore.BoardReporterRelations{}, Display: viewstore.BoardDisplay{Ready: true, Exact: true, Title: issue.Title, Number: seeded, Actor: issue.Actor}}
						return w.ReplaceBoardItem(t.Context(), viewstore.BoardUpdate{ProjectID: projectID, WorkItemID: id, ExpectedRevision: item.Revision, Current: &row})
					}); err != nil {
						t.Fatal(err)
					}
					searchable := issue
					searchable.Body = issueorigin.Stamp("Resume", issueorigin.Origin{Kind: "worker", Fingerprint: "example-key"})
					if seeded == 1 {
						searchable.Actor.PrincipalID = "another-owner"
					}
					if err := h.Repository.WriteTenant(t.Context(), targetOrg, corestore.Background, func(w tenantstore.Writer) error {
						return publishItemPage(t.Context(), h.Admin, w, searchable)
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			seedOrg(org, fixture.Project.ID, owner)
			seedOrg(otherOrg, otherFixture.Project.ID, "other-tenant-owner")
			details.setBeforeRead(func(context.Context) error { return errors.New("search page read an object") })
			for _, role := range []string{"operator", "reporter"} {
				for _, include := range []string{"summary", "board", "work"} {
					for _, filter := range []struct {
						name, key, value string
						match            bool
					}{{"query", "q", "resume", true}, {"no query match", "q", "absentuniqueterm", false}, {"fingerprint", "fingerprint", "example-key", true}, {"no fingerprint match", "fingerprint", "absent-key", false}} {
						key := role + "/" + include + "/" + filter.name
						t.Run(key, func(t *testing.T) {
							params := url.Values{"include": {include}, "limit": {"200"}, filter.key: {filter.value}}
							var response *httptest.ResponseRecorder
							if role == "reporter" {
								response = h.Request(t, reporter, http.MethodGet, fixture.Base+"/work-items?"+params.Encode(), nil)
							} else {
								response = h.Request(t, operator, http.MethodGet, fixture.Base+"/work-items?"+params.Encode(), nil)
							}
							hubfixture.RequireStatus(t, response, http.StatusOK)
							var page tracker.NativeIssuePage
							hubfixture.Decode(t, response, &page)
							want := 0
							if filter.match {
								want = size
								if filter.key == "fingerprint" {
									want--
								}
								if role == "reporter" {
									want--
								}
							}
							if len(page.Items) != want {
								t.Fatalf("items=%d want=%d", len(page.Items), want)
							}
							items := slices.Clone(page.Items)
							if include == "work" {
								if page.Work == nil || len(page.Work.Items) != want {
									t.Fatalf("work page=%+v want=%d", page.Work, want)
								}
								items = append(items, page.Work.Items...)
							}
							for _, item := range items {
								if item.OrganizationID != org || item.ProjectID != fixture.Project.ID || role == "reporter" && item.WorkItemID == "wi_search_0001" {
									t.Fatalf("search leaked unauthorized item: %+v", item)
								}
								if filter.key == "q" && !strings.Contains(strings.ToLower(item.Snippet), "credential") {
									t.Fatalf("search snippet=%q", item.Snippet)
								}
							}
						})
					}
				}
			}
		})
	}
}

func TestBoardRequestPreservesPageContract(t *testing.T) {
	t.Parallel()
	const size = 11
	for _, org := range []tracker.OrganizationID{hubfixture.Primary, hubfixture.Secondary} {
		t.Run(string(org), func(t *testing.T) {
			details := newGuardedDetails()
			h := openHostedForOrg(t, org, details)
			fixture := hubfixture.NewNative(t, h.Hub, org, "Example")
			operator := h.User(t, "operator", "admin", "operator@example.test", "", "")
			h.Grant(t, operator, fixture.Project.ID, true, false)
			reporter := h.User(t, "reporter", "reporter", "reporter@example.test", "", "")
			h.Grant(t, reporter, fixture.Project.ID, false, false)
			owner := memberPrincipalID(t, h, reporter)
			now := h.Now().UTC().Truncate(time.Microsecond)
			for seeded := 1; seeded <= size; seeded++ {
				id := tracker.NativeWorkItemID(fmt.Sprintf("wi_example_%04d", seeded))
				card := tracker.NativeBoardCard{Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: fixture.Project.ID, WorkItemID: id, Number: seeded, Revision: 1}, Title: "Example", State: "Todo", Actor: tracker.Actor{Kind: "human", PrincipalID: owner}, CreatedAt: now, UpdatedAt: now}}
				payload, err := viewstore.NewContent(details).PrepareBoard(t.Context(), card)
				if err != nil {
					t.Fatal(err)
				}
				err = h.Repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
					item, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: org, ProjectID: fixture.Project.ID, NativeID: id, Number: int64(seeded), Title: "Example", WorkflowStateName: new("Todo"), ActorKind: new("human"), ActorPrincipalID: new(owner)})
					if err != nil {
						return err
					}
					row := viewstore.BoardRecord{OrganizationID: org, ProjectID: fixture.Project.ID, WorkItemID: id, SourceRevision: item.Revision, Position: viewstore.BoardPosition{State: "Todo", Identifier: fmt.Sprintf("%s#%04d", fixture.Project.ID, seeded)}, Dispatchable: true, CreatedAt: now, UpdatedAt: now, Payload: payload, ActorPrincipalID: owner, PageIssue: &card.Issue, ListIssue: &card.Issue, ListBytes: 1024, ProjectedAt: now, ReporterRelations: &viewstore.BoardReporterRelations{DependencyReady: true}, Display: viewstore.BoardDisplay{Ready: true, Exact: true, Title: "Example", Number: seeded, Actor: tracker.Actor{Kind: "human"}}}
					return w.ReplaceBoardItem(t.Context(), viewstore.BoardUpdate{ProjectID: fixture.Project.ID, WorkItemID: id, ExpectedRevision: item.Revision, Current: &row})
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			for _, limit := range []int{1, 10, 200} {
				for _, include := range []string{"board", "work", "summary", ""} {
					t.Run(fmt.Sprintf("%d/%d/%s", size, limit, include), func(t *testing.T) {
						details.setBeforeRead(func(context.Context) error { return errors.New("page request read an object") })
						adminFetch := func(params url.Values) *httptest.ResponseRecorder {
							return h.Request(t, operator, http.MethodGet, fixture.Base+"/work-items?"+params.Encode(), nil)
						}
						reporterFetch := func(params url.Values) *httptest.ResponseRecorder {
							return h.Request(t, reporter, http.MethodGet, fixture.Base+"/work-items?"+params.Encode(), nil)
						}
						page := boardHandlerArrayContract(t, org, fixture.Project.ID, "", adminFetch, url.Values{"include": {include}, "limit": {fmt.Sprint(limit)}})
						if len(page.Items) == 0 || len(page.Items) > min(limit, size) || page.Total != -1 {
							t.Fatalf("items=%d total=%d", len(page.Items), page.Total)
						}
						if include == "work" && ((len(page.Work.Items) == 0 || len(page.Work.Items) > min(limit, size)) || page.Work.Items[0].Number != size) {
							t.Fatalf("work page=%+v", page.Work)
						}
						for _, item := range page.Items {
							if item.OrganizationID != org {
								t.Fatal("cross-tenant item")
							}
						}
						reporterPage := boardHandlerArrayContract(t, org, fixture.Project.ID, "reporter", reporterFetch, url.Values{"include": {include}, "limit": {fmt.Sprint(limit)}})
						if len(reporterPage.Items) != len(page.Items) {
							t.Fatal("reporter lost owned items")
						}
						boardHandlerArrayContract(t, org, fixture.Project.ID, "", adminFetch, url.Values{"include": {include}, "state": {"Backlog"}})
					})
				}
			}
			for _, part := range []string{"counts", "status"} {
				t.Run(fmt.Sprintf("%d/%s", size, part), func(t *testing.T) {
					boardPartContract(t, h, operator, details, fixture.Base, size, part)
				})
			}
		})
	}
}

func boardHandlerArrayContract(t *testing.T, org tracker.OrganizationID, projectID tracker.ProjectID, role string, fetch func(url.Values) *httptest.ResponseRecorder, params url.Values) tracker.NativeIssuePage {
	t.Helper()
	recorder := fetch(params)
	if recorder.Code != http.StatusOK {
		t.Fatalf("board handler status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var page tracker.NativeIssuePage
	if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.Items == nil || params.Get("include") == "board" && page.Cards == nil {
		t.Fatal("empty page collections must be arrays")
	}
	if params.Get("include") == "board" || params.Get("include") == "work" {
		if page.Work == nil || page.Work.Items == nil || page.Work.Lanes == nil || page.Work.ShippedWindows == nil {
			t.Fatal("empty work summary collections must be arrays")
		}
	}
	var check func(json.RawMessage)
	check = func(raw json.RawMessage) {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(raw, &object); err != nil {
			t.Fatal(err)
		}
		if _, issue := object["work_item_id"]; issue {
			for _, field := range []string{"labels", "assignees", "dependencies", "blockers", "dependents", "related", "external_references"} {
				if string(object[field]) != "[]" {
					t.Errorf("%s must be [], got %s", field, object[field])
				}
			}
		}
		for _, field := range []string{"items", "cards", "lanes", "shipped_windows"} {
			if value, exists := object[field]; exists {
				var values []json.RawMessage
				if err := json.Unmarshal(value, &values); err != nil || values == nil {
					t.Fatalf("%s must be an array, got %s", field, value)
				}
				for _, item := range values {
					check(item)
				}
			}
		}
		for _, field := range []string{"issue", "work"} {
			if value, exists := object[field]; exists {
				check(value)
			}
		}
	}
	check(recorder.Body.Bytes())
	operator, err := json.Marshal(operatortool.NativeWorkPageView(string(projectID), page))
	if err != nil {
		t.Fatal(err)
	}
	check(operator)
	if directory := os.Getenv("DETENT_TEST_BOARD_CONTRACT_DIR"); directory != "" {
		name := fmt.Sprintf("%s-%s-%s-%s-%s.json", org, role, params.Get("include"), params.Get("limit"), params.Get("state"))
		if err := os.WriteFile(filepath.Join(directory, name), recorder.Body.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "operator-"+name), operator, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return page
}

func boardPartContract(t *testing.T, h *hubfixture.Hosted, user hubfixture.HostedUser, details *guardedDetails, base string, size int, part string) {
	t.Helper()
	details.setBeforeRead(func(context.Context) error { return errors.New("page part read an object") })
	params := url.Values{}
	for index := 1; index <= 10; index++ {
		params.Add("item", fmt.Sprintf("wi_example_%04d", index))
	}
	response := h.Request(t, user, http.MethodGet, base+"/board/"+part+"?"+params.Encode(), nil)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if part == "counts" {
		var envelope viewstore.BoardSummaryPage
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, row := range envelope.Rows {
			if row.Kind == "total" {
				found = row.Total == int64(size)
			}
		}
		if !found {
			t.Fatalf("missing total=%d in %+v", size, envelope.Rows)
		}
	} else {
		var rows []viewstore.BoardStatusRecord
		if err := json.Unmarshal(response.Body.Bytes(), &rows); err != nil || len(rows) != 10 {
			t.Fatalf("status rows=%d error=%v", len(rows), err)
		}
	}
}
