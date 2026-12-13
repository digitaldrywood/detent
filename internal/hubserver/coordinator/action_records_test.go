package coordinator

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type moveAnswerStubReader struct {
	tenantstore.Reader
	item    corestore.WorkItem
	attempt leasestore.Attempt
	err     error
}

func (r moveAnswerStubReader) WorkItem(context.Context, tracker.ProjectID, tracker.NativeWorkItemID) (corestore.WorkItem, error) {
	return r.item, nil
}

func (r moveAnswerStubReader) LatestAttempt(context.Context, int64) (leasestore.Attempt, error) {
	return r.attempt, r.err
}

func TestMoveAnswerCheckFallbackOnMissingAttemptMetadata(t *testing.T) {
	t.Parallel()
	humanAction := "human_action"
	progress := "progress"
	for _, test := range []struct {
		name             string
		target           string
		answer           string
		claimDisposition *string
		readErr          error
		wantErr          error
		wantRequestCode  string
		wantBlockerID    string
	}{
		{
			name:    "missing run event moving to Done succeeds",
			target:  "Done",
			answer:  "closing stale item",
			readErr: corestore.ErrNotFound,
		},
		{
			name:             "missing lease moving to Cancelled succeeds",
			target:           "Cancelled",
			answer:           "no longer needed",
			claimDisposition: &progress,
			readErr:          sql.ErrNoRows,
		},
		{
			name:    "native not found moving to Backlog succeeds",
			target:  "Backlog",
			answer:  "deferring work",
			readErr: hubapi.NativeNotFound(),
		},
		{
			name:             "human_action disposition still requires answer when run event missing",
			target:           "Todo",
			answer:           "",
			claimDisposition: &humanAction,
			readErr:          corestore.ErrNotFound,
			wantRequestCode:  "invalid_request",
		},
		{
			name:             "human_action disposition binds blocker attempt when answer supplied",
			target:           "Todo",
			answer:           "use staging credentials",
			claimDisposition: &humanAction,
			readErr:          corestore.ErrNotFound,
			wantBlockerID:    "att_orphaned",
		},
		{
			name:    "real storage failure is not swallowed",
			target:  "Done",
			answer:  "closing",
			readErr: operatortool.ErrServiceUnavailable,
			wantErr: operatortool.ErrServiceUnavailable,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			deps := MoveAnswerDeps{
				ReadTenant: func(_ context.Context, _ tracker.OrganizationID, read func(tenantstore.Reader) error) error {
					return read(moveAnswerStubReader{
						item:    corestore.WorkItem{ID: 42, NativeID: "wi_example"},
						attempt: leasestore.Attempt{ID: "att_orphaned", ClaimDisposition: test.claimDisposition},
					})
				},
				ReadAttempt: func(context.Context, hubscope.NativeScope, string, string) (tracker.NativeAttempt, error) {
					return tracker.NativeAttempt{}, test.readErr
				},
			}
			got, err := deps.Check(
				t.Context(),
				hubscope.NativeScope{Organization: "org_example", Project: "prj_example"},
				tracker.NativeIssue{NativeReference: tracker.NativeReference{WorkItemID: "wi_example"}, State: "Blocked"},
				test.target,
				test.answer,
			)
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("error = %v, want %v", err, test.wantErr)
				}
				return
			}
			if test.wantRequestCode != "" {
				var reqErr *operatortool.RequestError
				if !errors.As(err, &reqErr) || reqErr.Code != test.wantRequestCode {
					t.Fatalf("error = %v, want RequestError(%q)", err, test.wantRequestCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.BlockerAttemptID != test.wantBlockerID {
				t.Fatalf("BlockerAttemptID = %q, want %q", got.BlockerAttemptID, test.wantBlockerID)
			}
		})
	}
}

