package nativechange

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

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
			if err == nil || result.Success {
				t.Fatalf("expected invalid add_comment (%s) to be refused, got result=%+v err=%v", invalid.name, result, err)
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
