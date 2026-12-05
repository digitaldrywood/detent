package agentselect

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/runner/dispatchctl"
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/store"
)

var ErrMissingAgentBackend = errors.New("runner agent backend is required")

type BackendSet[B any] struct {
	Backends       map[string]B
	BackendConfigs map[string]config.AgentBackend
	BackendOrder   []string
	Router         *dispatchctl.Router
	ModelSelection config.ModelSelection
}

func EffectiveModel(values ...string) string {
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			return value
		}
	}
	return ""
}

func BackendSupportsReadOnly(cfg config.AgentBackend) bool {
	switch cfg.Kind {
	case config.AgentBackendAntigravity, config.AgentBackendOpenCode, config.AgentBackendPiAgent:
		return false
	default:
		return true
	}
}

func isReadOnlyRole(role string) bool {
	switch dispatchctl.NormalizeRole(role) {
	case dispatchctl.RolePlan, dispatchctl.RoleReview, dispatchctl.RoleValidator, dispatchctl.RoleSecurityAudit, dispatchctl.RoleRoutine:
		return true
	default:
		return false
	}
}

func hasExplicitStageBackend(modelSelection config.ModelSelection, role string) bool {
	if !modelSelection.Active() {
		return false
	}
	stage, ok := modelSelection.Stages[dispatchctl.NormalizeRole(role)]
	return ok && stage.Backend != nil && strings.TrimSpace(*stage.Backend) != ""
}

func selectReadOnlyFallback[B any](set BackendSet[B], selection dispatchctl.RouteSelection, backend B, backendConfig config.AgentBackend) (dispatchctl.RouteSelection, B, config.AgentBackend) {
	if BackendSupportsReadOnly(backendConfig) {
		return selection, backend, backendConfig
	}
	ids := set.BackendOrder
	if len(ids) == 0 {
		ids = make([]string, 0, len(set.BackendConfigs))
		for id := range set.BackendConfigs {
			ids = append(ids, id)
		}
		slices.Sort(ids)
	}
	for _, id := range ids {
		cfg, ok := set.BackendConfigs[id]
		if !ok || !BackendSupportsReadOnly(cfg) {
			continue
		}
		if candidate, ok := set.Backends[id]; ok {
			return dispatchctl.RouteSelection{BackendID: id}, candidate, cfg
		}
	}
	return selection, backend, backendConfig
}

func SelectReadOnlyBackend[B any](set BackendSet[B], issue connector.Issue, ctx selector.Context, role string) (string, dispatchctl.RouteSelection, B, config.AgentBackend, error) {
	selection, backend, backendConfig, err := SelectBackendForRole(set, issue, ctx, role)
	if err != nil || BackendSupportsReadOnly(backendConfig) {
		return role, selection, backend, backendConfig, err
	}
	if routineSel, routineBackend, routineCfg, routineErr := SelectBackendForRole(set, issue, ctx, dispatchctl.RoleRoutine); routineErr == nil && BackendSupportsReadOnly(routineCfg) {
		return dispatchctl.RoleRoutine, routineSel, routineBackend, routineCfg, nil
	}
	selection, backend, backendConfig = selectReadOnlyFallback(set, selection, backend, backendConfig)
	return role, selection, backend, backendConfig, nil
}

func DefaultModelForRole(router *dispatchctl.Router, role string) string {
	return router.DefaultModelForRole(role)
}

func DefaultModelForSelection(router *dispatchctl.Router, role string, selection dispatchctl.RouteSelection) string {
	return router.DefaultModelForRoleBackend(role, selection.BackendID)
}

func EffectiveRunRole(router *dispatchctl.Router, modelSelection config.ModelSelection, role string) string {
	role = dispatchctl.NormalizeRole(role)
	if role == dispatchctl.RoleCode || router.HasRole(role) {
		return role
	}
	if modelSelection.Active() {
		if stage, ok := modelSelection.Stages[role]; ok && stage.Backend != nil && strings.TrimSpace(*stage.Backend) != "" {
			return role
		}
	}
	return dispatchctl.RoleCode
}

func SelectBackendForRole[B any](set BackendSet[B], issue connector.Issue, ctx selector.Context, role string) (dispatchctl.RouteSelection, B, config.AgentBackend, error) {
	effectiveRole := EffectiveRunRole(set.Router, set.ModelSelection, role)
	explicitStage := hasExplicitStageBackend(set.ModelSelection, role)
	explicitRole := set.Router != nil && set.Router.HasRole(role)
	var (
		selection     dispatchctl.RouteSelection
		backend       B
		backendConfig config.AgentBackend
		err           error
	)
	if s, b, cfg, ok := stageBackendSelection(set, effectiveRole); ok {
		selection, backend, backendConfig = s, b, cfg
	} else {
		selection, err = set.Router.RouteForRole(issue, ctx, effectiveRole)
		if err != nil {
			var zero B
			return dispatchctl.RouteSelection{}, zero, config.AgentBackend{}, err
		}
		selection, backend, backendConfig, err = BackendForSelection(set, selection)
		if err != nil {
			var zero B
			return dispatchctl.RouteSelection{}, zero, config.AgentBackend{}, err
		}
	}
	if !explicitStage && !explicitRole && isReadOnlyRole(role) {
		selection, backend, backendConfig = selectReadOnlyFallback(set, selection, backend, backendConfig)
	}
	return selection, backend, backendConfig, nil
}

