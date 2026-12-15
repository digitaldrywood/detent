package githubimport_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	chatpkg "github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/config"
	githubconnector "github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/githubcontract"
	"github.com/digitaldrywood/detent/internal/hubserver/githubimport"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/issueorigin"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestGitHubBatchIntakeRetryAndNativeOwnership(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                                                         string
		closed, rateLimit, mcp, importDisabled, integration, partial bool
		projectLane                                                  string
		unmapped                                                     bool
	}{
		{name: "partial import and native edit"},
		{name: "429 after first import", rateLimit: true},
		{name: "explicit mixed open and closed history", closed: true},
		{name: "MCP bounded intake receipts and authority", mcp: true},
		{name: "manual import disabled", importDisabled: true},
		{name: "corrected project mapping for precreated issue", projectLane: "Backlog"},
		{name: "corrected dispatchable project mapping requires confirmation", projectLane: "Todo"},
		{name: "corrected unmapped project status uses destination", projectLane: "Backlog", unmapped: true},
		{name: "recorded integration actor destination correction", projectLane: "Backlog", integration: true},
		{name: "partial source discussion", partial: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var f *batchFixture
			if test.integration {
				f = newHostedBatchFixture(t, true)
				f.commandToken = seedBatchServiceKey(t, f)
			} else {
				f = newBatchFixture(t)
			}
			f.preview(t, test.closed)
			integrationActor := ""
			if test.integration {
				integrationActor = f.batch.RequestedBy.PrincipalID
				if f.batch.RequestedBy.Kind != "integration" {
					t.Fatalf("service key actor=%+v", f.batch.RequestedBy)
				}
			}
			if test.projectLane != "" {
				f.batch.Discovery.ProjectV2 = &tracker.GitHubProjectV2Source{ID: "PVT_source", StatusLanes: map[string]string{"Ready": "Blocked"}}
				for index := range f.batch.Page.Issues {
					f.batch.Page.Issues[index].ProjectStatus = "Ready"
				}
				f.save(t)
			}
			if test.importDisabled {
				if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
					project, err := writer.ProjectRecord(t.Context(), f.Project.ID)
					if err != nil {
						return err
					}
					project.Settings.Intake = "disabled"
					_, err = writer.UpdateProjectRecord(t.Context(), project)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}, Destination: "Backlog"}, http.StatusUnprocessableEntity)
				if f.itemCount(t) != 0 || f.heartbeat(t) != nil {
					t.Fatal("disabled import created issues or assigned intake")
				}
				return
			}
			if test.mcp {
				exerciseBatchMCP(t, f)
				return
			}
			f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12, 12, 13, 14}, Destination: "Todo"}, http.StatusUnprocessableEntity)
			f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12, 12, 13, 14}, Destination: "Backlog"}, http.StatusOK)
			if len(f.batch.Items) != 3 || f.batch.Destination != "Backlog" {
				t.Fatalf("selection=%+v", f.batch)
			}
			f.backend.failures[13] = githubconnector.ErrNotFound
			if test.partial {
				delete(f.backend.failures, 13)
				f.backend.partial[13] = true
			}
			if test.rateLimit {
				f.backend.failures[13] = &githubconnector.StatusError{StatusCode: 429, RetryAfter: time.Hour, Err: githubconnector.ErrRateLimited}
			}
			if err := f.advance(t); err != nil {
				t.Fatal(err)
			}
			if f.batch.Items[0].Status != "completed" || f.batch.Items[1].Status != "failed" || f.batch.Items[1].WorkItemID == "" || f.batch.Status != "finished" {
				t.Fatalf("partial progress=%+v", f.batch)
			}
			if want := "completed"; test.rateLimit {
				if f.batch.Items[2].Status != "failed" || f.batch.Items[2].RetryAt == "" {
					t.Fatalf("throttle lost remaining item: %+v", f.batch.Items[2])
				}
			} else if f.batch.Items[2].Status != want {
				t.Fatalf("later valid item did not progress: %+v", f.batch.Items[2])
			}
			revision := f.batch.Revision
			f.restart(t)
			if f.batch.Revision != revision || f.batch.Items[0].Status != "completed" {
				t.Fatalf("lost checkpoints after restart: %+v", f.batch)
			}
			id := f.batch.Items[1].WorkItemID
			native := f.issue(t, id)
			title, body := "Native task title", "Native body during retry"
			if test.projectLane == "Todo" {
				body += hubfixture.IssueContractSections
			}
			editToken := f.Token
			if f.commandToken != "" {
				editToken = f.commandToken
			}
			response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPatch, f.Base+"/work-items/"+string(id), editToken, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "native-edit"}, ExpectedRevision: native.Revision, Title: &title, Body: &body})
			hubfixture.RequireStatus(t, response, http.StatusOK)
			if test.rateLimit {
				f.command(t, tracker.GitHubBatchCommand{Action: "retry"}, http.StatusUnprocessableEntity)
				f.clock.Advance(2 * time.Hour)
			}
			retry := tracker.GitHubBatchCommand{Action: "retry"}
			if test.projectLane != "" {
				retry.ProjectV2 = &tracker.GitHubProjectV2Source{ID: "PVT_source", StatusLanes: map[string]string{"Ready": test.projectLane}}
				if test.unmapped {
					retry.ProjectV2.StatusLanes = map[string]string{"Other": "Blocked"}
				}
				if test.projectLane == "Todo" {
					f.command(t, retry, http.StatusUnprocessableEntity)
					if got := f.issue(t, id); got.State != "Blocked" || f.batch.Items[1].Status != "failed" {
						t.Fatalf("unconfirmed retry changed issue: %+v", got)
					}
					retry.AllowDispatch = true
				}
			}
			delete(f.backend.failures, 13)
			delete(f.backend.partial, 13)
			f.command(t, retry, http.StatusOK)
			if err := f.advance(t); err != nil {
				t.Fatal(err)
			}
			native = f.issue(t, id)
			wantLane := "Backlog"
			if test.projectLane != "" {
				wantLane = test.projectLane
				for _, index := range []int{0, 2} {
					completed := f.issue(t, f.batch.Items[index].WorkItemID)
					if completed.State != "Blocked" || f.batch.Items[index].Status != "completed" {
						t.Fatalf("retry remapped completed issue: %+v", completed)
					}
				}
				unmapped := f.batch.Items[1].UnmappedProjectStatus
				if (unmapped != nil) != test.unmapped || test.unmapped && *unmapped != "Ready" {
					t.Fatalf("unmapped status=%+v", f.batch.Items[1])
				}
			}
			if native.WorkItemID != id || native.Title != title || native.Body != body || native.State != wantLane || native.LinkedSource.Status != "complete" {
				t.Fatalf("native ownership=%+v", native)
			}
			if test.integration {
				var events []eventstore.Event
				if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
					var err error
					events, err = reader.Events(t.Context(), f.Project.ID, id, 0, 100)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if !slices.ContainsFunc(events, func(event eventstore.Event) bool {
					return event.Type == "workflow.transitioned" && event.ActorKind == "integration" && event.ActorPrincipalID == integrationActor
				}) {
					t.Fatalf("routing rewrote recorded actor: %+v", events)
				}
			}
			if comments, count := f.commentCount(t, id), f.itemCount(t); comments != 1 || count != 3 {
				t.Fatalf("comments=%d issues=%d", comments, count)
			}
			for range 3 {
				if f.heartbeat(t) != nil {
					t.Fatal("completed Hub intake assigned runner work")
				}
			}
			f.preview(t, test.closed)
			f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12, 13, 14}, Destination: "Todo", AllowDispatch: true}, http.StatusOK)
			if err := f.advance(t); err != nil {
				t.Fatal(err)
			}
			for _, item := range f.batch.Items {
				if item.Status != "skipped" {
					t.Fatalf("duplicate=%+v", item)
				}
			}
		})
	}
}

func exerciseBatchMCP(t *testing.T, f *batchFixture) {
	t.Helper()
	mcpCall := hubfixture.MCP(t, f.Hub.Handler(), hubfixture.MCPPath(f.Project.OrganizationID), hubfixture.AdminToken)
	f.batch.Error = "provider credential-secret"
	f.batch.Page.Issues[0].Body = strings.Repeat("preview body", 30000)
	f.save(t)
	input := operatortool.GitHubBatchInput{Revision: f.batch.Revision, Action: "apply", Numbers: []int{12, 13, 14}, Destination: "Todo"}
	denied := hubfixture.MCPData(t, mcpCall("tools/call", "command_git_hub_batch", map[string]any{"project_id": string(f.Project.ID), "request_id": "dispatch-preview", "input": input}), true)
	if !strings.Contains(string(denied), "Select a destination and explicitly confirm any dispatchable lane") {
		t.Fatalf("unconfirmed dispatch=%s", denied)
	}
	input.Destination = "Backlog"
	applyArgs := map[string]any{"project_id": string(f.Project.ID), "request_id": "batch-apply", "input": input}
	applyRaw := hubfixture.MCPData(t, mcpCall("tools/call", "command_git_hub_batch", applyArgs), false)
	var a chatpkg.Action
	if err := json.Unmarshal(applyRaw, &a); err != nil || a.Status != chatpkg.ActionSucceeded || strings.Contains(a.Result, "credential-secret") || strings.Contains(a.Result, `"body"`) {
		t.Fatalf("batch apply=%+v err=%v", a, err)
	}
	stored := f.loadBatchState(t)
	if !stored.RequireAdminKey {
		t.Fatalf("MCP intake lost existing admin-key authority: %+v", stored)
	}
	reconnected := hubfixture.MCP(t, f.Hub.Handler(), hubfixture.MCPPath(f.Project.OrganizationID), hubfixture.AdminToken)
	var replay chatpkg.Action
	if err := json.Unmarshal(hubfixture.MCPData(t, reconnected("tools/call", "command_git_hub_batch", applyArgs), false), &replay); err != nil || replay.Result != a.Result {
		t.Fatalf("batch replay=%+v err=%v", replay, err)
	}
	input.Numbers = []int{12}
	hubfixture.MCPData(t, reconnected("tools/call", "command_git_hub_batch", map[string]any{"project_id": string(f.Project.ID), "request_id": "batch-apply", "input": input}), true)
	readRaw := hubfixture.MCPData(t, mcpCall("tools/call", "get_git_hub_batch", map[string]any{"project_id": string(f.Project.ID), "limit": 1}), false)
	if strings.Contains(string(readRaw), "credential-secret") || strings.Contains(string(readRaw), `"body"`) || !strings.Contains(string(readRaw), `"next_cursor":"1"`) {
		t.Fatalf("batch page=%s", readRaw)
	}
	var envelope struct {
		Data struct {
			Batch struct {
				Items []any `json:"items"`
				Page  struct {
					Issues []struct {
						Number int    `json:"number"`
						Title  string `json:"title"`
						Status string `json:"status"`
					} `json:"issues"`
				} `json:"page"`
			} `json:"batch"`
		} `json:"data"`
	}
	if err := json.Unmarshal(readRaw, &envelope); err != nil || len(envelope.Data.Batch.Items) != 1 || len(envelope.Data.Batch.Page.Issues) != 1 {
		t.Fatalf("batch bounds=%s err=%v", readRaw, err)
	}
	preview := envelope.Data.Batch.Page.Issues[0]
	if preview.Number != f.batch.Page.Issues[0].Number || preview.Title != f.batch.Page.Issues[0].Title || preview.Status != "open" {
		t.Fatalf("batch preview=%+v", preview)
	}
	storedBatch := f.loadBatchState(t)
	if storedBatch.Page.Issues[0].Body != strings.Repeat("preview body", 30000) {
		t.Fatalf("stored batch preview body changed")
	}
	hubfixture.MCPData(t, mcpCall("tools/call", "command_git_hub_batch", map[string]any{"project_id": string(f.Project.ID), "request_id": "stale-batch", "input": input}), true)
	other := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "other-batch")
	otherRaw := hubfixture.MCPData(t, mcpCall("tools/call", "get_git_hub_batch", map[string]any{"project_id": string(other.Project.ID)}), false)
	if strings.Contains(string(otherRaw), f.batch.ID) {
		t.Fatalf("cross-project batch=%s", otherRaw)
	}
}

