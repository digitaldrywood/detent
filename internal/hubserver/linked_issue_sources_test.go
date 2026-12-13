package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/coreimport"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/neutralimport"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func linkedFixture(t *testing.T) nativeFixture {
	t.Helper()
	f := newNativeFixture(t, nil, "", "linked")
	f.service.config.ImportBackend = linkedTestImporter{snapshot: linkedSnapshot()}
	_, repository, _, err := tracker.ParseGitHubIssueURL(linkedSnapshot().URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		project, err := w.ProjectRecord(t.Context(), f.project.ID)
		if err != nil {
			return err
		}
		project.Settings.Repository, project.Settings.CheckoutRepository, project.Settings.RepositoryEnabled = repository, repository, true
		project.Settings.Intake = "manual"
		project.States = hubrecords.NativeTriageStates(append(nativeFixtureStates(), tracker.NativeState{Name: "Cancelled", Terminal: true}))
		_, err = w.UpdateProjectRecord(t.Context(), project)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f nativeFixture) link(t *testing.T, key string) tracker.NativeIssue {
	t.Helper()
	r := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items", f.token, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: key}, GitHubIssueURL: "github.com/Acme/Orders/issues/12", State: "Todo"})
	requireNativeStatus(t, r, http.StatusOK)
	var issue tracker.NativeIssue
	decodeHubResponse(t, r, &issue)
	return issue
}

func TestLinkedIssueCreation(t *testing.T) {
	t.Parallel()
	f := linkedFixture(t)
	scope := hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		project, err := w.ProjectRecord(t.Context(), scope.Project)
		if err != nil {
			return err
		}
		project.Settings.Repository, project.Settings.CheckoutRepository, project.Settings.RepositoryEnabled = "", "", false
		states := append([]tracker.NativeState{{Name: "Backlog", Transitions: []string{"Todo"}}}, nativeFixtureStates()...)
		project.States = hubrecords.NativeTriageStates(append(states, tracker.NativeState{Name: "Cancelled", Terminal: true}))
		_, err = w.UpdateProjectRecord(t.Context(), project)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var first tracker.NativeIssue
	for _, test := range []struct {
		name, state, source, wantState string
		want                           int
	}{
		{"default in unbound project", "", "", "Backlog", http.StatusOK},
		{"linked intake", "", "github.com/Acme/Orders/issues/12", "Triage", http.StatusOK},
		{"default with Triage first", "", "", "Backlog", http.StatusOK},
		{"explicit unlinked Triage", "Triage", "", "", http.StatusUnprocessableEntity},
		{"explicit ordinary state", "Todo", "", "Todo", http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.source != "" {
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
					project, err := w.ProjectRecord(t.Context(), scope.Project)
					if err != nil {
						return err
					}
					_, repository, _, err := tracker.ParseGitHubIssueURL(test.source)
					if err != nil {
						return err
					}
					project.Settings.Repository, project.Settings.CheckoutRepository, project.Settings.RepositoryEnabled = repository, repository, true
					_, err = w.UpdateProjectRecord(t.Context(), project)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			request := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: test.name}, Title: test.name, Body: nativeContractTestBody, State: test.state, GitHubIssueURL: test.source}
			r := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items", f.token, request)
			requireNativeStatus(t, r, test.want)
			if test.want != http.StatusOK {
				requireNativeCode(t, r, test.want, "invalid_request")
				return
			}
			var issue tracker.NativeIssue
			decodeHubResponse(t, r, &issue)
			if issue.State != test.wantState || (issue.LinkedSource != nil) != (test.source != "") {
				t.Fatalf("created issue=%+v", issue)
			}
			if test.source != "" {
				first = issue
			}
			project, err := f.service.ReadProjectRecord(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			wantStates := []tracker.NativeState{
				{Name: "Triage", Transitions: []string{"Backlog", "Todo", "Cancelled"}},
				{Name: "Backlog", Transitions: []string{"Todo"}},
				{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}},
				{Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Done"}},
				{Name: "Done", Terminal: true, Transitions: []string{"Todo"}},
				{Name: "Cancelled", Terminal: true, Transitions: []string{}},
			}
			if !reflect.DeepEqual(project.States, wantStates) {
				t.Fatalf("states=%+v want=%+v", project.States, wantStates)
			}
		})
	}
	if len(first.ExternalReferences) < 1 || first.ExternalReferences[0].Repository != "acme/orders" || first.ExternalReferences[0].Number != 12 {
		t.Fatalf("linked issue lost source reference: %+v", first.ExternalReferences)
	}
	if first.LinkedSource == nil || first.LinkedSource.Status != "complete" || first.LinkedSource.URL != "https://github.com/acme/orders/issues/12" {
		t.Fatalf("linked issue = %#v", first)
	}
	if first.Title != "linked intake" || first.Body != nativeContractTestBody || first.LinkedSource.Snapshot == nil || first.LinkedSource.Snapshot.Title != linkedSnapshot().Title {
		t.Fatalf("source hydration changed supplied fields: %+v", first)
	}
	response := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/"+string(first.WorkItemID)+"/comments", f.token, nil)
	requireNativeStatus(t, response, http.StatusOK)
	var comments tracker.Page[tracker.NativeComment]
	decodeHubResponse(t, response, &comments)
	if len(comments.Items) != 1 || comments.Items[0].Body != "Source discussion" || comments.Items[0].Provenance == nil || comments.Items[0].Provenance.ExternalID != "C_source" {
		t.Fatalf("initial source discussion=%+v", comments.Items)
	}
	backend := f.service.config.ImportBackend
	f.service.config.ImportBackend = scheduledContractImporter(func(context.Context, GitHubImportRequest) (GitHubImportPage, error) {
		t.Error("receipt replay or existing source refetched GitHub")
		return GitHubImportPage{}, errors.New("transport unavailable")
	})
	response = performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items", f.token, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "linked intake"}, Title: "linked intake", Body: nativeContractTestBody, GitHubIssueURL: "github.com/Acme/Orders/issues/12"})
	requireNativeStatus(t, response, http.StatusOK)
	var replay tracker.NativeIssue
	decodeHubResponse(t, response, &replay)
	if replay.WorkItemID != first.WorkItemID || replay.LinkedSource == nil || replay.LinkedSource.Status != "complete" {
		t.Fatalf("linked replay=%+v", replay)
	}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		project, err := w.ProjectRecord(t.Context(), scope.Project)
		if err != nil {
			return err
		}
		project.Settings.DuplicateChallenge = true
		_, err = w.UpdateProjectRecord(t.Context(), project)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Go(func() {
			if got := f.link(t, fmt.Sprint("duplicate-", i)); got.WorkItemID != first.WorkItemID {
				t.Errorf("duplicate issue = %s", got.WorkItemID)
			}
		})
	}
	wg.Wait()
	f.service.config.ImportBackend = backend
	for _, url := range []string{"https://github.com/acme/unrelated/issues/12", "https://github.com/acme/orders/pull/12", "https://example.com/acme/orders/issues/12"} {
		r := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items", f.token, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: url}, GitHubIssueURL: url, State: "Todo"})
		requireNativeStatus(t, r, http.StatusUnprocessableEntity)
	}
	for _, name := range []string{"fetched fields", "invalid source is atomic", "source discussion bound", "repository changed during fetch"} {
		t.Run(name, func(t *testing.T) {
			other := newNativeFixture(t, f.service, f.project.OrganizationID, "Example linked project "+name)
			snapshot := linkedSnapshot()
			snapshot.URL = "https://github.com/example-org/example-project/issues/12"
			configure := func(repository string) {
				t.Helper()
				if err := other.service.config.TenantRepository.WriteTenant(t.Context(), other.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					project, err := w.ProjectRecord(t.Context(), other.project.ID)
					if err != nil {
						return err
					}
					project.Settings.Repository, project.Settings.CheckoutRepository, project.Settings.RepositoryEnabled = repository, repository, true
					_, err = w.UpdateProjectRecord(t.Context(), project)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			configure("example-org/example-project")
			if name == "invalid source is atomic" {
				snapshot.Comments[0].Body = strings.Repeat("x", 64<<10+1)
			}
			if name == "source discussion bound" {
				comment := snapshot.Comments[0]
				snapshot.Comments = nil
				for i := range 1001 {
					comment.Provenance.ExternalID = fmt.Sprintf("source-comment-%d", i)
					snapshot.Comments = append(snapshot.Comments, comment)
				}
			}
			other.service.config.ImportBackend = scheduledContractImporter(func(ctx context.Context, request GitHubImportRequest) (GitHubImportPage, error) {
				if name == "repository changed during fetch" && request.Stage == "issue" {
					configure("example-org/another-project")
				}
				return (linkedTestImporter{snapshot: snapshot}).FetchImportPage(ctx, request)
			})
			defer func() { other.service.config.ImportBackend = backend }()
			request := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "initial-source"}, GitHubIssueURL: snapshot.URL}
			response := performHubAPIRequest(t, other.service, http.MethodPost, other.base+"/work-items", other.token, request)
			if name == "fetched fields" {
				requireNativeStatus(t, response, http.StatusOK)
				var issue tracker.NativeIssue
				decodeHubResponse(t, response, &issue)
				if issue.WorkItemID == first.WorkItemID || issue.Title != snapshot.Title || issue.Body != snapshot.Body || issue.LinkedSource == nil || issue.LinkedSource.Status != "complete" {
					t.Fatalf("fetched issue=%+v", issue)
				}
				readWorkItem(t, other, issue.WorkItemID, "")
				readWorkItem(t, f, first.WorkItemID, "")
				return
			}
			requireNativeStatus(t, response, http.StatusUnprocessableEntity)
			if err := other.service.config.TenantRepository.ReadTenant(t.Context(), other.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				items, err := r.WorkItems(t.Context(), other.project.ID, 0, 2)
				if err != nil {
					return err
				}
				if len(items) != 0 {
					t.Fatalf("failed creation persisted items=%+v", items)
				}
				_, err = r.LinkedSourceByURL(t.Context(), other.project.ID, snapshot.URL)
				if !errors.Is(err, corestore.ErrNotFound) {
					t.Fatalf("failed creation source err=%v", err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}

}

func linkedSnapshot() tracker.GitHubIssueSnapshot {
	now := time.Now().UTC()
	prov := tracker.Provenance{Provider: "github", ExternalID: "I_source", AuthorID: "author", CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Minute), ObservedAt: now}
	comment := prov
	comment.ExternalID = "C_source"
	return tracker.GitHubIssueSnapshot{URL: "https://github.com/acme/orders/issues/12", Title: "Fetched source title", Body: "Full source body" + issueContractTestSections, Provenance: prov, Comments: []tracker.GitHubIssueComment{{Body: "Source discussion", Provenance: comment}}}
}

func moveLinkedFixtureToTodo(t *testing.T, f nativeFixture, item tracker.NativeWorkItemID) {
	t.Helper()
	monthlyBudgetState(t, f, item, "Todo")
}

func TestLinkedIssueIntakeAtomicAndNativeEdits(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"unedited", "native edits", "title edit", "body edit", "edit back to placeholder", "incomplete source contract"} {
		projections := []string{"typed", "unknown", "backfilled", "opaque differs"}
		if mode == "incomplete source contract" {
			projections = []string{"typed"}
		}
		for _, projection := range projections {
			t.Run(mode+"/"+projection, func(t *testing.T) {
				f := newDefaultNativeFixture(t, Config{})
				snapshot := linkedSnapshot()
				snapshot.URL = "https://github.com/example-org/example-project/issues/12"
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					project, err := w.ProjectRecord(t.Context(), f.project.ID)
					if err != nil {
						return err
					}
					project.Settings.Repository, project.Settings.CheckoutRepository, project.Settings.RepositoryEnabled = "example-org/example-project", "example-org/example-project", true
					_, err = w.UpdateProjectRecord(t.Context(), project)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				titleOwned := mode != "unedited" && mode != "incomplete source contract" && mode != "body edit"
				bodyOwned := mode != "unedited" && mode != "incomplete source contract" && mode != "title edit"
				var issue tracker.NativeIssue
				if projection == "typed" {
					response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items", f.token, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "linked-create"}, GitHubIssueURL: snapshot.URL, State: "Todo"})
					requireNativeStatus(t, response, http.StatusOK)
					decodeHubResponse(t, response, &issue)
					if titleOwned || bodyOwned {
						title, body := issue.Title, issue.Body
						if body == "" {
							body = nativeContractTestBody
						}
						if titleOwned && mode != "edit back to placeholder" {
							title = "Native title"
						}
						if bodyOwned && mode != "edit back to placeholder" {
							body = "Native body" + issueContractTestSections
						}
						update := tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "edit"}, ExpectedRevision: issue.Revision}
						if titleOwned {
							update.Title = &title
						}
						if bodyOwned {
							update.Body = &body
						}
						response = performHubAPIRequest(t, f.service, http.MethodPatch, f.base+"/work-items/"+string(issue.WorkItemID), f.token, update)
						requireNativeStatus(t, response, http.StatusOK)
					} else if mode == "unedited" {
						response = performHubAPIRequest(t, f.service, http.MethodPatch, f.base+"/work-items/"+string(issue.WorkItemID), f.token, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "label-only"}, ExpectedRevision: issue.Revision, Labels: &[]string{"example"}})
						requireNativeStatus(t, response, http.StatusOK)
					}
					moveLinkedFixtureToTodo(t, f, issue.WorkItemID)
				} else {
					source := coreWorkItemNeutralFixture(t, f.project.OrganizationID, f.project.ID, false)
					linked := newCoreNeutralFixture(t, f.project.OrganizationID, "linked_issue_sources")
					source.Tables["linked_issue_sources"] = linked.Tables["linked_issue_sources"]
					source.Records["native_comments"] = nil
					versions := source.Records["collaboration_versions"][:0]
					for _, row := range source.Records["collaboration_versions"] {
						if strings.HasPrefix(string(row.Values["record_id"].Data), "wi_core_import") {
							versions = append(versions, row)
						}
					}
					source.Records["collaboration_versions"] = versions
					for itemIndex, suffix := range []string{"", "_second"} {
						item := tracker.NativeWorkItemID("wi_core_import" + suffix)
						url := fmt.Sprintf("https://github.com/example-org/example-project/issues/%d", 12+itemIndex)
						source.Add("linked_issue_sources", map[string]any{"work_item_id": item, "source_url": url, "title_supplied": false, "body_supplied": false, "snapshot_json": nil})
						source.Set("queue_entries", map[string]string{"issue_id": strconv.Itoa(41 + itemIndex*2)}, map[string]any{"scope": string(f.project.ID)})
						title, body := "Updated title", nativeContractTestBody
						if titleOwned && mode != "edit back to placeholder" {
							title = "Native title"
						}
						if bodyOwned && mode != "edit back to placeholder" {
							body = "Native body" + issueContractTestSections
						}
						at := parseTestTime(t, "2026-10-02T00:00:00Z")
						current := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: item, Number: 1 + itemIndex*2, Revision: 2, Profile: "native"}, Title: title, Body: body, State: "Todo", Actor: tracker.Actor{Kind: "human", PrincipalID: "example-owner"}, Labels: []string{"needs-review"}, Assignees: []string{"example-assignee"}, CreatedAt: parseTestTime(t, "2026-10-01T00:00:00Z"), UpdatedAt: at, LastActivityAt: at, LinkedSource: &tracker.LinkedIssueSource{URL: url, Status: "pending"}}
						raw, err := json.Marshal(current)
						if err != nil {
							t.Fatal(err)
						}
						keys, values, err := neutralimport.VersionObject(raw)
						if err != nil {
							t.Fatal(err)
						}
						raw, err = neutralimport.VersionObjectBytes(keys, values)
						if err != nil {
							t.Fatal(err)
						}
						source.Set("collaboration_versions", map[string]string{"record_id": string(item), "revision": "2"}, map[string]any{"encoding": "snapshot", "record_json": string(raw)})
						source.Set("issues", map[string]string{"native_id": string(item)}, map[string]any{"title": title, "body": body})
						fields := []string{"labels"}
						if titleOwned {
							fields = append(fields, "title")
						}
						if bodyOwned {
							fields = append(fields, "body")
						}
						data, _ := json.Marshal(tracker.CollaborationData{Revision: 2, Fields: fields})
						updates := map[string]any{"data_json": string(data)}
						if projection == "backfilled" || projection == "opaque differs" {
							typedTitle, typedBody := titleOwned, bodyOwned
							if projection == "opaque differs" {
								typedTitle, typedBody = !typedTitle, !typedBody
							}
							updates["page_projection_ready"], updates["edited_title"], updates["edited_body"] = true, typedTitle, typedBody
						}
						source.Set("collaboration_events", map[string]string{"work_item_id": string(item), "type": "issue.edited"}, updates)
					}
					input := coreimport.CoreWorkItemImportSource{BundlePath: source.Write(), OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, Objects: f.service.RunDetailStore()}
					if count, err := coreimport.ImportCoreWorkItems(t.Context(), f.service.database.postgres, input); err != nil || count != 2 {
						t.Fatalf("historical ownership import count=%d error=%v", count, err)
					}
					issue = readWorkItem(t, f, "wi_core_import", "")
					if projection == "opaque differs" {
						titleOwned, bodyOwned = !titleOwned, !bodyOwned
					}
				}
				issue = readWorkItem(t, f, issue.WorkItemID, "")
				path := f.base + "/work-items/" + string(issue.WorkItemID)
				title, body := issue.Title, issue.Body
				assertOwnership := func() {
					t.Helper()
					if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
						linked, err := r.LinkedSource(t.Context(), f.project.ID, issue.WorkItemID)
						if err != nil {
							return err
						}
						if linked.TitleOwned != titleOwned || linked.BodyOwned != bodyOwned {
							t.Fatalf("ownership title=%t body=%t want title=%t body=%t", linked.TitleOwned, linked.BodyOwned, titleOwned, bodyOwned)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				assertOwnership()
				if titleOwned && projection == "typed" {
					current := readWorkItem(t, f, issue.WorkItemID, "")
					same := current.Title
					response := performHubAPIRequest(t, f.service, http.MethodPatch, f.base+"/work-items/"+string(issue.WorkItemID), f.token, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "resave-owned-title"}, ExpectedRevision: current.Revision, Title: &same})
					requireNativeStatus(t, response, http.StatusOK)
					if after := readWorkItem(t, f, issue.WorkItemID, ""); after.Revision != current.Revision || after.Title != same {
						t.Fatalf("no-op edit of an owned linked title changed the issue: revision %d -> %d", current.Revision, after.Revision)
					}
					assertOwnership()
				}
				commentCount := func() int {
					t.Helper()
					count := 0
					if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
						rows, err := r.Comments(t.Context(), f.project.ID, issue.WorkItemID, 0, 100)
						count = len(rows)
						return err
					}); err != nil {
						t.Fatal(err)
					}
					return count
				}
				runner := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
				runner.enroll(t)
				worker := runner.redemption.Credential
				descriptor := hubTestPolicy()
				approveHubTestPolicy(t, f.service, f.base+"/policy", descriptor)
				heartbeat := map[string]any{"display_name": runner.redemption.DisplayName, "capacity": 2, "version": "test", "backend_isolation": runner.redemption.BackendIsolation, "capacity_configuration": runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 2, ClientLimit: 2, RuntimeLimit: 2, Manageable: true, ObservedAt: f.service.config.Clock()}}
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/machines/"+string(runner.binding.MachineID)+"/heartbeat", worker, heartbeat), http.StatusOK)
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					return w.ReplaceRunnerCheckoutReport(t.Context(), runnerstore.CheckoutReport{OrganizationID: f.project.OrganizationID, RunnerID: string(runner.binding.RunnerID), ProjectID: f.project.ID, Repository: "example-org/example-project", ReportedAt: f.service.config.Clock()})
				}); err != nil {
					t.Fatal(err)
				}
				claim := tracker.NativeClaim{WorkItemID: issue.WorkItemID, MachineID: runner.binding.MachineID, SessionID: "session", PolicyID: descriptor.ID, TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}}
				if projection != "typed" {
					claim.Assignees = []string{"example-assignee"}
				}
				r := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", worker, claim)
				requireNativeStatus(t, r, http.StatusOK)
				var lease tracker.NativeLease
				decodeHubResponse(t, r, &lease)
				if mode == "incomplete source contract" {
					snapshot.Body = "## Roadmap Summary\nRepair the failed build."
					request := tracker.GitHubIntake{Mutation: tracker.Mutation{IdempotencyKey: "incomplete-contract", LeaseID: lease.ID, FencingToken: lease.FencingToken}, Snapshot: snapshot}
					response := performHubAPIRequest(t, f.service, http.MethodPost, path+"/source-intake", worker, request)
					requireNativeStatus(t, response, http.StatusUnprocessableEntity)
					preserved := readWorkItem(t, f, issue.WorkItemID, "")
					if preserved.LinkedSource.Status != "pending" || preserved.Body != issue.Body {
						t.Fatalf("refused intake persisted: %+v", preserved)
					}
					return
				}
				request := tracker.GitHubIntake{Mutation: tracker.Mutation{IdempotencyKey: "intake", LeaseID: lease.ID, FencingToken: lease.FencingToken}, Snapshot: snapshot}
				invalid := request
				invalid.IdempotencyKey = "invalid"
				invalid.Snapshot.Comments = append([]tracker.GitHubIssueComment{}, snapshot.Comments...)
				invalid.Snapshot.Comments = append(invalid.Snapshot.Comments, tracker.GitHubIssueComment{})
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/source-intake", worker, invalid), http.StatusUnprocessableEntity)
				if count := commentCount(); count != 0 {
					t.Fatalf("partial comments = %d", count)
				}
				stale := request
				stale.IdempotencyKey, stale.FencingToken = "stale", lease.FencingToken+1
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/source-intake", worker, stale), http.StatusConflict)
				var wg sync.WaitGroup
				responses := make(chan *httptest.ResponseRecorder, 3)
				for i := range 3 {
					wg.Go(func() {
						next := request
						next.IdempotencyKey = fmt.Sprint("retry-", i)
						responses <- performHubAPIRequest(t, f.service, http.MethodPost, path+"/source-intake", worker, next)
					})
				}
				wg.Wait()
				close(responses)
				for r := range responses {
					requireNativeStatus(t, r, http.StatusOK)
				}
				r = performHubAPIRequest(t, f.service, http.MethodGet, path, f.token, nil)
				requireNativeStatus(t, r, http.StatusOK)
				var hydrated tracker.NativeIssue
				decodeHubResponse(t, r, &hydrated)
				if !titleOwned {
					title = snapshot.Title
				}
				if !bodyOwned {
					body = snapshot.Body
				}
				if hydrated.Title != title || hydrated.Body != body || hydrated.LinkedSource.Status != "complete" || hydrated.LinkedSource.Snapshot.Body != snapshot.Body || hydrated.Provenance.ExternalID != "I_source" {
					t.Fatalf("hydrated = %#v", hydrated)
				}
				if count := commentCount(); count != 1 {
					t.Fatalf("comments = %d", count)
				}
				assertOwnership()
				request.IdempotencyKey = "later-source-edit"
				request.Snapshot.Title, request.Snapshot.Body = "Updated GitHub title", "Updated GitHub body"+issueContractTestSections
				request.Snapshot.Provenance.UpdatedAt = snapshot.Provenance.UpdatedAt.Add(time.Second)
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/source-intake", worker, request), http.StatusOK)
				r = performHubAPIRequest(t, f.service, http.MethodGet, path, f.token, nil)
				requireNativeStatus(t, r, http.StatusOK)
				decodeHubResponse(t, r, &hydrated)
				if !titleOwned {
					title = request.Snapshot.Title
				}
				if !bodyOwned {
					body = request.Snapshot.Body
				}
				if hydrated.Title != title || hydrated.Body != body || hydrated.LinkedSource.Snapshot.Body != request.Snapshot.Body {
					t.Fatalf("later GitHub edit = %#v", hydrated)
				}
				if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
					rows, err := r.Events(t.Context(), f.project.ID, issue.WorkItemID, 0, 100)
					if err != nil {
						return err
					}
					count := 0
					for _, row := range rows {
						if row.Type == "github.imported" {
							count++
						}
					}
					if count != 2 {
						t.Fatalf("import events = %d", count)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestWorkflowTransitionIgnoresStaleVersionLinkedSourceWithoutRow(t *testing.T) {
	t.Parallel()
	f := linkedFixture(t)
	issue := f.link(t, "stale-linked-create")
	if issue.LinkedSource == nil || issue.LinkedSource.Status != "complete" {
		t.Fatalf("created issue = %+v", issue)
	}

	if _, err := nativeAttemptTestDatabase(t, f).ExecContext(
		t.Context(),
		"DELETE FROM linked_issue_sources WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3",
		f.project.OrganizationID, f.project.ID, issue.WorkItemID,
	); err != nil {
		t.Fatal(err)
	}

	transitioned := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(issue.WorkItemID)+"/workflow", f.token, tracker.Transition{
		Mutation:         tracker.Mutation{IdempotencyKey: "stale-linked-unblock"},
		ExpectedRevision: issue.Revision,
		State:            "Todo",
		Reason:           "user_requested",
	})
	requireNativeStatus(t, transitioned, http.StatusOK)
	var updated tracker.NativeIssue
	decodeHubResponse(t, transitioned, &updated)
	if updated.State != "Todo" || updated.LinkedSource != nil {
		t.Fatalf("transitioned issue = %+v", updated)
	}
}

