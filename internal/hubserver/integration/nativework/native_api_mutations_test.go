package nativework_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const pullRequestTestURL = "https://github.com/example/repo/pull/1"

func claimNativeAttempt(t *testing.T, f hubfixture.Native, worker, hostname, session string, item tracker.NativeWorkItemID) tracker.NativeLease {
	t.Helper()
	machine := tracker.MachineID(hostname)
	if runner, ok := f.Runners[worker]; ok && runner.Identity.MachineID != "" {
		machine = runner.Identity.MachineID
	}
	report := map[string]any{"id": machine, "hostname": hostname, "display_name": "Example runner", "version": "test", "capacity": 1, "backend_isolation": isolation.Report{"codex": {isolation.Sandbox, isolation.NativeTrusted}}}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/register", worker, report), http.StatusOK)
	report["capacity_configuration"] = runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 1, ClientLimit: 1, RuntimeLimit: 1, Manageable: true, ObservedAt: f.Hub.Now()}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(machine)+"/heartbeat", worker, report), http.StatusOK)
	response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", worker, tracker.NativeClaim{
		PolicyID: hubfixture.Policy().ID, WorkItemID: item, MachineID: machine, SessionID: session, TTLSeconds: 90,
		ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability},
	})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, response, &lease)
	return lease
}

func TestNativeIssueOrganizationLookup(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewNative(t, nil, "", "granted")
	granted := f.Create(t, "readable")
	other := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "ungranted")
	if f.Token == other.Token {
		t.Fatal("distinct projects reused a credential")
	}
	for _, fixture := range []hubfixture.Native{f, other} {
		response := f.Hub.Request(t, http.MethodGet, fixture.Base, fixture.Token, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var project tracker.NativeProject
		hubfixture.Decode(t, response, &project)
		if project.ID != fixture.Project.ID || project.Name != fixture.Project.Name {
			t.Fatalf("credential returned another project: %+v", project)
		}
	}
	ungranted := other.Create(t, "private")
	for _, test := range []struct {
		name         string
		organization tracker.OrganizationID
		item         tracker.NativeWorkItemID
		want         int
		code         string
	}{
		{"granted project", f.Project.OrganizationID, granted.WorkItemID, http.StatusOK, ""},
		{"ungranted project", f.Project.OrganizationID, ungranted.WorkItemID, http.StatusNotFound, "not_found"},
		{"unknown ID", f.Project.OrganizationID, "wi_unknown", http.StatusNotFound, "not_found"},
		{"other organization", "org_other", granted.WorkItemID, http.StatusUnauthorized, "unauthorized"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := "/api/v2/organizations/" + string(test.organization) + "/work-items/" + string(test.item)
			response := f.Hub.Request(t, http.MethodGet, path, f.Token, nil)
			hubfixture.RequireStatus(t, response, test.want)
			if test.want != http.StatusOK {
				hubfixture.RequireCode(t, response, test.want, test.code)
				return
			}
			var issue tracker.NativeIssue
			hubfixture.Decode(t, response, &issue)
			if issue.WorkItemID != granted.WorkItemID || issue.ProjectID != f.Project.ID || issue.Title != granted.Title {
				t.Fatalf("issue = %#v", issue)
			}
			if response.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("issue lookup must not be cached")
			}
		})
	}
}

