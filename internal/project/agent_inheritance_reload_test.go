package project_test

import (
	"context"
	"testing"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/testutil/projectfixture"
)

func TestManagerReloadsInheritedAgentSelection(t *testing.T) {
	ctx := context.Background()
	global := globalconfig.Config{
		Global:   globalconfig.Settings{Agents: workflowconfig.Agents{ModelSelection: workflowconfig.ModelSelection{Enabled: new(true), Stages: map[string]workflowconfig.ModelSelectionStage{"code": {Model: new("gpt-6.1-sol"), Effort: new("high")}}}}},
		Projects: []globalconfig.Project{{ID: "alpha", Weight: 1}, {ID: "beta", Weight: 1}},
	}
	created := 0
	manager, err := projectfixture.NewManager(project.ManagerConfigFromGlobal(global), project.ManagerDependencies{
		ProjectFactory: func(cfg globalconfig.Project) (*project.Project, error) {
			created++
			workflow := workflowConfig(workflowconfig.TrackerHubNative)
			if cfg.ID == "beta" {
				workflow.Agents.ModelSelection.Stages = map[string]workflowconfig.ModelSelectionStage{"plan": {Model: new("beta-complex")}}
			}
			return projectfixture.New(project.Config{Project: cfg, Workflow: workflowconfig.Workflow{Config: workflow}}, project.Dependencies{Runner: blockingRunner{}})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, item := range manager.Registry().List() {
			if err := item.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	before, _ := manager.Registry().Get("alpha")
	for _, tt := range []struct {
		name    string
		invalid bool
	}{{name: "valid reload"}, {name: "invalid reference", invalid: true}, {name: "future registration"}, {name: "database selection"}} {
		t.Run(tt.name, func(t *testing.T) {
			next := global
			next.Global.Agents.ModelSelection.Stages = map[string]workflowconfig.ModelSelectionStage{"code": {Model: new("host-normal"), Effort: new("high")}}
			if tt.invalid {
				next.Global.Agents.Routes = []workflowconfig.AgentRoute{{Name: "broken", Backend: "missing"}}
			}
			if tt.name == "future registration" {
				next.Projects = append(append([]globalconfig.Project(nil), global.Projects...), globalconfig.Project{ID: "future", Weight: 1})
			}
			wantNormal := "host-normal"
			if tt.name == "database selection" {
				wantNormal = "db-normal"
				next.Projects = append([]globalconfig.Project(nil), global.Projects...)
				for i := range next.Projects {
					override := workflowconfig.ModelSelection{}
					if next.Projects[i].ID == "beta" {
						override.Stages = map[string]workflowconfig.ModelSelectionStage{"plan": {Model: new("beta-complex")}}
					}
					next.Projects[i].ModelSelection = new(workflowconfig.ResolveCloudModelSelection(workflowconfig.ModelSelection{Enabled: new(true), Stages: map[string]workflowconfig.ModelSelectionStage{"code": {Model: new(wantNormal), Effort: new("high")}}}, override))
					next.Projects[i].Priority = i
				}
			}
			_, err := manager.Reconcile(ctx, project.ManagerConfigFromGlobal(next))
			if tt.invalid {
				if err == nil {
					t.Fatal("invalid reload accepted")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			after, _ := manager.Registry().Get("alpha")
			if before != after {
				t.Fatal("host policy reload restarted project")
			}
			if model := after.Workflow().Config.EffectiveModelSelection().Stages["code"].Model; model == nil || *model != wantNormal {
				t.Fatalf("code model = %v, want %s", model, wantNormal)
			}
			beta, _ := manager.Registry().Get("beta")
			if model := beta.Workflow().Config.EffectiveModelSelection().Stages["plan"].Model; model == nil || *model != "beta-complex" {
				t.Fatalf("plan model = %v, want beta-complex", model)
			}
			if tt.name == "database selection" && after.DispatchCandidate().Rank != 0 {
				t.Fatalf("rank=%d", after.DispatchCandidate().Rank)
			}
			if tt.name == "future registration" {
				future, ok := manager.Registry().Get("future")
				if !ok || future.Workflow().Config.EffectiveModelSelection().Stages["code"].Model == nil || *future.Workflow().Config.EffectiveModelSelection().Stages["code"].Model != "host-normal" {
					t.Fatal("future project did not inherit")
				}
			}
		})
	}
	if created != 3 {
		t.Fatalf("created = %d, want 3", created)
	}
}
