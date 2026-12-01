package coordinator

import (
	"context"
	"database/sql"
	"errors"
	"testing"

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
