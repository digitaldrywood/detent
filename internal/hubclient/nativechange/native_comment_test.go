package nativechange

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestNativeExecutionAddCommentToolContract(t *testing.T) {
	t.Parallel()
	leasedID := tracker.NativeWorkItemID("wi_" + strings.Repeat("a", 32))
	wantPath := "/api/v2/organizations/org_test/projects/prj_test/work-items/" + string(leasedID) + "/comments"

	type recordedComment struct {
		path    string
		request tracker.CreateComment
	}
	var (
		mu       sync.Mutex
		requests []recordedComment
		byKey    = map[string]tracker.NativeComment{}
		status   = http.StatusOK
		respBody string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/comments") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
			return
		}
		var req tracker.CreateComment
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, recordedComment{path: r.URL.Path, request: req})
		currentStatus := status
		currentRespBody := respBody
		if currentStatus == http.StatusOK {
			existing, ok := byKey[req.IdempotencyKey]
			if !ok {
				existing = tracker.NativeComment{ID: fmt.Sprintf("cmt_%d", len(byKey)+1), Body: req.Body}
				byKey[req.IdempotencyKey] = existing
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(existing)
			return
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(currentStatus)
		_, _ = w.Write([]byte(currentRespBody))
	}))
	t.Cleanup(server.Close)

	client, err := newTestClient(t, Config{URL: server.URL, TokenSource: func() string { return "test" }, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	scheduler, err := newTestScheduler(client, SchedulerConfig{Machine: Machine{ID: "machine", Hostname: "host", Version: "test", Capacity: 1}, HeartbeatInterval: time.Second, LeaseTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	native, err := client.Native("org_test", "prj_test")
	if err != nil {
		t.Fatal(err)
	}
	source, _ := NewNativeConnector(native)
	descriptor := clientTestPolicy()
	lease := tracker.NativeLease{WorkItemID: leasedID, ID: "lease-1", FencingToken: 7, PolicyID: descriptor.ID}
	fixtureInstallClaim(t, scheduler, nativeClaim{source: source, lease: lease, deadline: time.Now().Add(time.Hour)}, descriptor, "project")
	execution := &nativeExecution{
		scheduler: authority(scheduler),
		claim:     nativeClaim{source: source, lease: lease, deadline: time.Now().Add(time.Hour)},
		data: tracker.NativeRunData{
			RunID: "run_1", AttemptID: "attempt_1", LeaseID: lease.ID, FencingToken: lease.FencingToken,
			Identity: &tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "example-model"},
		},
	}

	tools, handler := execution.AgentTools()
	var commentDef *runner.AgentTool
	for i := range tools {
		if tools[i].Name == operatortool.AddComment {
			commentDef = &tools[i]
			break
		}
	}
	if commentDef == nil {
		t.Fatal("worker MCP toolset omitted lease-scoped add_comment")
	}
	var schema struct {
		AdditionalProperties bool                       `json:"additionalProperties"`
		Required             []string                   `json:"required"`
		Properties           map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(commentDef.InputSchema, &schema); err != nil {
		t.Fatalf("decode add_comment schema: %v", err)
	}
	if schema.AdditionalProperties || !slices.Equal(schema.Required, []string{"body"}) || len(schema.Properties) != 1 || schema.Properties["body"] == nil {
		t.Fatalf("unexpected add_comment schema: %s", commentDef.InputSchema)
	}

	for _, invalid := range []struct {
		name string
		args []byte
	}{
		{"unknown identifier", []byte(`{"body":"evidence","identifier":"wi_other"}`)},
		{"unknown project_id", []byte(`{"body":"evidence","project_id":"prj_foreign"}`)},
		{"unknown work_item_id", []byte(`{"body":"evidence","work_item_id":"wi_other"}`)},
		{"blank body", []byte(`{"body":"   \n\t  "}`)},
		{"oversized body", []byte(`{"body":"` + strings.Repeat("a", maxWorkerCommentBytes+1) + `"}`)},
		{"null byte", []byte(`{"body":"bad\u0000byte"}`)},
		{"invalid utf8", []byte("{\"body\":\"bad\xffbyte\"}")},
		{"trailing json", []byte(`{"body":"ok"}{}`)},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			result, err := handler(t.Context(), runner.AgentToolCall{
				Name:      operatortool.AddComment,
				Arguments: json.RawMessage(invalid.args),
			})
			if err == nil || result.Success || errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
				t.Fatalf("expected invalid add_comment (%s) to be refused for invalid arguments, got result=%+v err=%v", invalid.name, result, err)
			}
		})
	}
	mu.Lock()
	if len(requests) != 0 {
		t.Fatalf("invalid add_comment inputs triggered %d HTTP requests", len(requests))
	}
	mu.Unlock()

	rawFirst := json.RawMessage(`{"body":"Verification evidence"}`)
	firstRes, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.AddComment, Arguments: rawFirst})
	if err != nil || !firstRes.Success {
		t.Fatalf("leased add_comment failed: result=%+v err=%v", firstRes, err)
	}
	var first tracker.NativeComment
	if err := json.Unmarshal([]byte(firstRes.Content), &first); err != nil {
		t.Fatalf("decode first comment: %v", err)
	}
	replayRes, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.AddComment, Arguments: rawFirst})
	if err != nil || !replayRes.Success {
		t.Fatalf("replayed add_comment failed: result=%+v err=%v", replayRes, err)
	}
	var replay tracker.NativeComment
	if err := json.Unmarshal([]byte(replayRes.Content), &replay); err != nil {
		t.Fatalf("decode replay comment: %v", err)
	}
	if replay.ID != first.ID {
		t.Fatalf("replay comment id = %q, want %q", replay.ID, first.ID)
	}
	secondRes, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.AddComment, Arguments: json.RawMessage(`{"body":"Second verification note"}`)})
	if err != nil || !secondRes.Success {
		t.Fatalf("second add_comment failed: result=%+v err=%v", secondRes, err)
	}
	var second tracker.NativeComment
	if err := json.Unmarshal([]byte(secondRes.Content), &second); err != nil {
		t.Fatalf("decode second comment: %v", err)
	}
	if second.ID == first.ID {
		t.Fatalf("distinct comment reused id %q", first.ID)
	}

	mu.Lock()
	if len(requests) != 3 {
		t.Fatalf("recorded comment requests = %d, want 3", len(requests))
	}
	for i, rec := range requests {
		if rec.path != wantPath {
			t.Fatalf("request[%d] path = %q, want %q", i, rec.path, wantPath)
		}
		if rec.request.LeaseID != lease.ID || rec.request.FencingToken != lease.FencingToken {
			t.Fatalf("request[%d] fence = (%q, %d), want (%q, %d)", i, rec.request.LeaseID, rec.request.FencingToken, lease.ID, lease.FencingToken)
		}
	}
	if requests[0].request.IdempotencyKey != requests[1].request.IdempotencyKey {
		t.Fatalf("identical comment bodies used different idempotency keys: %q vs %q", requests[0].request.IdempotencyKey, requests[1].request.IdempotencyKey)
	}
	if requests[0].request.IdempotencyKey == requests[2].request.IdempotencyKey {
		t.Fatalf("distinct comment bodies shared idempotency key %q", requests[0].request.IdempotencyKey)
	}
	status = http.StatusConflict
	respBody = `{"code":"stale_fencing_token","error":"Lease fencing token is stale"}`
	mu.Unlock()

	staleRes, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.AddComment, Arguments: json.RawMessage(`{"body":"Stale fence body"}`)})
	if !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) || staleRes.Success {
		t.Fatalf("stale fence response = (%+v, %v), want ErrExecutionAuthorityUnavailable", staleRes, err)
	}

	mu.Lock()
	beforeLoss := len(requests)
	mu.Unlock()
	execution.mu.Lock()
	execution.claim.lease = tracker.NativeLease{}
	execution.mu.Unlock()
	noLeaseRes, err := execution.addComment(t.Context(), json.RawMessage(`{"body":"Without lease"}`))
	if !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) || noLeaseRes.Success {
		t.Fatalf("no-lease addComment = (%+v, %v), want ErrExecutionAuthorityUnavailable", noLeaseRes, err)
	}
	fixtureSetNow(scheduler, time.Now().Add(2*time.Hour))
	expiredRes, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.AddComment, Arguments: json.RawMessage(`{"body":"After lease expiry"}`)})
	if !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) || expiredRes.Success {
		t.Fatalf("expired-lease add_comment = (%+v, %v), want ErrExecutionAuthorityUnavailable", expiredRes, err)
	}
	mu.Lock()
	if len(requests) != beforeLoss {
		t.Fatalf("lost-lease add_comment sent %d unexpected HTTP requests", len(requests)-beforeLoss)
	}
	mu.Unlock()
}