func TestNativeIssueMutationConcurrencyAndHistory(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	issue := f.Create(t, "one")
	if !strings.HasPrefix(string(issue.WorkItemID), "wi_") || issue.Revision != 1 || len(issue.Body) < 500 {
		t.Fatalf("issue = %#v", issue)
	}
	path := f.Base + "/work-items/" + string(issue.WorkItemID)
	for _, test := range []struct {
		name     string
		key      string
		expected tracker.Revision
		want     int
	}{
		{"edit", "edit-one", 1, http.StatusOK},
		{"retry", "edit-one", 1, http.StatusOK},
		{"stale", "edit-two", 1, http.StatusConflict},
		{"missing revision", "edit-three", 0, http.StatusUnprocessableEntity},
	} {
		t.Run(test.name, func(t *testing.T) {
			title := "Edited"
			response := f.Hub.Request(t, http.MethodPatch, path, f.Token, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: test.key}, ExpectedRevision: test.expected, Title: &title})
			hubfixture.RequireStatus(t, response, test.want)
		})
	}
	var wg sync.WaitGroup
	responses := make(chan int, 12)
	for index := range 12 {
		wg.Go(func() {
			title := fmt.Sprintf("Concurrent %d", index)
			response := f.Hub.Request(t, http.MethodPatch, path, f.Token, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("concurrent-%d", index)}, ExpectedRevision: 2, Title: &title})
			responses <- response.Code
		})
	}
	wg.Wait()
	close(responses)
	winners := 0
	for status := range responses {
		if status == http.StatusOK {
			winners++
		} else if status != http.StatusConflict {
			t.Errorf("concurrent status = %d", status)
		}
	}
	if winners != 1 {
		t.Fatalf("concurrent edits accepted = %d", winners)
	}
	response := f.Hub.Request(t, http.MethodGet, path+"/history", f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var history tracker.Page[tracker.CollaborationEvent]
	hubfixture.Decode(t, response, &history)
	if len(history.Items) != 3 {
		t.Fatalf("history count = %d", len(history.Items))
	}
	for index, event := range history.Items {
		if event.AggregateSequence != int64(index+1) || event.SchemaVersion != 1 || event.Actor.PrincipalID == "" {
			t.Errorf("event = %#v", event)
		}
	}
	t.Run("concurrent issue number allocation", func(t *testing.T) {
		if err := f.Hub.Repository.WriteTenant(t.Context(), f.Organization(), corestore.Serving, func(w tenantstore.Writer) error {
			record, err := w.ProjectRecord(t.Context(), f.Project.ID)
			if err != nil {
				return err
			}
			record.Settings.DuplicateChallenge = false
			_, err = w.UpdateProjectRecord(t.Context(), record)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		path := f.Base + "/work-items"
		repeatedBody := "## Acceptance criteria\n- Idempotent replay preserves the original sequence number.\n\n## Must not break\n- Concurrent retries never allocate duplicate identifiers.\n\n## How we know it worked\n- Both identical requests return byte-equal receipt payloads."
		separateBody := "## Acceptance criteria\n- Distinct mutation keys allocate consecutive monotonic numbers.\n\n## Must not break\n- Parallel writers serialize counter increments safely.\n\n## How we know it worked\n- Separate key receives the next integer after the replayed item."
		requests := []tracker.CreateIssue{
			{Mutation: tracker.Mutation{IdempotencyKey: "allocate-same"}, Title: "Repeated allocation", Body: repeatedBody},
			{Mutation: tracker.Mutation{IdempotencyKey: "allocate-same"}, Title: "Repeated allocation", Body: repeatedBody},
			{Mutation: tracker.Mutation{IdempotencyKey: "allocate-next"}, Title: "Separate allocation", Body: separateBody},
		}
		replies := make([]*httptest.ResponseRecorder, len(requests))
		var workers sync.WaitGroup
		for i, request := range requests {
			workers.Go(func() {
				replies[i] = f.Hub.Request(t, http.MethodPost, path, f.Token, request)
			})
		}
		workers.Wait()
		for _, response := range replies {
			hubfixture.RequireStatus(t, response, http.StatusOK)
		}
		if replies[0].Body.String() != replies[1].Body.String() {
			t.Fatal("concurrent create replay changed the committed receipt")
		}
		var repeated, separate tracker.NativeIssue
		hubfixture.Decode(t, replies[0], &repeated)
		hubfixture.Decode(t, replies[2], &separate)
		numbers := []int{repeated.Number, separate.Number}
		slices.Sort(numbers)
		if repeated.WorkItemID == separate.WorkItemID || !slices.Equal(numbers, []int{issue.Number + 1, issue.Number + 2}) {
			t.Fatalf("concurrent requests allocated issue numbers %v", numbers)
		}
	})
	t.Run("activity", func(t *testing.T) {
		clock := hubtest.NewClock(time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC))
		f := hubfixture.NewChange(t, hubfixture.Open(t, hubfixture.Config{Clock: clock.Now}))
		if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			project, err := w.ProjectRecord(t.Context(), f.Project.ID)
			if err != nil {
				return err
			}
			project.Settings.RepositoryEnabled = true
			project.Settings.Repository, project.Settings.CheckoutRepository = "example/repo", "example/repo"
			_, err = w.UpdateProjectRecord(t.Context(), project)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		path := f.Base + "/work-items/" + string(f.Issue.WorkItemID)
		linked := f.Create(t, "activity-linked")
		unrelated := f.Create(t, "activity-unrelated")
		worker := f.Worker(t, "activity-worker")
		var start tracker.NativeRunEvent
		var comment, workpad tracker.NativeComment
		var version tracker.ChangeVersion
		changePath := f.Path
		if !f.Issue.LastActivityAt.Equal(clock.Now()) {
			t.Fatalf("creation activity = %s, want %s", f.Issue.LastActivityAt, clock.Now())
		}
		for index, test := range []struct {
			name        string
			editsIssue  bool
			linkedEvent bool
			apply       func(*testing.T, tracker.NativeIssue)
		}{
			{"issue edit", true, false, func(t *testing.T, issue tracker.NativeIssue) {
				title := "Activity edit"
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPatch, path, f.Token, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: t.Name()}, ExpectedRevision: issue.Revision, Title: &title}), http.StatusOK)
			}},
			{"lane move", true, false, func(t *testing.T, issue tracker.NativeIssue) {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/workflow", f.Token, tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: t.Name()}, ExpectedRevision: issue.Revision, State: "In Progress", Reason: "user_requested"}), http.StatusOK)
			}},
			{"comment", false, false, func(t *testing.T, _ tracker.NativeIssue) {
				response := f.Hub.Request(t, http.MethodPost, path+"/comments", f.Token, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: t.Name()}, Body: "Activity comment"})
				hubfixture.RequireStatus(t, response, http.StatusOK)
				hubfixture.Decode(t, response, &comment)
			}},
			{"comment edit", false, false, func(t *testing.T, _ tracker.NativeIssue) {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPatch, path+"/comments/"+comment.ID, f.Token, tracker.UpdateComment{Mutation: tracker.Mutation{IdempotencyKey: t.Name()}, ExpectedRevision: comment.Revision, Body: "Edited activity comment"}), http.StatusOK)
			}},
			{"Workpad creation", false, false, func(t *testing.T, _ tracker.NativeIssue) {
				response := f.Hub.Request(t, http.MethodPost, path+"/comments", f.Token, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: t.Name()}, Body: "## Codex Workpad\nPlan: implement activity"})
				hubfixture.RequireStatus(t, response, http.StatusOK)
				hubfixture.Decode(t, response, &workpad)
			}},
			{"Workpad update", false, false, func(t *testing.T, _ tracker.NativeIssue) {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPatch, path+"/comments/"+workpad.ID, f.Token, tracker.UpdateComment{Mutation: tracker.Mutation{IdempotencyKey: t.Name()}, ExpectedRevision: workpad.Revision, Body: "## Codex Workpad\nValidation: activity verified"}), http.StatusOK)
			}},
			{"run start", false, false, func(t *testing.T, _ tracker.NativeIssue) {
				start = hubfixture.StartedEvent(claimNativeAttempt(t, f.Native, worker, "activity-machine", "activity-session", f.Issue.WorkItemID))
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/events", worker, start), http.StatusOK)
			}},
			{"run finish", false, false, func(t *testing.T, _ tracker.NativeIssue) {
				finish := start
				finish.Type, finish.IdempotencyKey, finish.Data.Sequence, finish.Data.Outcome = "run.finished", "activity-finish", 2, "succeeded"
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/events", worker, finish), http.StatusOK)
			}},
			{"change creation", false, true, func(t *testing.T, _ tracker.NativeIssue) {
				response := f.Hub.Request(t, http.MethodPost, path+"/changes", f.Token, tracker.CreateChange{Mutation: tracker.Mutation{IdempotencyKey: t.Name()}, Title: "Activity change", LinkedIssues: []tracker.NativeWorkItemID{linked.WorkItemID}})
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var change tracker.ChangeRequest
				hubfixture.Decode(t, response, &change)
				changePath = path + "/changes/" + change.ID
			}},
			{"change version", false, true, func(t *testing.T, _ tracker.NativeIssue) {
				input := hubfixture.ChangeInput()
				input.External = &tracker.ChangeExternalReference{Provider: "github", ID: "1", URL: pullRequestTestURL}
				response := f.Hub.Request(t, http.MethodPost, changePath+"/versions", f.Token, tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: t.Name()}, ChangeVersionInput: input})
				hubfixture.RequireStatus(t, response, http.StatusOK)
				hubfixture.Decode(t, response, &version)
			}},
			{"change discussion", false, true, func(t *testing.T, _ tracker.NativeIssue) {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, changePath+"/discussion", f.Token, tracker.DiscussChange{Mutation: tracker.Mutation{IdempotencyKey: t.Name()}, Body: "Activity discussion"}), http.StatusOK)
			}},
			{"change review", false, true, func(t *testing.T, _ tracker.NativeIssue) {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, changePath+"/versions/"+version.ID+"/reviews", f.Token, tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: t.Name()}, Decision: "approved"}), http.StatusOK)
			}},
			{"change check", false, true, func(t *testing.T, _ tracker.NativeIssue) {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, changePath+"/versions/"+version.ID+"/checks", f.Token, hubfixture.CheckResult(version)), http.StatusOK)
			}},
			{"PR event", false, true, func(t *testing.T, _ tracker.NativeIssue) {
				key := projectstore.GitHubPullRequestRefreshKey{ProjectID: f.Project.ID, ChangeID: version.ChangeID, Repository: "example/repo", Number: 1}
				if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					return w.(projectstore.GitHubPullRequestRefreshWriter).RequestGitHubPullRequests(t.Context(), []projectstore.GitHubPullRequestRefresh{{GitHubPullRequestRefreshKey: key, WorkItemID: f.Issue.WorkItemID, RequestedVersion: version.ID, RequestedHeadSHA: version.HeadSHA, RequestedAt: clock.Now()}})
				}); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
						owner := w.(projectstore.GitHubPullRequestRefreshWriter)
						current, err := owner.GitHubPullRequestRefresh(t.Context(), key)
						if err != nil {
							return err
						}
						return owner.CompleteGitHubPullRequestRefresh(t.Context(), current, projectstore.GitHubPullRequestObservation{Repository: key.Repository, Number: key.Number, HeadSHA: version.HeadSHA, SourceUpdatedAt: clock.Now(), ObservedAt: clock.Now(), State: "open", Mergeable: new(true), Checks: tracker.CheckSummary{Status: "completed", Conclusion: "success", Total: 1, Passed: 1}, Reviews: tracker.ReviewSummary{State: "known", Decision: "approved", Approvals: 1}})
					}); err != nil {
						t.Fatal(err)
					}
				}
			}},
			{"change landing", true, true, func(t *testing.T, _ tracker.NativeIssue) {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, changePath+"/versions/"+version.ID+"/landing", f.Token, tracker.LandChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: t.Name()}, MergeSHA: strings.Repeat("e", 40), BaseRef: "main", Method: "squash"}), http.StatusOK)
			}},
		} {
			t.Run(test.name, func(t *testing.T) {
				before := hubfixture.ReadWorkItem(t, f.Native, f.Issue.WorkItemID, "")
				clock.Advance(time.Duration(index+1) * 10 * time.Millisecond)
				test.apply(t, before)
				after := hubfixture.ReadWorkItem(t, f.Native, f.Issue.WorkItemID, "")
				wantUpdated := before.UpdatedAt
				if test.editsIssue {
					wantUpdated = clock.Now()
				}
				if !after.LastActivityAt.Equal(clock.Now()) || !after.UpdatedAt.Equal(wantUpdated) {
					t.Fatalf("activity = %s, updated = %s; want %s, %s", after.LastActivityAt, after.UpdatedAt, clock.Now(), wantUpdated)
				}
				linkedAfter := hubfixture.ReadWorkItem(t, f.Native, linked.WorkItemID, "")
				if test.linkedEvent && (!linkedAfter.LastActivityAt.Equal(clock.Now()) || !linkedAfter.UpdatedAt.Equal(linked.UpdatedAt)) {
					t.Fatalf("linked issue activity = %s, updated = %s", linkedAfter.LastActivityAt, linkedAfter.UpdatedAt)
				}
				if got := hubfixture.ReadWorkItem(t, f.Native, unrelated.WorkItemID, ""); !got.LastActivityAt.Equal(unrelated.LastActivityAt) {
					t.Fatalf("unrelated activity moved to %s", got.LastActivityAt)
				}
				var page tracker.NativeIssuePage
				hubfixture.Decode(t, f.Hub.Request(t, http.MethodGet, f.Base+"/work-items?include=work", f.Token, nil), &page)
				found := false
				for _, item := range page.Items {
					if item.WorkItemID == after.WorkItemID {
						found = true
						if !item.LastActivityAt.Equal(after.LastActivityAt) {
							t.Fatalf("list activity = %s, item activity = %s", item.LastActivityAt, after.LastActivityAt)
						}
					}
				}
				if !found || page.Work == nil {
					t.Fatal("list omitted the issue or work projection")
				}
				for _, item := range page.Work.Items {
					if item.WorkItemID == after.WorkItemID && !item.LastActivityAt.Equal(after.LastActivityAt) {
						t.Fatalf("compact activity = %s, item activity = %s", item.LastActivityAt, after.LastActivityAt)
					}
				}
				for _, item := range []operatortool.NativeItem{operatortool.NativeItemView(string(f.Project.ID), after), operatortool.NativeItemPage(string(f.Project.ID), tracker.Page[tracker.NativeIssue]{Items: []tracker.NativeIssue{after}}).Items[0]} {
					raw, err := json.Marshal(item)
					if err != nil {
						t.Fatal(err)
					}
					var fields map[string]json.RawMessage
					if err := json.Unmarshal(raw, &fields); err != nil || string(fields["last_activity_at"]) != strconv.Quote(hubapi.FormatHubTime(clock.Now())) {
						t.Fatalf("operator activity = %s, error = %v", fields["last_activity_at"], err)
					}
				}
			})
		}
		latest := hubfixture.ReadWorkItem(t, f.Native, f.Issue.WorkItemID, "").LastActivityAt
		for _, stamp := range []time.Time{latest.Add(-time.Nanosecond), latest.Truncate(time.Second), f.Issue.CreatedAt, latest} {
			before := hubfixture.ReadWorkItem(t, f.Native, f.Issue.WorkItemID, "")
			clock.Advance(stamp.Sub(clock.Now()))
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/comments", f.Token, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: "older-" + hubapi.FormatHubTime(stamp)}, Body: "Older activity"}), http.StatusOK)
			after := hubfixture.ReadWorkItem(t, f.Native, f.Issue.WorkItemID, "")
			if !after.LastActivityAt.Equal(before.LastActivityAt) || !after.UpdatedAt.Equal(before.UpdatedAt) {
				t.Fatalf("older event changed activity %s -> %s or updated %s -> %s", before.LastActivityAt, after.LastActivityAt, before.UpdatedAt, after.UpdatedAt)
			}
			title := "Older edit " + hubapi.FormatHubTime(stamp)
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPatch, path, f.Token, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "older-edit-" + hubapi.FormatHubTime(stamp)}, ExpectedRevision: after.Revision, Title: &title}), http.StatusOK)
			edited := hubfixture.ReadWorkItem(t, f.Native, f.Issue.WorkItemID, "")
			if !edited.LastActivityAt.Equal(latest) || !edited.UpdatedAt.Equal(stamp.Truncate(time.Microsecond)) {
				t.Fatalf("older edit activity = %s, updated = %s; want %s, %s", edited.LastActivityAt, edited.UpdatedAt, latest, stamp)
			}
		}
	})
}

