package nativechange

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/scenariotest"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestNativeTerminalFailedReleaseSemantics(t *testing.T) {
	t.Parallel()

	t.Run("failed_terminal_closes_worker_before_run_finished_and_releases_before_ttl", func(t *testing.T) {
		t.Parallel()
		h := newNativeChangeHubTransport(t, "In Review", []tracker.NativeState{
			{Name: "In Progress", Dispatchable: true, Transitions: []string{"Done"}},
			{Name: "Done", Terminal: true},
		}, true)
		issue := h.createInProgress(t, "failed terminal closes worker before finish")
		h.claim(t, issue.ID)
		execution := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test"}); err != nil {
			t.Fatal(err)
		}
		var order []string
		if err := execution.KeepWorker(func(context.Context) error {
			order = append(order, "worker_close")
			return nil
		}, nil); err != nil {
			t.Fatal(err)
		}
		if err := execution.PrepareFinish(t.Context(), "failed", "attempt failed", nil); err != nil {
			t.Fatal(err)
		}
		client := execution.claim.source.NativeClient().Transport()
		next := fixtureClient(client).requests.Load()
		fixtureClient(client).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
			switch {
			case request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/events"):
				order = append(order, "run_finished")
			case request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/release"):
				order = append(order, "release")
			}
			return next.RoundTrip(request)
		}))
		if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
			t.Fatalf("ReleaseClaim = %v", err)
		}
		if len(order) != 3 || order[0] != "worker_close" || order[1] != "run_finished" || order[2] != "release" {
			t.Fatalf("order = %v, want [worker_close run_finished release]", order)
		}
		evidence, err := h.admin.RuntimeEvidence(t.Context(), tracker.NativeWorkItemID(issue.ID), "")
		if err != nil || evidence.Attempt == nil {
			t.Fatalf("RuntimeEvidence = %+v, %v", evidence, err)
		}
		if evidence.Attempt.Status != "failed" || evidence.Attempt.ClaimReleasedAt == nil {
			t.Fatalf("attempt = status=%s released=%v, want failed with ClaimReleasedAt", evidence.Attempt.Status, evidence.Attempt.ClaimReleasedAt)
		}
	})

	t.Run("live_worker_blocks_release_and_protects_successor_until_retired", func(t *testing.T) {
		t.Parallel()
		h := newNativeChangeHubTransport(t, "In Review", []tracker.NativeState{
			{Name: "In Progress", Dispatchable: true, Transitions: []string{"Done"}},
			{Name: "Done", Terminal: true},
		}, true)
		issue := h.createInProgress(t, "live worker blocks release")
		h.claim(t, issue.ID)
		execution := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test"}); err != nil {
			t.Fatal(err)
		}
		var retired atomic.Bool
		if err := execution.KeepWorker(func(context.Context) error {
			if !retired.Load() {
				return errors.New("worker still live")
			}
			return nil
		}, nil); err != nil {
			t.Fatal(err)
		}
		if err := execution.PrepareFinish(t.Context(), "failed", "attempt failed", nil); err != nil {
			t.Fatal(err)
		}
		if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err == nil {
			t.Fatal("ReleaseClaim succeeded while worker was still live")
		}
		evidence, err := h.admin.RuntimeEvidence(t.Context(), tracker.NativeWorkItemID(issue.ID), "")
		if err != nil || evidence.Attempt == nil {
			t.Fatalf("RuntimeEvidence = %+v, %v", evidence, err)
		}
		if evidence.Attempt.ClaimReleasedAt != nil {
			t.Fatalf("lease was released while worker was still live: %+v", evidence.Attempt)
		}
		if candidates := h.candidates(t); len(candidates) != 0 {
			t.Fatalf("successor saw claimable candidate while live worker held lease: %+v", candidates)
		}
		retired.Store(true)
		if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
			t.Fatalf("ReleaseClaim after retirement = %v", err)
		}
		evidence, err = h.admin.RuntimeEvidence(t.Context(), tracker.NativeWorkItemID(issue.ID), "")
		if err != nil || evidence.Attempt == nil {
			t.Fatalf("RuntimeEvidence after retirement = %+v, %v", evidence, err)
		}
		if evidence.Attempt.ClaimReleasedAt == nil {
			t.Fatalf("lease was not released after worker retirement: %+v", evidence.Attempt)
		}
	})

	t.Run("completion_rejection_does_not_mask_transient_release_failure", func(t *testing.T) {
		t.Parallel()
		h := newNativeChangeHubTransport(t, "In Review", []tracker.NativeState{
			{Name: "In Progress", Dispatchable: true, Transitions: []string{"Done"}},
			{Name: "Done", Terminal: true},
		}, true)
		issue := h.createInProgress(t, "completion rejection release retry")
		h.claim(t, issue.ID)
		execution := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test"}); err != nil {
			t.Fatal(err)
		}
		if err := execution.PrepareFinish(t.Context(), "failed", "attempt failed", nil); err != nil {
			t.Fatal(err)
		}
		client := execution.claim.source.NativeClient().Transport()
		next := fixtureClient(client).requests.Load()
		var eventPosts, releasePosts atomic.Int32
		var failRelease atomic.Bool
		failRelease.Store(true)
		fixtureClient(client).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/events") {
				if eventPosts.Add(1) == 1 {
					payload, _ := json.Marshal(map[string]any{
						"code":    "invalid_request",
						"message": "permanent event rejection",
						"details": map[string]any{"rejection": tracker.PublicationRejection{Category: "event_validation", Field: "data.completion_body"}},
					})
					return &http.Response{StatusCode: http.StatusUnprocessableEntity, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(payload))), Request: request}, nil
				}
			}
			if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/release") {
				releasePosts.Add(1)
				if failRelease.Load() {
					payload, _ := json.Marshal(map[string]any{"code": "conflict", "message": "temporary release conflict"})
					return &http.Response{StatusCode: http.StatusConflict, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(payload))), Request: request}, nil
				}
			}
			return next.RoundTrip(request)
		}))
		err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed")
		if err == nil {
			t.Fatal("ReleaseClaim succeeded despite release 409 conflict")
		}
		var rejected interface{ CompletionRejected() }
		if errors.As(err, &rejected) {
			t.Fatalf("CompletionRejected masked release failure: %v", err)
		}
		failRelease.Store(false)
		err = h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed")
		if err == nil || !errors.As(err, &rejected) {
			t.Fatalf("ReleaseClaim retry = %v, want CompletionRejected after release succeeds", err)
		}
		evidence, err := h.admin.RuntimeEvidence(t.Context(), tracker.NativeWorkItemID(issue.ID), "")
		if err != nil || evidence.Attempt == nil {
			t.Fatalf("RuntimeEvidence = %+v, %v", evidence, err)
		}
		if evidence.Attempt.ClaimReleasedAt == nil {
			t.Fatalf("lease was not released after retry: %+v", evidence.Attempt)
		}
	})

	for _, tc := range []struct {
		name       string
		status     int
		code       string
		wantErr    bool
		wantActive bool
	}{
		{name: "already_finished_failed_attempt_with_stale_409_runner_session_releases_before_ttl", status: http.StatusConflict, code: "stale_fencing_token"},
		{name: "already_finished_failed_attempt_with_403_forbidden_runner_session_does_not_bypass_error", status: http.StatusForbidden, code: "forbidden", wantErr: true, wantActive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newNativeChangeHubTransport(t, "In Review", []tracker.NativeState{
				{Name: "In Progress", Dispatchable: true, Transitions: []string{"Done"}},
				{Name: "Done", Terminal: true},
			}, true)
			issue := h.createInProgress(t, tc.name)
			h.claim(t, issue.ID)
			execution := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
			if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test"}); err != nil {
				t.Fatal(err)
			}
			sessions := api.NewRunnerSessions(execution.claim.source.NativeClient())
			r, err := runner.NewRunner(runner.Dependencies{
				Store:         sessions,
				ProcessSource: scenariotest.EmptyProcessSource,
				Workspace:     &scenariotest.ConversationStubWorkspace{Info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"}},
				AgentBackend:  &scenariotest.CommittingAgent{},
			})
			if err != nil {
				t.Fatalf("NewRunner = %v", err)
			}
			cb := r.LocalRunCallbacks(runner.RunRequest{Execution: execution})
			sessionIDVal, err := cb.Handle(t.Context(), "store.StartSession", []json.RawMessage{mustJSON(t, store.SessionStart{
				ProjectID:        string(h.project),
				IssueID:          issue.ID,
				Identifier:       issue.Identifier,
				StartedAt:        time.Now().UTC(),
				AgentBackendKind: "codex",
				AgentRole:        "implement",
			})})
			if err != nil {
				t.Fatalf("Handle(start_session) = %v", err)
			}
			if _, err := cb.Handle(t.Context(), "usage", []json.RawMessage{mustJSON(t, runner.UsageUpdate{DetentSessionID: sessionIDVal.(int64), TurnCount: 1})}); err != nil {
				t.Fatalf("Handle(usage) = %v", err)
			}
			if err := execution.KeepWorker(func(closeCtx context.Context) error {
				return cb.Finish(closeCtx, time.Now().UTC())
			}, nil); err != nil {
				t.Fatal(err)
			}
			if err := execution.PrepareFinish(t.Context(), "failed", "attempt failed", nil); err != nil {
				t.Fatal(err)
			}
			if err := execution.Finish(t.Context(), "failed"); err != nil {
				t.Fatalf("Finish(failed) = %v", err)
			}
			client := execution.claim.source.NativeClient().Transport()
			next := fixtureClient(client).requests.Load()
			var deniedPosts atomic.Int32
			fixtureClient(client).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
				if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/runner-sessions") {
					deniedPosts.Add(1)
					payload, _ := json.Marshal(map[string]any{"code": tc.code, "message": tc.code})
					return &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(payload))), Request: request}, nil
				}
				return next.RoundTrip(request)
			}))
			err = h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ReleaseClaim = nil, want error for %d %s", tc.status, tc.code)
				}
			} else if err != nil {
				t.Fatalf("ReleaseClaim = %v", err)
			}
			if deniedPosts.Load() == 0 {
				t.Fatalf("expected /runner-sessions %d %s to be exercised", tc.status, tc.code)
			}
			evidence, err := h.admin.RuntimeEvidence(t.Context(), tracker.NativeWorkItemID(issue.ID), "")
			if err != nil || evidence.Attempt == nil {
				t.Fatalf("RuntimeEvidence = %+v, %v", evidence, err)
			}
			if tc.wantActive {
				if evidence.Attempt.ClaimReleasedAt != nil {
					t.Fatalf("lease was released despite %d %s: %+v", tc.status, tc.code, evidence.Attempt)
				}
			} else if evidence.Attempt.Status != "failed" || evidence.Attempt.ClaimReleasedAt == nil {
				t.Fatalf("attempt = status=%s released=%v, want failed with ClaimReleasedAt", evidence.Attempt.Status, evidence.Attempt.ClaimReleasedAt)
			}
		})
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