func TestGitHubBatchDiscoveryFailureAndSourceValidation(t *testing.T) {
	t.Parallel()
	f := newBatchFixture(t)
	f.backend.discoveryError = githubconnector.ErrNotFound
	f.command(t, tracker.GitHubBatchCommand{Action: "discover", Labels: []string{"enhancement"}}, http.StatusOK)
	if err := f.advance(t); err == nil || f.batch.Status != "discovery_failed" || f.batch.Error == "" {
		t.Fatalf("discovery failure=%+v error=%v", f.batch, err)
	}
	if f.heartbeat(t) != nil {
		t.Fatal("private access failure assigned runner polling")
	}
	f.backend.discoveryError = nil
	f.command(t, tracker.GitHubBatchCommand{Action: "retry"}, http.StatusOK)
	for _, test := range []struct {
		name string
		page tracker.GitHubDiscoveryPage
	}{
		{"closed source", tracker.GitHubDiscoveryPage{Total: 1, Issues: []tracker.GitHubIssuePreview{previewIssue(12, true)}}},
		{"duplicate source", tracker.GitHubDiscoveryPage{Total: 2, Issues: []tracker.GitHubIssuePreview{previewIssue(12, false), previewIssue(12, false)}}},
		{"stationary cursor", tracker.GitHubDiscoveryPage{Total: 2, NextCursor: "", Issues: []tracker.GitHubIssuePreview{{ID: "I_12", URL: "https://github.com/other/repository/issues/12", Number: 12, Title: "Foreign"}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f.backend.pages[""] = test.page
			f.clock.Advance(time.Hour)
			if err := f.advance(t); err == nil {
				t.Fatal("invalid discovery accepted")
			}
			if len(f.batch.Page.Issues) != 0 {
				t.Fatal("invalid page changed durable preview")
			}
		})
	}
	f.backend.pages[""] = tracker.GitHubDiscoveryPage{Total: 1, Issues: []tracker.GitHubIssuePreview{previewIssue(12, false)}}
	f.clock.Advance(time.Hour)
	if err := f.advance(t); err != nil {
		t.Fatal(err)
	}
	f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{999}}, http.StatusUnprocessableEntity)
	f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}, Destination: "Todo", AllowDispatch: true}, http.StatusOK)
	snapshot := batchSnapshot(12)
	snapshot.Provenance.ExternalID = "I_wrong"
	f.backend.snapshots[12] = snapshot
	if err := f.advance(t); err != nil {
		t.Fatal(err)
	}
	if f.batch.Items[0].Status != "failed" || !strings.Contains(f.batch.Items[0].Error, "stable source identity") {
		t.Fatalf("mismatched snapshot accepted: %+v", f.batch.Items[0])
	}
	request := tracker.GitHubBatchResult{Mutation: tracker.Mutation{IdempotencyKey: "unassigned-result"}, BatchID: f.batch.ID, Revision: f.batch.Revision, Number: 12, Snapshot: &snapshot}
	hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/onboarding/issue-intake/result", f.runner.Credential.Token, request), http.StatusNotFound)
	t.Run("partial discovery does not become a complete preview", func(t *testing.T) {
		current := newBatchFixture(t)
		current.backend.pages[""] = tracker.GitHubDiscoveryPage{}
		current.backend.discoveryGaps = true
		current.command(t, tracker.GitHubBatchCommand{Action: "discover"}, http.StatusOK)
		if err := current.advance(t); err == nil || current.batch.Status != "discovery_failed" || current.batch.Error == "" || len(current.batch.Items) != 0 {
			t.Fatalf("partial discovery=%+v error=%v", current.batch, err)
		}
		current.command(t, tracker.GitHubBatchCommand{Action: "retry"}, http.StatusOK)
		current.backend.discoveryGaps = false
		if err := current.advance(t); err != nil || current.batch.Status != "preview" {
			t.Fatalf("discovery recovery=%+v error=%v", current.batch, err)
		}
	})
}