func TestNativeEditKeepsQueueFactsWhenHubClockMovesBackward(t *testing.T) {
	t.Parallel()
	clock := hubtest.NewClock(time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC))
	f := hubfixture.NewNative(t, hubfixture.Open(t, hubfixture.Config{Clock: clock.Now}), "", "Example project")
	clock.Advance(time.Hour)
	first := f.Create(t, "first")
	clock.Advance(time.Minute)
	second := f.Create(t, "second")
	queue := func(t *testing.T) []claimstore.QueueEntry {
		t.Helper()
		var entries []claimstore.QueueEntry
		if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			for _, item := range []tracker.NativeIssue{first, second} {
				entry, err := r.QueueEntry(t.Context(), f.Project.ID, item.WorkItemID, string(f.Project.ID))
				if err != nil {
					return err
				}
				entries = append(entries, entry)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return entries
	}
	edit := func(t *testing.T, at time.Time, key string) {
		t.Helper()
		clock.Advance(at.Sub(clock.Now()))
		current := hubfixture.ReadWorkItem(t, f, first.WorkItemID, "")
		title := "Edited at " + hubapi.FormatHubTime(at)
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPatch, f.Base+"/work-items/"+string(first.WorkItemID), f.Token, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: key}, ExpectedRevision: current.Revision, Title: &title}), http.StatusOK)
		if edited := hubfixture.ReadWorkItem(t, f, first.WorkItemID, ""); edited.Title != title || edited.Revision != current.Revision+1 {
			t.Fatalf("edit at %s committed title=%q revision=%d", at, edited.Title, edited.Revision)
		}
	}
	for _, test := range []struct {
		name        string
		at          time.Time
		wantUpdated time.Time
	}{
		{"before queue creation", first.CreatedAt.Add(-30 * time.Minute), first.CreatedAt},
		{"after queue creation", first.CreatedAt.Add(10 * time.Minute), first.CreatedAt.Add(10 * time.Minute)},
		{"before previous update", first.CreatedAt.Add(5 * time.Minute), first.CreatedAt.Add(10 * time.Minute)},
	} {
		t.Run(test.name, func(t *testing.T) {
			edit(t, test.at, strings.ReplaceAll(test.name, " ", "-"))
			entries := queue(t)
			if !entries[0].CreatedAt.Equal(first.CreatedAt) || !entries[0].UpdatedAt.Equal(test.wantUpdated) || entries[0].State != "Todo" {
				t.Fatalf("edited queue entry created=%s updated=%s state=%s; want created=%s updated=%s", entries[0].CreatedAt, entries[0].UpdatedAt, entries[0].State, first.CreatedAt, test.wantUpdated)
			}
			if !entries[1].CreatedAt.Equal(second.CreatedAt) || !entries[1].UpdatedAt.Equal(second.CreatedAt) || !entries[0].CreatedAt.Before(entries[1].CreatedAt) {
				t.Fatalf("queue order changed: first created=%s second created=%s updated=%s", entries[0].CreatedAt, entries[1].CreatedAt, entries[1].UpdatedAt)
			}
		})
	}
}