func TestActionHTTPPostDurableDecisionAndCancellation(t *testing.T) {
	t.Parallel()
	storedArgs := json.RawMessage(`{"work_item_id":"wi_1","title":"Stored title"}`)
	reorderedArgs := json.RawMessage(`{"title":"Stored title","work_item_id":"wi_1"}`)
	tamperedArgs := json.RawMessage(`{"work_item_id":"wi_1","title":"Tampered title"}`)
	for _, test := range []struct {
		name           string
		action         chat.Action
		state          ActionState
		authorizeErr   error
		wantStatus     int
		wantExecuted   bool
		wantPublished  chat.ActionStatus
		wantRequireCfg bool
		wantBoundArgs  json.RawMessage
		wantResourceID string
	}{
		{
			name:          "cancel records rejected decision without executing",
			action:        chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_1", Status: chat.ActionRejected},
			state:         ActionState{Proposal: &chat.Action{ID: "req_1", Kind: operatortool.EditItem, ProjectID: "prj_example", Title: "edit item"}},
			wantStatus:    http.StatusOK,
			wantPublished: chat.ActionRejected,
		},
		{
			name:       "repeat cancel is idempotent without republishing",
			action:     chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_1", Status: chat.ActionRejected},
			state:      ActionState{Decision: chat.ActionRejected},
			wantStatus: http.StatusOK,
		},
		{
			name:       "repeat approve after completion is idempotent without executing",
			action:     chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_1", Status: chat.ActionApproved},
			state:      ActionState{Decision: chat.ActionSucceeded},
			wantStatus: http.StatusOK,
		},
		{
			name:         "unauthorized repeat approve after completion is refused",
			action:       chat.Action{Kind: "set_runner_tier", ProjectID: "prj_example", RequestID: "req_1", Status: chat.ActionApproved},
			state:        ActionState{Decision: chat.ActionSucceeded},
			authorizeErr: operatortool.ErrAccessDenied,
			wantStatus:   http.StatusForbidden,
		},
		{
			name:       "approve after cancel conflicts without executing",
			action:     chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_1", Status: chat.ActionApproved},
			state:      ActionState{Decision: chat.ActionRejected},
			wantStatus: http.StatusConflict,
		},
		{
			name:       "approve while pending conflicts without executing",
			action:     chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_1", Status: chat.ActionApproved},
			state:      ActionState{Decision: chat.ActionPending},
			wantStatus: http.StatusConflict,
		},
		{
			name:       "cancel while pending conflicts without publishing",
			action:     chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_1", Status: chat.ActionRejected},
			state:      ActionState{Decision: chat.ActionPending},
			wantStatus: http.StatusConflict,
		},
		{
			name:       "cancel after completion conflicts",
			action:     chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_1", Status: chat.ActionRejected},
			state:      ActionState{Decision: chat.ActionSucceeded},
			wantStatus: http.StatusConflict,
		},
		{
			name:         "unauthorized cancel is refused without publishing",
			action:       chat.Action{Kind: "set_runner_tier", ProjectID: "prj_example", RequestID: "req_1", Status: chat.ActionRejected},
			authorizeErr: operatortool.ErrAccessDenied,
			wantStatus:   http.StatusForbidden,
		},
		{
			name:       "mismatched proposal kind is rejected",
			action:     chat.Action{Kind: operatortool.MoveItem, ProjectID: "prj_example", RequestID: "req_1", Status: chat.ActionApproved},
			state:      ActionState{Proposal: &chat.Action{ID: "req_1", Kind: operatortool.EditItem, ProjectID: "prj_example"}},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "mismatched proposal target issue is rejected before execution",
			action:     chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_1", IssueID: "wi_other", Identifier: "wi_1", Arguments: storedArgs, Status: chat.ActionApproved},
			state:      ActionState{Proposal: &chat.Action{ID: "req_1", Kind: operatortool.EditItem, ProjectID: "prj_example", IssueID: "wi_1", Identifier: "wi_1", Arguments: storedArgs}},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "mismatched proposal arguments are rejected before execution",
			action:     chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_1", IssueID: "wi_1", Identifier: "wi_1", Arguments: tamperedArgs, Status: chat.ActionApproved},
			state:      ActionState{Proposal: &chat.Action{ID: "req_1", Kind: operatortool.EditItem, ProjectID: "prj_example", IssueID: "wi_1", Identifier: "wi_1", Arguments: storedArgs}},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "undecided empty status proposal payload is rejected without executing",
			action:     chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_undecided_empty", IssueID: "wi_1", Identifier: "wi_1", Arguments: storedArgs},
			state:      ActionState{Proposal: &chat.Action{ID: "req_undecided_empty", Kind: operatortool.EditItem, ProjectID: "prj_example", IssueID: "wi_1", Identifier: "wi_1", Arguments: storedArgs}},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "undecided pending proposal payload is rejected without executing",
			action:     chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_undecided_pending", IssueID: "wi_1", Identifier: "wi_1", Arguments: storedArgs, Status: chat.ActionPending},
			state:      ActionState{Proposal: &chat.Action{ID: "req_undecided_pending", Kind: operatortool.EditItem, ProjectID: "prj_example", IssueID: "wi_1", Identifier: "wi_1", Arguments: storedArgs}},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid action status is rejected",
			action:     chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_1", Status: chat.ActionSucceeded},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:           "pending proposal binds stored resource and arguments and executes",
			action:         chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_2", IssueID: "wi_1", Identifier: "wi_1", Arguments: reorderedArgs, RequiresConfirmation: false, Status: chat.ActionApproved},
			state:          ActionState{Proposal: &chat.Action{ID: "req_2", Kind: operatortool.EditItem, ProjectID: "prj_example", IssueID: "wi_1", Identifier: "wi_1", Arguments: storedArgs, RequiresConfirmation: true}},
			wantStatus:     http.StatusOK,
			wantExecuted:   true,
			wantPublished:  chat.ActionSucceeded,
			wantRequireCfg: true,
			wantBoundArgs:  storedArgs,
			wantResourceID: "wi_1",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c, rec := newActionTestContext(t, test.action)
			executed := false
			var executedAction chat.Action
			var publishedStatus chat.ActionStatus
			deps := newActionTestDeps(test.authorizeErr, func(context.Context, chat.Action) (ActionState, error) {
				return test.state, nil
			}, nil, func(_ context.Context, action chat.Action) (chat.ActionExecution, error) {
				executed = true
				executedAction = action
				return chat.ActionExecution{Message: "Issue updated."}, nil
			}, func(_ context.Context, action chat.Action, _ ActionClaim) error {
				publishedStatus = action.Status
				return nil
			})
			if err := deps.Post(c); err != nil {
				t.Fatalf("Post() error = %v", err)
			}
			if rec.Code != test.wantStatus {
				t.Fatalf("status = %d (%s), want %d", rec.Code, rec.Body.String(), test.wantStatus)
			}
			if executed != test.wantExecuted {
				t.Fatalf("executed = %v, want %v", executed, test.wantExecuted)
			}
			if publishedStatus != test.wantPublished {
				t.Fatalf("publishedStatus = %q, want %q", publishedStatus, test.wantPublished)
			}
			if test.wantRequireCfg && !executedAction.RequiresConfirmation {
				t.Fatal("stored proposal RequiresConfirmation was not preserved")
			}
			if test.wantBoundArgs != nil {
				if !bytes.Equal(executedAction.Arguments, test.wantBoundArgs) {
					t.Fatalf("executed arguments = %s, want %s", executedAction.Arguments, test.wantBoundArgs)
				}
				wantMutation, err := (mutation.Metadata{
					PrincipalID:    "user_example",
					OrganizationID: "org_example",
					ProjectID:      "prj_example",
					ResourceID:     test.wantResourceID,
					Action:         string(test.action.Kind),
					Source:         "chat",
					Confirmation:   "explicit",
				}).Bind(test.action.RequestID, test.wantBoundArgs)
				if err != nil {
					t.Fatal(err)
				}
				if executedAction.Mutation.ResourceID != test.wantResourceID || executedAction.Mutation.InputHash != wantMutation.InputHash {
					t.Fatalf("mutation binding = %+v, want resource=%q hash=%q", executedAction.Mutation, test.wantResourceID, wantMutation.InputHash)
				}
			}
		})
	}
}