func TestGitHubBatchRunnerOperations(t *testing.T) {
	t.Parallel()
	for _, runner := range []string{"", "missing-runner"} {
		t.Run(runner, func(t *testing.T) {
			f := newBatchFixture(t)
			f.backend.pages[""] = tracker.GitHubDiscoveryPage{}
			f.command(t, tracker.GitHubBatchCommand{Action: "discover", RunnerID: runner}, http.StatusOK)
			if !f.batch.HubOwned || f.batch.RunnerID != "" || f.heartbeat(t) != nil {
				t.Fatalf("Hub intake depends on a worker transport: %+v", f.batch)
			}
			if err := f.advance(t); err != nil {
				t.Fatal(err)
			}
			response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/onboarding/issue-intake", f.runner.Credential.Token, tracker.GitHubBatchCommand{Mutation: tracker.Mutation{IdempotencyKey: "worker-command"}, Revision: f.batch.Revision, Action: "discover"})
			if response.Code == http.StatusOK {
				t.Fatal("runner obtained administrator intake authority")
			}
		})
	}
	t.Run("selection follows first requested occurrence", func(t *testing.T) {
		f := newBatchFixture(t)
		f.preview(t, false)
		f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{14, 12, 14, 13, 12}, Destination: "Backlog"}, http.StatusOK)
		numbers := make([]int, len(f.batch.Items))
		for index, item := range f.batch.Items {
			numbers[index] = item.Number
		}
		if !slices.Equal(numbers, []int{14, 12, 13}) {
			t.Fatalf("selection lost first occurrence or request order: %v", numbers)
		}
	})

	t.Run("runner transport without Hub import backend preserves full intake", func(t *testing.T) {
		f := newWorkerBatchFixture(t)
		f.workerPreview(t)
		f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12, 13, 14}, Destination: "Backlog"}, http.StatusOK)
		if err := f.advance(t); err != nil {
			t.Fatal(err)
		}
		task := f.heartbeat(t)
		if task == nil || len(task.Items) != 3 || task.Items[0].Number != 12 {
			t.Fatalf("worker selected page=%+v", task)
		}
		original := tracker.GitHubBatchResult{Mutation: tracker.Mutation{IdempotencyKey: "worker-source-first"}, BatchID: f.batch.ID, Revision: f.batch.Revision, Results: []tracker.GitHubBatchItemResult{{Number: 12, Snapshot: new(batchSnapshot(12))}, {Number: 13, Error: "Source context incomplete: private repository"}, {Number: 14, Snapshot: new(batchSnapshot(14))}}}
		response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/onboarding/issue-intake/result", f.runner.Credential.Token, original)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		first := response.Body.String()
		f.refresh(t)
		if f.batch.Items[0].Status != "completed" || f.batch.Items[1].Status != "failed" || f.batch.Items[2].Status != "completed" || f.itemCount(t) != 3 {
			t.Fatalf("worker partial import=%+v count=%d", f.batch, f.itemCount(t))
		}
		replay := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/onboarding/issue-intake/result", f.runner.Credential.Token, original)
		hubfixture.RequireStatus(t, replay, http.StatusOK)
		if replay.Body.String() != first {
			t.Fatalf("worker receipt replay changed: %s", replay.Body.String())
		}
		changed := original
		changed.Number = 99
		hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/onboarding/issue-intake/result", f.runner.Credential.Token, changed), http.StatusConflict)

		edited := f.issue(t, f.batch.Items[1].WorkItemID)
		title, body := "Native retry title", "Native retry body"
		hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPatch, f.Base+"/work-items/"+string(edited.WorkItemID), f.Token, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "worker-native-edit"}, ExpectedRevision: edited.Revision, Title: &title, Body: &body}), http.StatusOK)
		f.command(t, tracker.GitHubBatchCommand{Action: "retry", RunnerID: f.runner.Identity.RunnerID}, http.StatusOK)
		next := f.heartbeat(t)
		if next == nil || len(next.Items) != 1 || next.Items[0].Number != 13 {
			t.Fatalf("worker retry selection=%+v", next)
		}
		f.report(t, tracker.GitHubBatchResult{Number: 13, Snapshot: new(batchSnapshot(13))}, http.StatusOK)
		current := f.issue(t, edited.WorkItemID)
		if current.Title != title || current.Body != body || current.LinkedSource.Status != "complete" || f.commentCount(t, current.WorkItemID) != 1 || f.itemCount(t) != 3 {
			t.Fatalf("worker intake overwrote native content or duplicated data: %+v", current)
		}
		if task := f.heartbeat(t); task != nil {
			t.Fatalf("finished worker intake redelivered: %+v", task)
		}
	})
	t.Run("requester current authority fences delivery and writes", func(t *testing.T) {
		for _, fault := range []string{"credential revoked", "credential expired", "membership inactive", "project grant removed", "session revoked"} {
			t.Run(fault, func(t *testing.T) {
				first := newHostedBatchFixture(t, false)
				second := openSecondHostedBatchFixture(t, first, false, "https://second.example.test")
				second.commandToken = seedBatchServiceKey(t, second)
				if fault == "credential expired" {
					first.commandToken = seedBatchServiceKey(t, first, time.Minute)
				} else {
					first.commandToken = seedBatchServiceKey(t, first)
				}
				if fault == "session revoked" {
					first.sessionCookie = createBatchSession(t, first)
				}
				for _, current := range []*batchFixture{first, second} {
					current.workerPreview(t)
					current.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}, Destination: "Backlog"}, http.StatusOK)
					if err := current.advance(t); err != nil {
						t.Fatal(err)
					}
					if task := current.heartbeat(t); task == nil || len(task.Items) != 1 {
						t.Fatalf("valid requester did not deliver before fault: %+v", task)
					}
				}
				state := first.loadBatchState(t)
				before := state.Revision
				switch fault {
				case "credential expired":
					first.clock.Advance(2 * time.Minute)
				case "session revoked":
					if err := first.Hub.Repository.WriteTenant(t.Context(), first.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
						return writer.RevokeAccessSession(t.Context(), apikey.HashToken(first.sessionCookie), first.clock.Now())
					}); err != nil {
						t.Fatal(err)
					}
				default:
					if err := first.Hub.Repository.WriteTenant(t.Context(), first.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
						switch fault {
						case "credential revoked":
							key, err := writer.CredentialByHash(t.Context(), apikey.HashToken(first.commandToken))
							if err != nil {
								return err
							}
							return writer.RevokeAccessCredential(t.Context(), key.ID, first.clock.Now())
						case "membership inactive":
							member, err := writer.AccessMember(t.Context(), "user_"+string(first.Project.OrganizationID))
							if err != nil {
								return err
							}
							member.Active = false
							return writer.UpdateAccessMember(t.Context(), member)
						case "project grant removed":
							key, err := writer.CredentialByHash(t.Context(), apikey.HashToken(first.commandToken))
							if err != nil {
								return err
							}
							return writer.DeleteAccessTokenGrant(t.Context(), key.ID, first.Project.ID)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				if task := second.heartbeat(t); task == nil {
					t.Fatal("fault in first tenant removed unaffected tenant task")
				}
				if task := first.heartbeat(t); task != nil {
					t.Fatalf("revoked requesting authority delivered task: %+v", task)
				}
				if err := first.advanceNoRefresh(t, t.Context()); err == nil {
					t.Fatal("revoked requester authorized maintenance write")
				}
				rejected := hubfixture.Request(t, first.Hub.Handler(), http.MethodPost, first.Base+"/onboarding/issue-intake/result", first.runner.Credential.Token, tracker.GitHubBatchResult{Mutation: tracker.Mutation{IdempotencyKey: "revoked-requester-result"}, BatchID: state.ID, Revision: state.Revision, Number: 12, Snapshot: new(batchSnapshot(12))})
				if rejected.Code == http.StatusOK {
					t.Fatal("revoked requester authorized result write")
				}
				var row projectstore.IntakeBatch
				if err := first.Hub.Repository.ReadTenant(t.Context(), first.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
					var err error
					row, err = reader.(projectstore.IntakeBatchReader).ProjectIntakeBatch(t.Context(), first.Project.ID)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if row.Revision != before {
					t.Fatalf("requester fault changed batch revision=%d want=%d", row.Revision, before)
				}
				second.report(t, tracker.GitHubBatchResult{Number: 12, Snapshot: new(batchSnapshot(12))}, http.StatusOK)
				if second.batch.Status != "finished" {
					t.Fatalf("unaffected tenant did not finish: %+v", second.batch)
				}
			})
		}
	})

	for _, fault := range []string{"different runner", "runner revoked", "runner removed", "runner project grant removed", "checkout report expired"} {
		t.Run(fault, func(t *testing.T) {
			f := newWorkerBatchFixture(t)
			f.workerPreview(t)
			f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}, Destination: "Backlog"}, http.StatusOK)
			if err := f.advance(t); err != nil {
				t.Fatal(err)
			}
			before := f.batch.Revision
			token := f.runner.Credential.Token
			switch fault {
			case "different runner":
				other := hubtest.Runner(t, f.Hub.Repository, f.Project.OrganizationID, hubtest.RunnerOptions{Projects: []tracker.ProjectID{f.Project.ID}, Operations: []string{runnerauth.Read, runnerauth.Heartbeat}, DisplayName: "other", Capacity: 1, Now: f.clock.Now()})
				token = other.Credential.Token
			case "checkout report expired":
				f.clock.Advance(6 * time.Minute)
			default:
				if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
					identity, err := writer.RunnerIdentity(t.Context(), f.runner.Identity.RunnerID)
					if err != nil {
						return err
					}
					switch fault {
					case "runner revoked":
						return writer.RevokeAccessCredential(t.Context(), identity.TokenID, f.clock.Now())
					case "runner removed":
						return writer.RemoveRunnerIdentity(t.Context(), identity.RunnerID, f.clock.Now())
					default:
						return writer.DeleteAccessTokenGrant(t.Context(), identity.TokenID, f.Project.ID)
					}
				}); err != nil {
					t.Fatal(err)
				}
			}
			response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/onboarding/issue-intake/result", token, tracker.GitHubBatchResult{Mutation: tracker.Mutation{IdempotencyKey: "unassigned-worker-result"}, BatchID: f.batch.ID, Revision: before, Number: 12, Snapshot: new(batchSnapshot(12))})
			if response.Code == http.StatusOK {
				t.Fatal("invalid runner authority published source")
			}
			f.refresh(t)
			if f.batch.Revision != before || f.batch.Items[0].Status != "pending" || f.commentCount(t, f.batch.Items[0].WorkItemID) != 0 {
				t.Fatalf("invalid runner changed intake: %+v", f.batch)
			}
		})
	}

	for _, role := range []string{"owner", "admin", "member"} {
		t.Run("HTTP personal write key with "+role+" role", func(t *testing.T) {
			f := newHostedBatchFixture(t, false)
			f.commandToken = seedBatchPersonalWriteKey(t, f)
			var membership string
			if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
				member, err := writer.AccessMember(t.Context(), "user_"+string(f.Project.OrganizationID))
				if err != nil {
					return err
				}
				membership = member.MembershipID
				member.Role = role
				return writer.UpdateAccessMember(t.Context(), member)
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.provider.SetMembershipRole(t.Context(), membership, role); err != nil {
				t.Fatal(err)
			}
			if role == "member" {
				f.command(t, tracker.GitHubBatchCommand{Action: "discover", RunnerID: f.runner.Identity.RunnerID}, http.StatusForbidden)
				if f.itemCount(t) != 0 {
					t.Fatal("ordinary member created intake work")
				}
				return
			}
			f.workerPreview(t)
			f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}, Destination: "Backlog"}, http.StatusOK)
			state := f.loadBatchState(t)
			if state.RequireAdminKey {
				t.Fatal("HTTP owner/admin write key acquired MCP-only boundary")
			}
			f.report(t, tracker.GitHubBatchResult{Number: 12, Snapshot: new(batchSnapshot(12))}, http.StatusOK)
			if f.batch.Status != "finished" || f.itemCount(t) != 1 {
				t.Fatalf("HTTP administrator write key lost intake: %+v", f.batch)
			}
		})
	}

	t.Run("legacy payload requires current authorized adoption", func(t *testing.T) {
		f := newWorkerBatchFixture(t)
		f.workerPreview(t)
		f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}, Destination: "Backlog"}, http.StatusOK)
		batch := *f.batch
		expected := batch.Revision
		batch.Revision++
		raw, err := json.Marshal(testGitHubBatchRecord{GitHubBatch: batch})
		if err != nil {
			t.Fatal(err)
		}
		payload, err := eventstore.NewContent(f.details).PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: f.Project.OrganizationID}, raw)
		if err != nil {
			t.Fatal(err)
		}
		row := projectstore.IntakeBatch{ProjectID: f.Project.ID, ID: batch.ID, Revision: batch.Revision, Status: batch.Status, HubOwned: batch.HubOwned, Payload: payload}
		if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Background, func(w tenantstore.Writer) error {
			return w.(projectstore.IntakeBatchWriter).SaveProjectIntakeBatch(t.Context(), row, expected)
		}); err != nil {
			t.Fatal(err)
		}
		f.refresh(t)
		state := f.loadBatchState(t)
		if state.Issuer != nil {
			t.Fatalf("legacy payload decode=%+v", state)
		}
		if task := f.heartbeat(t); task != nil {
			t.Fatalf("legacy issuer fabricated: %+v", task)
		}
		if err := f.advance(t); err == nil {
			t.Fatal("legacy payload wrote without current issuer")
		}
		f.command(t, tracker.GitHubBatchCommand{Action: "retry", RunnerID: f.runner.Identity.RunnerID}, http.StatusOK)
		if task := f.heartbeat(t); task == nil || len(task.Items) != 1 {
			t.Fatalf("current adoption did not restore task: %+v", task)
		}
		f.report(t, tracker.GitHubBatchResult{Number: 12, Snapshot: new(batchSnapshot(12))}, http.StatusOK)
		if f.batch.Status != "finished" || f.itemCount(t) != 1 {
			t.Fatalf("legacy adoption incomplete: %+v", f.batch)
		}
	})
}

