package nativework_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/searchstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestNativeWorkDateFilters(t *testing.T) {
	t.Parallel()
	hosted, projectID, base := hubfixture.OpenHostedSecurity(t)
	user := hosted.User(t, "dates", "member", "dates@example.test", "read", "")
	stamps := []string{"2026-10-11T23:59:59.999999Z", "2026-10-12T00:00:00Z", "2026-10-12T06:00:00+05:00", "2026-10-13T00:00:00Z", "2026-10-12T00:00:00.000001Z", "2026-10-12T00:00:00.001Z", "2026-10-12T00:00:00.0015Z"}
	ids := make([]tracker.NativeWorkItemID, len(stamps))
	for index, stamp := range stamps {
		date, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			t.Fatal(err)
		}
		ids[index] = seedHostedSearchIssue(t, hosted, projectID, index+1, fmt.Sprintf("Date fixture %d", index), "", date)
	}
	for _, test := range []struct {
		name   string
		params url.Values
		want   []int
		status int
	}{
		{"inclusive created", url.Values{"created_after": {"2026-10-12T00:00:00Z"}}, []int{1, 2, 3, 4, 5, 6}, 200},
		{"exclusive before", url.Values{"created_before": {"2026-10-12T00:00:00Z"}}, []int{0}, 200},
		{"day window", url.Values{"created_after": {"2026-10-12T00:00:00Z"}, "created_before": {"2026-10-13T00:00:00Z"}}, []int{1, 2, 4, 5, 6}, 200},
		{"updated offset", url.Values{"updated_after": {"2026-10-12T06:00:00+05:00"}}, []int{2, 3}, 200},
		{"before microsecond", url.Values{"created_before": {"2026-10-12T00:00:00.000001Z"}}, []int{0, 1}, 200},
		{"fractional precision", url.Values{"updated_after": {"2026-10-12T00:00:00.0015Z"}}, []int{2, 3, 6}, 200},
		{"board rejects date selectors", url.Values{"include": {"board"}, "created_after": {"2026-10-12T00:00:00Z"}}, nil, 422},
		{"invalid date", url.Values{"created_after": {"private invalid date"}}, nil, 422},
		{"invalid before", url.Values{"created_before": {"today"}}, nil, 422},
		{"invalid updated", url.Values{"updated_after": {"2026-10-12"}}, nil, 422},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := hosted.Request(t, user, http.MethodGet, base+"/work-items?"+test.params.Encode(), nil)
			hubfixture.RequireStatus(t, response, test.status)
			if test.status != 200 {
				if strings.Contains(response.Body.String(), test.params.Get("created_after")) && test.params.Get("created_after") != "" {
					t.Fatal("invalid date echoed content")
				}
				return
			}
			var page tracker.NativeIssuePage
			hubfixture.Decode(t, response, &page)
			got := make([]tracker.NativeWorkItemID, len(page.Items))
			for index, item := range page.Items {
				got[index] = item.WorkItemID
			}
			want := make([]tracker.NativeWorkItemID, len(test.want))
			for index, id := range test.want {
				want[index] = ids[id]
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("items %v want %v", got, want)
			}
		})
	}
}