func TestNativeImportsAndAdministrationBoundaries(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	sourceTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	request := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "import"}, Title: "Imported issue", Body: "Complete body" + hubfixture.IssueContractSections, State: "Todo", Provenance: &tracker.Provenance{Provider: "github", ExternalID: "external-issue", AuthorID: "source-author", CreatedAt: sourceTime, UpdatedAt: sourceTime, ObservedAt: sourceTime.Add(time.Hour)}}
	response := f.Hub.Request(t, http.MethodPost, f.Base+"/work-items", f.Token, request)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var issue tracker.NativeIssue
	hubfixture.Decode(t, response, &issue)
	request.IdempotencyKey = "reimport"
	response = f.Hub.Request(t, http.MethodPost, f.Base+"/work-items", f.Token, request)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var repeated tracker.NativeIssue
	hubfixture.Decode(t, response, &repeated)
	if repeated.WorkItemID != issue.WorkItemID || len(repeated.ExternalReferences) != 1 || repeated.Actor.PrincipalID == "source-author" {
		t.Fatalf("reimport = %#v", repeated)
	}
	for _, test := range []struct {
		name, path string
		want       int
	}{
		{"issue version", f.Base + "/work-items/" + string(issue.WorkItemID) + "/versions/1", http.StatusOK},
		{"invalid version", f.Base + "/work-items/" + string(issue.WorkItemID) + "/versions/0", http.StatusUnprocessableEntity},
		{"missing version", f.Base + "/work-items/" + string(issue.WorkItemID) + "/versions/2", http.StatusNotFound},
		{"instance administration", "/api/v2/organizations", http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, test.path, f.Token, nil), test.want)
		})
	}
	response = f.Hub.Request(t, http.MethodPost, "/api/v1/tokens", hubfixture.AdminToken, map[string]any{"name": "tenant-admin", "scope": "admin"})
	hubfixture.RequireStatus(t, response, http.StatusNotFound)
	rawToken, err := apikey.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	tokenID := hubapi.NewID("token")
	now := f.Hub.Now().UTC().Truncate(time.Microsecond)
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		return w.CreateAccessCredential(t.Context(), accessstore.Credential{
			OrganizationID: f.Project.OrganizationID,
			ID:             tokenID,
			Name:           "tenant-admin",
			Hash:           apikey.HashToken(rawToken),
			Scope:          string(hubapi.APIScopeAdmin),
			KeyScope:       "admin",
			ProjectAccess:  "selected",
			Kind:           "service",
			CreatedAt:      now,
			UpdatedAt:      now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, "/api/v2/tokens/"+tokenID+"/grants", hubfixture.AdminToken, map[string]any{"organization_id": f.Project.OrganizationID, "project_id": f.Project.ID}), http.StatusNoContent)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, "/api/v2/organizations", rawToken, nil), http.StatusForbidden)
	worker := f.Worker(t, "import-denied-worker")
	request.IdempotencyKey = "worker-import"
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items", worker, request), http.StatusUnprocessableEntity)
}