type linkedSourceHookRepository struct {
	tenantstore.Repository
	onLinkedSource func(ctx context.Context, r tenantstore.Reader, project tracker.ProjectID, item tracker.NativeWorkItemID) (eventstore.LinkedSource, error)
}

func (r linkedSourceHookRepository) ReadTenant(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	return r.Repository.ReadTenant(ctx, organization, workload, func(reader tenantstore.Reader) error {
		return read(linkedSourceHookReader{Reader: reader, onLinkedSource: r.onLinkedSource})
	})
}

type linkedSourceHookReader struct {
	tenantstore.Reader
	onLinkedSource func(ctx context.Context, r tenantstore.Reader, project tracker.ProjectID, item tracker.NativeWorkItemID) (eventstore.LinkedSource, error)
}

func (r linkedSourceHookReader) LinkedSource(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID) (eventstore.LinkedSource, error) {
	if r.onLinkedSource != nil {
		return r.onLinkedSource(ctx, r.Reader, project, item)
	}
	return r.Reader.LinkedSource(ctx, project, item)
}

func TestWorkflowTransitionLinkedSourceMissingAccessAndOwnership(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name              string
		mode              string
		wantStatus        int
		wantState         string
		wantLinkedPresent bool
	}{
		{name: "missing_linked_source_row", mode: "missing", wantStatus: http.StatusOK, wantState: "Todo", wantLinkedPresent: false},
		{name: "existing_linked_source", mode: "existing", wantStatus: http.StatusOK, wantState: "Todo", wantLinkedPresent: true},
		{name: "denied_project_access", mode: "denied", wantStatus: http.StatusNotFound, wantState: "Triage", wantLinkedPresent: true},
		{name: "mismatched_linked_source_ownership", mode: "mismatch", wantStatus: http.StatusInternalServerError, wantState: "Triage", wantLinkedPresent: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := linkedFixture(t)
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				project, err := w.ProjectRecord(t.Context(), f.project.ID)
				if err != nil {
					return err
				}
				project.Settings.Repository = "example-org/example-project"
				project.Settings.CheckoutRepository = "example-org/example-project"
				project.Settings.RepositoryEnabled = true
				_, err = w.UpdateProjectRecord(t.Context(), project)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			firstSnapshot := linkedSnapshot()
			firstSnapshot.URL = "https://github.com/example-org/example-project/issues/12"
			firstSnapshot.Provenance.ExternalID = "I_source_1"
			f.service.config.ImportBackend = linkedTestImporter{snapshot: firstSnapshot}
			firstRes := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items", f.token, tracker.CreateIssue{
				Mutation:       tracker.Mutation{IdempotencyKey: "import-first-" + test.name},
				GitHubIssueURL: firstSnapshot.URL,
				State:          "Todo",
			})
			requireNativeStatus(t, firstRes, http.StatusOK)
			var first tracker.NativeIssue
			decodeHubResponse(t, firstRes, &first)

			secondSnapshot := linkedSnapshot()
			secondSnapshot.URL = "https://github.com/example-org/example-project/issues/13"
			secondSnapshot.Provenance.ExternalID = "I_source_2"
			f.service.config.ImportBackend = linkedTestImporter{snapshot: secondSnapshot}
			secondRes := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items", f.token, tracker.CreateIssue{
				Mutation:       tracker.Mutation{IdempotencyKey: "import-second-" + test.name},
				GitHubIssueURL: secondSnapshot.URL,
				State:          "Todo",
			})
			requireNativeStatus(t, secondRes, http.StatusOK)
			var second tracker.NativeIssue
			decodeHubResponse(t, secondRes, &second)

			if first.LinkedSource == nil || second.LinkedSource == nil {
				t.Fatalf("imported issues missing linked source: first=%+v second=%+v", first, second)
			}

			token := f.token
			baseRepo := f.service.config.TenantRepository
			adminDB := nativeAttemptTestDatabase(t, f)
			var reads atomic.Int32
			switch test.mode {
			case "missing":
				f.service.config.TenantRepository = linkedSourceHookRepository{
					Repository: baseRepo,
					onLinkedSource: func(ctx context.Context, r tenantstore.Reader, project tracker.ProjectID, item tracker.NativeWorkItemID) (eventstore.LinkedSource, error) {
						if item == first.WorkItemID && reads.Add(1) == 2 {
							if _, err := adminDB.ExecContext(ctx, "DELETE FROM linked_issue_sources WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3", f.project.OrganizationID, f.project.ID, first.WorkItemID); err != nil {
								return eventstore.LinkedSource{}, err
							}
						}
						return r.LinkedSource(ctx, project, item)
					},
				}
			case "mismatch":
				f.service.config.TenantRepository = linkedSourceHookRepository{
					Repository: baseRepo,
					onLinkedSource: func(ctx context.Context, r tenantstore.Reader, project tracker.ProjectID, item tracker.NativeWorkItemID) (eventstore.LinkedSource, error) {
						if item == first.WorkItemID && reads.Add(1) >= 2 {
							return r.LinkedSource(ctx, project, second.WorkItemID)
						}
						return r.LinkedSource(ctx, project, item)
					},
				}
			case "denied":
				deniedID := hubapi.NewID("credential")
				deniedSecret := hubapi.NewID("token")
				now := time.Now().UTC().Truncate(time.Microsecond)
				if err := baseRepo.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					return w.CreateAccessCredential(t.Context(), accessstore.Credential{
						OrganizationID: f.project.OrganizationID,
						ID:             deniedID,
						Name:           "Denied operator " + deniedID,
						Hash:           apikey.HashToken(deniedSecret),
						Scope:          "operator",
						NativeOnly:     true,
						Kind:           "service",
						ProjectAccess:  "selected",
						CreatedAt:      now,
						UpdatedAt:      now,
					})
				}); err != nil {
					t.Fatal(err)
				}
				token = deniedSecret
			}

			response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(first.WorkItemID)+"/workflow", token, tracker.Transition{
				Mutation:         tracker.Mutation{IdempotencyKey: "transition-" + test.name},
				ExpectedRevision: first.Revision,
				State:            "Todo",
				Reason:           "user_requested",
			})
			requireNativeStatus(t, response, test.wantStatus)

			f.service.config.TenantRepository = baseRepo
			if test.wantStatus == http.StatusOK {
				var updated tracker.NativeIssue
				decodeHubResponse(t, response, &updated)
				if updated.State != test.wantState || (updated.LinkedSource != nil) != test.wantLinkedPresent {
					t.Fatalf("transitioned issue = %+v, want state=%q linked=%t", updated, test.wantState, test.wantLinkedPresent)
				}
				if test.wantLinkedPresent && updated.LinkedSource.Status != "complete" {
					t.Fatalf("transitioned linked source = %+v, want complete", updated.LinkedSource)
				}
			} else {
				firstGet := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/"+string(first.WorkItemID), f.token, nil)
				requireNativeStatus(t, firstGet, http.StatusOK)
				var firstCurrent tracker.NativeIssue
				decodeHubResponse(t, firstGet, &firstCurrent)
				if firstCurrent.State != test.wantState || firstCurrent.Revision != first.Revision {
					t.Fatalf("refused transition mutated first issue = %+v, want state=%q revision=%d", firstCurrent, test.wantState, first.Revision)
				}
			}

			secondGet := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/"+string(second.WorkItemID), f.token, nil)
			requireNativeStatus(t, secondGet, http.StatusOK)
			var secondCurrent tracker.NativeIssue
			decodeHubResponse(t, secondGet, &secondCurrent)
			if secondCurrent.LinkedSource == nil || secondCurrent.LinkedSource.URL != secondSnapshot.URL {
				t.Fatalf("second imported issue linked source changed = %+v", secondCurrent.LinkedSource)
			}
		})
	}
}

