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
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/store"
)

const (
	roleCode          = "code"
	rolePlan          = "plan"
	roleRoutine       = "routine"
	roleReview        = "review"
	roleValidator     = "validator"
	roleSecurityAudit = "security_audit"
)

var (
	ErrMissingAgentBackend = errors.New("runner agent backend is required")
	ErrMissingAgentRoutes  = errors.New("agent routes are required")
)

type RouteSelection struct {
	BackendID string
	Model     string
	RouteName string
}

type roleRouter interface {
	HasRole(role string) bool
}

type Router interface {
	roleRouter
	RouteForRole(issue connector.Issue, ctx selector.Context, role string) (RouteSelection, error)
}

type BackendSet[B any] struct {
	Backends       map[string]B
	BackendConfigs map[string]config.AgentBackend
	BackendOrder   []string
	Router         Router
	ModelSelection config.ModelSelection
}

func normalizeRole(role string) string {
	if role = strings.ToLower(strings.TrimSpace(role)); role == "" {
		return roleCode
	}
	return role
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
	switch normalizeRole(role) {
	case rolePlan, roleReview, roleValidator, roleSecurityAudit, roleRoutine:
		return true
	default:
		return false
	}
}

func hasExplicitStageBackend(modelSelection config.ModelSelection, role string) bool {
	if !modelSelection.Active() {
		return false
	}
	stage, ok := modelSelection.Stages[normalizeRole(role)]
	return ok && stage.Backend != nil && strings.TrimSpace(*stage.Backend) != ""
}

func HasExplicitStageSelection(modelSelection config.ModelSelection, role string) bool {
	if !modelSelection.Active() {
		return false
	}
	stage, ok := modelSelection.Stages[normalizeRole(role)]
	if !ok {
		return false
	}
	return (stage.Backend != nil && strings.TrimSpace(*stage.Backend) != "") ||
		(stage.Model != nil && strings.TrimSpace(*stage.Model) != "")
}

func selectReadOnlyRoute[B any](set BackendSet[B], issue connector.Issue, ctx selector.Context, role string) (RouteSelection, B, config.AgentBackend, bool) {
	var zero B
	if set.Router == nil {
		return RouteSelection{}, zero, config.AgentBackend{}, false
	}
	normalized := normalizeRole(role)
	if !set.Router.HasRole(normalized) {
		return RouteSelection{}, zero, config.AgentBackend{}, false
	}
	routeSel, err := set.Router.RouteForRole(issue, ctx, normalized)
	if err != nil {
		return RouteSelection{}, zero, config.AgentBackend{}, false
	}
	routeSel, candidate, cfg, err := BackendForSelection(set, routeSel)
	if err != nil || !BackendSupportsReadOnly(cfg) {
		return RouteSelection{}, zero, config.AgentBackend{}, false
	}
	return routeSel, candidate, cfg, true
}

func selectReadOnlyFallback[B any](set BackendSet[B], issue connector.Issue, ctx selector.Context, role string, selection RouteSelection, backend B, backendConfig config.AgentBackend) (RouteSelection, B, config.AgentBackend) {
	if BackendSupportsReadOnly(backendConfig) {
		return selection, backend, backendConfig
	}
	if routeSel, candidate, cfg, ok := selectReadOnlyRoute(set, issue, ctx, role); ok {
		return routeSel, candidate, cfg
	}
	if normalizeRole(role) != roleRoutine {
		if routeSel, candidate, cfg, ok := selectReadOnlyRoute(set, issue, ctx, roleRoutine); ok {
			return routeSel, candidate, cfg
		}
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
			return RouteSelection{BackendID: id}, candidate, cfg
		}
	}
	return selection, backend, backendConfig
}