func TestActionHTTPPostOverlappingDecisions(t *testing.T) {
	t.Parallel()
	t.Run("approve claims before overlapping cancel and second approve skips executor", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var decision chat.ActionStatus
		var executeCalls atomic.Int32
		inExecute := make(chan struct{})
		releaseExecute := make(chan struct{})
		t.Cleanup(func() {
			if t.Failed() {
				select {
				case <-releaseExecute:
				default:
					close(releaseExecute)
				}
			}
		})

		action := chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_overlap_approve", Status: chat.ActionApproved}
		cancelAction := action
		cancelAction.Status = chat.ActionRejected

		deps := newActionTestDeps(
			nil,
			func(context.Context, chat.Action) (ActionState, error) {
				mu.Lock()
				defer mu.Unlock()
				return ActionState{Decision: decision}, nil
			},
			func(_ context.Context, _ chat.Action) (ActionClaim, error) {
				mu.Lock()
				defer mu.Unlock()
				if decision == chat.ActionSucceeded {
					return ActionClaim{Decision: chat.ActionSucceeded}, nil
				}
				if err := conflictForApprove(decision); err != nil {
					return ActionClaim{}, err
				}
				decision = chat.ActionPending
				return ActionClaim{MessageID: "msg_claim_1", Sequence: 1, CreatedAt: time.Unix(1, 0).UTC()}, nil
			},
			func(_ context.Context, _ chat.Action) (chat.ActionExecution, error) {
				executeCalls.Add(1)
				close(inExecute)
				<-releaseExecute
				return chat.ActionExecution{Message: "Issue updated."}, nil
			},
			func(_ context.Context, a chat.Action, claim ActionClaim) error {
				mu.Lock()
				defer mu.Unlock()
				if claim.MessageID != "" {
					decision = a.Status
					return nil
				}
				if decision == a.Status {
					return nil
				}
				if a.Status == chat.ActionRejected {
					if err := conflictForCancel(decision); err != nil {
						return err
					}
				}
				decision = a.Status
				return nil
			},
		)

		approveDone := make(chan int, 1)
		go func() {
			c, rec := newActionTestContext(t, action)
			if err := deps.Post(c); err != nil {
				t.Errorf("approve Post() error = %v", err)
			}
			approveDone <- rec.Code
		}()

		<-inExecute

		cancelCtx, cancelRec := newActionTestContext(t, cancelAction)
		if err := deps.Post(cancelCtx); err != nil {
			t.Fatalf("cancel Post() error = %v", err)
		}
		if cancelRec.Code != http.StatusConflict {
			t.Fatalf("overlapping cancel status = %d (%s), want %d", cancelRec.Code, cancelRec.Body.String(), http.StatusConflict)
		}

		close(releaseExecute)
		if approveCode := <-approveDone; approveCode != http.StatusOK {
			t.Fatalf("approve status = %d, want %d", approveCode, http.StatusOK)
		}

		repeatCtx, repeatRec := newActionTestContext(t, action)
		if err := deps.Post(repeatCtx); err != nil {
			t.Fatalf("repeat approve Post() error = %v", err)
		}
		if repeatRec.Code != http.StatusOK {
			t.Fatalf("repeat approve status = %d (%s), want %d", repeatRec.Code, repeatRec.Body.String(), http.StatusOK)
		}

		mu.Lock()
		finalDecision := decision
		mu.Unlock()
		if finalDecision != chat.ActionSucceeded {
			t.Fatalf("durable decision = %q, want %q", finalDecision, chat.ActionSucceeded)
		}
		if calls := executeCalls.Load(); calls != 1 {
			t.Fatalf("executor calls = %d, want 1", calls)
		}
	})

	t.Run("cancel commits before overlapping approve reaches claim", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var decision chat.ActionStatus
		var executeCalls atomic.Int32
		approveReadDone := make(chan struct{})
		releaseApproveClaim := make(chan struct{})
		t.Cleanup(func() {
			if t.Failed() {
				select {
				case <-releaseApproveClaim:
				default:
					close(releaseApproveClaim)
				}
			}
		})

		action := chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_overlap_cancel", Status: chat.ActionApproved}
		cancelAction := action
		cancelAction.Status = chat.ActionRejected

		deps := newActionTestDeps(
			nil,
			func(_ context.Context, a chat.Action) (ActionState, error) {
				mu.Lock()
				current := decision
				mu.Unlock()
				if a.Status == chat.ActionApproved {
					close(approveReadDone)
					<-releaseApproveClaim
				}
				return ActionState{Decision: current}, nil
			},
			func(_ context.Context, _ chat.Action) (ActionClaim, error) {
				mu.Lock()
				defer mu.Unlock()
				if err := conflictForApprove(decision); err != nil {
					return ActionClaim{}, err
				}
				decision = chat.ActionPending
				return ActionClaim{MessageID: "msg_claim_2", Sequence: 1, CreatedAt: time.Unix(1, 0).UTC()}, nil
			},
			func(_ context.Context, _ chat.Action) (chat.ActionExecution, error) {
				executeCalls.Add(1)
				return chat.ActionExecution{Message: "Issue updated."}, nil
			},
			func(_ context.Context, a chat.Action, _ ActionClaim) error {
				mu.Lock()
				defer mu.Unlock()
				if decision == a.Status {
					return nil
				}
				if a.Status == chat.ActionRejected {
					if err := conflictForCancel(decision); err != nil {
						return err
					}
				}
				decision = a.Status
				return nil
			},
		)

		approveDone := make(chan int, 1)
		go func() {
			c, rec := newActionTestContext(t, action)
			if err := deps.Post(c); err != nil {
				t.Errorf("approve Post() error = %v", err)
			}
			approveDone <- rec.Code
		}()

		<-approveReadDone

		cancelCtx, cancelRec := newActionTestContext(t, cancelAction)
		if err := deps.Post(cancelCtx); err != nil {
			t.Fatalf("cancel Post() error = %v", err)
		}
		if cancelRec.Code != http.StatusOK {
			t.Fatalf("cancel status = %d (%s), want %d", cancelRec.Code, cancelRec.Body.String(), http.StatusOK)
		}

		close(releaseApproveClaim)
		if approveCode := <-approveDone; approveCode != http.StatusConflict {
			t.Fatalf("approve status = %d, want %d", approveCode, http.StatusConflict)
		}

		mu.Lock()
		finalDecision := decision
		mu.Unlock()
		if finalDecision != chat.ActionRejected {
			t.Fatalf("durable decision = %q, want %q", finalDecision, chat.ActionRejected)
		}
		if calls := executeCalls.Load(); calls != 0 {
			t.Fatalf("executor calls = %d, want 0", calls)
		}
	})

	t.Run("uncertain executor error keeps claim pending without publishing failure", func(t *testing.T) {
		t.Parallel()
		action := chat.Action{Kind: "scale_up_sprite_pool", ProjectID: "prj_example", RequestID: "req_uncertain_overlap", Arguments: json.RawMessage(`{"revision":1}`), Status: chat.ActionApproved}
		var published bool
		deps := newActionTestDeps(
			nil,
			func(context.Context, chat.Action) (ActionState, error) {
				return ActionState{}, nil
			},
			func(context.Context, chat.Action) (ActionClaim, error) {
				return ActionClaim{MessageID: "msg_claim_uncertain", Sequence: 1, CreatedAt: time.Unix(1, 0).UTC()}, nil
			},
			func(context.Context, chat.Action) (chat.ActionExecution, error) {
				return chat.ActionExecution{}, ActionError(mutation.ErrUncertain)
			},
			func(context.Context, chat.Action, ActionClaim) error {
				published = true
				return nil
			},
		)
		var capturedErr error
		deps.APIError = func(c echo.Context, err error, _ ...any) error {
			capturedErr = err
			if errors.Is(err, mutation.ErrUncertain) {
				return c.NoContent(http.StatusConflict)
			}
			return c.NoContent(http.StatusInternalServerError)
		}
		c, rec := newActionTestContext(t, action)
		if err := deps.Post(c); err != nil {
			t.Fatalf("Post() error = %v", err)
		}
		if !errors.Is(capturedErr, mutation.ErrUncertain) {
			t.Fatalf("APIError err = %v, want mutation.ErrUncertain", capturedErr)
		}
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusConflict)
		}
		if published {
			t.Fatal("expected uncertain error to leave claim pending without publishing terminal failure")
		}
	})

	t.Run("completion publication survives request cancellation and recovers after publication failure with one mutation", func(t *testing.T) {
		t.Parallel()
		t.Run("client disconnect after execute commits still publishes completion", func(t *testing.T) {
			t.Parallel()
			reqCtx, cancelReq := context.WithCancel(t.Context())
			defer cancelReq()
			var executeCalls atomic.Int32
			var publishedStatus chat.ActionStatus
			var publishCtxErr error
			action := chat.Action{
				Kind:      operatortool.EditItem,
				ProjectID: "prj_example",
				RequestID: "req_disconnect",
				Arguments: json.RawMessage(`{"work_item_id":"wi_1","title":"Updated"}`),
				Status:    chat.ActionApproved,
			}
			deps := newActionTestDeps(
				nil,
				func(context.Context, chat.Action) (ActionState, error) {
					return ActionState{}, nil
				},
				func(context.Context, chat.Action) (ActionClaim, error) {
					return ActionClaim{MessageID: "msg_disconnect", Sequence: 1, CreatedAt: time.Unix(1, 0).UTC()}, nil
				},
				func(context.Context, chat.Action) (chat.ActionExecution, error) {
					executeCalls.Add(1)
					cancelReq()
					return chat.ActionExecution{Message: "Issue updated."}, nil
				},
				func(ctx context.Context, a chat.Action, _ ActionClaim) error {
					publishCtxErr = ctx.Err()
					publishedStatus = a.Status
					return nil
				},
			)
			c, rec := newActionTestContextWithContext(t, reqCtx, action)
			if err := deps.Post(c); err != nil {
				t.Fatalf("Post() error = %v", err)
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d (%s), want %d", rec.Code, rec.Body.String(), http.StatusOK)
			}
			if publishCtxErr != nil {
				t.Fatalf("publish ctx.Err() = %v, want nil after request cancel", publishCtxErr)
			}
			if publishedStatus != chat.ActionSucceeded {
				t.Fatalf("publishedStatus = %q, want %q", publishedStatus, chat.ActionSucceeded)
			}
			if calls := executeCalls.Load(); calls != 1 {
				t.Fatalf("executeCalls = %d, want 1", calls)
			}
		})

		t.Run("interrupted publication records receipt and recovers without re-executing", func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var decision chat.ActionStatus
			var decisionHash string
			var claimRecord ActionClaim
			var recordedResult *chat.ActionExecution
			var executeCalls atomic.Int32
			var publishCalls atomic.Int32
			action := chat.Action{
				Kind:      operatortool.EditItem,
				ProjectID: "prj_example",
				RequestID: "req_publish_recover",
				Arguments: json.RawMessage(`{"work_item_id":"wi_1","title":"Recovered"}`),
				Status:    chat.ActionApproved,
			}
			otherArgsAction := action
			otherArgsAction.Arguments = json.RawMessage(`{"work_item_id":"wi_1","title":"Different"}`)
			cancelAction := action
			cancelAction.Status = chat.ActionRejected

			deps := newActionTestDeps(
				nil,
				func(context.Context, chat.Action) (ActionState, error) {
					mu.Lock()
					defer mu.Unlock()
					var resultCopy *chat.ActionExecution
					if recordedResult != nil {
						r := *recordedResult
						resultCopy = &r
					}
					return ActionState{
						Decision:        decision,
						InputHash:       decisionHash,
						Claim:           claimRecord,
						CompletedResult: resultCopy,
					}, nil
				},
				func(_ context.Context, a chat.Action) (ActionClaim, error) {
					mu.Lock()
					defer mu.Unlock()
					if decision != "" {
						return ActionClaim{}, conflictForApprove(decision)
					}
					decision = chat.ActionPending
					decisionHash = a.Mutation.InputHash
					claimRecord = ActionClaim{MessageID: "msg_recover", Sequence: 1, CreatedAt: time.Unix(1, 0).UTC(), InputHash: a.Mutation.InputHash}
					return claimRecord, nil
				},
				func(context.Context, chat.Action) (chat.ActionExecution, error) {
					executeCalls.Add(1)
					return chat.ActionExecution{Message: "Issue updated."}, nil
				},
				func(_ context.Context, a chat.Action, claim ActionClaim) error {
					if publishCalls.Add(1) == 1 {
						return errors.New("interrupted publication")
					}
					mu.Lock()
					defer mu.Unlock()
					if claim.MessageID != claimRecord.MessageID {
						return errors.New("missing claim message id on recovery")
					}
					decision = a.Status
					return nil
				},
			)
			deps.RecordCompletion = func(_ context.Context, a chat.Action, res chat.ActionExecution) error {
				mu.Lock()
				defer mu.Unlock()
				r := res
				recordedResult = &r
				decisionHash = a.Mutation.InputHash
				return nil
			}

			firstCtx, firstRec := newActionTestContext(t, action)
			if err := deps.Post(firstCtx); err != nil {
				t.Fatalf("first Post() error = %v", err)
			}
			if firstRec.Code != http.StatusInternalServerError {
				t.Fatalf("first status = %d (%s), want %d", firstRec.Code, firstRec.Body.String(), http.StatusInternalServerError)
			}

			cancelCtx, cancelRec := newActionTestContext(t, cancelAction)
			if err := deps.Post(cancelCtx); err != nil {
				t.Fatalf("cancel Post() error = %v", err)
			}
			if cancelRec.Code != http.StatusConflict {
				t.Fatalf("cancel status = %d (%s), want %d", cancelRec.Code, cancelRec.Body.String(), http.StatusConflict)
			}

			mismatchCtx, mismatchRec := newActionTestContext(t, otherArgsAction)
			if err := deps.Post(mismatchCtx); err != nil {
				t.Fatalf("mismatch Post() error = %v", err)
			}
			if mismatchRec.Code != http.StatusConflict {
				t.Fatalf("mismatch status = %d (%s), want %d", mismatchRec.Code, mismatchRec.Body.String(), http.StatusConflict)
			}

			recoverCtx, recoverRec := newActionTestContext(t, action)
			if err := deps.Post(recoverCtx); err != nil {
				t.Fatalf("recover Post() error = %v", err)
			}
			if recoverRec.Code != http.StatusOK {
				t.Fatalf("recover status = %d (%s), want %d", recoverRec.Code, recoverRec.Body.String(), http.StatusOK)
			}
			var recovered chat.ActionExecution
			if err := json.Unmarshal(recoverRec.Body.Bytes(), &recovered); err != nil {
				t.Fatalf("decode recovered response: %v", err)
			}
			if recovered.Message != "Issue updated." {
				t.Fatalf("recovered message = %q, want %q", recovered.Message, "Issue updated.")
			}
			mu.Lock()
			finalDecision := decision
			mu.Unlock()
			if finalDecision != chat.ActionSucceeded {
				t.Fatalf("final durable decision = %q, want %q", finalDecision, chat.ActionSucceeded)
			}
			if calls := executeCalls.Load(); calls != 1 {
				t.Fatalf("executeCalls = %d, want 1", calls)
			}
		})

		t.Run("interrupted failure publication records receipt and recovers terminal failure", func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var decision chat.ActionStatus
			var recoveredDecision chat.ActionStatus
			var decisionHash string
			var claimRecord ActionClaim
			var executeCalls atomic.Int32
			var publishCalls atomic.Int32
			action := chat.Action{
				Kind:      operatortool.EditItem,
				ProjectID: "prj_example",
				RequestID: "req_failed_publish_recover",
				Arguments: json.RawMessage(`{"work_item_id":"wi_1","title":"Refused"}`),
				Status:    chat.ActionApproved,
			}
			cancelAction := action
			cancelAction.Status = chat.ActionRejected

			deps := newActionTestDeps(
				nil,
				func(context.Context, chat.Action) (ActionState, error) {
					mu.Lock()
					defer mu.Unlock()
					return ActionState{
						Decision:          decision,
						RecoveredDecision: recoveredDecision,
						InputHash:         decisionHash,
						Claim:             claimRecord,
					}, nil
				},
				func(_ context.Context, a chat.Action) (ActionClaim, error) {
					mu.Lock()
					defer mu.Unlock()
					if decision != "" {
						return ActionClaim{}, conflictForApprove(decision)
					}
					decision = chat.ActionPending
					decisionHash = a.Mutation.InputHash
					claimRecord = ActionClaim{MessageID: "msg_failed_recover", Sequence: 1, CreatedAt: time.Unix(1, 0).UTC(), InputHash: a.Mutation.InputHash}
					return claimRecord, nil
				},
				func(context.Context, chat.Action) (chat.ActionExecution, error) {
					executeCalls.Add(1)
					return chat.ActionExecution{}, actionConflict("mutation refused")
				},
				func(_ context.Context, a chat.Action, claim ActionClaim) error {
					if publishCalls.Add(1) == 1 {
						return errors.New("interrupted failure publication")
					}
					mu.Lock()
					defer mu.Unlock()
					if claim.MessageID != claimRecord.MessageID {
						return errors.New("missing claim message id on failure recovery")
					}
					decision = a.Status
					return nil
				},
			)
			deps.RecordCompletion = func(_ context.Context, a chat.Action, _ chat.ActionExecution) error {
				mu.Lock()
				defer mu.Unlock()
				recoveredDecision = a.Status
				decisionHash = a.Mutation.InputHash
				return nil
			}

			firstCtx, firstRec := newActionTestContext(t, action)
			if err := deps.Post(firstCtx); err != nil {
				t.Fatalf("first Post() error = %v", err)
			}
			if firstRec.Code != http.StatusConflict {
				t.Fatalf("first status = %d (%s), want %d", firstRec.Code, firstRec.Body.String(), http.StatusConflict)
			}
			mu.Lock()
			gotRecovered := recoveredDecision
			mu.Unlock()
			if gotRecovered != chat.ActionFailed {
				t.Fatalf("recorded fallback decision = %q, want %q", gotRecovered, chat.ActionFailed)
			}

			retryCtx, retryRec := newActionTestContext(t, action)
			if err := deps.Post(retryCtx); err != nil {
				t.Fatalf("retry Post() error = %v", err)
			}
			if retryRec.Code != http.StatusConflict || !strings.Contains(retryRec.Body.String(), "already failed") {
				t.Fatalf("retry response = %d (%s), want 409 already failed", retryRec.Code, retryRec.Body.String())
			}

			cancelCtx, cancelRec := newActionTestContext(t, cancelAction)
			if err := deps.Post(cancelCtx); err != nil {
				t.Fatalf("cancel Post() error = %v", err)
			}
			if cancelRec.Code != http.StatusConflict || !strings.Contains(cancelRec.Body.String(), "already failed") {
				t.Fatalf("cancel response = %d (%s), want 409 already failed", cancelRec.Code, cancelRec.Body.String())
			}

			mu.Lock()
			finalDecision := decision
			mu.Unlock()
			if finalDecision != chat.ActionFailed {
				t.Fatalf("final durable decision = %q, want %q", finalDecision, chat.ActionFailed)
			}
			if calls := executeCalls.Load(); calls != 1 {
				t.Fatalf("executeCalls = %d, want 1", calls)
			}
		})
	})

	t.Run("claim replay with archived empty row data reloads archive hash and rejects mismatched payload", func(t *testing.T) {
		t.Parallel()
		firstAction := chat.Action{
			Kind:      operatortool.EditItem,
			ProjectID: "prj_example",
			RequestID: "req_archived_replay",
			Arguments: json.RawMessage(`{"work_item_id":"wi_1","title":"First"}`),
			Status:    chat.ActionApproved,
		}
		secondAction := chat.Action{
			Kind:      operatortool.EditItem,
			ProjectID: "prj_example",
			RequestID: "req_archived_replay",
			Arguments: json.RawMessage(`{"work_item_id":"wi_1","title":"Second"}`),
			Status:    chat.ActionApproved,
		}
		firstMutation, err := (mutation.Metadata{
			PrincipalID:    "user_example",
			OrganizationID: "org_example",
			ProjectID:      "prj_example",
			Action:         string(firstAction.Kind),
			Source:         "chat",
			Confirmation:   "explicit",
		}).Bind(firstAction.RequestID, firstAction.Arguments)
		if err != nil {
			t.Fatal(err)
		}

		var readCalls atomic.Int32
		var executeCalls atomic.Int32
		deps := newActionTestDeps(
			nil,
			func(context.Context, chat.Action) (ActionState, error) {
				if readCalls.Add(1) == 1 {
					return ActionState{}, nil
				}
				return ActionState{Decision: chat.ActionSucceeded, InputHash: firstMutation.InputHash}, nil
			},
			func(context.Context, chat.Action) (ActionClaim, error) {
				return ActionClaim{Decision: chat.ActionSucceeded, InputHash: ""}, nil
			},
			func(context.Context, chat.Action) (chat.ActionExecution, error) {
				executeCalls.Add(1)
				return chat.ActionExecution{Message: "Issue updated."}, nil
			},
			func(context.Context, chat.Action, ActionClaim) error {
				return nil
			},
		)

		c, rec := newActionTestContext(t, secondAction)
		if err := deps.Post(c); err != nil {
			t.Fatalf("Post() error = %v", err)
		}
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d (%s), want %d", rec.Code, rec.Body.String(), http.StatusConflict)
		}
		if readCalls.Load() != 2 {
			t.Fatalf("readCalls = %d, want 2 (initial read + archive-aware replay read)", readCalls.Load())
		}
		if executeCalls.Load() != 0 {
			t.Fatalf("executeCalls = %d, want 0", executeCalls.Load())
		}
	})
}

