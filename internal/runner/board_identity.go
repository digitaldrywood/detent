package runner

import (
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
	cfg    config.Config
	router *Router
	ctx    selector.Context
}

func NewBoardIdentityResolver(cfg config.Config, ctx selector.Context) (*BoardIdentityResolver, error) {
	router, err := NewRouter(routesFromConfig(cfg.AgentRouteConfigs()))
	if err != nil {
		return nil, err
	}
	return &BoardIdentityResolver{cfg: cfg, router: router, ctx: runworkspace.SelectorContext(ctx, config.Workflow{Config: cfg})}, nil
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
	return r.IdentityForRole(issue, runworkspace.RunRole(mode, issue))
}

// IdentityForRole previews the same stage-specific selection used by workers.
func (r *BoardIdentityResolver) IdentityForRole(issue connector.Issue, role string) (agentidentity.Identity, error) {
	cfg := r.cfg
	routeRole := agentselect.EffectiveRunRole(r.router, config.ModelSelection{}, role)
	route, err := r.router.RouteForRole(issue, r.ctx, routeRole)
	if err != nil {
		return agentidentity.Identity{}, err
	}
	for _, backend := range cfg.AgentBackendConfigs() {
		if backend.ID != route.BackendID {
			continue
		}
		baseModel := agentselect.EffectiveModel(route.Model, agentselect.DefaultModelForRole(r.router, role))
		if role == RoleValidator {
			baseModel = agentselect.EffectiveModel(gate.Effective(cfg.Gate).Validator.Model, baseModel)
		}
		selected := agentselect.PreviewSelection(agentselect.ConfiguredRequest{Issue: issue, BaseModel: baseModel, Role: role, Config: cfg, BackendConfig: backend})
		if selected.Err != nil {
			return agentidentity.Identity{}, selected.Err
		}
		identity := agentselect.ConfiguredRuntimeIdentity(agentselect.RouteSelection(route), backend, role, selected.Model, time.Time{})
		if selected.Effort != "" {
			identity.ReasoningEffort = agentidentity.NewValue(selected.Effort, agentidentity.ProvenanceConfigured)
		}
		return identity, nil
	}
	return agentidentity.Identity{}, ErrMissingAgentBackend
}

type agentSelectRouter struct{ *Router }

func (r agentSelectRouter) RouteForRole(issue connector.Issue, ctx selector.Context, role string) (agentselect.RouteSelection, error) {
	sel, err := r.Router.RouteForRole(issue, ctx, role)
	return agentselect.RouteSelection(sel), err
}