func SelectReadOnlyBackend[B any](set BackendSet[B], issue connector.Issue, ctx selector.Context, role string) (string, RouteSelection, B, config.AgentBackend, error) {
	selection, backend, backendConfig, err := SelectBackendForRole(set, issue, ctx, role)
	if err != nil || BackendSupportsReadOnly(backendConfig) {
		return role, selection, backend, backendConfig, err
	}
	effectiveRole := effectiveRunRole(set.Router, set.ModelSelection, role)
	if HasExplicitStageSelection(set.ModelSelection, role) || (!isReadOnlyRole(role) && HasExplicitStageSelection(set.ModelSelection, effectiveRole)) {
		if !isReadOnlyRole(role) && HasExplicitStageSelection(set.ModelSelection, roleRoutine) {
			routineSel, routineBackend, routineCfg, routineErr := SelectBackendForRole(set, issue, ctx, roleRoutine)
			if routineErr != nil {
				var zero B
				return roleRoutine, RouteSelection{}, zero, config.AgentBackend{}, routineErr
			}
			if BackendSupportsReadOnly(routineCfg) {
				return roleRoutine, routineSel, routineBackend, routineCfg, nil
			}
			var zero B
			return roleRoutine, RouteSelection{}, zero, config.AgentBackend{}, fmt.Errorf("%w: stage %q backend %q (%s) does not support read-only execution", ErrMissingAgentBackend, roleRoutine, routineSel.BackendID, routineCfg.Kind)
		}
		var zero B
		return role, RouteSelection{}, zero, config.AgentBackend{}, fmt.Errorf("%w: stage %q backend %q (%s) does not support read-only execution", ErrMissingAgentBackend, normalizeRole(role), selection.BackendID, backendConfig.Kind)
	}
	if routeSel, candidate, cfg, ok := selectReadOnlyRoute(set, issue, ctx, role); ok {
		return role, routeSel, candidate, cfg, nil
	}
	if routineSel, routineBackend, routineCfg, routineErr := SelectBackendForRole(set, issue, ctx, roleRoutine); routineErr == nil {
		if BackendSupportsReadOnly(routineCfg) {
			return roleRoutine, routineSel, routineBackend, routineCfg, nil
		}
		if HasExplicitStageSelection(set.ModelSelection, roleRoutine) {
			var zero B
			return roleRoutine, RouteSelection{}, zero, config.AgentBackend{}, fmt.Errorf("%w: stage %q backend %q (%s) does not support read-only execution", ErrMissingAgentBackend, roleRoutine, routineSel.BackendID, routineCfg.Kind)
		}
	} else if HasExplicitStageSelection(set.ModelSelection, roleRoutine) {
		var zero B
		return roleRoutine, RouteSelection{}, zero, config.AgentBackend{}, routineErr
	}
	selection, backend, backendConfig = selectReadOnlyFallback(set, issue, ctx, role, selection, backend, backendConfig)
	return role, selection, backend, backendConfig, nil
}

func DefaultModelForSelection(router interface{ DefaultModelForRoleBackend(string, string) string }, role string, selection RouteSelection) string {
	if router == nil {
		return ""
	}
	return router.DefaultModelForRoleBackend(role, selection.BackendID)
}

func effectiveRunRole(router roleRouter, modelSelection config.ModelSelection, role string) string {
	role = normalizeRole(role)
	if role == roleCode || (router != nil && router.HasRole(role)) {
		return role
	}
	if modelSelection.Active() {
		if stage, ok := modelSelection.Stages[role]; ok && stage.Backend != nil && strings.TrimSpace(*stage.Backend) != "" {
			return role
		}
	}
	return roleCode
}

func hasExplicitStageModelWithAllowedBackends(modelSelection config.ModelSelection, role string) bool {
	if !modelSelection.Active() {
		return false
	}
	normalizedRole := normalizeRole(role)
	stage, ok := modelSelection.Stages[normalizedRole]
	if !ok {
		return false
	}
	if stage.Backend != nil && strings.TrimSpace(*stage.Backend) != "" {
		return false
	}
	if stage.Model == nil || strings.TrimSpace(*stage.Model) == "" {
		return false
	}
	return modelSelection.StageAllowedBackends(normalizedRole) != ""
}

