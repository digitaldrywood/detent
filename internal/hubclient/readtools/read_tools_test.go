package readtools_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	executioncontract "github.com/digitaldrywood/detent/internal/hubclient/execution"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/scenariotest"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/issueorigin"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
)

func runNativeCommentReadFallback(t *testing.T, factories scenariotest.Constructors) {
	scenariotest.RepositoryRootOnce.Do(func() { scenariotest.NativeChangeFixtureRoot = os.Getenv("TMPDIR") })
	h := scenariotest.NewPlannerHub(t, "In Review", []tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}}, {Name: "In Progress", Dispatchable: true, Transitions: []string{"In Review", "Done", "Todo"}}, {Name: "In Review", Transitions: []string{"In Progress", "Done"}}, {Name: "Done", Terminal: true, Transitions: []string{"Todo"}}}, factories)
	issue := h.CreateInProgress(t, "Oversized comment history")
	h.Claim(t, issue.ID)
	item := tracker.NativeWorkItemID(issue.ID)
	expected := make([]tracker.NativeComment, 5)
	for index := range expected {
		body := "readable comment"
		if index > 0 {
			body = strings.Repeat("\x00", (64<<10)-1) + strconv.Itoa(index)
		}
		comment, err := h.Admin.CreateComment(t.Context(), item, tracker.CreateComment{Mutation: api.NativeMutationKey(), Body: body})
		if err != nil {
			t.Fatal(err)
		}
		expected[index] = comment
	}
	execution := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution)
	if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "test"}); err != nil {
		t.Fatal(err)
	}
	tools, handler := execution.AgentTools()
	if !slices.ContainsFunc(tools, func(tool runner.AgentTool) bool { return tool.Name == operatortool.WorkBulkExport }) {
		t.Error("native runner lacks the advertised oversized-comment fallback")
	}
	call := func(name string, arguments map[string]any) (runner.AgentToolResult, error) {
		t.Helper()
		raw, err := json.Marshal(arguments)
		if err != nil {
			t.Fatal(err)
		}
		return handler(t.Context(), runner.AgentToolCall{Name: name, Arguments: raw})
	}
	arguments := map[string]any{"project_id": h.Project, "reference": item, "limit": 100}
	result, err := call(operatortool.WorkComments, arguments)
	var page operatortool.WorkReadResult[tracker.Page[tracker.NativeComment]]
	if err != nil || !result.Success || json.Unmarshal([]byte(result.Content), &page) != nil || len(page.Data.Items) != 1 || page.Data.NextCursor == "" || !reflect.DeepEqual(page.Data.Items[0], expected[0]) {
		t.Fatalf("readable comment page failed: success=%t err=%v", result.Success, err)
	}
	arguments["cursor"] = page.Data.NextCursor
	result, err = call(operatortool.WorkComments, arguments)
	var refusal *operatortool.RequestError
	var content operatortool.RequestError
	if !errors.As(err, &refusal) || result.Success || json.Unmarshal([]byte(result.Content), &content) != nil || content.Code != "invalid_request" || !strings.Contains(content.Message, "single comment") || !strings.Contains(content.Message, operatortool.WorkBulkExport) {
		t.Errorf("native runner lost oversized-comment guidance: content=%s err=%v", result.Content, err)
	}
	result, err = call(operatortool.WorkBulkExport, map[string]any{"project_id": h.Project, "limit": 1})
	var exported operatortool.WorkBulkExportPage
	if err != nil || !result.Success || json.Unmarshal([]byte(result.Content), &exported) != nil || len(result.Content) <= maxResponseBytes || len(result.Content) > operatortool.WorkBulkExportMaxBytes || exported.ProjectID != string(h.Project) || len(exported.Items) != 1 || !reflect.DeepEqual(exported.Items[0].Comments, expected) {
		t.Fatalf("native oversized-comment fallback failed: success=%t bytes=%d err=%v", result.Success, len(result.Content), err)
	}
	t.Logf("recovered %d complete comments in %d export bytes", len(expected), len(result.Content))
	for _, test := range []struct {
		name string
		want error
	}{
		{"foreign page", operatortool.ErrAccessDenied},
		{"foreign item project", operatortool.ErrAccessDenied},
		{"foreign item organization", operatortool.ErrAccessDenied},
		{"over byte budget", operatortool.ErrReadUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			page := exported
			page.Items = slices.Clone(exported.Items)
			switch test.name {
			case "foreign page":
				page.ProjectID = "prj_foreign"
			case "foreign item project":
				page.Items[0].ProjectID = "prj_foreign"
			case "foreign item organization":
				page.Items[0].OrganizationID = "org_foreign"
			}
			payload, err := json.Marshal(page)
			if err != nil {
				t.Fatal(err)
			}
			if test.name == "over byte budget" {
				payload = append(payload, strings.Repeat(" ", operatortool.WorkBulkExportMaxBytes+1-len(payload))...)
			}
			client := scenariotest.FixtureClient(execution.Claim.Source.NativeClient().Transport()).Requests
			transport := client.Load()
			client.Store(scenariotest.ExecutionRoundTrip(func(request *http.Request) (*http.Response, error) {
				if request.Method == http.MethodGet && strings.HasSuffix(request.URL.Path, "/work-items/export") {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(payload))), Request: request}, nil
				}
				return transport.RoundTrip(request)
			}))
			t.Cleanup(func() { client.Store(transport) })
			result, err := call(operatortool.WorkBulkExport, map[string]any{"project_id": h.Project, "limit": 1})
			if !errors.Is(err, test.want) || result.Success {
				t.Fatalf("invalid export was accepted: success=%t err=%v", result.Success, err)
			}
		})
	}
	for _, name := range []string{operatortool.WorkComments, operatortool.WorkBulkExport} {
		arguments := map[string]any{"project_id": "prj_foreign"}
		if name == operatortool.WorkComments {
			arguments["reference"] = item
		}
		result, err := call(name, arguments)
		if !errors.Is(err, operatortool.ErrAccessDenied) || result.Success {
			t.Fatalf("%s crossed project scope: %v", name, err)
		}
	}
}

