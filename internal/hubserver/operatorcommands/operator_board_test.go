package operatorcommands

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestBoardDepsReadAuthorizesBeforeHydratingProjectBlobs(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	org := tracker.OrganizationID("org_example")
	allowedID := tracker.ProjectID("prj_allowed")
	deniedID := tracker.ProjectID("prj_denied")

	var hydrated []tracker.ProjectID
	deps := BoardDeps{
		Now: func() time.Time { return now },
		ListProjects: func(context.Context, hubscope.NativeScope, int) ([]projectstore.Record, bool, error) {
			return []projectstore.Record{
				{Core: corestore.Project{OrganizationID: org, ID: deniedID, Name: "denied", Profile: "native"}},
				{Core: corestore.Project{OrganizationID: org, ID: allowedID, Name: "allowed", Profile: "native"}},
			}, false, nil
		},
		NativeProject: func(_ context.Context, record projectstore.Record) (tracker.NativeProject, error) {
			hydrated = append(hydrated, record.Core.ID)
			if record.Core.ID == deniedID {
				return tracker.NativeProject{}, artifact.ErrStorage
			}
			return tracker.NativeProject{
				OrganizationID: org,
				ID:             record.Core.ID,
				Name:           record.Core.Name,
				Profile:        record.Core.Profile,
				States:         []tracker.NativeState{{Name: "Todo", Dispatchable: true}},
			}, nil
		},
		ReadIssues: func(context.Context, hubscope.NativeScope, url.Values) (tracker.NativeIssuePage, error) {
			return tracker.NativeIssuePage{
				Work: &tracker.NativeWorkSummary{
					Lanes: []tracker.NativeWorkLane{{State: "Todo", Total: 2}},
				},
			}, nil
		},
	}

	identity := operatortool.Identity{
		PrincipalID:    "usr_example",
		OrganizationID: string(org),
		CredentialID:   "cred_example",
	}
	ctx := operatortool.WithConnection(t.Context(), operatortool.Connection{
		Identity: identity,
		Resolve: func(context.Context) (operatortool.Authority, error) {
			return operatortool.Authority{
				Identity: identity,
				Check: func(_ context.Context, req operatortool.Requirement) error {
					if req.ProjectID == string(deniedID) {
						return operatortool.ErrAccessDenied
					}
					return nil
				},
			}, nil
		},
	})
	ctx = context.WithValue(ctx, hubscope.NativeOperatorScopeKey{}, func(context.Context) (hubscope.NativeScope, error) {
		return hubscope.NativeScope{Organization: org}, nil
	})

	result, err := deps.Read(ctx, operatortool.Call{Name: operatortool.Dashboard, Arguments: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatalf("BoardDeps.Read error = %v, want nil", err)
	}
	if len(hydrated) != 1 || hydrated[0] != allowedID {
		t.Fatalf("hydrated projects = %v, want only [%s]", hydrated, allowedID)
	}
	var board NativeBoardResult
	if err := json.Unmarshal(result.Content, &board); err != nil {
		t.Fatalf("unmarshal board result: %v", err)
	}
	if len(board.Projects) != 1 || board.Projects[0].Project.ID != allowedID || board.Counts.Open != 2 {
		t.Fatalf("board result = %+v, want only %s with 2 open", board, allowedID)
	}

	_, err = deps.Read(ctx, operatortool.Call{Name: operatortool.Dashboard, Arguments: json.RawMessage(`{"project_id":"prj_denied"}`)})
	if !errors.Is(err, operatortool.ErrAccessDenied) {
		t.Fatalf("explicit denied project_id error = %v, want ErrAccessDenied", err)
	}
}
