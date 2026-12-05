package runnerops

import (
	"context"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestHostedFleetSpriteOrganizationResolution(t *testing.T) {
	t.Parallel()
	keyring := &hubsecrets.Keyring{}
	spriteName := "sprite-alpha"
	visible := map[tracker.ProjectID]bool{
		"prj_alpha": true,
		"prj_beta":  true,
	}
	for _, tt := range []struct {
		name               string
		storedOrganization string
		projectOrgs        map[tracker.ProjectID]string
		wantOrganization   string
		wantStatus         string
		wantCanWake        bool
	}{
		{
			name:               "managed member keeps stored organization across conflicting project tokens",
			storedOrganization: "example-org-two",
			projectOrgs: map[tracker.ProjectID]string{
				"prj_alpha": "example-org-one",
				"prj_beta":  "example-org-two",
			},
			wantOrganization: "example-org-two",
			wantStatus:       "running",
			wantCanWake:      true,
		},
		{
			name: "unmanaged online runner omits ambiguous organization when project tokens disagree",
			projectOrgs: map[tracker.ProjectID]string{
				"prj_alpha": "example-org-one",
				"prj_beta":  "example-org-two",
			},
			wantOrganization: "",
			wantStatus:       "running",
			wantCanWake:      true,
		},
		{
			name: "unmanaged online runner uses organization when all visible project tokens agree",
			projectOrgs: map[tracker.ProjectID]string{
				"prj_alpha": "example-org-one",
				"prj_beta":  "example-org-one",
			},
			wantOrganization: "example-org-one",
			wantStatus:       "running",
			wantCanWake:      true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			service := New(Deps{
				SecretKeys: keyring,
				ResolveSpritesSecret: func(_ context.Context, scope hubscope.NativeScope) (hubscope.NativeScope, string, hubsecrets.Envelope, error) {
					org, ok := tt.projectOrgs[scope.Project]
					if !ok {
						return scope, "", hubsecrets.Envelope{}, corestore.ErrNotFound
					}
					return scope, org, hubsecrets.Envelope{}, nil
				},
			})
			view := HostedFleetRunner{ID: "runner_1"}
			runner := runnerauth.Runner{
				Binding:          runnerauth.Binding{RunnerID: "runner_1", MachineID: "machine_1"},
				OrganizationID:   "org_1",
				Hostname:         spriteName,
				ConnectionHealth: "online",
				Routing:          runnerauth.Routing{State: "active", Scope: "organization"},
			}
			facts := runnerfleet.MachineSpriteFacts{Name: &spriteName}
			if err := service.hostedFleetSprite(t.Context(), t.Context(), hubapi.APICredential{}, &view, runner, facts, tt.storedOrganization, visible); err != nil {
				t.Fatal(err)
			}
			if view.Sprite == nil {
				t.Fatal("expected Sprite metadata")
			}
			if view.Sprite.Organization != tt.wantOrganization || view.Sprite.Status != tt.wantStatus || view.Sprite.CanWake != tt.wantCanWake {
				t.Fatalf("sprite=%+v, want org=%q status=%q can_wake=%t", view.Sprite, tt.wantOrganization, tt.wantStatus, tt.wantCanWake)
			}
		})
	}
}