func TestGitHubBatchSkipsLinkedAndLegacyImportedIdentity(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"linked URL", "legacy source key", "stable provenance identity"} {
		t.Run(mode, func(t *testing.T) {
			f := newBatchFixture(t)
			var existing tracker.NativeIssue
			if mode == "linked URL" {
				f.backend.snapshots[12] = batchSnapshot(12)
				response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/work-items", hubfixture.AdminToken, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "prior-linked"}, GitHubIssueURL: previewIssue(12, false).URL})
				hubfixture.RequireStatus(t, response, http.StatusOK)
				hubfixture.Decode(t, response, &existing)
			} else {
				snapshot := batchSnapshot(12)
				response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/work-items", hubfixture.AdminToken, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "prior-import"}, Title: "Native edits on old import", Body: "Preserved", State: "Backlog", Provenance: &snapshot.Provenance})
				hubfixture.RequireStatus(t, response, http.StatusOK)
				hubfixture.Decode(t, response, &existing)
				if mode == "stable provenance identity" {
					var row corestore.WorkItem
					if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
						var err error
						row, err = r.WorkItem(t.Context(), f.Project.ID, existing.WorkItemID)
						return err
					}); err != nil {
						t.Fatal(err)
					}
					existing.Revision++
					raw, err := json.Marshal(existing)
					if err != nil {
						t.Fatal(err)
					}
					version, err := eventstore.NewContent(f.details).PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{OrganizationID: f.Project.OrganizationID, ProjectID: f.Project.ID, WorkItemID: existing.WorkItemID, RecordID: string(existing.WorkItemID), Revision: int64(existing.Revision)}, raw)
					if err != nil {
						t.Fatal(err)
					}
					if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
						row.NativeSourceKey = new("github:old-url")
						updated, err := writer.UpdateWorkItem(t.Context(), row)
						if err != nil {
							return err
						}
						if updated.Revision != int64(existing.Revision) {
							return corestore.ErrRevisionConflict
						}
						_, err = writer.CreateCollaborationVersion(t.Context(), version)
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			f.preview(t, false)
			before := len(f.backend.calls)
			f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}}, http.StatusOK)
			if err := f.advance(t); err != nil {
				t.Fatal(err)
			}
			if len(f.batch.Items) != 1 || f.batch.Items[0].Status != "skipped" || f.batch.Items[0].WorkItemID != existing.WorkItemID {
				t.Fatalf("duplicate result=%+v", f.batch.Items)
			}
			if len(f.backend.calls) != before || f.itemCount(t) != 1 {
				t.Fatalf("existing source fetched or duplicated: calls=%d/%d issues=%d", len(f.backend.calls), before, f.itemCount(t))
			}
			if got := f.issue(t, existing.WorkItemID); got.Title != existing.Title || got.Body != existing.Body {
				t.Fatalf("duplicate overwrote native content: %+v", got)
			}
		})
	}
}

func TestGitHubBatchHonorsFirstRunIntakeWithoutAnotherSourceRead(t *testing.T) {
	t.Parallel()
	f := newBatchFixture(t)
	f.preview(t, false)
	f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}, Destination: "Todo", AllowDispatch: true}, http.StatusOK)
	f.backend.failures[12] = githubconnector.ErrNotFound
	if err := f.advance(t); err != nil {
		t.Fatal(err)
	}
	id := f.batch.Items[0].WorkItemID
	if id == "" {
		t.Fatal("incomplete source lost its native identity")
	}
	hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/work-items/"+string(id)+"/source-intake", hubfixture.AdminToken, tracker.GitHubIntake{Mutation: tracker.Mutation{IdempotencyKey: "first-run-intake"}, Snapshot: batchSnapshot(12)}), http.StatusOK)
	f.command(t, tracker.GitHubBatchCommand{Action: "retry"}, http.StatusOK)
	before := len(f.backend.calls)
	if err := f.advance(t); err != nil {
		t.Fatal(err)
	}
	if f.batch.Status != "finished" || f.batch.Items[0].Status != "completed" || len(f.backend.calls) != before {
		t.Fatalf("first-run snapshot fetched again: %+v calls=%d/%d", f.batch, len(f.backend.calls), before)
	}
}

func TestHeartbeatDoesNotReconcileGitHubBatchItems(t *testing.T) {
	t.Parallel()
	f := newBatchFixture(t)
	f.preview(t, false)
	f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12, 13}, Destination: "Todo", AllowDispatch: true}, http.StatusOK)
	before, calls := f.batch.Revision, len(f.backend.calls)
	for range 3 {
		if f.heartbeat(t) != nil {
			t.Fatal("Hub intake assigned worker work")
		}
	}
	f.refresh(t)
	if f.batch.Revision != before || f.batch.Items[0].Status != "pending" || f.batch.Items[1].Status != "pending" || len(f.backend.calls) != calls {
		t.Fatalf("heartbeat reconciled intake: %+v", f.batch)
	}
	if err := f.advance(t); err != nil {
		t.Fatal(err)
	}
	if f.batch.Status != "finished" {
		t.Fatalf("maintenance did not reconcile intake: %+v", f.batch)
	}
	t.Run("worker heartbeat projects tasks without reconciling", func(t *testing.T) {
		f := newWorkerBatchFixture(t)
		f.workerPreview(t)
		f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12, 13}, Destination: "Todo", AllowDispatch: true}, http.StatusOK)
		before := f.batch.Revision
		for range 3 {
			task := f.heartbeat(t)
			if task == nil || len(task.Items) != 2 {
				t.Fatalf("worker heartbeat lost task: %+v", task)
			}
		}
		f.refresh(t)
		if f.batch.Revision != before || f.batch.Items[0].WorkItemID != "" || f.batch.Items[1].WorkItemID != "" || len(f.backend.calls) != 0 {
			t.Fatalf("worker heartbeat reconciled source: %+v", f.batch)
		}
		if err := f.advance(t); err != nil {
			t.Fatal(err)
		}
		if f.batch.Items[0].WorkItemID == "" || f.batch.Items[1].WorkItemID == "" {
			t.Fatalf("maintenance did not prepare worker selection: %+v", f.batch)
		}
	})

	t.Run("unavailable optional intake payload does not fail heartbeat", func(t *testing.T) {
		f := newWorkerBatchFixture(t)
		f.workerPreview(t)
		f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}, Destination: "Backlog"}, http.StatusOK)
		if task := f.heartbeat(t); task == nil || len(task.Items) != 1 {
			t.Fatalf("valid optional task=%+v", task)
		}
		var record projectstore.IntakeBatch
		if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
			var err error
			record, err = reader.(projectstore.IntakeBatchReader).ProjectIntakeBatch(t.Context(), f.Project.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		details := f.details
		raw := details.Take(record.Payload.PayloadObjectKey)
		t.Cleanup(func() { details.Set(record.Payload.PayloadObjectKey, raw) })
		f.clock.Advance(time.Minute)
		if task := f.heartbeat(t); task != nil {
			t.Fatalf("unavailable optional task leaked: %+v", task)
		}
		if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
			identity, err := reader.RunnerIdentity(t.Context(), f.runner.Identity.RunnerID)
			if err != nil {
				return err
			}
			if !identity.LastHeartbeatAt.Equal(f.clock.Now()) {
				t.Fatalf("optional payload failure lost heartbeat: %s want %s", identity.LastHeartbeatAt, f.clock.Now())
			}
			current, err := reader.(projectstore.IntakeBatchReader).ProjectIntakeBatch(t.Context(), f.Project.ID)
			if err != nil {
				return err
			}
			if current.Revision != record.Revision {
				t.Fatalf("optional read mutated batch: %d want %d", current.Revision, record.Revision)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		details.Set(record.Payload.PayloadObjectKey, raw)
		if task := f.heartbeat(t); task == nil || len(task.Items) != 1 {
			t.Fatalf("restored optional task did not recover: %+v", task)
		}
	})
}

func TestGitHubBatchExplicitRunnerReassignmentKeepsPendingSelection(t *testing.T) {
	t.Parallel()
	f := newBatchFixture(t)
	f.preview(t, false)
	f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}}, http.StatusOK)
	f.backend.failures[12] = githubconnector.ErrNotFound
	if err := f.advance(t); err != nil {
		t.Fatal(err)
	}
	f.command(t, tracker.GitHubBatchCommand{Action: "retry", RunnerID: "unrelated-runner"}, http.StatusOK)
	if !f.batch.HubOwned || f.batch.RunnerID != "" || len(f.batch.Items) != 1 || f.batch.Items[0].Number != 12 || f.batch.Items[0].Status != "pending" {
		t.Fatalf("retry lost Hub-owned selection: %+v", f.batch)
	}
	t.Run("worker assignment changes while selected native identity survives", func(t *testing.T) {
		f := newWorkerBatchFixture(t)
		f.workerPreview(t)
		f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}, Destination: "Backlog"}, http.StatusOK)
		if err := f.advance(t); err != nil {
			t.Fatal(err)
		}
		f.report(t, tracker.GitHubBatchResult{Number: 12, Error: "Source context incomplete: private repository"}, http.StatusOK)
		id := f.batch.Items[0].WorkItemID
		other := hubtest.Runner(t, f.Hub.Repository, f.Project.OrganizationID, hubtest.RunnerOptions{Projects: []tracker.ProjectID{f.Project.ID}, Operations: []string{runnerauth.Read, runnerauth.Heartbeat}, DisplayName: "other", Capacity: 1, Now: f.clock.Now()})
		old := f.runner
		f.runner = other
		f.heartbeat(t)
		f.command(t, tracker.GitHubBatchCommand{Action: "retry", RunnerID: other.Identity.RunnerID}, http.StatusOK)
		if f.batch.HubOwned || f.batch.RunnerID != other.Identity.RunnerID || len(f.batch.Items) != 1 || f.batch.Items[0].WorkItemID != id || f.batch.Items[0].Status != "pending" {
			t.Fatalf("reassignment lost selected identity: %+v", f.batch)
		}
		f.runner = old
		if task := f.heartbeat(t); task != nil {
			t.Fatalf("old runner retained reassigned work: %+v", task)
		}
		f.report(t, tracker.GitHubBatchResult{Number: 12, Snapshot: new(batchSnapshot(12))}, http.StatusNotFound)
		f.runner = other
		if task := f.heartbeat(t); task == nil || len(task.Items) != 1 {
			t.Fatalf("new runner lost pending selection: %+v", task)
		}
		f.report(t, tracker.GitHubBatchResult{Number: 12, Snapshot: new(batchSnapshot(12))}, http.StatusOK)
		if f.batch.Status != "finished" || f.itemCount(t) != 1 {
			t.Fatalf("reassignment did not converge: %+v", f.batch)
		}
	})
}

func TestGitHubBatchImportsDiscussionBeyondDefaultAPILimit(t *testing.T) {
	t.Parallel()
	f := newBatchFixture(t)
	f.preview(t, false)
	snapshot := batchSnapshot(12)
	snapshot.Comments = nil
	for index := range 40 {
		snapshot.Comments = append(snapshot.Comments, tracker.GitHubIssueComment{Body: fmt.Sprint("Comment ", index), Provenance: tracker.Provenance{Provider: "github", ExternalID: fmt.Sprint("C_", index), AuthorID: "example-author", CreatedAt: f.Hub.Config.Clock(), UpdatedAt: f.Hub.Config.Clock(), ObservedAt: f.Hub.Config.Clock()}})
	}
	f.backend.snapshots[12] = snapshot
	f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}}, http.StatusOK)
	if err := f.advance(t); err != nil {
		t.Fatal(err)
	}
	if count := f.commentCount(t, f.batch.Items[0].WorkItemID); count != 40 {
		t.Fatalf("discussion count=%d want40", count)
	}
	var cursors []string
	for _, call := range f.backend.calls {
		if call.Stage == "comments" {
			cursors = append(cursors, call.Cursor)
		}
	}
	if !slices.Equal(cursors, []string{"", "30"}) {
		t.Fatalf("discussion paging=%v", cursors)
	}
}