func TestNativeExecutionLeaseScopedComment(t *testing.T) {
	t.Parallel()
	h := newNativeChangeHub(t, true)
	issue := h.createInProgress(t, "Publish visual verification evidence")
	other := createIndependentNativeIssue(t, h.admin, tracker.CreateIssue{
		Mutation: nativeMutationKey(),
		Title:    "Unleased sibling work item",
		Body:     issueContractTestSections,
		State:    "Todo",
	})

	h.claim(t, issue.ID)
	execution := h.scheduler.RunExecution(issue.ID)
	if execution == nil {
		t.Fatal("claimed worker execution is missing")
	}
	if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "test"}); err != nil {
		t.Fatal(err)
	}

	tools, handler := execution.(runner.ToolExecution).AgentTools()
	var commentDef *runner.AgentTool
	for i := range tools {
		if tools[i].Name == operatortool.AddComment {
			commentDef = &tools[i]
			break
		}
	}
	if commentDef == nil {
		t.Fatal("worker MCP toolset omitted lease-scoped add_comment")
	}
	var schema struct {
		AdditionalProperties bool                       `json:"additionalProperties"`
		Required             []string                   `json:"required"`
		Properties           map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(commentDef.InputSchema, &schema); err != nil {
		t.Fatalf("decode add_comment schema: %v", err)
	}
	if schema.AdditionalProperties || !slices.Equal(schema.Required, []string{"body"}) || len(schema.Properties) != 1 || schema.Properties["body"] == nil {
		t.Fatalf("unexpected add_comment schema: %s", commentDef.InputSchema)
	}

	for _, invalid := range []struct {
		name string
		args string
	}{
		{"unknown identifier", `{"body":"evidence","identifier":"` + string(other.WorkItemID) + `"}`},
		{"unknown project_id", `{"body":"evidence","project_id":"prj_foreign"}`},
		{"unknown work_item_id", `{"body":"evidence","work_item_id":"` + string(other.WorkItemID) + `"}`},
		{"blank body", `{"body":"   \n\t  "}`},
		{"oversized body", `{"body":"` + strings.Repeat("a", maxWorkerCommentBytes+1) + `"}`},
		{"null byte", `{"body":"bad\u0000byte"}`},
		{"trailing json", `{"body":"ok"}{}`},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			result, err := handler(t.Context(), runner.AgentToolCall{
				Name:      operatortool.AddComment,
				Arguments: json.RawMessage(invalid.args),
			})
			if err == nil || result.Success || errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
				t.Fatalf("expected invalid add_comment (%s) to be refused for invalid arguments, got result=%+v err=%v", invalid.name, result, err)
			}
		})
	}

	evidenceBody := "## Visual verification evidence\n\nVerified screenshot rendering across desktop and mobile."
	rawArgs, err := json.Marshal(map[string]string{"body": evidenceBody})
	if err != nil {
		t.Fatal(err)
	}
	result, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.AddComment, Arguments: rawArgs})
	if err != nil || !result.Success {
		t.Fatalf("leased add_comment failed: result=%+v err=%v", result, err)
	}
	var first tracker.NativeComment
	if err := json.Unmarshal([]byte(result.Content), &first); err != nil {
		t.Fatalf("decode first comment response: %v (content=%s)", err, result.Content)
	}
	if first.ID == "" || first.Body != evidenceBody {
		t.Fatalf("unexpected first comment: %+v", first)
	}

	replay, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.AddComment, Arguments: rawArgs})
	if err != nil || !replay.Success {
		t.Fatalf("idempotent add_comment replay failed: result=%+v err=%v", replay, err)
	}
	var replayed tracker.NativeComment
	if err := json.Unmarshal([]byte(replay.Content), &replayed); err != nil {
		t.Fatalf("decode replayed comment response: %v", err)
	}
	if replayed.ID != first.ID {
		t.Fatalf("replay created duplicate comment: got %s want %s", replayed.ID, first.ID)
	}

	secondBody := "Follow-up verification note: keyboard focus order confirmed."
	secondArgs, err := json.Marshal(map[string]string{"body": secondBody})
	if err != nil {
		t.Fatal(err)
	}
	secondResult, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.AddComment, Arguments: secondArgs})
	if err != nil || !secondResult.Success {
		t.Fatalf("second distinct add_comment failed: result=%+v err=%v", secondResult, err)
	}
	var second tracker.NativeComment
	if err := json.Unmarshal([]byte(secondResult.Content), &second); err != nil {
		t.Fatalf("decode second comment response: %v", err)
	}
	if second.ID == "" || second.ID == first.ID || second.Body != secondBody {
		t.Fatalf("unexpected second comment: %+v", second)
	}

	comments, err := h.admin.Comments(t.Context(), tracker.NativeWorkItemID(issue.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(comments.Items) != 2 {
		t.Fatalf("leased item comments = %d, want 2", len(comments.Items))
	}

	exec := execution.(*nativeExecution)
	exec.mu.Lock()
	activeLease := exec.claim.lease
	exec.mu.Unlock()

	if _, err := h.native.CreateComment(t.Context(), other.WorkItemID, tracker.CreateComment{
		Mutation: tracker.Mutation{IdempotencyKey: "wrong-item-comment", LeaseID: activeLease.ID, FencingToken: activeLease.FencingToken},
		Body:     "Cross-item comment attempt",
	}); !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
		t.Fatalf("cross-item comment with leased item's fence = %v, want ErrExecutionAuthorityUnavailable", err)
	}
	if _, err := h.native.CreateComment(t.Context(), other.WorkItemID, tracker.CreateComment{
		Mutation: tracker.Mutation{IdempotencyKey: "leaseless-other-comment"},
		Body:     "Leaseless comment on unleased item",
	}); !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
		t.Fatalf("leaseless comment on unleased item = %v, want ErrExecutionAuthorityUnavailable", err)
	}
	if _, err := h.native.CreateComment(t.Context(), activeLease.WorkItemID, tracker.CreateComment{
		Mutation: tracker.Mutation{IdempotencyKey: "wrong-fence-comment", LeaseID: activeLease.ID, FencingToken: activeLease.FencingToken + 1},
		Body:     "Wrong fencing token attempt",
	}); !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
		t.Fatalf("comment with mismatched fencing token = %v, want ErrExecutionAuthorityUnavailable", err)
	}
	otherComments, err := h.admin.Comments(t.Context(), other.WorkItemID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(otherComments.Items) != 0 {
		t.Fatalf("sibling item received unauthorized comment: %+v", otherComments.Items)
	}

	if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "released"); err != nil {
		t.Fatal(err)
	}
	afterRelease, err := handler(t.Context(), runner.AgentToolCall{
		Name:      operatortool.AddComment,
		Arguments: json.RawMessage(`{"body":"After lease release"}`),
	})
	if err == nil || afterRelease.Success {
		t.Fatalf("add_comment succeeded after lease release: result=%+v err=%v", afterRelease, err)
	}
}