func seedHostedSearchIssue(t *testing.T, hosted *hubfixture.Hosted, projectID tracker.ProjectID, number int, title, body string, at time.Time) tracker.NativeWorkItemID {
	t.Helper()
	id := tracker.NativeWorkItemID(fmt.Sprintf("wi_search_%d", number))
	issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: hosted.Primary, ProjectID: projectID, WorkItemID: id, Number: number, Revision: 1}, Title: title, Body: body, State: "Todo", Actor: tracker.Actor{Kind: "human", PrincipalID: "example"}, CreatedAt: at, UpdatedAt: at}
	payload, err := viewstore.NewContent(hosted.Config.RunDetails).PrepareBoard(t.Context(), tracker.NativeBoardCard{Issue: issue})
	if err != nil {
		t.Fatal(err)
	}
	if err := hosted.Repository.WriteTenant(t.Context(), hosted.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		project, err := w.ProjectRecord(t.Context(), projectID)
		if err != nil {
			return err
		}
		if _, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: hosted.Primary, ProjectID: projectID, NativeID: id, Number: int64(number), Revision: 1, Title: title, ActorKind: new("human"), ActorPrincipalID: new("example"), WorkflowStateName: new("Todo"), CreatedAt: at, UpdatedAt: at, NativeCreatedAt: at, NativeUpdatedAt: at}); err != nil {
			return err
		}
		record := viewstore.BoardRecord{OrganizationID: hosted.Primary, ProjectID: projectID, WorkItemID: id, SourceRevision: 1, SourceProjectRevision: project.Core.ContentSettingsRevision, Position: viewstore.BoardPosition{Lane: 1, State: "Todo", Activity: &at, Identifier: fmt.Sprintf("%s#%d", projectID, number)}, ActorPrincipalID: "example", CreatedAt: at, UpdatedAt: at, Payload: payload, PageIssue: &issue, ListIssue: &issue, ReporterRelations: &viewstore.BoardReporterRelations{}, ListBytes: 2048, ProjectedAt: at}
		return w.ReplaceBoardItem(t.Context(), viewstore.BoardUpdate{ProjectID: projectID, WorkItemID: id, ExpectedRevision: 1, ExpectedProjectRevision: project.Core.ContentSettingsRevision, Current: &record})
	}); err != nil {
		t.Fatal(err)
	}
	if err := hosted.Repository.WriteTenant(t.Context(), hosted.Primary, corestore.Background, func(w tenantstore.Writer) error {
		return publishSearchItemPage(t.Context(), hosted.Admin, w, issue)
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func publishSearchItemPage(ctx context.Context, admin *sql.DB, w tenantstore.Writer, issue tracker.NativeIssue) error {
	candidate := viewstore.PageCandidate{OrganizationID: issue.OrganizationID, ProjectID: issue.ProjectID, WorkItemID: issue.WorkItemID, Kind: "item"}
	if err := admin.QueryRowContext(ctx, "SELECT record_id,generation,source_at FROM native_work_item_page_dirty WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3 AND kind='item'", issue.OrganizationID, issue.ProjectID, issue.WorkItemID).Scan(&candidate.RecordID, &candidate.Generation, &candidate.SourceAt); err != nil {
		return err
	}
	return w.(viewstore.WorkItemPageWriter).PublishWorkItemPage(ctx, candidate, &viewstore.ItemPageRecord{Value: issue, Generation: candidate.Generation, SourceAt: candidate.SourceAt, ProjectedAt: issue.UpdatedAt}, nil)
}

type searchReadGuardDetails struct {
	attachment.DetailStore
	beforeRead func(context.Context) error
}

func (s *searchReadGuardDetails) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if s.beforeRead != nil {
		if err := s.beforeRead(ctx); err != nil {
			return nil, err
		}
	}
	return s.DetailStore.ReadDetail(ctx, organization, ref)
}

func TestBoardSearchReturnsHTTPAndMCPMatches(t *testing.T) {
	t.Parallel()
	details := &searchReadGuardDetails{DetailStore: hubtest.NewDetails()}
	h := hubfixture.Open(t, hubfixture.Config{RunDetails: details})
	for _, org := range []tracker.OrganizationID{hubfixture.Primary, hubfixture.Secondary} {
		t.Run(string(org), func(t *testing.T) {
			details.beforeRead = nil
			f := hubfixture.NewNative(t, h, org, "Example search")
			response := h.Request(t, http.MethodPost, f.Base+"/work-items", f.Token, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "first"}, Title: "Release audit resume credential", Body: "\nfingerprint: example-key\nbodyuniquemarker\n" + hubfixture.IssueContractSections, State: "Todo"})
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var first tracker.NativeIssue
			hubfixture.Decode(t, response, &first)
			second := f.Create(t, "Release audit")
			h.RefreshBoard(t, org)
			foreign := hubfixture.NewNative(t, h, org, "Private project")
			hidden := foreign.Create(t, "Private relationship sentinel")
			if err := h.Repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				row, err := w.BoardItem(t.Context(), f.Project.ID, first.WorkItemID)
				if err != nil {
					return err
				}
				related := []tracker.NativeDependency{{ID: hidden.WorkItemID, ProjectID: foreign.Project.ID, Number: hidden.Number, Title: hidden.Title, State: hidden.State}}
				row.PageIssue.Related, row.ListIssue.Related = related, related
				return w.ReplaceBoardItem(t.Context(), viewstore.BoardUpdate{ProjectID: f.Project.ID, WorkItemID: first.WorkItemID, ExpectedRevision: row.SourceRevision, ExpectedEventSequence: row.SourceEventSequence, ExpectedProjectRevision: row.SourceProjectRevision, Current: &row})
			}); err != nil {
				t.Fatal(err)
			}
			h.RefreshBoard(t, org)
			h.RefreshPages(t, org)
			if err := h.Repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
				page, err := r.(viewstore.WorkItemPageReader).WorkItemDetailPage(t.Context(), f.Project.ID, first.WorkItemID)
				if err == nil && !strings.Contains(page.Value.Body, "bodyuniquemarker") {
					return errors.New("maintenance did not publish searchable body")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := h.Admin.ExecContext(t.Context(), `INSERT INTO native_work_item_fingerprints(organization_id,project_id,work_item_id,kind,record_id,fingerprint_digest,is_origin,origin_kind) VALUES($1,$2,$3,'item',$3,$4,true,'worker')`, org, f.Project.ID, first.WorkItemID, searchstore.FingerprintDigest("example-key")); err != nil {
				t.Fatal(err)
			}
			send := hubfixture.MCP(t, h.Handler(), hubfixture.MCPPath(org), f.Token)
			details.beforeRead = func(context.Context) error { return errors.New("search read an object") }
			for _, test := range []struct {
				name, query, fingerprint string
				want                     []tracker.NativeWorkItemID
			}{
				{"matching query by relevance", "release audit resume credential", "", []tracker.NativeWorkItemID{first.WorkItemID, second.WorkItemID}},
				{"equal relevance newest first", "release audit", "", []tracker.NativeWorkItemID{second.WorkItemID, first.WorkItemID}},
				{"empty query", "absentuniqueterm", "", nil},
				{"body query", "bodyuniquemarker", "", []tracker.NativeWorkItemID{first.WorkItemID}},
				{"matching fingerprint", "", "example-key", []tracker.NativeWorkItemID{first.WorkItemID}},
				{"empty fingerprint", "", "absent-key", nil},
			} {
				t.Run(test.name, func(t *testing.T) {
					for _, include := range []string{"summary", "board", "work"} {
						t.Run("http/"+include, func(t *testing.T) {
							params := url.Values{"q": {test.query}, "fingerprint": {test.fingerprint}, "archived": {"all"}, "include": {include}, "limit": {"1"}}
							var got []tracker.NativeWorkItemID
							for {
								response := h.Request(t, http.MethodGet, f.Base+"/work-items?"+params.Encode(), f.Token, nil)
								hubfixture.RequireStatus(t, response, http.StatusOK)
								if strings.Contains(response.Body.String(), string(hidden.WorkItemID)) {
									t.Fatal("search restored an inaccessible relationship")
								}
								var page tracker.NativeIssuePage
								hubfixture.Decode(t, response, &page)
								for _, item := range page.Items {
									if item.OrganizationID != org || item.ProjectID != f.Project.ID {
										t.Fatal("search leaked another tenant or project")
									}
									got = append(got, item.WorkItemID)
								}
								if page.NextCursor == "" {
									break
								}
								params.Set("cursor", page.NextCursor)
								if len(got) > 2 {
									t.Fatal("search cursor repeated results")
								}
							}
							want := slices.Clone(test.want)
							if include == "board" {
								slices.Sort(got)
								slices.Sort(want)
							}
							if !slices.Equal(got, want) {
								t.Fatalf("%s search=%v want=%v", include, got, test.want)
							}
						})
					}
					t.Run("mcp", func(t *testing.T) {
						raw := hubfixture.MCPData(t, send("tools/call", operatortool.WorkList, map[string]any{"project_id": f.Project.ID, "query": test.query, "fingerprint": test.fingerprint, "archived": "all", "include": []string{"summary"}, "limit": 5}), false)
						if strings.Contains(string(raw), string(hidden.WorkItemID)) {
							t.Fatal("MCP search leaked an inaccessible relationship")
						}
						var result operatortool.WorkReadResult[operatortool.NativeWorkPage]
						if err := json.Unmarshal(raw, &result); err != nil {
							t.Fatal(err)
						}
						if len(result.Data.Items) != len(test.want) {
							t.Fatalf("MCP search=%s", raw)
						}
						for index, item := range result.Data.Items {
							wantNumber := map[tracker.NativeWorkItemID]int{first.WorkItemID: first.Number, second.WorkItemID: second.Number}[test.want[index]]
							if item.Number != wantNumber {
								t.Fatalf("MCP order=%s", raw)
							}
						}
					})
				})
			}
		})
	}
}