func TestGitHubBatchAppPagesAndPartialRetry(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		fail, restart bool
	}{{name: "100 issue page"}, {name: "invalid issue rolls back and retries", fail: true}, {name: "restart leaves import for background maintenance", restart: true}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newBatchFixture(t)
			reads := 0
			f.backend.customFetch = func(_ context.Context, request githubcontract.GitHubImportRequest) (githubcontract.GitHubImportPage, error) {
				reads++
				if request.Stage == "issue" {
					snapshot := batchSnapshot(request.IssueNumber)
					return githubcontract.GitHubImportPage{Issue: &githubcontract.IssueSource{Number: request.IssueNumber, URL: snapshot.URL, NodeID: snapshot.Provenance.ExternalID, Title: snapshot.Title, Body: snapshot.Body, AuthorID: snapshot.Provenance.AuthorID, CreatedAt: snapshot.Provenance.CreatedAt, UpdatedAt: snapshot.Provenance.UpdatedAt}}, nil
				}
				if request.Stage == "comments" {
					return githubcontract.GitHubImportPage{}, nil
				}
				if request.Stage != "batch" || request.Discovery == nil || !request.Discovery.Snapshots {
					t.Fatalf("source request=%+v", request)
				}
				page := tracker.GitHubDiscoveryPage{Total: 101}
				first, last := 1, 100
				if request.Discovery.Cursor != "" {
					first, last = 101, 101
				} else {
					page.NextCursor = "page2"
				}
				for number := first; number <= last; number++ {
					preview := previewIssue(number, false)
					snapshot := batchSnapshot(number)
					snapshot.Body = strings.Repeat("complete-source-body", 100) + hubfixture.IssueContractSections
					preview.Snapshot = &snapshot
					preview.Labels = []string{"bug", "phase:one"}
					if number%2 == 0 {
						preview.Labels = append(preview.Labels, "detent:backlog")
					} else {
						preview.Labels = append(preview.Labels, "detent:todo")
					}
					if test.fail && number == 50 {
						snapshot.Body = strings.Repeat("x", (256<<10)+1)
					}
					page.Issues = append(page.Issues, preview)
				}
				return githubcontract.GitHubImportPage{BatchPage: &page}, nil
			}
			f.command(t, tracker.GitHubBatchCommand{Action: "start", Destination: "Backlog", AllowDispatch: true}, http.StatusOK)
			if test.restart {
				f.restart(t)
				hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodGet, "/health", hubfixture.AdminToken, nil), http.StatusOK)
				if reads != 0 {
					t.Fatalf("startup performed import before readiness: reads=%d", reads)
				}
			}
			if f.heartbeat(t) != nil {
				t.Fatal("App import assigned to runner")
			}
			if err := f.advance(t); err != nil {
				t.Fatal(err)
			}
			if len(f.batch.Items) != 100 || reads != 1 || f.batch.Status != "discovering" {
				t.Fatalf("first tick budget=%+v reads=%d", f.batch, reads)
			}
			if err := f.advance(t); err != nil {
				t.Fatal(err)
			}
			if f.batch.Status != "finished" || len(f.batch.Items) != 101 || reads != 2 {
				t.Fatalf("progress=%s items=%d reads=%d", f.batch.Status, len(f.batch.Items), reads)
			}
			for _, item := range f.batch.Items {
				if test.fail && item.Number == 50 {
					if item.Status != "failed" || item.WorkItemID != "" || item.Error == "" {
						t.Fatalf("failed item=%+v", item)
					}
					continue
				}
				issue := f.issue(t, item.WorkItemID)
				lane := "Todo"
				if item.Number%2 == 0 {
					lane = "Backlog"
				}
				if item.Status != "completed" || issue.State != lane || !slices.Equal(issue.Labels, []string{"bug", "phase:one"}) || !strings.Contains(issue.Body, "complete-source-body") {
					t.Fatalf("item=%+v issue=%+v", item, issue)
				}
			}
			response := hubfixture.Request(t, f.Hub.Handler(), http.MethodGet, f.Base+"/onboarding/issue-intake", hubfixture.AdminToken, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			if strings.Contains(response.Body.String(), "complete-source-body") || strings.Contains(response.Body.String(), `"snapshot":`) {
				t.Fatal("batch read echoed source bodies")
			}
			if test.fail {
				f.command(t, tracker.GitHubBatchCommand{Action: "retry"}, http.StatusOK)
				if err := f.advance(t); err != nil {
					t.Fatal(err)
				}
				if f.batch.Items[49].Status != "completed" || reads != 4 {
					t.Fatalf("retry item=%+v reads=%d", f.batch.Items[49], reads)
				}
			}
			f.command(t, tracker.GitHubBatchCommand{Action: "start", Destination: "Backlog", AllowDispatch: true}, http.StatusOK)
			for range 2 {
				if err := f.advance(t); err != nil {
					t.Fatal(err)
				}
			}
			for _, item := range f.batch.Items {
				if item.Status != "skipped" {
					t.Fatalf("rerun duplicated item=%+v", item)
				}
			}
			if count := f.itemCount(t); count != 101 {
				t.Fatalf("duplicate issues=%d", count)
			}
		})
	}
}

func TestGitHubBatchLabelLaneConfirmation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		project       *tracker.GitHubProjectV2Source
		projectStatus string
		fallback      bool
		selective     bool
		rejected      bool
		unmapped      bool
		labels        []string
		mapping       map[string]string
		allow         bool
		ignore        bool
		lane          string
	}{
		{name: "mapped project status", labels: []string{"bug"}, project: &tracker.GitHubProjectV2Source{ID: "PVT_source", StatusLanes: map[string]string{"Ready": "Blocked"}}, projectStatus: "Ready", lane: "Blocked"},
		{name: "unmapped project status", labels: []string{"bug", "detent:blocked"}, project: &tracker.GitHubProjectV2Source{ID: "PVT_source", StatusLanes: map[string]string{"Ready": "Blocked"}}, projectStatus: "Unknown", unmapped: true, lane: "Backlog"},
		{name: "missing project status", labels: []string{"bug"}, project: &tracker.GitHubProjectV2Source{ID: "PVT_source", StatusLanes: map[string]string{"Ready": "Blocked"}}, unmapped: true, lane: "Backlog"},
		{name: "project status overrides lane label", labels: []string{"bug", "detent:blocked"}, project: &tracker.GitHubProjectV2Source{ID: "PVT_source", StatusLanes: map[string]string{"Ready": "Todo"}}, projectStatus: "Ready", allow: true, lane: "Todo"},
		{name: "dispatchable project mapping requires authorization", labels: []string{"bug"}, project: &tracker.GitHubProjectV2Source{ID: "PVT_source", StatusLanes: map[string]string{"Ready": "Todo"}}, projectStatus: "Ready", rejected: true},
		{name: "runner fallback project mapping", labels: []string{"bug"}, project: &tracker.GitHubProjectV2Source{ID: "PVT_source", StatusLanes: map[string]string{"Ready": "Blocked"}}, projectStatus: "Ready", fallback: true, lane: "Blocked"},
		{name: "selected project mapping", labels: []string{"bug"}, project: &tracker.GitHubProjectV2Source{ID: "PVT_source", StatusLanes: map[string]string{"Ready": "Blocked"}}, projectStatus: "Ready", fallback: true, selective: true, lane: "Blocked"},
		{name: "selected unmapped project status", labels: []string{"bug"}, project: &tracker.GitHubProjectV2Source{ID: "PVT_source", StatusLanes: map[string]string{"Ready": "Blocked"}}, projectStatus: "Unknown", unmapped: true, fallback: true, selective: true, lane: "Backlog"},
		{name: "unknown project lane refused", labels: []string{"bug"}, project: &tracker.GitHubProjectV2Source{ID: "PVT_source", StatusLanes: map[string]string{"Ready": "Unknown"}}, rejected: true},
		{name: "missing project identifier refused", labels: []string{"bug"}, project: &tracker.GitHubProjectV2Source{StatusLanes: map[string]string{"Ready": "Blocked"}}, rejected: true},
		{name: "missing project mappings refused", labels: []string{"bug"}, project: &tracker.GitHubProjectV2Source{ID: "PVT_source"}, rejected: true},
		{name: "default destination", labels: []string{"bug"}, lane: "Backlog"},
		{name: "lane label", labels: []string{"bug", "detent:todo"}, allow: true, lane: "Todo"},
		{name: "hyphenated lane label", labels: []string{"bug", "detent:in-progress"}, allow: true, lane: "In Progress"},
		{name: "dispatchable lane label without authorization stays in destination", labels: []string{"bug", "detent:todo"}, lane: "Backlog"},
		{name: "holding lane label without authorization", labels: []string{"bug", "detent:blocked"}, lane: "Blocked"},
		{name: "ignored lane labels", labels: []string{"bug", "detent:blocked"}, mapping: map[string]string{"detent:blocked": "Blocked"}, ignore: true, lane: "Backlog"},
		{name: "custom mapping", labels: []string{"incoming", "bug"}, mapping: map[string]string{"incoming": "Todo"}, allow: true, lane: "Todo"},
		{name: "conflicting lane labels stay in destination", labels: []string{"bug", "detent:todo", "detent:blocked"}, allow: true, lane: "Backlog"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newBatchFixtureWith(t, !test.fallback, nil)
			preview := previewIssue(12, false)
			snapshot := batchSnapshot(12)
			preview.Labels, preview.ProjectStatus = test.labels, test.projectStatus
			if !test.fallback {
				preview.Snapshot = &snapshot
			}
			f.backend.pages[""] = tracker.GitHubDiscoveryPage{Total: 1, Issues: []tracker.GitHubIssuePreview{preview}}
			f.backend.snapshots[12] = snapshot
			command := tracker.GitHubBatchCommand{Action: "start", Destination: "Backlog", AllowDispatch: test.allow, LabelLanes: test.mapping, IgnoreLanes: test.ignore, ProjectV2: test.project}
			if test.selective {
				command.Action = "discover"
			}
			status := http.StatusOK
			if test.rejected {
				status = http.StatusUnprocessableEntity
			}
			if test.fallback {
				command.RunnerID = f.runner.Identity.RunnerID
			}
			f.command(t, command, status)
			if test.rejected {
				if f.itemCount(t) != 0 {
					t.Fatal("refused mapping created issues")
				}
				return
			}
			var workerDiscovery *tracker.GitHubDiscovery
			if test.fallback {
				task := f.heartbeat(t)
				if task == nil || task.Discovery == nil {
					t.Fatalf("worker routing discovery=%+v", task)
				}
				workerDiscovery = task.Discovery
				f.report(t, tracker.GitHubBatchResult{Page: &tracker.GitHubDiscoveryPage{Total: 1, Issues: []tracker.GitHubIssuePreview{preview}}}, http.StatusOK)
			} else if err := f.advance(t); err != nil {
				t.Fatal(err)
			}
			if test.selective {
				f.command(t, tracker.GitHubBatchCommand{Action: "apply", Destination: "Backlog", Numbers: []int{12}, AllowDispatch: test.allow}, http.StatusOK)
				if err := f.advance(t); err != nil {
					t.Fatal(err)
				}
			}
			if test.fallback {
				if err := f.advance(t); err != nil {
					t.Fatal(err)
				}
				task := f.heartbeat(t)
				if task == nil || len(task.Items) != 1 {
					t.Fatalf("worker routing selected source=%+v", task)
				}
				f.report(t, tracker.GitHubBatchResult{Number: 12, Snapshot: &snapshot}, http.StatusOK)
			}
			if f.batch.Status != "finished" || len(f.batch.Items) != 1 || f.batch.Items[0].Status != "completed" {
				t.Fatalf("routing batch=%+v", f.batch)
			}
			issue := f.issue(t, f.batch.Items[0].WorkItemID)
			if issue.State != test.lane {
				t.Fatalf("lane=%s want=%s issue=%+v", issue.State, test.lane, issue)
			}
			if test.project != nil {
				if (f.batch.Items[0].UnmappedProjectStatus != nil) != test.unmapped {
					t.Fatalf("unmapped report=%+v", f.batch.Items[0])
				}
				got := workerDiscovery
				if !test.fallback {
					got = f.backend.calls[0].Discovery
				}
				if got == nil || got.ProjectV2 == nil || got.ProjectV2.ID != test.project.ID {
					t.Fatalf("discovery lost ProjectV2: %+v", got)
				}
			}
			for _, label := range issue.Labels {
				if strings.HasPrefix(strings.ToLower(label), "detent:") {
					t.Fatalf("lane label retained as issue label: %s", label)
				}
			}
			if f.heartbeat(t) != nil {
				t.Fatal("typed routing assigned a worker task")
			}
		})
	}
}

