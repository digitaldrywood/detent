package coordinator

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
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
	for _, test := range []struct {
		name           string
		action         chat.Action
		state          ActionState
		authorizeErr   error
		wantStatus     int
		wantExecuted   bool
		wantPublished  chat.ActionStatus
		wantRequireCfg bool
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
			name:       "approve after cancel conflicts without executing",
			action:     chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_1"},
			state:      ActionState{Decision: chat.ActionRejected},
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
			action:     chat.Action{Kind: operatortool.MoveItem, ProjectID: "prj_example", RequestID: "req_1"},
			state:      ActionState{Proposal: &chat.Action{ID: "req_1", Kind: operatortool.EditItem, ProjectID: "prj_example"}},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid action status is rejected",
			action:     chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_1", Status: chat.ActionSucceeded},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:           "pending proposal preserves required confirmation and executes",
			action:         chat.Action{Kind: operatortool.EditItem, ProjectID: "prj_example", RequestID: "req_2", RequiresConfirmation: false},
			state:          ActionState{Proposal: &chat.Action{ID: "req_2", Kind: operatortool.EditItem, ProjectID: "prj_example", RequiresConfirmation: true}},
			wantStatus:     http.StatusOK,
			wantExecuted:   true,
			wantPublished:  chat.ActionSucceeded,
			wantRequireCfg: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			body, err := json.Marshal(test.action)
			if err != nil {
				t.Fatal(err)
			}
			e := echo.New()
			req := httptest.NewRequest(http.MethodPost, "/api/v2/organizations/org_example/projects/prj_example/conversations/conv_example/actions", bytes.NewReader(body))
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

			executed := false
			var executedAction chat.Action
			var publishedStatus chat.ActionStatus
			deps := ActionHTTPDeps{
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
					return ctx, test.authorizeErr
				},
				ReadState:    func(context.Context, chat.Action) (ActionState, error) { return test.state, nil },
				CatalogWrite: func(string) bool { return false },
				Execute: func(_ context.Context, action chat.Action) (chat.ActionExecution, error) {
					executed = true
					executedAction = action
					return chat.ActionExecution{Message: "Issue updated."}, nil
				},
				Publish: func(_ context.Context, action chat.Action) error {
					publishedStatus = action.Status
					return nil
				},
			}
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
		})
	}
}