func newActionTestContext(t *testing.T, action chat.Action) (echo.Context, *httptest.ResponseRecorder) {
	t.Helper()
	return newActionTestContextWithContext(t, t.Context(), action)
}

func newActionTestContextWithContext(t *testing.T, ctx context.Context, action chat.Action) (echo.Context, *httptest.ResponseRecorder) {
	t.Helper()
	body, err := json.Marshal(action)
	if err != nil {
		t.Fatal(err)
	}
	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/api/v2/organizations/org_example/projects/prj_example/conversations/conv_example/actions", bytes.NewReader(body)).WithContext(ctx)
	req = req.WithContext(operatortool.WithConnection(req.Context(), operatortool.Connection{
		ID: "conn_example",
		Identity: operatortool.Identity{
			PrincipalID:    "user_example",
			OrganizationID: "org_example",
			CredentialID:   "cred_example",
		},
	}))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("organization", "project", "conversation")
	c.SetParamValues("org_example", "prj_example", "conv_example")
	c.Set("native_scope", hubscope.NativeScope{Organization: "org_example", Project: "prj_example"})
	return c, rec
}

func newActionTestDeps(
	authorizeErr error,
	readState func(context.Context, chat.Action) (ActionState, error),
	claim func(context.Context, chat.Action) (ActionClaim, error),
	execute actionExecutor,
	publish func(context.Context, chat.Action, ActionClaim) error,
) ActionHTTPDeps {
	return ActionHTTPDeps{
		InvalidRequest: func(c echo.Context, err error) error {
			return c.JSON(http.StatusBadRequest, map[string]string{"message": err.Error()})
		},
		APIError: func(c echo.Context, err error, _ ...any) error {
			var native *hubapi.NativeError
			if errors.As(err, &native) {
				return c.JSON(native.Status, native)
			}
			if errors.Is(err, operatortool.ErrAccessDenied) {
				return c.JSON(http.StatusForbidden, map[string]string{"message": "forbidden"})
			}
			return c.JSON(http.StatusInternalServerError, map[string]string{"message": err.Error()})
		},
		ReadConversation: func(context.Context, hubscope.NativeScope, string) (conversations.ConversationRecord, error) {
			return conversations.ConversationRecord{ID: "conv_example", OrganizationID: "org_example", ProjectID: "prj_example"}, nil
		},
		Authorize: func(context.Context, hubscope.NativeScope, bool) error { return nil },
		AuthorizeAction: func(ctx context.Context, _ chat.Action) (context.Context, error) {
			return ctx, authorizeErr
		},
		ReadState:    readState,
		Claim:        claim,
		CatalogWrite: func(string) bool { return false },
		Execute:      execute,
		Publish:      publish,
	}
}