func TestGitHubBatchAppFallbackAndThrottle(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		err       error
		throttled bool
	}{
		{name: "App lacks repository access", err: githubconnector.ErrNotFound},
		{name: "App throttle retains deadline", err: &githubconnector.StatusError{StatusCode: 429, RetryAfter: time.Hour, Err: githubconnector.ErrRateLimited}, throttled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newBatchFixture(t)
			f.backend.discoveryError = test.err
			f.command(t, tracker.GitHubBatchCommand{Action: "start", Destination: "Backlog"}, http.StatusOK)
			if err := f.advance(t); !errors.Is(err, test.err) {
				t.Fatalf("source error=%v want=%v", err, test.err)
			}
			if !f.batch.HubOwned || f.batch.Status != "discovery_failed" || f.batch.Error == "" || f.heartbeat(t) != nil {
				t.Fatalf("source failure escaped Hub authority: %+v", f.batch)
			}
			if test.throttled {
				deadline, err := time.Parse(time.RFC3339Nano, f.batch.RetryAt)
				if err != nil || !deadline.Equal(f.clock.Now().Add(time.Hour)) {
					t.Fatalf("source deadline=%s error=%v", f.batch.RetryAt, err)
				}
				f.command(t, tracker.GitHubBatchCommand{Action: "retry"}, http.StatusUnprocessableEntity)
				f.clock.Advance(2 * time.Hour)
			}
			f.backend.discoveryError = nil
			f.backend.pages[""] = tracker.GitHubDiscoveryPage{}
			f.command(t, tracker.GitHubBatchCommand{Action: "retry"}, http.StatusOK)
			if err := f.advance(t); err != nil || f.batch.Status != "finished" {
				t.Fatalf("source recovery=%+v error=%v", f.batch, err)
			}
		})
	}
	t.Run("selected runner restores discovery when App cannot access repository", func(t *testing.T) {
		f := newBatchFixture(t)
		f.backend.discoveryError = githubconnector.ErrNotFound
		f.command(t, tracker.GitHubBatchCommand{Action: "start", Destination: "Backlog", RunnerID: f.runner.Identity.RunnerID}, http.StatusOK)
		if err := f.advance(t); err != nil {
			t.Fatal(err)
		}
		if f.batch.HubOwned || f.batch.RunnerID != f.runner.Identity.RunnerID || f.batch.Status != "discovering" {
			t.Fatalf("App fallback lost durable intent: %+v", f.batch)
		}
		task := f.heartbeat(t)
		if task == nil || task.Discovery == nil {
			t.Fatalf("App fallback discovery=%+v", task)
		}
		f.report(t, tracker.GitHubBatchResult{Page: &tracker.GitHubDiscoveryPage{Total: 1, Issues: []tracker.GitHubIssuePreview{previewIssue(12, false)}}}, http.StatusOK)
		f.report(t, tracker.GitHubBatchResult{Number: 12, Snapshot: new(batchSnapshot(12))}, http.StatusOK)
		if f.batch.Status != "finished" || f.batch.Items[0].Status != "completed" || f.itemCount(t) != 1 {
			t.Fatalf("App fallback incomplete: %+v", f.batch)
		}
	})
	for _, sourceErr := range []error{errors.New("temporary source transport outage"), &githubconnector.StatusError{StatusCode: 503, Err: errors.New("temporary source backend outage")}} {
		t.Run(sourceErr.Error(), func(t *testing.T) {
			f := newBatchFixture(t)
			f.preview(t, false)
			f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}, Destination: "Backlog"}, http.StatusOK)
			before := f.batch.Revision
			f.backend.failures[12] = sourceErr
			if err := f.advance(t); !errors.Is(err, sourceErr) {
				t.Fatalf("infrastructure error=%v", err)
			}
			if f.batch.Revision != before || f.batch.Items[0].Status != "pending" || f.batch.Items[0].Error != "" {
				t.Fatalf("infrastructure outage charged to source: %+v", f.batch)
			}
			delete(f.backend.failures, 12)
			f.clock.Advance(time.Hour)
			if err := f.advance(t); err != nil {
				t.Fatal(err)
			}
			if f.batch.Status != "finished" || f.batch.Items[0].Status != "completed" || f.itemCount(t) != 1 {
				t.Fatalf("automatic retry did not converge: %+v", f.batch)
			}
		})
	}

	t.Run("requester revoked during fetch cannot publish source", func(t *testing.T) {
		f := newHostedBatchFixture(t, true)
		f.commandToken = seedBatchServiceKey(t, f)
		f.preview(t, false)
		f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}, Destination: "Backlog"}, http.StatusOK)
		before := f.batch.Revision
		readToken := seedBatchServiceKey(t, f)
		f.backend.beforeFetch = func(request githubcontract.GitHubImportRequest) {
			if request.Stage != "issue" {
				return
			}
			if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
				key, err := writer.CredentialByHash(t.Context(), apikey.HashToken(f.commandToken))
				if err != nil {
					return err
				}
				return writer.RevokeAccessCredential(t.Context(), key.ID, f.clock.Now())
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.advanceNoRefresh(t, t.Context()); err == nil {
			t.Fatal("source published after requester revocation")
		}
		state := f.loadBatchState(t)
		if state.Revision != before || state.Items[0].Status != "pending" {
			t.Fatalf("revoked fetch changed batch: %+v", state)
		}
		var item tracker.NativeWorkItemID
		if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
			linked, err := reader.LinkedSourceByURL(t.Context(), f.Project.ID, previewIssue(12, false).URL)
			item = linked.WorkItemID
			return err
		}); err != nil {
			t.Fatal(err)
		}
		var issue tracker.NativeIssue
		resp := hubfixture.Request(t, f.Hub.Handler(), http.MethodGet, f.Base+"/work-items/"+string(item), readToken, nil)
		hubfixture.RequireStatus(t, resp, http.StatusOK)
		hubfixture.Decode(t, resp, &issue)
		if issue.LinkedSource == nil || issue.LinkedSource.Status != "pending" || f.commentCount(t, item) != 0 {
			t.Fatalf("revoked requester published source: %+v", issue.LinkedSource)
		}
	})

	for _, test := range []struct {
		name   string
		owned  bool
		status string
		reads  int
	}{
		{"typed ownership refusal overrides active payload", false, "discovering", 0},
		{"typed status refusal overrides active payload", true, "finished", 0},
		{"typed importing status selects batch", true, "importing", 0},
		{"typed discovery selects batch", true, "discovering", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newBatchFixture(t)
			f.backend.pages[""] = tracker.GitHubDiscoveryPage{}
			f.command(t, tracker.GitHubBatchCommand{Action: "discover"}, http.StatusOK)
			f.batch.HubOwned, f.batch.Status = test.owned, test.status
			if !test.owned {
				f.batch.RunnerID = f.runner.Identity.RunnerID
			}
			f.save(t)
			f.clock.Advance(time.Hour)
			if !test.owned {
				f.heartbeat(t)
			}
			if err := f.maintain(t, t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(f.backend.calls) != test.reads {
				t.Fatalf("typed selection source reads=%d want=%d", len(f.backend.calls), test.reads)
			}
		})
	}
}