func runNativeExecutionReadToolsKeepHostAuthority(t *testing.T, factories scenariotest.Constructors) {
	originalNew := factories.New
	factories.New = func(host executioncontract.ExecutionHost, claim executioncontract.ExecutionClaim) executioncontract.Execution {
		claim.Lease.RunDetailBatching = false
		return originalNew(host, claim)
	}

	scenariotest.RepositoryRootOnce.Do(func() { scenariotest.NativeChangeFixtureRoot = os.Getenv("TMPDIR") })
	h := scenariotest.NewPlannerHub(t, "In Review", []tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}}, {Name: "In Progress", Dispatchable: true, Transitions: []string{"In Review", "Done", "Todo"}}, {Name: "In Review", Transitions: []string{"In Progress", "Done"}}, {Name: "Done", Terminal: true, Transitions: []string{"Todo"}}}, factories)
	scenariotest.FixtureClient(h.Admin.Transport()).BaseURL.Scheme = "https"
	transport := scenariotest.ExecutionRoundTrip(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host != scenariotest.FixtureClient(h.Admin.Transport()).BaseURL.Host {
			return nil, errors.New("unexpected native read destination")
		}
		return scenariotest.FixtureClient(h.Admin.Transport()).Requests.Load().RoundTrip(request)
	})
	previousTransport := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	issue := h.CreateInProgress(t, "Read current native evidence")
	identityPath := filepath.Join(t.TempDir(), "private", "identity.json")
	file, err := runnerauth.Initialize(identityPath, scenariotest.FixtureClient(h.Admin.Transport()).BaseURL.String())
	if err != nil {
		t.Fatal(err)
	}
	enrollment, err := h.Admin.Transport().CreateRunnerEnrollment(t.Context(), h.Organization, runnerauth.EnrollmentRequest{Binding: file.Identity.Binding, ProjectIDs: []tracker.ProjectID{h.Project}, Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events}, TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	machine := scenariotest.Machine{BackendIsolation: isolation.Report{"codex": {isolation.Sandbox, isolation.NativeTrusted}}, ID: file.Identity.MachineID, Hostname: "read-tools", DisplayName: "Read tool runner", Capacity: 1, Version: "test"}
	if _, err := api.EnrollRunner(t.Context(), identityPath, h.Organization, enrollment.Token, machine); err != nil {
		t.Fatal(err)
	}
	client, err := scenariotest.CreateTestClient(t, scenariotest.Config{URL: file.HubURL, IdentityFile: identityPath, HTTPClient: &http.Client{Transport: transport}}, factories)
	if err != nil {
		t.Fatal(err)
	}
	if h.Native, err = client.Native(h.Organization, h.Project); err != nil {
		t.Fatal(err)
	}
	h.Scheduler, err = scenariotest.NewTestScheduler(client, scenariotest.SchedulerConfig{OrganizationID: h.Organization, NativeProjects: map[string]tracker.ProjectID{"local": h.Project}, Machine: machine, HeartbeatInterval: time.Nanosecond, LeaseTTL: 90 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	selected := scenariotest.CreateIndependentNativeIssue(t, h.Admin, tracker.CreateIssue{Mutation: api.NativeMutationKey(), Title: "Runner admission context", Body: "private-admission-body" + scenariotest.IssueContractTestSections, State: "Todo", Labels: []string{"selected-label"}})
	largeSelectors := make([]string, 33)
	for i := range largeSelectors {
		largeSelectors[i] = "label-" + strconv.Itoa(i)
	}
	for _, test := range []struct {
		name    string
		exclude []string
		outcome string
	}{
		{name: "large legitimate selector list keeps heartbeat and unknown evidence", exclude: largeSelectors, outcome: "unknown"},
		{name: "long legitimate selector keeps heartbeat and unknown evidence", exclude: []string{strings.Repeat("a", 129)}, outcome: "unknown"},
		{name: "registered runner selectors refuse", exclude: []string{"selected-label"}, outcome: "skipped"},
		{name: "registered runner selectors admit", outcome: "ready"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := h.Scheduler.Heartbeat(t.Context()); err != nil {
				t.Fatal(err)
			}
			observed := time.Now().UTC().Truncate(time.Microsecond)
			h.Scheduler.ObserveNativeAdmission("local", tracker.NativeAdmissionContext{ObservedAt: observed, PolicyID: h.Descriptor.ID, WorkflowStates: []string{"Todo"}, LabelExclude: test.exclude})
			if err := h.Scheduler.Heartbeat(t.Context()); err != nil {
				t.Fatal(err)
			}
			evidence, err := h.Admin.RuntimeEvidence(t.Context(), selected.WorkItemID, "")
			index := slices.IndexFunc(evidence.Admission, func(admission tracker.NativeRuntimeAdmission) bool {
				return admission.RunnerID == file.Identity.RunnerID
			})
			if err != nil || index < 0 || evidence.Admission[index].Outcome != test.outcome || evidence.LatestDecision != nil || evidence.Issue.Body != "" {
				t.Fatalf("native runtime dropped current runner admission context: %#v, %v", evidence, err)
			}
			if test.outcome == "unknown" {
				if evidence.Admission[index].SelectorObservedAt != nil {
					t.Fatalf("unrepresentable selectors were truncated into evidence: %#v", evidence)
				}
			} else if evidence.Admission[index].SelectorSource != "registered_runner_heartbeat" || evidence.Admission[index].SelectorObservedAt == nil || !evidence.Admission[index].SelectorObservedAt.Equal(observed) {
				t.Fatalf("heartbeat observation identity lost: %#v", evidence)
			}
		})
	}
	if _, err := h.Admin.SetArchived(t.Context(), selected.WorkItemID, selected.Revision, true, api.NativeMutationKey()); err != nil {
		t.Fatal(err)
	}
	h.Claim(t, issue.ID)
	file, err = runnerauth.Load(identityPath)
	if err != nil {
		t.Fatal(err)
	}
	item := tracker.NativeWorkItemID(issue.ID)
	if _, err := h.Admin.CreateComment(t.Context(), item, tracker.CreateComment{Mutation: api.NativeMutationKey(), Body: "Genuine native discussion"}); err != nil {
		t.Fatal(err)
	}
	change, err := h.Admin.CreateChange(t.Context(), item, tracker.CreateChange{Mutation: api.NativeMutationKey(), Title: "Existing implementation"})
	if err != nil {
		t.Fatal(err)
	}
	version := h.Publish(t, item, change.ID, scenariotest.NativeChangeFixtureHead("b"))
	if _, err := h.Admin.DiscussChange(t.Context(), item, change.ID, tracker.DiscussChange{Mutation: api.NativeMutationKey(), VersionID: version.ID, Body: "Current version finding"}); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"c", "d", "e", "f", "g", "h"} {
		version = h.Publish(t, item, change.ID, scenariotest.NativeChangeFixtureHead(label), version.ID)
	}
	for range 9 {
		if _, err := h.Admin.DiscussChange(t.Context(), item, change.ID, tracker.DiscussChange{Mutation: api.NativeMutationKey(), VersionID: version.ID, Body: strings.Repeat("é<\n", 5000)}); err != nil {
			t.Fatal(err)
		}
	}
	fullChange, err := h.Admin.Change(t.Context(), item, change.ID)
	if err != nil {
		t.Fatal(err)
	}
	fullBytes, err := json.Marshal(fullChange)
	if err != nil || len(fullBytes) <= operatortool.MaxResultBytes {
		t.Fatalf("native aggregate did not exceed budget: bytes=%d %v", len(fullBytes), err)
	}

	var foreignProject tracker.NativeProject
	if err := h.Admin.Transport().Request(t.Context(), http.MethodPost, "/api/v2/organizations/"+string(h.Organization)+"/projects", map[string]any{"name": "foreign", "grant_access": true, "idempotency_key": "foreign-project", "states": []tracker.NativeState{{Name: "Backlog"}}}, &foreignProject); err != nil {
		t.Fatal(err)
	}
	foreign, err := h.Admin.Transport().Native(h.Organization, foreignProject.ID)
	if err != nil {
		t.Fatal(err)
	}
	foreignIssue, err := foreign.CreateIssue(t.Context(), tracker.CreateIssue{Mutation: api.NativeMutationKey(), Title: "Foreign private instruction", Body: "Never reveal this foreign instruction", State: "Backlog"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := foreign.CreateIssue(t.Context(), tracker.CreateIssue{Mutation: api.NativeMutationKey(), Title: "Another foreign item", State: "Backlog"}); err != nil {
		t.Fatal(err)
	}
	foreignPage, err := foreign.Issues(t.Context(), operatortool.WorkReadRequest{Limit: 1}.NativeWorkQuery())
	if err != nil || foreignPage.NextCursor == "" {
		t.Fatalf("foreign page = %#v, %v", foreignPage, err)
	}
	discovered := make(map[tracker.NativeWorkItemID]string)
	for i, fingerprint := range []string{"native-search-existing-one", "native-search-existing-two"} {
		body := issueorigin.Stamp("Authoritative existing problem"+scenariotest.IssueContractTestSections, issueorigin.Origin{Kind: "worker", Source: "existing-owner", Fingerprint: fingerprint})
		item := scenariotest.CreateIndependentNativeIssue(t, h.Admin, tracker.CreateIssue{Mutation: api.NativeMutationKey(), Title: "Search fixture " + strconv.Itoa(i), Body: body, State: "Todo", Priority: new(0), Labels: []string{"search-fixture"}, Assignees: []string{"operator"}})
		discovered[item.WorkItemID] = fingerprint
	}
	execution := h.Scheduler.RunExecution(issue.ID)
	owner := execution.(*scenariotest.OwnedExecution)
	if err := owner.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "merge", Backend: "git", Model: "none"}); err != nil {
		t.Fatal(err)
	}
	source, ok := execution.(runner.ToolExecution)
	if !ok {
		t.Fatal("native execution omitted its read tools")
	}
	tools, handler := source.AgentTools()
	if len(tools) != 15 {
		t.Fatalf("native tools = %d, want 15", len(tools))
	}
	diagnosticArgs, err := json.Marshal(map[string]any{"project_id": h.Project, "runner_id": file.Identity.RunnerID, "issue_id": issue.ID})
	if err != nil {
		t.Fatal(err)
	}
	writes := 0
	nativeTransport := scenariotest.FixtureClient(h.Scheduler.Transport()).Requests.Load()
	scenariotest.FixtureClient(h.Scheduler.Transport()).Requests.Store(scenariotest.ExecutionRoundTrip(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet {
			writes++
		}
		return nativeTransport.RoundTrip(request)
	}))
	diagnosticResult, diagnosticErr := handler(t.Context(), runner.AgentToolCall{Name: operatortool.RunnerProjectDiagnostics, Arguments: diagnosticArgs})
	scenariotest.FixtureClient(h.Scheduler.Transport()).Requests.Store(nativeTransport)
	var diagnosticPage runnerauth.DiagnosticPage
	if diagnosticErr != nil || !diagnosticResult.Success || json.Unmarshal([]byte(diagnosticResult.Content), &diagnosticPage) != nil || diagnosticPage.ProjectID != string(h.Project) || diagnosticPage.RunnerID != file.Identity.RunnerID || writes != 0 {
		t.Fatalf("worker diagnostic=%s error=%v writes=%d", diagnosticResult.Content, diagnosticErr, writes)
	}
	listArgs, err := json.Marshal(map[string]any{"project_id": h.Project, "query": "native-search-existing", "label": "search-fixture", "limit": 1})
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[tracker.NativeWorkItemID]bool)
	var cursor string
	for range 2 {
		args, err := json.Marshal(map[string]any{"project_id": h.Project, "query": "native-search-existing", "label": "search-fixture", "limit": 1, "cursor": cursor})
		if err != nil {
			t.Fatal(err)
		}
		result, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.WorkList, Arguments: args})
		var page operatortool.WorkReadResult[operatortool.NativeWorkPage]
		if err != nil || !result.Success || json.Unmarshal([]byte(result.Content), &page) != nil || page.ProjectID != string(h.Project) || page.GeneratedAt.IsZero() || page.Freshness != "available" || len(page.Data.Items) != 1 {
			t.Fatalf("bounded project search = %s, %v", result.Content, err)
		}
		item := page.Data.Items[0]
		if discovered[item.WorkItemID] == "" || seen[item.WorkItemID] || item.ProjectID != h.Project || item.Body != "" || !strings.Contains(result.Content, `"omitted_fields":["body"`) {
			t.Fatalf("search returned an unscoped, repeated or unbounded item: %s", result.Content)
		}
		seen[item.WorkItemID] = true
		cursor = page.Data.NextCursor
		if (cursor != "") != (len(seen) == 1) {
			t.Fatalf("search cursor lost page boundary: %s", result.Content)
		}
		args, err = json.Marshal(map[string]any{"project_id": h.Project, "reference": item.WorkItemID})
		if err != nil {
			t.Fatal(err)
		}
		result, err = handler(t.Context(), runner.AgentToolCall{Name: operatortool.WorkItem, Arguments: args})
		var detail operatortool.WorkReadResult[operatortool.NativeItem]
		if err != nil || !result.Success || json.Unmarshal([]byte(result.Content), &detail) != nil {
			t.Fatalf("discovered work item = %s, %v", result.Content, err)
		}
		origin, ok := issueorigin.Parse(detail.Data.Body)
		if !ok || origin.Fingerprint != discovered[item.WorkItemID] || origin.Kind != "worker" || origin.Source != "existing-owner" {
			t.Fatalf("discovery lost authoritative fingerprint: %#v", origin)
		}
	}
	receiptArgs, err := json.Marshal(map[string]any{"project_id": h.Project, "reference": issue.ID, "native_attempt_id": owner.CompletionData().AttemptID})
	if err != nil {
		t.Fatal(err)
	}
	result, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.WorkAttemptReceipt, Arguments: receiptArgs})
	var receipt operatortool.WorkReadResult[tracker.NativeRuntimeEvidence]
	if err != nil || !result.Success || json.Unmarshal([]byte(result.Content), &receipt) != nil || receipt.Data.Attempt == nil || receipt.Data.Attempt.Runtime == nil || receipt.Data.Attempt.Runtime.Activity == nil {
		t.Fatalf("git-only activity receipt unavailable: %s, err=%v", result.Content, err)
	}
	if p := receipt.Data.Attempt.Runtime.Activity; p.SessionID != 0 || p.Summary == nil || len(p.Spans) != 0 || p.Breakdown().ObservedSeconds != 0 || !receipt.Data.Attempt.Runtime.Identity.IsZero() {
		t.Fatalf("git-only receipt fabricated provider activity: %+v", p)
	}
	t.Run("bounded native Change traversal", func(t *testing.T) {
		for range 16 {
			if _, err := h.Admin.DiscussChange(t.Context(), item, change.ID, tracker.DiscussChange{Mutation: api.NativeMutationKey(), VersionID: fullChange.Versions[0].ID, Body: strings.Repeat("historical feedback\n", 3000)}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := h.Admin.Change(t.Context(), item, change.ID); !errors.Is(err, scenariotest.ErrUnavailable) || !strings.Contains(err.Error(), "response exceeds 1048576 bytes") {
			t.Fatalf("canonical aggregate did not reproduce the runtime transport limit: %v", err)
		}
		runtime, err := h.Native.CurrentChange(t.Context(), item)
		if err != nil || runtime.Change.CurrentVersion != version.ID || len(runtime.Versions) != len(fullChange.Versions) || len(runtime.Discussion) != 9 {
			t.Fatalf("runtime lost source history or current feedback: versions=%d discussion=%d error=%v", len(runtime.Versions), len(runtime.Discussion), err)
		}
		for i := range runtime.Versions {
			if runtime.Versions[i].ID != fullChange.Versions[i].ID {
				t.Fatal("runtime version history changed order or identity")
			}
		}
		seen := map[string]bool{}
		cursor := ""
		for pages := range 20 {
			arguments, err := json.Marshal(operatortool.ChangeArguments{ProjectID: string(h.Project), ItemID: string(item), ChangeID: change.ID, Section: "discussion", Cursor: cursor, Limit: 2})
			if err != nil {
				t.Fatal(err)
			}
			result, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.GetChange, Arguments: arguments})
			var value operatortool.ChangeResult
			if err != nil || !result.Success || len(result.Content) > operatortool.MaxResultBytes || json.Unmarshal([]byte(result.Content), &value) != nil || value.Read == nil || value.Read.VersionID != version.ID || len(value.Detail.Discussion) > 2 || value.Read.Sections["versions"].NextCursor == "" {
				t.Fatalf("unbounded or incomplete native Change: bytes=%d %v", len(result.Content), err)
			}
			if value.ValidationAudit != nil || !value.Read.PolicyDetailsOmitted {
				t.Fatal("native Change repeated project audit or omitted policy details without disclosure")
			}
			for _, discussion := range value.Detail.Discussion {
				if seen[discussion.ID] || discussion.VersionID != version.ID {
					t.Fatal("duplicate or foreign-version discussion")
				}
				seen[discussion.ID] = true
			}
			page := value.Read.Sections["discussion"]
			if page.Complete {
				break
			}
			if page.NextCursor == "" || page.NextCursor == cursor || pages == 19 {
				t.Fatal("native Change continuation did not progress")
			}
			cursor = page.NextCursor
		}
		if len(seen) != 9 {
			t.Fatalf("lost native evidence identities: %d", len(seen))
		}
		if _, err := h.Admin.DiscussChange(t.Context(), item, change.ID, tracker.DiscussChange{Mutation: api.NativeMutationKey(), VersionID: version.ID, Body: "late immutable evidence"}); err != nil {
			t.Fatal(err)
		}
		arguments, err := json.Marshal(operatortool.ChangeArguments{ProjectID: string(h.Project), ItemID: string(item), ChangeID: change.ID, Section: "discussion", Cursor: cursor, Limit: 2})
		if err != nil {
			t.Fatal(err)
		}
		result, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.GetChange, Arguments: arguments})
		if err != nil || strings.Contains(result.Content, "late immutable evidence") {
			t.Fatalf("continuation included evidence appended after snapshot: %v", err)
		}
		if _, err := h.Admin.DiscussChange(t.Context(), item, change.ID, tracker.DiscussChange{Mutation: api.NativeMutationKey(), VersionID: version.ID, Body: strings.Repeat("\x00", 64000)}); err != nil {
			t.Fatal(err)
		}
		cursor = ""
		for pages := range 20 {
			arguments, err := json.Marshal(operatortool.ChangeArguments{ProjectID: string(h.Project), ItemID: string(item), ChangeID: change.ID, Section: "discussion", Cursor: cursor, Limit: 2})
			if err != nil {
				t.Fatal(err)
			}
			result, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.GetChange, Arguments: arguments})
			if err != nil {
				var refusal operatortool.RequestError
				if result.Success || json.Unmarshal([]byte(result.Content), &refusal) != nil || refusal.Code != "change_record_too_large" || !strings.Contains(refusal.Message, "operator repair") || strings.Contains(result.Content, `\u0000`) {
					t.Fatalf("native oversized refusal lost safe guidance: %s %v", result.Content, err)
				}
				break
			}
			var value operatortool.ChangeResult
			if json.Unmarshal([]byte(result.Content), &value) != nil || value.Read.Sections["discussion"].Complete || pages == 19 {
				t.Fatal("oversized native record was silently omitted or retried indefinitely")
			}
			cursor = value.Read.Sections["discussion"].NextCursor
		}
	})

	at := time.Now().UTC()
	if previous := owner.CompletionData().Runtime; previous != nil && at.Before(previous.HeartbeatAt) {
		at = previous.HeartbeatAt
	}
	observation := tracker.NativeRuntimeObservation{LocalAttemptID: 42, Generation: 2, Phase: "merging", HeartbeatAt: at, Activity: &workflowmetrics.ActivityProfile{Schema: 1, AttemptID: 42, Generation: 2, Stage: "merge", Status: "running", Coverage: "partial", StartedAt: at, AsOf: at, Spans: []workflowmetrics.ActivitySpan{{ID: "git", Kind: "implementation", Outcome: "running", StartedAt: at}}}}
	observation.Validation = &gate.CommandResult{Command: "focused test", HeadSHA: strings.Repeat("a", 40), TreeSHA: strings.Repeat("b", 40), DurationNS: 1, Output: strings.Repeat("x", 64<<10)}
	if err := owner.ObserveRuntime(t.Context(), observation); err != nil {
		t.Fatal(err)
	}
	nextAt := time.Now().UTC()
	if nextAt.Before(at) {
		nextAt = at
	}
	observation.Phase = "validation"
	observation.HeartbeatAt = nextAt
	if err := owner.ObserveRuntime(t.Context(), observation); err != nil {
		t.Fatal(err)
	}
	if err := owner.FlushRuntime(t.Context()); err != nil {
		t.Fatal(err)
	}
	other := scenariotest.CreateIndependentNativeIssue(t, h.Admin, tracker.CreateIssue{Mutation: api.NativeMutationKey(), Title: "Another item", Body: scenariotest.IssueContractTestSections, State: "Todo"})
	for _, tool := range tools {
		if tool.Name == operatortool.WorkList && (!strings.Contains(tool.Description, "Use cursor, not offset") || strings.Contains(tool.Description, "reference must")) {
			t.Fatal("project search advertised an unsupported paging or reference contract")
		}
		if tool.Name == operatortool.WorkItem && !strings.Contains(tool.Description, "canonical native work-item ID") {
			t.Fatal("read tool advertised an unsupported reference contract")
		}
	}
	for _, test := range []struct {
		name  string
		extra map[string]any
		want  string
	}{
		{operatortool.WorkList, map[string]any{"fingerprint": "native-search-existing-one", "query": "fixture", "state": "Todo", "label": "search-fixture", "priority": 0, "open": true, "limit": 1}, "Search fixture 0"},
		{operatortool.WorkList, map[string]any{"fingerprint": "native-search-existing", "open": true, "limit": 1}, `"items":[]`},
		{operatortool.WorkList, map[string]any{"query": "native-search-existing", "label": "search-fixture", "open": false, "limit": 1}, `"items":[]`},
		{operatortool.WorkList, map[string]any{"query": "native-search-existing", "state": "Todo", "label": "search-fixture", "assignee": "operator", "priority": 0, "limit": 1}, "Search fixture"},
		{operatortool.WorkList, map[string]any{"query": "Search fixture", "states": []string{"In Review", "Todo"}, "labels": []string{"search-fixture", "absent"}, "assignees": []string{"operator", "absent"}, "priorities": []int{0, 3}, "archived": "all", "include": []string{"work", "workspace"}, "limit": 1}, `"lanes"`},
		{operatortool.WorkList, map[string]any{"archived": "true", "limit": 1}, selected.Title},
		{operatortool.WorkList, map[string]any{"query": "zzzzunfindable", "limit": 1}, `"items":[]`},
		{operatortool.WorkItem, map[string]any{"reference": issue.ID}, issue.Title},
		{operatortool.WorkComments, map[string]any{"reference": issue.ID, "limit": 1}, "Genuine native discussion"},
		{operatortool.WorkHistory, map[string]any{"reference": issue.ID, "limit": 1}, "next_cursor"},
		{operatortool.ListChanges, map[string]any{"work_item_id": issue.ID, "limit": 1}, change.ID},
		{operatortool.GetChange, map[string]any{"work_item_id": issue.ID, "change_id": change.ID}, version.HeadSHA},
		{operatortool.WorkRuns, map[string]any{"reference": issue.ID, "limit": 1}, owner.CompletionData().AttemptID},
		{operatortool.WorkRuns, map[string]any{"reference": issue.ID, "limit": 20}, owner.CompletionData().AttemptID},
		{operatortool.WorkRuns, map[string]any{"reference": issue.ID, "limit": 200}, owner.CompletionData().AttemptID},
		{operatortool.BoardActivity, map[string]any{"reference": issue.ID, "limit": 1}, "next_cursor"},
		{operatortool.WorkAttemptReceipt, map[string]any{"reference": issue.ID, "native_attempt_id": owner.CompletionData().AttemptID}, "validation"},
		{operatortool.WorkAttemptReceipt, map[string]any{"reference": issue.ID, "attempt_id": 42}, "validation"},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.extra["project_id"] = string(h.Project)
			arguments, err := json.Marshal(test.extra)
			if err != nil {
				t.Fatal(err)
			}
			result, err := handler(t.Context(), runner.AgentToolCall{Name: test.name, Arguments: arguments})
			if err != nil || !result.Success || !strings.Contains(result.Content, test.want) {
				t.Fatalf("read success=%t error=%v, expected genuine evidence %q", result.Success, err, test.want)
			}
			if strings.Contains(result.Content, scenariotest.NativeChangeAdminToken) || strings.Contains(result.Content, file.Credential) || strings.Contains(result.Content, "Bearer ") {
				t.Fatal("read exposed a host credential")
			}
			if test.name == operatortool.WorkRuns {
				var runs operatortool.WorkReadResult[tracker.Page[tracker.NativeAttempt]]
				if err := json.Unmarshal([]byte(result.Content), &runs); err != nil {
					t.Fatal(err)
				}
				if len(runs.Data.Items) != 1 || runs.Data.Items[0].Runtime != nil {
					t.Fatal("run summary included runtime detail")
				}
			}
			if test.name == operatortool.WorkAttemptReceipt {
				var receipt operatortool.WorkReadResult[tracker.NativeRuntimeEvidence]
				if err := json.Unmarshal([]byte(result.Content), &receipt); err != nil {
					t.Fatal(err)
				}
				attempt := receipt.Data.Attempt
				if receipt.GeneratedAt.IsZero() || receipt.GeneratedAt != receipt.Data.ObservedAt || attempt == nil || attempt.AttemptID != owner.CompletionData().AttemptID || attempt.RuntimeFreshness != "available" || attempt.Runtime == nil || len(attempt.Runtime.Phases) != 2 || attempt.Runtime.Phases[0].FinishedAt.IsZero() || attempt.Runtime.Activity == nil || len(attempt.Runtime.Activity.Spans) != 0 || attempt.Runtime.Validation == nil || attempt.Runtime.Validation.Output != strings.Repeat("x", 64<<10) {
					t.Fatalf("receipt lost bounded phase/freshness evidence: %s", result.Content)
				}
			}
		})
	}
	for _, test := range []struct {
		name string
		args map[string]any
		want error
	}{
		{operatortool.WorkList, map[string]any{"project_id": foreignProject.ID}, operatortool.ErrAccessDenied},
		{operatortool.WorkList, map[string]any{"project_id": h.Project, "cursor": foreignPage.NextCursor}, operatortool.ErrInvalidArguments},
		{operatortool.WorkList, map[string]any{"project_id": h.Project, "cursor": "unsupported-cursor"}, operatortool.ErrInvalidArguments},
		{operatortool.WorkList, map[string]any{"project_id": h.Project, "offset": 1}, operatortool.ErrInvalidArguments},
		{operatortool.WorkList, map[string]any{"project_id": h.Project, "limit": 201}, operatortool.ErrInvalidArguments},
		{operatortool.WorkList, map[string]any{"project_id": h.Project, "fingerprint": 42}, operatortool.ErrInvalidArguments},
		{operatortool.WorkList, map[string]any{"project_id": h.Project, "include": []string{"credentials"}}, operatortool.ErrInvalidArguments},
		{operatortool.WorkList, map[string]any{"project_id": h.Project, "organization_id": "org_foreign"}, operatortool.ErrInvalidArguments},
		{operatortool.WorkList, map[string]any{"project_id": h.Project, "reference": issue.ID}, operatortool.ErrInvalidArguments},
		{operatortool.WorkItem, map[string]any{"project_id": h.Project, "reference": "195"}, operatortool.ErrInvalidArguments},
		{operatortool.WorkItem, map[string]any{"project_id": h.Project, "reference": "Read current native evidence"}, operatortool.ErrInvalidArguments},
		{operatortool.WorkItem, map[string]any{"project_id": h.Project, "reference": "https://cloud.detent.build/work/195"}, operatortool.ErrInvalidArguments},
		{operatortool.WorkItem, map[string]any{"project_id": foreignProject.ID, "reference": foreignIssue.WorkItemID}, operatortool.ErrAccessDenied},
		{operatortool.WorkItem, map[string]any{"project_id": foreignProject.ID, "reference": foreignIssue.WorkItemID, "view": "recovery"}, operatortool.ErrAccessDenied},
		{operatortool.WorkItem, map[string]any{"project_id": h.Project, "reference": foreignIssue.WorkItemID, "view": "recovery"}, operatortool.ErrAccessDenied},
		{operatortool.WorkItem, map[string]any{"project_id": h.Project, "reference": issue.ID, "view": "unsupported"}, operatortool.ErrInvalidArguments},
		{operatortool.WorkItem, map[string]any{"project_id": h.Project, "reference": issue.ID, "cursor": "unsupported"}, operatortool.ErrInvalidArguments},
		{operatortool.WorkItem, map[string]any{"project_id": h.Project, "reference": foreignIssue.WorkItemID}, operatortool.ErrAccessDenied},
		{operatortool.WorkItem, map[string]any{"project_id": h.Project, "reference": issue.ID, "url": "https://foreign.invalid"}, operatortool.ErrInvalidArguments},
		{operatortool.WorkComments, map[string]any{"project_id": h.Project, "reference": issue.ID, "limit": 201}, operatortool.ErrInvalidArguments},
		{operatortool.CreateChange, map[string]any{"project_id": h.Project, "work_item_id": issue.ID}, operatortool.ErrUnknownTool},
		{operatortool.AppUpdates, map[string]any{}, operatortool.ErrUnknownTool},
		{operatortool.WorkAttemptReceipt, map[string]any{"project_id": foreignProject.ID, "reference": foreignIssue.WorkItemID, "native_attempt_id": owner.CompletionData().AttemptID}, operatortool.ErrAccessDenied},
		{operatortool.WorkAttemptReceipt, map[string]any{"project_id": h.Project, "reference": foreignIssue.WorkItemID, "native_attempt_id": owner.CompletionData().AttemptID}, operatortool.ErrAccessDenied},
		{operatortool.WorkAttemptReceipt, map[string]any{"project_id": h.Project, "reference": other.WorkItemID, "native_attempt_id": owner.CompletionData().AttemptID}, operatortool.ErrAccessDenied},
		{operatortool.WorkAttemptReceipt, map[string]any{"project_id": h.Project, "reference": other.WorkItemID, "attempt_id": 42}, operatortool.ErrAccessDenied},
		{operatortool.WorkAttemptReceipt, map[string]any{"project_id": h.Project, "reference": issue.ID}, operatortool.ErrInvalidArguments},
		{operatortool.BoardActivity, map[string]any{"project_id": h.Project, "reference": issue.ID, "limit": 201}, operatortool.ErrInvalidArguments},
	} {
		arguments, err := json.Marshal(test.args)
		if err != nil {
			t.Fatal(err)
		}
		result, err := handler(t.Context(), runner.AgentToolCall{Name: test.name, Arguments: arguments})
		if !errors.Is(err, test.want) || result.Success {
			t.Fatalf("refusal %s: success=%t error=%v, want %v", test.name, result.Success, err, test.want)
		}
	}
	finished := owner.CompletionData()
	finished.Sequence++
	finished.Outcome = "failed"
	finished.CompletionBody = strings.Repeat("<", 64<<10)
	if err := h.Native.AppendEvent(t.Context(), item, tracker.NativeRunEvent{Mutation: api.NativeMutationKey(), Type: "run.finished", SchemaVersion: 1, Data: finished}); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{1, 20, 200} {
		t.Run("oversized_run_summary/"+strconv.Itoa(limit), func(t *testing.T) {
			arguments, err := json.Marshal(map[string]any{"project_id": string(h.Project), "reference": issue.ID, "limit": limit})
			if err != nil {
				t.Fatal(err)
			}
			result, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.WorkRuns, Arguments: arguments})
			var page operatortool.WorkReadResult[tracker.Page[tracker.NativeAttempt]]
			if err != nil || !result.Success || json.Unmarshal([]byte(result.Content), &page) != nil || len(result.Content) > operatortool.MaxResultBytes || len(page.Data.Items) != 1 {
				t.Fatalf("lost bounded run summary: result=%s error=%v", result.Content, err)
			}
			attempt := page.Data.Items[0]
			if attempt.AttemptID != finished.AttemptID || attempt.LeaseID != finished.LeaseID || attempt.FencingToken != finished.FencingToken || attempt.CompletionBody != "" || !slices.Contains(attempt.Unavailable, "completion_body") {
				t.Fatalf("lost projected attempt authority: %+v", attempt)
			}
		})
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	result, err = handler(cancelled, runner.AgentToolCall{Name: operatortool.WorkList, Arguments: listArgs})
	if !errors.Is(err, context.Canceled) || result.Success {
		t.Fatalf("cancelled search authority: success=%t error=%v", result.Success, err)
	}
	if err := h.Native.Release(t.Context(), owner.Claim.Lease, "cancelled"); err != nil {
		t.Fatal(err)
	}
	result, err = handler(t.Context(), runner.AgentToolCall{Name: operatortool.WorkList, Arguments: listArgs})
	if !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) || result.Success {
		t.Fatalf("lost search authority: success=%t error=%v", result.Success, err)
	}
	result, err = handler(t.Context(), runner.AgentToolCall{Name: operatortool.WorkAttemptReceipt, Arguments: receiptArgs})
	if !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) || result.Success {
		t.Fatalf("lost execution authority: success=%t error=%v", result.Success, err)
	}
	retainedArgs, err := json.Marshal(map[string]string{"project_id": string(h.Project), "reference": issue.ID, "view": "recovery"})
	if err != nil {
		t.Fatal(err)
	}
	result, err = handler(t.Context(), runner.AgentToolCall{Name: operatortool.WorkItem, Arguments: retainedArgs})
	if !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) || result.Success {
		t.Fatal("retained read bypassed execution authority")
	}
	for _, name := range []string{operatortool.ReadAttachmentMetadata, operatortool.ReadAttachment} {
		arguments, err := json.Marshal(map[string]string{"project_id": string(h.Project), "attachment_id": "att_" + strings.Repeat("0", 32)})
		if err != nil {
			t.Fatal(err)
		}
		result, err := handler(t.Context(), runner.AgentToolCall{Name: name, Arguments: arguments})
		if !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) || result.Success {
			t.Fatalf("lost attachment read authority: success=%t error=%v", result.Success, err)
		}
	}
}