func orderedBackendIDs[B any](set BackendSet[B]) []string {
	if len(set.BackendOrder) > 0 {
		ids := make([]string, 0, len(set.BackendConfigs))
		seen := make(map[string]struct{}, len(set.BackendConfigs))
		for _, id := range set.BackendOrder {
			if _, ok := set.BackendConfigs[id]; ok {
				ids = append(ids, id)
				seen[id] = struct{}{}
			}
		}
		var extra []string
		for id := range set.BackendConfigs {
			if _, ok := seen[id]; !ok {
				extra = append(extra, id)
			}
		}
		slices.Sort(extra)
		return append(ids, extra...)
	}
	ids := make([]string, 0, len(set.BackendConfigs))
	for id := range set.BackendConfigs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func SelectBackendForRole[B any](set BackendSet[B], issue connector.Issue, ctx selector.Context, role string) (RouteSelection, B, config.AgentBackend, error) {
	effectiveRole := effectiveRunRole(set.Router, set.ModelSelection, role)
	explicitStage := hasExplicitStageBackend(set.ModelSelection, role)
	explicitModelAllowed := hasExplicitStageModelWithAllowedBackends(set.ModelSelection, role)
	explicitRole := set.Router != nil && set.Router.HasRole(role)
	var (
		selection     RouteSelection
		backend       B
		backendConfig config.AgentBackend
		err           error
	)
	if !explicitModelAllowed || normalizeRole(role) == effectiveRole {
		if s, b, cfg, ok, stageErr := stageBackendSelection(set, role, effectiveRole); stageErr != nil {
			var zero B
			return RouteSelection{}, zero, config.AgentBackend{}, stageErr
		} else if ok {
			selection, backend, backendConfig = s, b, cfg
		}
	}
	if selection.BackendID == "" {
		if set.Router == nil {
			var zero B
			return RouteSelection{}, zero, config.AgentBackend{}, ErrMissingAgentRoutes
		}
		selection, err = set.Router.RouteForRole(issue, ctx, effectiveRole)
		if err != nil {
			var zero B
			return RouteSelection{}, zero, config.AgentBackend{}, err
		}
		selection, backend, backendConfig, err = BackendForSelection(set, selection)
		if err != nil {
			var zero B
			return RouteSelection{}, zero, config.AgentBackend{}, err
		}
	}
	if !explicitStage && !explicitRole && isReadOnlyRole(role) {
		selection, backend, backendConfig = selectReadOnlyFallback(set, issue, ctx, role, selection, backend, backendConfig)
	}
	if explicitModelAllowed && normalizeRole(role) != effectiveRole {
		if s, b, cfg, ok, stageErr := stageAllowedBackendSelection(set, role, backendConfig); stageErr != nil {
			var zero B
			return RouteSelection{}, zero, config.AgentBackend{}, stageErr
		} else if ok {
			selection, backend, backendConfig = s, b, cfg
		}
	}
	if !explicitStage && !explicitRole && normalizeRole(role) != effectiveRole {
		if model := stageModelFor(set.ModelSelection, role, backendConfig); model != "" {
			selection.Model = model
		}
	}
	return selection, backend, backendConfig, nil
}

func stageAllowedBackendSelection[B any](set BackendSet[B], requestedRole string, current config.AgentBackend) (RouteSelection, B, config.AgentBackend, bool, error) {
	var zero B
	normalizedRole := normalizeRole(requestedRole)
	stage, ok := set.ModelSelection.Stages[normalizedRole]
	if !ok || stage.Model == nil {
		return RouteSelection{}, zero, config.AgentBackend{}, false, nil
	}
	stageModel := strings.TrimSpace(*stage.Model)
	allowed := set.ModelSelection.StageAllowedBackends(normalizedRole)
	if stageModel == "" || allowed == "" || set.ModelSelection.AppliesToStageBackendKind(normalizedRole, current.Kind) {
		return RouteSelection{}, zero, config.AgentBackend{}, false, nil
	}
	ids := orderedBackendIDs(set)
	matchedConfig := false
	readOnly := isReadOnlyRole(normalizedRole)
	var fallbackID string
	var fallbackBackend B
	var fallbackCfg config.AgentBackend
	hasFallback := false
	for _, id := range ids {
		cfg, ok := set.BackendConfigs[id]
		if !ok || !set.ModelSelection.AppliesToStageBackendKind(normalizedRole, cfg.Kind) {
			continue
		}
		matchedConfig = true
		backend, ok := set.Backends[id]
		if !ok {
			continue
		}
		if !readOnly || BackendSupportsReadOnly(cfg) {
			return RouteSelection{BackendID: id, Model: stageModel, RouteName: "model_selection." + normalizedRole}, backend, cfg, true, nil
		}
		if !hasFallback {
			fallbackID, fallbackBackend, fallbackCfg, hasFallback = id, backend, cfg, true
		}
	}
	if hasFallback {
		return RouteSelection{BackendID: fallbackID, Model: stageModel, RouteName: "model_selection." + normalizedRole}, fallbackBackend, fallbackCfg, true, nil
	}
	if matchedConfig {
		return RouteSelection{}, zero, config.AgentBackend{}, false, fmt.Errorf("%w: stage %q requires backend %q for model %q which is unavailable on this runner", ErrMissingAgentBackend, normalizedRole, allowed, stageModel)
	}
	return RouteSelection{}, zero, config.AgentBackend{}, false, fmt.Errorf("%w: stage %q requires backend %q for model %q which is not configured in detent.yaml", ErrMissingAgentBackend, normalizedRole, allowed, stageModel)
}

func stageModelFor(modelSelection config.ModelSelection, requestedRole string, cfg config.AgentBackend) string {
	normalizedRequestedRole := normalizeRole(requestedRole)
	if !ModelSelectionAppliesToBackend(modelSelection, normalizedRequestedRole, cfg.Kind) {
		return ""
	}
	if requestedStage, ok := modelSelection.Stages[normalizedRequestedRole]; ok && requestedStage.Model != nil {
		return strings.TrimSpace(*requestedStage.Model)
	}
	return ""
}

func stageBackendSelection[B any](set BackendSet[B], requestedRole, backendRole string) (RouteSelection, B, config.AgentBackend, bool, error) {
	var zero B
	if !set.ModelSelection.Active() {
		return RouteSelection{}, zero, config.AgentBackend{}, false, nil
	}
	normalizedBackendRole := normalizeRole(backendRole)
	stage, ok := set.ModelSelection.Stages[normalizedBackendRole]
	if !ok || stage.Backend == nil {
		return RouteSelection{}, zero, config.AgentBackend{}, false, nil
	}
	target := strings.TrimSpace(*stage.Backend)
	if target == "" {
		return RouteSelection{}, zero, config.AgentBackend{}, false, nil
	}
	targetIsKind := config.ValidModelSelectionBackend(target)
	if cfg, ok := set.BackendConfigs[target]; ok && (!targetIsKind || strings.EqualFold(strings.TrimSpace(cfg.Kind), target)) {
		if backend, ok := set.Backends[target]; ok {
			return RouteSelection{BackendID: target, Model: stageModelFor(set.ModelSelection, requestedRole, cfg), RouteName: "model_selection." + normalizedBackendRole}, backend, cfg, true, nil
		}
		if !targetIsKind {
			return RouteSelection{}, zero, config.AgentBackend{}, false, fmt.Errorf("%w: stage %q requires backend %q which is unavailable on this runner", ErrMissingAgentBackend, normalizeRole(requestedRole), target)
		}
	}
	ids := make([]string, 0, len(set.BackendConfigs))
	for id := range set.BackendConfigs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	matchedConfig := false
	for _, id := range ids {
		cfg := set.BackendConfigs[id]
		if strings.EqualFold(strings.TrimSpace(cfg.Kind), target) {
			matchedConfig = true
			if backend, ok := set.Backends[id]; ok {
				return RouteSelection{BackendID: id, Model: stageModelFor(set.ModelSelection, requestedRole, cfg), RouteName: "model_selection." + normalizedBackendRole}, backend, cfg, true, nil
			}
		}
	}
	if matchedConfig {
		return RouteSelection{}, zero, config.AgentBackend{}, false, fmt.Errorf("%w: stage %q requires backend %q which is unavailable on this runner", ErrMissingAgentBackend, normalizeRole(requestedRole), target)
	}
	return RouteSelection{}, zero, config.AgentBackend{}, false, fmt.Errorf("%w: stage %q requires backend %q which is not configured in detent.yaml", ErrMissingAgentBackend, normalizeRole(requestedRole), target)
}

func BackendForSelection[B any](set BackendSet[B], selection RouteSelection) (RouteSelection, B, config.AgentBackend, error) {
	var zero B
	backend, ok := set.Backends[selection.BackendID]
	if !ok {
		return RouteSelection{}, zero, config.AgentBackend{}, fmt.Errorf("%w: %s", ErrMissingAgentBackend, selection.BackendID)
	}
	backendConfig, ok := set.BackendConfigs[selection.BackendID]
	if !ok {
		return RouteSelection{}, zero, config.AgentBackend{}, fmt.Errorf("agent backend config not found: %s", selection.BackendID)
	}
	return selection, backend, backendConfig, nil
}

func HasResumeIdentity(resume bool, state store.AgentResumeState) bool {
	return resume && !resumeStateEmpty(state) && !state.RuntimeIdentity.IsZero()
}

func resumeStateEmpty(state store.AgentResumeState) bool {
	return strings.TrimSpace(state.ProviderThreadID) == "" && strings.TrimSpace(state.ProviderSessionID) == ""
}

func SelectRequestBackend[B any](set BackendSet[B], req SelectionRequest, ctx selector.Context, role string) (RouteSelection, B, config.AgentBackend, error) {
	if !HasResumeIdentity(req.Resume, req.ResumeState) {
		return SelectBackendForRole(set, req.Issue, ctx, role)
	}
	identity := req.ResumeState.RuntimeIdentity
	normalizedRole := normalizeRole(role)
	effectiveRole := effectiveRunRole(set.Router, set.ModelSelection, role)
	explicitModelAllowed := hasExplicitStageModelWithAllowedBackends(set.ModelSelection, role)
	if (!explicitModelAllowed || normalizedRole == effectiveRole) && hasExplicitStageBackend(set.ModelSelection, effectiveRole) {
		if _, _, _, _, stageErr := stageBackendSelection(set, role, effectiveRole); stageErr != nil {
			var zero B
			return RouteSelection{}, zero, config.AgentBackend{}, stageErr
		}
		target := strings.TrimSpace(*set.ModelSelection.Stages[normalizeRole(effectiveRole)].Backend)
		targetIsKind := config.ValidModelSelectionBackend(target)
		matches := identity.BackendID == target
		if targetIsKind {
			matches = strings.EqualFold(strings.TrimSpace(identity.BackendKind), target)
		}
		if !matches {
			var zero B
			return RouteSelection{}, zero, config.AgentBackend{}, fmt.Errorf("%w: resumed session backend %q (%s) does not match stage %q required backend %q; start a fresh attempt", ErrMissingAgentBackend, identity.BackendID, identity.BackendKind, normalizedRole, target)
		}
	}
	backend, ok := set.Backends[identity.BackendID]
	backendConfig := set.BackendConfigs[identity.BackendID]
	if explicitModelAllowed && normalizedRole != effectiveRole && !set.ModelSelection.AppliesToStageBackendKind(normalizedRole, identity.BackendKind) {
		if _, _, _, _, stageErr := stageAllowedBackendSelection(set, role, config.AgentBackend{Kind: identity.BackendKind}); stageErr != nil {
			var zero B
			return RouteSelection{}, zero, config.AgentBackend{}, stageErr
		}
		var zero B
		return RouteSelection{}, zero, config.AgentBackend{}, fmt.Errorf("%w: resumed session backend %q (%s) is not allowed for stage %q (requires %q); start a fresh attempt", ErrMissingAgentBackend, identity.BackendID, identity.BackendKind, normalizedRole, set.ModelSelection.StageAllowedBackends(normalizedRole))
	}
	if !ok || backendConfig.Kind != identity.BackendKind {
		var zero B
		return RouteSelection{}, zero, config.AgentBackend{}, errors.New("resumed agent backend is no longer configured; restore the established backend or start a fresh attempt")
	}
	model := EffectiveModel("", identity.RequestedModel.Value, identity.ResolvedModel.Value)
	return RouteSelection{BackendID: identity.BackendID, Model: model, RouteName: identity.Route}, backend, backendConfig, nil
}

func ConfiguredRuntimeIdentity(selection RouteSelection, backend config.AgentBackend, role string, requestedModel string, observedAt time.Time) agentidentity.Identity {
	modelProvider, serviceTier, effort := AgentTurnIdentityOptions(backend)
	provider := EffectiveModel(backend.Provider, modelProvider)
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

func VerifyStageExecutionIdentity(role, expectedBackendID, expectedBackendKind, expectedModel string, observed agentidentity.Identity, requireObserved bool) error {
	observed = observed.Normalize()
	expectedBackendID = strings.TrimSpace(expectedBackendID)
	expectedBackendKind = strings.TrimSpace(expectedBackendKind)
	expectedModel = strings.TrimSpace(expectedModel)
	if expectedBackendID != "" {
		if requireObserved && observed.BackendID == "" {
			return fmt.Errorf("stage %q did not report an execution backend for configured backend %q", role, expectedBackendID)
		}
		if observed.BackendID != "" && observed.BackendID != expectedBackendID {
			return fmt.Errorf("stage %q executed on backend %q instead of configured backend %q", role, observed.BackendID, expectedBackendID)
		}
	}
	if expectedBackendKind != "" {
		if requireObserved && observed.BackendKind == "" {
			return fmt.Errorf("stage %q did not report an execution backend kind for configured backend kind %q", role, expectedBackendKind)
		}
		if observed.BackendKind != "" && !strings.EqualFold(observed.BackendKind, expectedBackendKind) {
			return fmt.Errorf("stage %q executed on backend kind %q instead of configured backend kind %q", role, observed.BackendKind, expectedBackendKind)
		}
	}
	if expectedModel != "" {
		if requireObserved && observed.ResolvedModel.Value == "" {
			return fmt.Errorf("stage %q did not report a resolved model for configured model %q", role, expectedModel)
		}
		if observed.ResolvedModel.Value != "" && observed.ResolvedModel.Value != expectedModel {
			return fmt.Errorf("stage %q executed on model %q instead of configured model %q", role, observed.ResolvedModel.Value, expectedModel)
		}
		if requireObserved && observed.ResolvedModel.Provenance != agentidentity.ProvenanceRuntime {
			return fmt.Errorf("stage %q did not report a runtime-observed resolved model for configured model %q (provenance %q)", role, expectedModel, observed.ResolvedModel.Provenance)
		}
	}
	if requireObserved && observed.RequestedModel.Value != "" {
		if observed.ResolvedModel.Value == "" {
			return fmt.Errorf("stage %q did not report a resolved model for requested model %q", role, observed.RequestedModel.Value)
		}
		if observed.ResolvedModel.Provenance != agentidentity.ProvenanceRuntime {
			return fmt.Errorf("stage %q did not report a runtime-observed resolved model for requested model %q (provenance %q)", role, observed.RequestedModel.Value, observed.ResolvedModel.Provenance)
		}
	}
	if observed.RequestedDiffers() {
		return fmt.Errorf("stage %q executed on model %q instead of requested model %q", role, observed.ResolvedModel.Value, observed.RequestedModel.Value)
	}
	return nil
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