type claimPreviewLinkedSourceHookRepository struct {
	tenantstore.Repository
	snapshot           tenantstore.SnapshotRepository
	onClaimPreviewRows func(ctx context.Context, project tracker.ProjectID, candidates []claimstore.Candidate, rows []tenantstore.ClaimPreviewPlanRow) ([]tenantstore.ClaimPreviewPlanRow, error)
}

func (r claimPreviewLinkedSourceHookRepository) ReadTenantSnapshot(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	return r.snapshot.ReadTenantSnapshot(ctx, organization, workload, func(reader tenantstore.Reader) error {
		return read(claimPreviewLinkedSourceHookReader{Reader: reader, onClaimPreviewRows: r.onClaimPreviewRows})
	})
}

type claimPreviewLinkedSourceHookReader struct {
	tenantstore.Reader
	onClaimPreviewRows func(ctx context.Context, project tracker.ProjectID, candidates []claimstore.Candidate, rows []tenantstore.ClaimPreviewPlanRow) ([]tenantstore.ClaimPreviewPlanRow, error)
}

func (r claimPreviewLinkedSourceHookReader) ClaimPreviewPlanRows(ctx context.Context, project tracker.ProjectID, candidates []claimstore.Candidate) ([]tenantstore.ClaimPreviewPlanRow, error) {
	batch, ok := r.Reader.(tenantstore.ClaimPreviewPlanRowsReader)
	if !ok {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	rows, err := batch.ClaimPreviewPlanRows(ctx, project, candidates)
	if err != nil || r.onClaimPreviewRows == nil {
		return rows, err
	}
	return r.onClaimPreviewRows(ctx, project, candidates, rows)
}

func TestClaimPreviewLinkedSourceMissingAccessAndOwnership(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name              string
		mode              string
		wantStatus        int
		wantLinkedPresent bool
	}{
		{name: "missing_linked_source_row", mode: "missing", wantStatus: http.StatusOK, wantLinkedPresent: false},
		{name: "existing_linked_source", mode: "existing", wantStatus: http.StatusOK, wantLinkedPresent: true},
		{name: "denied_project_access", mode: "denied", wantStatus: http.StatusNotFound, wantLinkedPresent: true},
		{name: "mismatched_linked_source_ownership", mode: "mismatch", wantStatus: http.StatusOK, wantLinkedPresent: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := linkedFixture(t)
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				project, err := w.ProjectRecord(t.Context(), f.project.ID)
				if err != nil {
					return err
				}
				project.Settings.Repository = "example-org/example-project"
				project.Settings.CheckoutRepository = "example-org/example-project"
				project.Settings.RepositoryEnabled = true
				_, err = w.UpdateProjectRecord(t.Context(), project)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			importToTodo := func(suffix, url, externalID string) tracker.NativeIssue {
				t.Helper()
				snapshot := linkedSnapshot()
				snapshot.URL = url
				snapshot.Provenance.ExternalID = externalID
				f.service.config.ImportBackend = linkedTestImporter{snapshot: snapshot}
				created := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items", f.token, tracker.CreateIssue{
					Mutation:       tracker.Mutation{IdempotencyKey: "import-" + suffix + "-" + test.name},
					GitHubIssueURL: snapshot.URL,
					State:          "Todo",
				})
				requireNativeStatus(t, created, http.StatusOK)
				var issue tracker.NativeIssue
				decodeHubResponse(t, created, &issue)
				if issue.State != "Todo" {
					moved := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(issue.WorkItemID)+"/workflow", f.token, tracker.Transition{
						Mutation:         tracker.Mutation{IdempotencyKey: "todo-" + suffix + "-" + test.name},
						ExpectedRevision: issue.Revision,
						State:            "Todo",
						Reason:           "user_requested",
					})
					requireNativeStatus(t, moved, http.StatusOK)
					decodeHubResponse(t, moved, &issue)
				}
				return issue
			}

			firstURL := "https://github.com/example-org/example-project/issues/12"
			secondURL := "https://github.com/example-org/example-project/issues/13"
			first := importToTodo("first", firstURL, "I_preview_source_1")
			second := importToTodo("second", secondURL, "I_preview_source_2")
			if first.LinkedSource == nil || second.LinkedSource == nil {
				t.Fatalf("imported issues missing linked source: first=%+v second=%+v", first, second)
			}

			runner := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
			runner.enroll(t)
			worker := runner.redemption.Credential
			descriptor := hubTestPolicy()
			approveHubTestPolicy(t, f.service, f.base+"/policy", descriptor)
			heartbeat := map[string]any{
				"display_name":      runner.redemption.DisplayName,
				"capacity":          2,
				"version":           minimumSupportedRunnerVersion,
				"backend_isolation": runner.redemption.BackendIsolation,
				"capacity_configuration": runnerauth.CapacityConfig{
					Revision:     strings.Repeat("c", 64),
					LocalLimit:   2,
					ClientLimit:  2,
					RuntimeLimit: 2,
					Manageable:   true,
					ObservedAt:   f.service.config.Clock(),
				},
			}
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/machines/"+string(runner.binding.MachineID)+"/heartbeat", worker, heartbeat), http.StatusOK)
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				return w.ReplaceRunnerCheckoutReport(t.Context(), runnerstore.CheckoutReport{
					OrganizationID: f.project.OrganizationID,
					RunnerID:       string(runner.binding.RunnerID),
					ProjectID:      f.project.ID,
					Repository:     "example-org/example-project",
					ReportedAt:     f.service.config.Clock(),
				})
			}); err != nil {
				t.Fatal(err)
			}

			baseRepo := f.service.config.TenantRepository
			adminDB := nativeAttemptTestDatabase(t, f)
			token := worker
			switch test.mode {
			case "missing":
				if _, err := adminDB.ExecContext(
					t.Context(),
					"UPDATE issues SET native_source_key=$1 WHERE organization_id=$2 AND project_id=$3 AND native_id=$4",
					"github:"+firstURL, f.project.OrganizationID, f.project.ID, first.WorkItemID,
				); err != nil {
					t.Fatal(err)
				}
				if _, err := adminDB.ExecContext(
					t.Context(),
					"DELETE FROM linked_issue_sources WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3",
					f.project.OrganizationID, f.project.ID, first.WorkItemID,
				); err != nil {
					t.Fatal(err)
				}
			case "denied":
				deniedID := hubapi.NewID("credential")
				deniedSecret := hubapi.NewID("token")
				now := time.Now().UTC().Truncate(time.Microsecond)
				if err := baseRepo.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					return w.CreateAccessCredential(t.Context(), accessstore.Credential{
						OrganizationID: f.project.OrganizationID,
						ID:             deniedID,
						Name:           "Denied worker " + deniedID,
						Hash:           apikey.HashToken(deniedSecret),
						Scope:          "worker",
						NativeOnly:     true,
						Kind:           "service",
						ProjectAccess:  "selected",
						CreatedAt:      now,
						UpdatedAt:      now,
					})
				}); err != nil {
					t.Fatal(err)
				}
				token = deniedSecret
			case "mismatch":
				snapshotRepo, ok := baseRepo.(tenantstore.SnapshotRepository)
				if !ok {
					t.Fatalf("tenant repository does not implement SnapshotRepository")
				}
				f.service.config.TenantRepository = claimPreviewLinkedSourceHookRepository{
					Repository: baseRepo,
					snapshot:   snapshotRepo,
					onClaimPreviewRows: func(_ context.Context, _ tracker.ProjectID, candidates []claimstore.Candidate, rows []tenantstore.ClaimPreviewPlanRow) ([]tenantstore.ClaimPreviewPlanRow, error) {
						var secondSource *eventstore.LinkedSource
						for i, candidate := range candidates {
							if candidate.WorkItemID == second.WorkItemID && rows[i].LinkedSource != nil {
								copied := *rows[i].LinkedSource
								secondSource = &copied
							}
						}
						if secondSource == nil {
							t.Fatalf("second candidate linked source missing in preview rows")
						}
						for i, candidate := range candidates {
							if candidate.WorkItemID == first.WorkItemID {
								rows[i].LinkedSource = secondSource
							}
						}
						return rows, nil
					},
				}
			}

			preview := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims/preview", token, tracker.NativeCapacityPreview{
				NativeClaim: tracker.NativeClaim{
					PolicyID:      descriptor.ID,
					MachineID:     runner.binding.MachineID,
					TTLSeconds:    90,
					ProtocolMajor: 2,
					Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability},
				},
			})
			f.service.config.TenantRepository = baseRepo
			requireNativeStatus(t, preview, test.wantStatus)

			if test.wantStatus == http.StatusOK {
				var page tracker.NativeCapacityPage
				decodeHubResponse(t, preview, &page)
				byID := make(map[tracker.NativeWorkItemID]tracker.NativeIssue, len(page.Items))
				for _, item := range page.Items {
					byID[item.WorkItemID] = item
				}
				gotFirst, ok := byID[first.WorkItemID]
				if test.mode == "mismatch" {
					if ok {
						t.Fatalf("preview included mismatched work item %s; got %+v", first.WorkItemID, gotFirst)
					}
				} else {
					if !ok {
						t.Fatalf("preview omitted affected work item %s; got %+v", first.WorkItemID, page.Items)
					}
					if (gotFirst.LinkedSource != nil) != test.wantLinkedPresent {
						t.Fatalf("first preview item linked source = %+v, want present=%t", gotFirst.LinkedSource, test.wantLinkedPresent)
					}
					if test.wantLinkedPresent && gotFirst.LinkedSource.Status != "complete" {
						t.Fatalf("first preview item linked source = %+v, want complete", gotFirst.LinkedSource)
					}
				}
				gotSecond, ok := byID[second.WorkItemID]
				if !ok {
					t.Fatalf("preview omitted second work item %s; got %+v", second.WorkItemID, page.Items)
				}
				if gotSecond.LinkedSource == nil || gotSecond.LinkedSource.URL != secondURL || gotSecond.LinkedSource.Status != "complete" {
					t.Fatalf("second preview item linked source = %+v, want complete %q", gotSecond.LinkedSource, secondURL)
				}
			}
		})
	}
}
