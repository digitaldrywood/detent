package nativechange

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const maxWorkerCommentBytes = 32768

func commentTool() runner.AgentTool {
	return runner.AgentTool{
		Name:        operatortool.AddComment,
		Description: "Post a human-readable verification or evidence comment on the currently leased native work item. Scoped strictly to this attempt's active fenced lease; cannot target other work items or projects. Identical comment bodies within the same attempt replay idempotently. Never use comments as a machine execution-state bus or for Workpad updates. Maximum body length is 32768 bytes; attach larger diagnostic files with attach_evidence.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"body":{"type":"string","minLength":1,"maxLength":32768}},"required":["body"],"additionalProperties":false}`),
	}
}

func (e *nativeExecution) addComment(ctx context.Context, raw json.RawMessage) (runner.AgentToolResult, error) {
	comment, err := e.postComment(ctx, raw)
	if err != nil {
		return runner.AgentToolResult{Content: err.Error()}, err
	}
	content, err := json.Marshal(comment)
	return runner.AgentToolResult{Content: string(content), Success: err == nil}, err
}

func (e *nativeExecution) postComment(ctx context.Context, raw json.RawMessage) (tracker.NativeComment, error) {
	if !utf8.Valid(raw) {
		return tracker.NativeComment{}, operatortool.ErrInvalidArguments
	}
	var args struct {
		Body string `json:"body"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		return tracker.NativeComment{}, err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) || strings.TrimSpace(args.Body) == "" || len(args.Body) > maxWorkerCommentBytes || strings.ContainsRune(args.Body, 0) {
		return tracker.NativeComment{}, operatortool.ErrInvalidArguments
	}
	e.mu.Lock()
	attempt, lease, source := e.data.AttemptID, e.claim.lease, e.claim.source
	e.mu.Unlock()
	if source == nil || lease.ID == "" || lease.FencingToken <= 0 || lease.WorkItemID == "" {
		return tracker.NativeComment{}, runner.ErrExecutionAuthorityUnavailable
	}
	digest := sha256.New()
	if err := json.NewEncoder(digest).Encode([]string{attempt, args.Body}); err != nil {
		return tracker.NativeComment{}, err
	}
	mutation := tracker.Mutation{
		IdempotencyKey: "comment:" + hex.EncodeToString(digest.Sum(nil)),
		LeaseID:        lease.ID,
		FencingToken:   lease.FencingToken,
	}
	comment, err := source.NativeClient().CreateComment(ctx, lease.WorkItemID, tracker.CreateComment{Mutation: mutation, Body: args.Body})
	return comment, nativeMutationError(err)
}