func TestNativeConcurrentDependencyCycle(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	a, b := f.Create(t, "a"), f.Create(t, "b")
	start := make(chan struct{})
	results := make(chan int, 2)
	var wg sync.WaitGroup
	for _, pair := range [][2]tracker.NativeIssue{{a, b}, {b, a}} {
		wg.Go(func() {
			<-start
			request := tracker.DependencyMutation{Mutation: tracker.Mutation{IdempotencyKey: string(pair[0].WorkItemID)}, ExpectedRevision: 1, RelatedWorkItemID: pair[1].WorkItemID, Operation: "add"}
			response := f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(pair[0].WorkItemID)+"/dependencies", f.Token, request)
			results <- response.Code
		})
	}
	close(start)
	wg.Wait()
	close(results)
	counts := map[int]int{}
	for status := range results {
		counts[status]++
	}
	if counts[http.StatusOK] != 1 || counts[http.StatusUnprocessableEntity] != 1 {
		t.Fatalf("concurrent graph results = %v", counts)
	}
}

func TestNativeTenantIsolationAndCursorBinding(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	one := f.Create(t, "one")
	f.Create(t, "two")
	otherProject := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "same-org")
	other := otherProject.Create(t, "other-project-issue")
	response := f.Hub.Request(t, http.MethodPost, "/api/v2/organizations", hubfixture.AdminToken, map[string]any{"name": "Other tenant"})
	hubfixture.RequireStatus(t, response, http.StatusCreated)
	var organization struct {
		ID tracker.OrganizationID `json:"organization_id"`
	}
	hubfixture.Decode(t, response, &organization)
	otherTenant := hubfixture.NewNative(t, f.Hub, organization.ID, "tenant-two")
	foreign := otherTenant.Create(t, "foreign")
	f.Hub.RefreshBoard(t, f.Project.OrganizationID)
	f.Hub.RefreshBoard(t, organization.ID)
	response = f.Hub.Request(t, http.MethodGet, f.Base+"/work-items?limit=1", f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var page tracker.Page[tracker.NativeIssue]
	hubfixture.Decode(t, response, &page)
	if page.NextCursor == "" || len(page.Items) != 1 {
		t.Fatalf("page = %#v", page)
	}
	for _, test := range []struct {
		name, path, token string
		want              int
	}{
		{"next page", f.Base + "/work-items?limit=1&cursor=" + url.QueryEscape(page.NextCursor), f.Token, http.StatusOK},
		{"query changed", f.Base + "/work-items?state=Done&cursor=" + url.QueryEscape(page.NextCursor), f.Token, http.StatusUnprocessableEntity},
		{"project cursor", otherProject.Base + "/work-items?cursor=" + url.QueryEscape(page.NextCursor), otherProject.Token, http.StatusUnprocessableEntity},
		{"tenant cursor", otherTenant.Base + "/work-items?cursor=" + url.QueryEscape(page.NextCursor), otherTenant.Token, http.StatusUnprocessableEntity},
		{"guessed project", otherProject.Base + "/work-items/" + string(other.WorkItemID), f.Token, http.StatusNotFound},
		{"guessed tenant", otherTenant.Base + "/work-items/" + string(foreign.WorkItemID), f.Token, http.StatusUnauthorized},
		{"guessed item", f.Base + "/work-items/" + string(foreign.WorkItemID), f.Token, http.StatusNotFound},
		{"guessed comments", f.Base + "/work-items/" + string(other.WorkItemID) + "/comments", f.Token, http.StatusNotFound},
		{"v1 downgrade", "/api/v1/work-items", f.Token, http.StatusNotFound},
		{"bad cursor", f.Base + "/work-items?cursor=modified.invalid", f.Token, http.StatusUnprocessableEntity},
		{"malformed list query", f.Base + "/work-items?label=bug%ZZ", f.Token, http.StatusUnprocessableEntity},
		{"malformed comment query", f.Base + "/work-items/" + string(one.WorkItemID) + "/comments?cursor=%ZZ", f.Token, http.StatusUnprocessableEntity},
		{"malformed history query", f.Base + "/work-items/" + string(one.WorkItemID) + "/history?cursor=%ZZ", f.Token, http.StatusUnprocessableEntity},
		{"malformed attempts query", f.Base + "/work-items/" + string(one.WorkItemID) + "/attempts?cursor=%ZZ", f.Token, http.StatusUnprocessableEntity},
	} {
		t.Run(test.name, func(t *testing.T) {
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, test.path, test.token, nil), test.want)
		})
	}
	var legacyID int64
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		item, err := r.WorkItem(t.Context(), f.Project.ID, one.WorkItemID)
		legacyID = item.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, fmt.Sprintf("/api/v1/work-items/%d", legacyID), hubfixture.AdminToken, nil), http.StatusNotFound)
}