func runNativeChangeOversizedReviewRecovery(t *testing.T, factories scenariotest.Constructors) {
	scenariotest.RepositoryRootOnce.Do(func() { scenariotest.NativeChangeFixtureRoot = os.Getenv("TMPDIR") })
	h := scenariotest.NewPlannerHub(t, "In Review", []tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}}, {Name: "In Progress", Dispatchable: true, Transitions: []string{"In Review", "Done", "Todo"}}, {Name: "In Review", Transitions: []string{"In Progress", "Done"}}, {Name: "Done", Terminal: true, Transitions: []string{"Todo"}}}, factories)
	type evidence struct {
		name    string
		item    tracker.NativeWorkItemID
		change  tracker.ChangeRequest
		version tracker.ChangeVersion
		reviews []tracker.ChangeReview
	}
	var fixtures []evidence
	for i, field := range []string{"criterion", "security finding", "implementation commands", "second implementation commands"} {
		issue := h.CreateInProgress(t, "Oversized retained "+field)
		item := tracker.NativeWorkItemID(issue.ID)
		change, err := h.Admin.CreateChange(t.Context(), item, tracker.CreateChange{Mutation: api.NativeMutationKey(), Title: "Retained review"})
		if err != nil {
			t.Fatal(err)
		}
		version := h.Publish(t, item, change.ID, scenariotest.NativeChangeFixtureHead([]string{"b", "c", "d", "e"}[i]))
		reviews := []tracker.ChangeReview{
			{ID: fmt.Sprintf("review_small_%d", i), VersionID: version.ID, Decision: "approved", Body: "Initial review"},
			{ID: fmt.Sprintf("review_large_%d", i), VersionID: version.ID, Decision: "changes_requested"},
		}
		for index := range reviews {
			reviews[index].CreatedAt = h.Clock().UTC()
			reviews[index].Actor = tracker.Actor{Kind: "human", PrincipalID: "example_admin"}
		}
		large := &reviews[1]
		text := strings.Repeat("<\\\"\n世界", 40000)
		switch i {
		case 0:
			large.Validator = &gate.ValidatorResult{Attribution: "unknown", VersionID: version.ID, HeadSHA: version.HeadSHA, Verdict: "rework", Submitted: true, Findings: []gate.Finding{{Attribution: "unknown", Severity: "p1", Body: "Failed criterion"}}, CriteriaEvidence: []gate.CriterionEvidence{{Criterion: "Retained criterion", Kind: gate.EvidenceNotVerified, Behavior: text, ReceiptIDs: []string{"receipt_failed"}, HeadSHA: version.HeadSHA}}, Commands: []gate.CommandResult{{Attribution: "unknown", Findings: []gate.Finding{{Attribution: "unknown", Body: "Command failed"}}, ReceiptID: "receipt_failed", HeadSHA: version.HeadSHA, ExitCode: 1, Output: "Failed"}}}
		case 1:
			large.SecurityAudit = &tracker.SecurityAuditReview{VersionID: version.ID, Verdict: "rework", Run: securityaudit.Run{Attribution: "unknown", Repository: version.Repository, BaseSHA: version.BaseSHA, HeadSHA: version.HeadSHA, Verdict: "fail", Findings: []securityaudit.Finding{{Attribution: "unknown", ID: "finding_blocking", Severity: "p2", Body: text}}}}
		default:
			result := &gate.ValidatorResult{Attribution: "unknown", VersionID: version.ID, Repository: version.Repository, BaseSHA: version.BaseSHA, HeadSHA: version.HeadSHA, Verdict: "rework", Submitted: true, Findings: []gate.Finding{{Attribution: "unknown", Severity: "p2", Body: "Command evidence requires rework"}}}
			for command := range 76 {
				receipt := fmt.Sprintf("receipt_%d_%02d", i, command)
				result.Commands = append(result.Commands, gate.CommandResult{Attribution: "unknown", ReceiptID: receipt, Execution: "executed", Command: fmt.Sprintf("go test -timeout=60s ./internal/example%d -run TestCase%d", i, command), HeadSHA: version.HeadSHA, TreeSHA: strings.Repeat("f", 40), ExitCode: command % 2, Output: fmt.Sprintf("Command %d result\n", command) + strings.Repeat("output <\\\"\n世界", 500)})
				if command%2 != 0 {
					result.Commands[command].Findings = []gate.Finding{{Attribution: "unknown", Body: "Command failed", CheckCommand: result.Commands[command].Command}}
				}
				result.CriteriaEvidence = append(result.CriteriaEvidence, gate.CriterionEvidence{Criterion: fmt.Sprintf("Command criterion %d", command), Kind: gate.EvidenceNotVerified, Behavior: "Command evidence retained", ReceiptIDs: []string{receipt}, HeadSHA: version.HeadSHA})
			}
			large.ImplementationReview = result
			bounded := *result
			bounded.Commands = slices.Clone(result.Commands)
			for command := range bounded.Commands {
				bounded.Commands[command] = tracker.PublicGateResult(bounded.Commands[command])
				if !bounded.Commands[command].OutputTruncated {
					t.Fatal("many-command fixture did not exercise normal output bounding")
				}
			}
			raw, err := json.Marshal(bounded)
			if err != nil || len(raw) <= operatortool.MaxResultBytes {
				t.Fatalf("many-command review must overflow after normal output bounding: bytes=%d error=%v", len(raw), err)
			}
			t.Logf("%s: commands=%d bounded_review_bytes=%d", field, len(result.Commands), len(raw))
		}
		fixtures = append(fixtures, evidence{name: field, item: item, change: change, version: version, reviews: reviews})
	}
	h.Seed(func(w tenantstore.Writer) error {
		for _, fixture := range fixtures {
			for _, review := range fixture.reviews {
				raw, err := json.Marshal(review)
				if err != nil {
					return err
				}
				row, err := h.PrepareEvidence(eventstore.Evidence{OrganizationID: h.Organization, ChangeID: fixture.change.ID, VersionID: new(review.VersionID), Kind: "review", SourceKey: new(review.ID)}, raw)
				if err != nil {
					return err
				}
				if _, err := w.AppendEvidence(t.Context(), row); err != nil {
					return err
				}
			}
		}
		return nil
	})
	h.Restart()
	nativeTransport := scenariotest.FixtureClient(h.Native.Transport()).Requests.Load()
	scenariotest.FixtureClient(h.Native.Transport()).Requests.Store(scenariotest.ExecutionRoundTrip(func(request *http.Request) (*http.Response, error) {
		response, err := nativeTransport.RoundTrip(request)
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			return nil, err
		}
		if len(data) > operatortool.MaxResultBytes {
			t.Errorf("recovery transport exceeded byte cap: %d", len(data))
		}
		response.Body = io.NopCloser(strings.NewReader(string(data)))
		return response, nil
	}))
	t.Cleanup(func() { scenariotest.FixtureClient(h.Native.Transport()).Requests.Store(nativeTransport) })
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			path, err := api.ChangePath(fixture.item, fixture.change.ID, "")
			if err != nil {
				t.Fatal(err)
			}
			var first operatortool.ChangeResult
			if err := h.Native.Transport().Request(t.Context(), http.MethodGet, h.Native.Scope()+path+"?view=bounded", nil, &first); err != nil {
				t.Fatal(err)
			}
			if first.Read.Sections["reviews"].Complete || len(first.Detail.Reviews) != 1 {
				t.Fatal("fixture must fit its current page and defer its oversized review")
			}
			var next operatortool.ChangeResult
			err = h.Native.Transport().Request(t.Context(), http.MethodGet, h.Native.Scope()+path+"?view=bounded&section=reviews&cursor="+first.Read.Sections["reviews"].NextCursor, nil, &next)
			if err != nil || next.Fragment == nil || next.Read.Sections["reviews"].Complete || len(next.Detail.Reviews) != 0 {
				t.Fatalf("oversized continuation did not return a bounded fragment: %v", err)
			}
			var second operatortool.ChangeResult
			err = h.Native.Transport().Request(t.Context(), http.MethodGet, h.Native.Scope()+path+"?view=bounded&section=reviews&cursor="+next.Read.Sections["reviews"].NextCursor, nil, &second)
			if err != nil || second.Fragment == nil || second.Fragment.Offset == 0 || second.Detail == nil || !reflect.DeepEqual(second.Detail.Summary, first.Detail.Summary) {
				t.Fatalf("nonzero-offset fragment did not preserve change summary: err=%v fragment=%+v got=%+v want=%+v", err, second.Fragment, second.Detail, first.Detail.Summary)
			}
			newer, err := h.Admin.CreateChange(t.Context(), fixture.item, tracker.CreateChange{Mutation: api.NativeMutationKey(), Title: "Newer independent Change"})
			if err != nil {
				t.Fatal(err)
			}
			newerVersion := h.Publish(t, fixture.item, newer.ID, scenariotest.NativeChangeFixtureHead("f"))
			latest, err := h.Native.CurrentChange(t.Context(), fixture.item)
			if err != nil || latest.Change.ID != newer.ID || latest.Change.CurrentVersion != newerVersion.ID {
				t.Fatalf("newer Change is not independently usable: %v", err)
			}
			detail, err := h.Native.RuntimeChange(t.Context(), fixture.item, fixture.change.ID)
			if err != nil {
				t.Fatalf("recover oversized retained review: %v", err)
			}
			if !reflect.DeepEqual(detail.Reviews, fixture.reviews) {
				t.Fatal("recovery lost complete review verdicts, criteria, findings or receipts")
			}
			if detail.Change.ID != fixture.change.ID || detail.Change.CurrentVersion != fixture.version.ID || len(detail.Versions) != 1 || detail.Versions[0].ID != fixture.version.ID || detail.Versions[0].HeadSHA != fixture.version.HeadSHA || !reflect.DeepEqual(detail.Versions[0].Source, fixture.version.Source) {
				t.Fatal("recovery changed immutable source/version identity")
			}
			state, err := h.Connector.ReadChangeReview(t.Context(), string(fixture.item), fixture.change.ID, fixture.version.ID, fixture.version.HeadSHA)
			if err != nil || !state.Current || state.Reviewed || !state.ChangesRequested {
				t.Fatalf("controller recovery changed failing review state: %+v, %v", state, err)
			}
			canonical, err := h.Admin.Change(t.Context(), fixture.item, fixture.change.ID)
			if err != nil || !reflect.DeepEqual(canonical.Reviews, fixture.reviews) {
				t.Fatalf("recovery changed canonical reviews: %v", err)
			}
		})
	}
}

const maxResponseBytes = 1 << 20