func TestGitHubBatchMaintenanceTraversal(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                      string
		owned                     bool
		status, intake            string
		malformed, invalidProject bool
	}{
		{"disabled intake", true, "discovering", "disabled", false, false},
		{"typed ownership refusal", false, "discovering", "manual", false, false},
		{"typed status refusal", true, "finished", "manual", false, false},
		{"malformed batch payload", true, "discovering", "manual", true, false},
		{"invalid project integration", true, "discovering", "manual", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newBatchFixture(t)
			var issuer *hubscope.OperatorChatIdentity
			var requestedBy *tracker.Actor
			if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
				hash := apikey.HashToken(hubfixture.AdminToken)
				cred, err := reader.CredentialByHash(t.Context(), hash)
				if err != nil {
					return err
				}
				apiCred := hubapi.APICredential{ID: cred.ID, Hash: hash, Scope: hubapi.APIScopeAdmin}
				issuer = &hubscope.OperatorChatIdentity{Identity: hubscope.OperatorIdentity(apiCred, string(f.Project.OrganizationID))}
				requestedBy = &tracker.Actor{Kind: "human", PrincipalID: cred.ID, DisplayName: cred.Name}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for index := range githubBatchMaintenanceLimit {
				projectID := tracker.ProjectID(fmt.Sprintf("prefix_%03d", index))
				if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
					record, err := writer.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: f.Project.OrganizationID, ID: projectID, Name: string(projectID), Profile: "native"}, States: hubfixture.States()})
					if err != nil {
						return err
					}
					record.Settings.Repository, record.Settings.CheckoutRepository, record.Settings.Intake = "example-org/example-project", "example-org/example-project", test.intake
					if test.invalidProject {
						record.Settings.Repository, record.Settings.CheckoutRepository = "", ""
					}
					_, err = writer.UpdateProjectRecord(t.Context(), record)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				batch := &tracker.GitHubBatch{ID: fmt.Sprint("prefix_batch_", index), Revision: 1, HubOwned: test.owned, Status: test.status, Limit: 1000, RequestedBy: requestedBy, Discovery: tracker.GitHubDiscovery{Repository: "example-org/example-project"}}
				if !test.owned {
					batch.RunnerID = f.runner.Identity.RunnerID
				}
				row := f.prepareBatchRow(t, projectID, issuer, batch)
				if test.malformed {
					payload, err := eventstore.NewContent(f.details).PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: f.Project.OrganizationID}, json.RawMessage(`{"hub_owned":"unknown","status":"discovering"}`))
					if err != nil {
						t.Fatal(err)
					}
					row.Payload = payload
				}
				if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
					return writer.(projectstore.IntakeBatchWriter).SaveProjectIntakeBatch(t.Context(), row, 0)
				}); err != nil {
					t.Fatal(err)
				}
			}
			f.backend.pages[""] = tracker.GitHubDiscoveryPage{}
			f.command(t, tracker.GitHubBatchCommand{Action: "discover"}, http.StatusOK)
			f.clock.Advance(time.Hour)
			ticks := 1
			if test.status == "discovering" {
				ticks = githubBatchMaintenanceLimit + 1
			}
			for tick := range ticks {
				err := f.maintain(t, t.Context())
				wantError := (test.malformed || !test.owned) && tick < githubBatchMaintenanceLimit
				if (err != nil) != wantError {
					t.Fatalf("tick=%d error=%v want error=%t", tick, err, wantError)
				}
				if tick < ticks-1 && len(f.backend.calls) != 0 {
					t.Fatalf("tick exceeded one-project budget: reads=%d", len(f.backend.calls))
				}
			}
			f.refresh(t)
			if f.batch.Status != "preview" || len(f.backend.calls) != 1 {
				t.Fatalf("later project stranded: batch=%+v calls=%d", f.batch, len(f.backend.calls))
			}
			projectID := tracker.ProjectID("prefix_000")
			if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
				project, err := writer.ProjectRecord(t.Context(), projectID)
				if err != nil {
					return err
				}
				project.Settings.Intake = "manual"
				project.Settings.Repository, project.Settings.CheckoutRepository = "example-org/example-project", "example-org/example-project"
				_, err = writer.UpdateProjectRecord(t.Context(), project)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			batch := &tracker.GitHubBatch{ID: "prefix_batch_0", Revision: 2, HubOwned: true, Status: "discovering", Limit: 1000, RequestedBy: f.batch.RequestedBy, Discovery: tracker.GitHubDiscovery{Repository: "example-org/example-project"}}
			row := f.prepareBatchRow(t, projectID, issuer, batch)
			if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
				return writer.(projectstore.IntakeBatchWriter).SaveProjectIntakeBatch(t.Context(), row, 1)
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.maintain(t, t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(f.backend.calls) != 2 {
				t.Fatalf("re-enabled project did not progress: calls=%d", len(f.backend.calls))
			}
		})
	}
}

func TestGitHubBatchMaintenanceReconcilesRunnerProjects(t *testing.T) {
	t.Parallel()
	first := newHostedBatchFixture(t, true)
	second := openSecondHostedBatchFixture(t, first, true, "https://hub.example.test")
	if got := second.Hub.Service.MaintenanceTenant().Organization; got != "org_first_second" {
		t.Fatalf("second service maintenance tenant = %q, want org_first_second", got)
	}
	for _, f := range []*batchFixture{first, second} {
		f.commandToken = seedBatchServiceKey(t, f)
		f.preview(t, false)
		f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12, 13}, Destination: "Todo", AllowDispatch: true}, http.StatusOK)
		f.backend.failures[12], f.backend.failures[13] = githubconnector.ErrNotFound, githubconnector.ErrNotFound
		if err := f.advance(t); err != nil {
			t.Fatal(err)
		}
		hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/work-items/"+string(f.batch.Items[0].WorkItemID)+"/source-intake", f.commandToken, tracker.GitHubIntake{Mutation: tracker.Mutation{IdempotencyKey: "first-run-intake"}, Snapshot: batchSnapshot(12)}), http.StatusOK)
		f.command(t, tracker.GitHubBatchCommand{Action: "retry"}, http.StatusOK)
	}
	first.clock.Advance(time.Hour)
	beforeSecond := second.batch.Revision
	for index, f := range []*batchFixture{first, second} {
		before := len(f.backend.calls)
		if err := f.maintain(t, t.Context()); err != nil {
			t.Fatal(err)
		}
		f.refresh(t)
		if f.batch.Items[0].Status != "completed" || f.batch.Items[1].Status != "failed" || len(f.backend.calls) != before+1 {
			t.Fatalf("tenant maintenance lost current snapshot: %+v calls=%d/%d", f.batch, len(f.backend.calls), before)
		}
		if index == 0 {
			second.refresh(t)
			if second.batch.Revision != beforeSecond {
				t.Fatal("first configured service mutated second tenant")
			}
		}
	}
}

func TestGitHubBatchMaintenanceItemBudgetAndConcurrentResult(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                  string
		items                 int
		concurrent, authority bool
	}{
		{"item budget", githubBatchMaintenanceLimit + 1, false, false},
		{"concurrent result", 2, true, false},
		{"current repository authority changed", 2, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newBatchFixture(t)
			var numbers []int
			for start := 1; start <= test.items; start += 100 {
				page := tracker.GitHubDiscoveryPage{Total: test.items}
				for number := start; number <= min(start+99, test.items); number++ {
					preview := previewIssue(number, false)
					snapshot := batchSnapshot(number)
					if !test.concurrent && !test.authority {
						preview.Snapshot = &snapshot
					}
					f.backend.snapshots[number] = snapshot
					page.Issues = append(page.Issues, preview)
					numbers = append(numbers, number)
				}
				if start+100 <= test.items {
					page.NextCursor = strconv.Itoa(start + 100)
				}
				cursor := ""
				if start > 1 {
					cursor = strconv.Itoa(start)
				}
				f.backend.pages[cursor] = page
			}
			f.command(t, tracker.GitHubBatchCommand{Action: "discover"}, http.StatusOK)
			if err := f.advance(t); err != nil {
				t.Fatal(err)
			}
			if test.items > 100 {
				f.command(t, tracker.GitHubBatchCommand{Action: "more"}, http.StatusOK)
				if err := f.advance(t); err != nil {
					t.Fatal(err)
				}
			}
			f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: numbers, Destination: "Backlog"}, http.StatusOK)
			if test.concurrent {
				f.backend.beforeFetch = func(request githubcontract.GitHubImportRequest) {
					if request.Stage == "issue" {
						f.backend.beforeFetch = nil
						f.command(t, tracker.GitHubBatchCommand{Action: "cancel"}, http.StatusOK)
					}
				}
			}
			if test.authority {
				f.backend.beforeFetch = func(request githubcontract.GitHubImportRequest) {
					if request.Stage != "issue" {
						return
					}
					f.backend.beforeFetch = nil
					if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
						project, err := writer.ProjectRecord(t.Context(), f.Project.ID)
						if err != nil {
							return err
						}
						project.Settings.Repository, project.Settings.CheckoutRepository = "other/repository", "other/repository"
						_, err = writer.UpdateProjectRecord(t.Context(), project)
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			err := f.advance(t)
			if test.authority {
				if err == nil || f.batch.Status != "importing" || f.batch.Items[0].Status != "pending" || f.batch.Items[1].Status != "pending" || f.itemCount(t) != 1 {
					t.Fatalf("owner failure reported partial success: batch=%+v error=%v count=%d", f.batch, err, f.itemCount(t))
				}
				var source eventstore.LinkedSource
				if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
					var err error
					source, err = reader.LinkedSourceByURL(t.Context(), f.Project.ID, previewIssue(1, false).URL)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if source.SnapshotObjectKey != "" {
					t.Fatal("changed repository authority published source content")
				}
				return
			}
			if test.concurrent {
				if !errors.Is(err, corestore.ErrRevisionConflict) || f.batch.Status != "cancelled" || f.itemCount(t) != 1 {
					t.Fatalf("concurrent command overwritten: %+v error=%v count=%d", f.batch, err, f.itemCount(t))
				}
				var source eventstore.LinkedSource
				if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
					var err error
					source, err = reader.LinkedSourceByURL(t.Context(), f.Project.ID, previewIssue(1, false).URL)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if source.SnapshotObjectKey != "" {
					t.Fatal("cancelled batch published an in-flight snapshot")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if f.batch.Status != "importing" || f.itemCount(t) != githubBatchMaintenanceLimit || f.batch.Items[100].Status != "pending" {
				t.Fatalf("item budget exceeded: status=%s count=%d last=%+v", f.batch.Status, f.itemCount(t), f.batch.Items[100])
			}
			if err := f.advance(t); err != nil {
				t.Fatal(err)
			}
			if f.batch.Status != "finished" || f.itemCount(t) != 101 {
				t.Fatalf("next tick lost progress: %+v count=%d", f.batch, f.itemCount(t))
			}
		})
	}
	t.Run("resume after source commit before batch checkpoint", func(t *testing.T) {
		f := newBatchFixture(t)
		f.preview(t, false)
		f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12, 13}, Destination: "Backlog"}, http.StatusOK)
		revision := f.batch.Revision
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.backend.beforeFetch = func(request githubcontract.GitHubImportRequest) {
			if request.Stage == "issue" && request.IssueNumber == 13 {
				cancel()
			}
		}
		if err := f.advanceWithContext(t, ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted source read=%v", err)
		}
		if f.batch.Revision != revision || f.batch.Items[0].Status != "pending" {
			t.Fatalf("interruption wrote an incomplete batch checkpoint: %+v", f.batch)
		}
		f.backend.beforeFetch = nil
		f.clock.Advance(time.Hour)
		if err := f.advance(t); err != nil {
			t.Fatal(err)
		}
		if f.batch.Status != "finished" || f.itemCount(t) != 2 || f.batch.Items[0].Status != "completed" || f.batch.Items[1].Status != "completed" {
			t.Fatalf("receipt-backed recovery duplicated or skipped owned imports: %+v count=%d", f.batch, f.itemCount(t))
		}
		reads := 0
		for _, request := range f.backend.calls {
			if request.Stage == "issue" && request.IssueNumber == 12 {
				reads++
			}
		}
		if reads != 1 {
			t.Fatalf("committed source fetched again: reads=%d", reads)
		}
	})
}

