package runner

import (
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/runner/agentselect"
	"github.com/digitaldrywood/detent/internal/runner/runworkspace"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/selector"
)

// BoardIdentityResolver previews configured identities with a router shared by
// all cards in a project snapshot. It never starts a backend or consults its catalog.
type BoardIdentityResolver struct {
	cfg        config.Config
	router     *Router
	backendSet agentselect.BackendSet[struct{}]
	ctx        selector.Context
}

func NewBoardIdentityResolver(cfg config.Config, ctx selector.Context) (*BoardIdentityResolver, error) {
	router, err := NewRouter(routesFromConfig(cfg.AgentRouteConfigs()))
	if err != nil {
		return nil, err
	}
	backendConfigs := cfg.AgentBackendConfigs()
	backends := make(map[string]struct{}, len(backendConfigs))
	configsByID := make(map[string]config.AgentBackend, len(backendConfigs))
	backendOrder := make([]string, 0, len(backendConfigs))
	for _, backendConfig := range backendConfigs {
		if strings.TrimSpace(backendConfig.ID) == "" {
			continue
		}
		if _, seen := configsByID[backendConfig.ID]; !seen {
			backendOrder = append(backendOrder, backendConfig.ID)
		}
		configsByID[backendConfig.ID] = backendConfig
		backends[backendConfig.ID] = struct{}{}
	}
	modelSelection := cfg.EffectiveModelSelection()
	if len(cfg.Agents.Backends) == 0 && len(modelSelection.Stages) > 0 {
		stageNames := make([]string, 0, len(modelSelection.Stages))
		for name := range modelSelection.Stages {
			stageNames = append(stageNames, name)
		}
		slices.Sort(stageNames)
		for _, name := range stageNames {
			stage := modelSelection.Stages[name]
			if stage.Backend == nil {
				continue
			}
			target := strings.TrimSpace(*stage.Backend)
			if target == "" {
				continue
			}
			if _, seen := configsByID[target]; seen {
				continue
			}
			matchedKind := false
			for _, existing := range configsByID {
				if strings.EqualFold(strings.TrimSpace(existing.Kind), target) {
					matchedKind = true
					break
				}
			}
			if matchedKind {
				continue
			}
			kind := target
			if target == "claude" {
				kind = config.AgentBackendClaudeCode
			}
			backendOrder = append(backendOrder, target)
			configsByID[target] = config.AgentBackend{ID: target, Kind: kind}
			backends[target] = struct{}{}
		}
	}
	return &BoardIdentityResolver{
		cfg:    cfg,
		router: router,
		backendSet: agentselect.BackendSet[struct{}]{
			Backends:       backends,
			BackendConfigs: configsByID,
			BackendOrder:   backendOrder,
			Router:         agentSelectRouter{router},
			ModelSelection: modelSelection,
		},
		ctx: runworkspace.SelectorContext(ctx, config.Workflow{Config: cfg}),
	}, nil
}

// Identity resolves each issue independently; attempt identity remains authoritative.
func (r *BoardIdentityResolver) Identity(issue connector.Issue) (agentidentity.Identity, error) {
	mode := RunModeImplement
	if r.cfg.Plan.Enabled && strings.EqualFold(strings.TrimSpace(issue.State), "todo") {
		mode = RunModePlan
	}
	return r.IdentityForMode(issue, mode)
}

func (r *BoardIdentityResolver) IdentityForMode(issue connector.Issue, mode string) (agentidentity.Identity, error) {
	if runworkspace.NormalizeRunMode(mode) == RunModeTriage {
		role, selection, _, backend, err := agentselect.SelectReadOnlyBackend(r.backendSet, issue, r.ctx, runworkspace.RunRole(mode, issue))
		if err != nil {
			return agentidentity.Identity{}, err
		}
		return r.identityForSelection(issue, role, selection, backend)
	}
	return r.IdentityForRole(issue, runworkspace.RunRole(mode, issue))
}

// IdentityForRole previews the same stage-specific selection used by workers.
func (r *BoardIdentityResolver) IdentityForRole(issue connector.Issue, role string) (agentidentity.Identity, error) {
	selection, _, backend, err := agentselect.SelectBackendForRole(r.backendSet, issue, r.ctx, role)
	if err != nil {
		return agentidentity.Identity{}, err
	}
	return r.identityForSelection(issue, role, selection, backend)
}

func (r *BoardIdentityResolver) identityForSelection(issue connector.Issue, role string, selection agentselect.RouteSelection, backend config.AgentBackend) (agentidentity.Identity, error) {
	cfg := r.cfg
	baseModel := agentselect.EffectiveModel(selection.Model, agentselect.DefaultModelForSelection(r.router, role, selection))
	if role == RoleValidator {
		baseModel = agentselect.EffectiveModel(gate.Effective(cfg.Gate).Validator.Model, baseModel)
	}
	selected := agentselect.PreviewSelection(agentselect.ConfiguredRequest{Issue: issue, BaseModel: baseModel, Role: role, Config: cfg, BackendConfig: backend})
	if selected.Err != nil {
		return agentidentity.Identity{}, selected.Err
	}
	identity := agentselect.ConfiguredRuntimeIdentity(selection, backend, role, selected.Model, time.Time{})
	if selected.Effort != "" {
		identity.ReasoningEffort = agentidentity.NewValue(selected.Effort, agentidentity.ProvenanceConfigured)
	}
	return identity, nil
}

type agentSelectRouter struct{ *Router }

func (r agentSelectRouter) RouteForRole(issue connector.Issue, ctx selector.Context, role string) (agentselect.RouteSelection, error) {
	sel, err := r.Router.RouteForRole(issue, ctx, role)
	return agentselect.RouteSelection(sel), err
}