func stageBackendSelection[B any](set BackendSet[B], role string) (dispatchctl.RouteSelection, B, config.AgentBackend, bool) {
	var zero B
	if !set.ModelSelection.Active() {
		return dispatchctl.RouteSelection{}, zero, config.AgentBackend{}, false
	}
	normalized := dispatchctl.NormalizeRole(role)
	stage, ok := set.ModelSelection.Stages[normalized]
	if !ok || stage.Backend == nil {
		return dispatchctl.RouteSelection{}, zero, config.AgentBackend{}, false
	}
	target := strings.TrimSpace(*stage.Backend)
	if target == "" {
		return dispatchctl.RouteSelection{}, zero, config.AgentBackend{}, false
	}
	stageModel := ""
	if stage.Model != nil {
		stageModel = set.ModelSelection.Model(strings.TrimSpace(*stage.Model))
	}
	if backend, ok := set.Backends[target]; ok {
		if cfg, ok := set.BackendConfigs[target]; ok {
			return dispatchctl.RouteSelection{BackendID: target, Model: stageModel, RouteName: "model_selection." + normalized}, backend, cfg, true
		}
	}
	ids := make([]string, 0, len(set.BackendConfigs))
	for id := range set.BackendConfigs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		cfg := set.BackendConfigs[id]
		if strings.EqualFold(strings.TrimSpace(cfg.Kind), target) {
			if backend, ok := set.Backends[id]; ok {
				return dispatchctl.RouteSelection{BackendID: id, Model: stageModel, RouteName: "model_selection." + normalized}, backend, cfg, true
			}
		}
	}
	return dispatchctl.RouteSelection{}, zero, config.AgentBackend{}, false
}

func BackendForSelection[B any](set BackendSet[B], selection dispatchctl.RouteSelection) (dispatchctl.RouteSelection, B, config.AgentBackend, error) {
	var zero B
	backend, ok := set.Backends[selection.BackendID]
	if !ok {
		return dispatchctl.RouteSelection{}, zero, config.AgentBackend{}, fmt.Errorf("%w: %s", ErrMissingAgentBackend, selection.BackendID)
	}
	backendConfig, ok := set.BackendConfigs[selection.BackendID]
	if !ok {
		return dispatchctl.RouteSelection{}, zero, config.AgentBackend{}, fmt.Errorf("agent backend config not found: %s", selection.BackendID)
	}
	return selection, backend, backendConfig, nil
}

func HasResumeIdentity(resume bool, state store.AgentResumeState) bool {
	return resume && !ResumeStateEmpty(state) && !state.RuntimeIdentity.IsZero()
}

func ResumeStateEmpty(state store.AgentResumeState) bool {
	return strings.TrimSpace(state.ProviderThreadID) == "" && strings.TrimSpace(state.ProviderSessionID) == ""
}

func SelectRequestBackend[B any](set BackendSet[B], req SelectionRequest, ctx selector.Context, role string) (dispatchctl.RouteSelection, B, config.AgentBackend, error) {
	if !HasResumeIdentity(req.Resume, req.ResumeState) {
		return SelectBackendForRole(set, req.Issue, ctx, role)
	}
	identity := req.ResumeState.RuntimeIdentity
	backend, ok := set.Backends[identity.BackendID]
	backendConfig := set.BackendConfigs[identity.BackendID]
	if !ok || backendConfig.Kind != identity.BackendKind {
		var zero B
		return dispatchctl.RouteSelection{}, zero, config.AgentBackend{}, errors.New("resumed agent backend is no longer configured; restore the established backend or start a fresh attempt")
	}
	model := EffectiveModel("", identity.RequestedModel.Value, identity.ResolvedModel.Value)
	return dispatchctl.RouteSelection{BackendID: identity.BackendID, Model: model, RouteName: identity.Route}, backend, backendConfig, nil
}

func ConfiguredRuntimeIdentity(selection dispatchctl.RouteSelection, backend config.AgentBackend, role string, requestedModel string, observedAt time.Time) agentidentity.Identity {
	provider := strings.TrimSpace(backend.Provider)
	effort := ""
	serviceTier := ""
	switch backend.Kind {
	case config.AgentBackendCodex:
		options := backend.CodexOptions()
		if provider == "" {
			provider = options.ModelProvider
		}
		serviceTier = options.ServiceTier
	case config.AgentBackendPiAgent:
		effort = backend.PiAgentOptions().ThinkingLevel
	case config.AgentBackendAntigravity:
		effort = backend.AntigravityOptions().Effort
	case config.AgentBackendClaudeCode:
		effort = backend.ClaudeCodeOptions().Effort
	}
	return agentidentity.Configured(
		selection.BackendID,
		backend.Kind,
		selection.RouteName,
		role,
		requestedModel,
		provider,
		effort,
		serviceTier,
		observedAt,
	)
}

func AgentTurnIdentityOptions(backend config.AgentBackend) (modelProvider string, serviceTier string, effort string) {
	switch backend.Kind {
	case config.AgentBackendCodex:
		options := backend.CodexOptions()
		return options.ModelProvider, options.ServiceTier, ""
	case config.AgentBackendPiAgent:
		return backend.Provider, "", backend.PiAgentOptions().ThinkingLevel
	case config.AgentBackendAntigravity:
		return backend.Provider, "", backend.AntigravityOptions().Effort
	case config.AgentBackendClaudeCode:
		return "", "", backend.ClaudeCodeOptions().Effort
	default:
		return "", "", ""
	}
}