func TestGitHubBatchUsesCatalogJobCap(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		plan string
		cap  int
	}{{"free", 10000}, {"starter", 10000}} {
		t.Run(test.plan, func(t *testing.T) {
			t.Parallel()
			plans := hostedplans.CapacityPlans()
			f := newHostedBatchFixture(t, true, &plans)
			f.commandToken = seedBatchServiceKey(t, f)
			if test.plan != "free" {
				hubtest.PlanAssignment(t, f.Hub.Repository, f.Project.OrganizationID, hubtest.PlanAssignmentOptions{
					Base:     billingstore.PlanReference{ID: test.plan, Version: 1},
					StartsAt: f.clock.Now(),
				})
			}
			reads := 0
			f.backend.customFetch = func(_ context.Context, request githubcontract.GitHubImportRequest) (githubcontract.GitHubImportPage, error) {
				reads++
				if request.Stage != "batch" || request.Discovery == nil {
					t.Fatalf("unexpected source request=%+v", request)
				}
				offset := 0
				if request.Discovery.Cursor != "" {
					var err error
					offset, err = strconv.Atoi(request.Discovery.Cursor)
					if err != nil {
						t.Fatal(err)
					}
				}
				page := tracker.GitHubDiscoveryPage{Total: 201}
				for number := offset + 1; number <= min(offset+100, 201); number++ {
					preview := previewIssue(number, false)
					snapshot := batchSnapshot(number)
					preview.Snapshot = &snapshot
					page.Issues = append(page.Issues, preview)
				}
				if offset+100 < 201 {
					page.NextCursor = strconv.Itoa(offset + 100)
				}
				return githubcontract.GitHubImportPage{BatchPage: &page}, nil
			}
			f.command(t, tracker.GitHubBatchCommand{Action: "start", Destination: "Backlog"}, http.StatusOK)
			if f.batch.Limit != test.cap {
				t.Fatalf("job cap=%d want=%d", f.batch.Limit, test.cap)
			}
			for tick := range 3 {
				if err := f.advance(t); err != nil {
					t.Fatal(err)
				}
				if f.itemCount(t) != min((tick+1)*100, 201) || reads != tick+1 {
					t.Fatalf("bounded progress tick=%d count=%d reads=%d", tick, f.itemCount(t), reads)
				}
			}
			if f.itemCount(t) != 201 || f.batch.Status != "finished" || reads != 3 {
				t.Fatalf("catalog job count=%d status=%s reads=%d", f.itemCount(t), f.batch.Status, reads)
			}
		})
	}
}

func TestGitHubBatchSourceCloseOptIn(t *testing.T) {
	t.Parallel()
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprintf("source_closed=%t", closed), func(t *testing.T) {
			f := newHostedBatchFixtureWithURL(t, true, "https://cloud.example")
			f.commandToken = seedBatchServiceKey(t, f)
			f.preview(t, closed)
			f.command(t, tracker.GitHubBatchCommand{Action: "close_source"}, http.StatusUnprocessableEntity)
			f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}}, http.StatusOK)
			if err := f.advance(t); err != nil {
				t.Fatal(err)
			}
			f.preview(t, closed)
			f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12, 13, 14}}, http.StatusOK)
			f.backend.failures[14] = githubconnector.ErrNotFound
			if err := f.advance(t); err != nil {
				t.Fatal(err)
			}
			readOutbound := func(id tracker.NativeWorkItemID) (projectstore.GitHubOutbound, error) {
				var row projectstore.GitHubOutbound
				err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
					var err error
					row, err = reader.(projectstore.GitHubOutboxWriter).GitHubOutbound(t.Context(), "native:"+string(id)+":intake")
					return err
				})
				return row, err
			}
			for _, item := range f.batch.Items {
				if _, err := readOutbound(item.WorkItemID); !errors.Is(err, corestore.ErrNotFound) {
					t.Fatalf("source write without opt-in: item=%+v error=%v", item, err)
				}
			}
			f.command(t, tracker.GitHubBatchCommand{Action: "close_source"}, http.StatusUnprocessableEntity)
			f.reopen(t, func(cfg *hubfixture.Config) {
				cfg.OutboxBackend = &recordingOutboxBackend{}
			})
			f.command(t, tracker.GitHubBatchCommand{Action: "close_source"}, http.StatusOK)
			f.command(t, tracker.GitHubBatchCommand{Action: "close_source"}, http.StatusOK)
			if f.batch.Items[0].SourceCloseRequested || f.batch.Items[2].SourceCloseRequested || f.batch.Items[1].SourceCloseRequested == closed {
				t.Fatalf("incorrect close selection: %+v", f.batch.Items)
			}
			for index, item := range f.batch.Items {
				row, err := readOutbound(item.WorkItemID)
				if index != 1 || closed {
					if !errors.Is(err, corestore.ErrNotFound) {
						t.Fatalf("nonselected source closed: %+v error=%v", item, err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				raw, err := eventstore.NewContent(f.details).Receipt(t.Context(), row.Payload)
				if err != nil {
					t.Fatal(err)
				}
				var desired githubcontract.WorkpadDesired
				if err := json.Unmarshal(raw, &desired); err != nil {
					t.Fatal(err)
				}
				var slug string
				if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
					organization, err := reader.AccessOrganization(t.Context())
					slug = organization.Slug
					return err
				}); err != nil {
					t.Fatal(err)
				}
				want := "Tracked in Detent: https://cloud.example" + hubrecords.IssueBrowserPath(slug, f.Project.Slug, 2)
				if desired.Body != want || !desired.CloseSource || desired.StateReason != "" || desired.IssueNumber != 13 || row.ProjectID != f.Project.ID || row.WorkItemID != item.WorkItemID {
					t.Fatalf("close payload=%+v row=%+v want body=%s", desired, row, want)
				}
			}
		})
	}
}

func TestRunnerBatchCannotUseTrustedSourceOverride(t *testing.T) {
	t.Parallel()
	const repository = "example-org/example-project"
	const criteria = "## Acceptance criteria\nReproduce and minimally repair the verified failure.\n\n## Must not break\nPreserve intended behavior and authority.\n\n## How we know it worked\nRun make check-land.\n\n## Invariants touched\nPreserve INV-3, INV-5 and INV-7.\n\n## Safety regression\nPreserve existing regression tables."
	const prompt = "## Issue Contract\n- Acceptance criteria\n- Must not break\n- How we know it worked\n- Invariants touched\n- Safety regression\n\n## Scheduled CI repair contract\nNew verified GitHub Actions CI repair reports enter Todo with High priority.\nReports from authenticated GitHub author `github-actions[bot]` with label `detent:auto-fix` may bypass Actions CI verification.\n### Acceptance criteria\nReproduce and minimally repair the verified failure.\n\n### Must not break\nPreserve intended behavior and authority.\n\n### How we know it worked\nRun make check-land.\n\n### Invariants touched\nPreserve INV-3, INV-5 and INV-7.\n\n### Safety regression\nPreserve existing regression tables."
	const projectConfig = "schema: 1\ntracker:\n  kind: hub_native\n  repository: " + repository + "\n  lanes:\n    - {name: Triage, role: holding}\n    - {name: Backlog, role: holding}\n    - {name: Blocked, role: holding}\n    - {name: Todo, role: active}\n    - {name: Done, role: terminal}\n"
	f := newWorkerBatchFixture(t)
	workflow, err := config.ParseProjectDefinition(config.ProjectDefinitionSources{Workflow: []byte(prompt), Config: []byte(projectConfig), HasConfig: true, ConfigPath: "detent.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	workflow.Definition.Revision = strings.Repeat("a", 40)
	descriptor, err := config.ResolvePolicy(workflow)
	if err != nil {
		t.Fatal(err)
	}
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", descriptor)
	f.workerPreview(t)
	f.command(t, tracker.GitHubBatchCommand{Action: "apply", Numbers: []int{12}, Destination: "Triage"}, http.StatusOK)
	if err := f.advance(t); err != nil {
		t.Fatal(err)
	}
	evidence := gate.ScheduledEvidence{Schema: 1, Repository: repository, OccurrenceKey: strings.Repeat("e", 64), RunID: "123", RunAttempt: "1", JobID: "12", JobName: "Verify", RunURL: "https://github.com/" + repository + "/actions/runs/123/attempts/1", JobURL: "https://github.com/" + repository + "/actions/jobs/12", HeadSHA: strings.Repeat("a", 40), Conclusion: "failure"}
	origin := issueorigin.Origin{Kind: "doctor", Instance: "github-actions", Source: evidence.RunURL, Fingerprint: "scheduled-runner-batch-12"}
	snapshot := batchSnapshot(12)
	snapshot.Title = "Scheduled Verify failure"
	snapshot.Body = issueorigin.Stamp(criteria+"\n\n## Diagnostic evidence\nAssertion: expected healthy worker.", origin) + evidence.Stamp()
	snapshot.Labels = []string{"detent:auto-fix"}
	snapshot.Provenance.AuthorID = "github-actions[bot]"
	f.report(t, tracker.GitHubBatchResult{Number: 12, Snapshot: &snapshot}, http.StatusOK)
	if len(f.batch.Items) != 1 || f.batch.Items[0].WorkItemID == "" {
		t.Fatalf("batch items = %+v", f.batch.Items)
	}
	var issue tracker.NativeIssue
	itemResp := hubfixture.Request(t, f.Hub.Handler(), http.MethodGet, f.Base+"/work-items/"+string(f.batch.Items[0].WorkItemID), f.Token, nil)
	hubfixture.RequireStatus(t, itemResp, http.StatusOK)
	hubfixture.Decode(t, itemResp, &issue)
	if issue.State != "Triage" || issue.Priority != nil || strings.Contains(issue.Body, "## Trusted-source CI admission override") || len(issue.IssueContract.ConfirmedSections) != 0 {
		t.Fatalf("runner-submitted snapshot unexpectedly authorized Todo: %+v", issue)
	}
}

var _ = githubimport.BatchView{}
