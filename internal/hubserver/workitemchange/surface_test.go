package workitemchange

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type stubTenantRepository struct {
	reader tenantstore.Reader
	org    tracker.OrganizationID
	load   corestore.Workload
}

func (r *stubTenantRepository) ReadTenant(_ context.Context, org tracker.OrganizationID, load corestore.Workload, fn func(tenantstore.Reader) error) error {
	r.org = org
	r.load = load
	return fn(r.reader)
}

func (r *stubTenantRepository) WriteTenant(context.Context, tracker.OrganizationID, corestore.Workload, func(tenantstore.Writer) error) error {
	return errors.New("unexpected write")
}

type stubBoardReader struct {
	tenantstore.Reader
	record    viewstore.BoardRecord
	err       error
	projectID tracker.ProjectID
	itemID    tracker.NativeWorkItemID
}

func (r *stubBoardReader) BoardItem(_ context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID) (viewstore.BoardRecord, error) {
	r.projectID = project
	r.itemID = item
	return r.record, r.err
}

func TestServiceReadPage(t *testing.T) {
	unexpectedErr := errors.New("database timeout")
	projectedChange := &tracker.NativeIssueChange{
		Connector: tracker.NativeChangeConnectorNone,
		ChangeID:  "chg_example",
		HeadSHA:   "0123456789abcdef0123456789abcdef01234567",
	}
	projectedListChange := &tracker.NativeListChange{
		Branch:  "develop",
		HeadSHA: "0123456789abcdef0123456789abcdef01234567",
	}
	projectedPR := &tracker.NativePullRequest{
		Number: 42,
		URL:    "https://example.com/example-org/example-project/pull/42",
	}
	validRecord := viewstore.BoardRecord{
		SourceRevision: 3,
		Display: viewstore.BoardDisplay{
			ChangePrincipalID: "principal_owner",
		},
		PageIssue: &tracker.NativeIssue{
			Change:      projectedChange,
			ListChange:  projectedListChange,
			PullRequest: projectedPR,
		},
	}

	tests := []struct {
		name            string
		scope           hubapi.Scope
		record          viewstore.BoardRecord
		boardErr        error
		wantUnavailable bool
		wantErr         error
		wantPopulated   bool
	}{
		{
			name: "missing native_board_items row returns storage unavailable",
			scope: hubapi.NewScope(hubapi.Facts{
				Organization: "org_example",
				Project:      "prj_example",
				HostedRole:   "operator",
			}, nil),
			boardErr:        corestore.ErrNotFound,
			wantUnavailable: true,
		},
		{
			name: "wrapped missing native_board_items row returns storage unavailable",
			scope: hubapi.NewScope(hubapi.Facts{
				Organization: "org_example",
				Project:      "prj_example",
				HostedRole:   "operator",
			}, nil),
			boardErr:        fmt.Errorf("native_board_items lookup: %w", corestore.ErrNotFound),
			wantUnavailable: true,
		},
		{
			name: "unexpected store error propagates unchanged",
			scope: hubapi.NewScope(hubapi.Facts{
				Organization: "org_example",
				Project:      "prj_example",
				HostedRole:   "operator",
			}, nil),
			boardErr: unexpectedErr,
			wantErr:  unexpectedErr,
		},
		{
			name: "stale source revision returns storage unavailable",
			scope: hubapi.NewScope(hubapi.Facts{
				Organization: "org_example",
				Project:      "prj_example",
				HostedRole:   "operator",
			}, nil),
			record: viewstore.BoardRecord{
				SourceRevision: 2,
				PageIssue:      validRecord.PageIssue,
			},
			wantUnavailable: true,
		},
		{
			name: "reporter with different principal gets empty change surface",
			scope: hubapi.NewScope(hubapi.Facts{
				Organization: "org_example",
				Project:      "prj_example",
				HostedRole:   "reporter",
				Actor:        tracker.Actor{PrincipalID: "principal_other"},
			}, nil),
			record:        validRecord,
			wantPopulated: false,
		},
		{
			name: "reporter with empty principal gets empty change surface",
			scope: hubapi.NewScope(hubapi.Facts{
				Organization: "org_example",
				Project:      "prj_example",
				HostedRole:   "reporter",
			}, nil),
			record:        validRecord,
			wantPopulated: false,
		},
		{
			name: "reporter with matching principal receives projected change surface",
			scope: hubapi.NewScope(hubapi.Facts{
				Organization: "org_example",
				Project:      "prj_example",
				HostedRole:   "reporter",
				Actor:        tracker.Actor{PrincipalID: "principal_owner"},
			}, nil),
			record:        validRecord,
			wantPopulated: true,
		},
		{
			name: "operator receives projected change surface",
			scope: hubapi.NewScope(hubapi.Facts{
				Organization: "org_example",
				Project:      "prj_example",
				HostedRole:   "operator",
			}, nil),
			record:        validRecord,
			wantPopulated: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reader := &stubBoardReader{record: tc.record, err: tc.boardErr}
			repo := &stubTenantRepository{reader: reader}
			svc := New(Deps{Repository: repo})
			issue := &tracker.NativeIssue{
				NativeReference: tracker.NativeReference{
					OrganizationID: tc.scope.Organization,
					ProjectID:      tc.scope.Project,
					WorkItemID:     "wi_example",
					Revision:       3,
				},
			}

			err := svc.ReadPage(t.Context(), tc.scope, issue)
			if repo.org != tc.scope.Organization || repo.load != corestore.Serving {
				t.Fatalf("ReadTenant called with org=%q load=%v, want org=%q load=%v", repo.org, repo.load, tc.scope.Organization, corestore.Serving)
			}
			if reader.projectID != tc.scope.Project || reader.itemID != issue.WorkItemID {
				t.Fatalf("BoardItem called with project=%q item=%q, want project=%q item=%q", reader.projectID, reader.itemID, tc.scope.Project, issue.WorkItemID)
			}

			if tc.wantUnavailable {
				var apiErr *hubapi.Error
				if !errors.As(err, &apiErr) {
					t.Fatalf("ReadPage error = %v, want *hubapi.Error", err)
				}
				if apiErr.Code != "not_ready" || apiErr.Status != http.StatusServiceUnavailable {
					t.Fatalf("ReadPage error = %+v, want code=not_ready status=%d", apiErr, http.StatusServiceUnavailable)
				}
				if issue.Change != nil || issue.ListChange != nil || issue.PullRequest != nil {
					t.Fatalf("ReadPage mutated issue on unavailable error: %+v", issue)
				}
				return
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("ReadPage error = %v, want %v", err, tc.wantErr)
				}
				if issue.Change != nil || issue.ListChange != nil || issue.PullRequest != nil {
					t.Fatalf("ReadPage mutated issue on store error: %+v", issue)
				}
				return
			}
			if err != nil {
				t.Fatalf("ReadPage unexpected error: %v", err)
			}
			if tc.wantPopulated {
				if issue.Change != projectedChange || issue.ListChange != projectedListChange || issue.PullRequest != projectedPR {
					t.Fatalf("ReadPage populated change=%+v list=%+v pr=%+v, want projected values", issue.Change, issue.ListChange, issue.PullRequest)
				}
			} else if issue.Change != nil || issue.ListChange != nil || issue.PullRequest != nil {
				t.Fatalf("ReadPage populated issue unexpectedly: change=%+v list=%+v pr=%+v", issue.Change, issue.ListChange, issue.PullRequest)
			}
		})
	}
}