func TestNativeClaimRefusesWorkBlockedByHiddenDependency(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, runnerScope string
		crossProject      bool
	}{
		{"hidden=true", "projects", true},
		{"hidden=false", "projects", false},
		{"organization runner", "organization", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
			f := hubfixture.NewNative(t, hubfixture.Open(t, hubfixture.Config{Clock: func() time.Time { return now }}), "", "hidden-blocker-claim")
			owner := f
			if test.crossProject {
				owner = hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "private-blocker")
			}
			r := hubfixture.PrepareRunnerForScope(t, f, test.runnerScope, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
			r.Enroll(t)
			r.ReportCapacity(t)
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
			issue := f.Create(t, "blocked work")
			blocker := owner.Create(t, "blocker")
			request := tracker.DependencyMutation{Mutation: tracker.Mutation{IdempotencyKey: "blocker"}, ExpectedRevision: 1, RelatedWorkItemID: blocker.WorkItemID, Operation: "add"}
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(issue.WorkItemID)+"/dependencies", hubfixture.AdminToken, request), http.StatusOK)
			hidden := test.crossProject && test.runnerScope == "projects"
			if hidden {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, owner.Base+"/work-items/"+string(blocker.WorkItemID), r.Redemption.Credential, nil), http.StatusNotFound)
			} else if test.crossProject {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, owner.Base+"/work-items/"+string(blocker.WorkItemID), r.Redemption.Credential, nil), http.StatusOK)
			}
			claim := tracker.NativeClaim{PolicyID: hubfixture.Policy().ID, WorkItemID: issue.WorkItemID, MachineID: r.Binding.MachineID, SessionID: "work", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}}
			refused := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", r.Redemption.Credential, claim)
			hubfixture.RequireCode(t, refused, http.StatusConflict, "no_claimable_work")
			if current := hubfixture.ReadWorkItem(t, f, issue.WorkItemID, ""); current.State != "Todo" || current.Revision != issue.Revision+1 {
				t.Fatalf("refused claim moved the dependent: state=%q revision=%d", current.State, current.Revision)
			}
			if hidden {
				if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					item, err := w.WorkItem(t.Context(), owner.Project.ID, blocker.WorkItemID)
					if err != nil {
						return err
					}
					item.WorkflowStateName = new("Done")
					_, err = w.UpdateWorkItem(t.Context(), item)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				done := tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "blocker-done"}, ExpectedRevision: blocker.Revision, State: "Done", Reason: "user_requested"}
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, owner.Base+"/work-items/"+string(blocker.WorkItemID)+"/workflow", owner.Token, done), http.StatusOK)
			}
			claimed := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", r.Redemption.Credential, claim)
			hubfixture.RequireStatus(t, claimed, http.StatusOK)
			var lease tracker.NativeLease
			hubfixture.Decode(t, claimed, &lease)
			if lease.WorkItemID != issue.WorkItemID {
				t.Fatalf("claimed %s, want %s", lease.WorkItemID, issue.WorkItemID)
			}
			if lease.NativeClaimDependencyFacts == nil || !lease.DependencyReady {
				t.Fatal("claim did not report dependency readiness")
			}
			if len(lease.Blockers) != 0 {
				t.Fatalf("ready lease returned %d blockers", len(lease.Blockers))
			}
		})
	}
}
