package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/agentoverride"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type attemptAgentSelectionKey struct{}

type attemptAgentSelection struct {
	execution    Execution
	role         string
	selection    agentSelection
	identity     *tracker.NativeExecutionIdentity
	requestModel string
}

func attemptSelectionFromContext(ctx context.Context) *attemptAgentSelection {
	if current, ok := ctx.Value(attemptAgentSelectionKey{}).(*attemptAgentSelection); ok {
		return current
	}
	return nil
}

func nativeAttemptIdentity(ctx context.Context, execution Execution, role, backendID string, backend AgentBackend, request *AgentTurnRequest) tracker.NativeExecutionIdentity {
	identity := tracker.NativeExecutionIdentity{
		Role:            role,
		Backend:         backendID,
		Model:           providerCapacityModel(backend, executionProviderModels(execution, backendID), request.Model),
		ReasoningEffort: request.ReasoningEffort,
	}
	current := attemptSelectionFromContext(ctx)
	if current == nil || execution == nil || current.execution != execution {
		return identity
	}
	if current.identity == nil {
		current.identity = &identity
		current.requestModel = request.Model
	} else {
		identity = *current.identity
		request.Model = current.requestModel
		request.ReasoningEffort = identity.ReasoningEffort
	}
	return identity
}

type agentSelection struct {
	resolvedAgentOverride
	Selection    agentidentity.Selection
	CatalogError string
	Err          error
}

type IssueConfigurationError struct {
	Field  string
	Reason string
}

func (e *IssueConfigurationError) Error() string {
	return fmt.Sprintf("agent override rejected: %s: %s", e.Field, e.Reason)
}

func hasResumeIdentity(req RunRequest) bool {
	return req.RetryMode == RetryModeResume && !agentResumeStateEmpty(req.ResumeState) && !req.ResumeState.RuntimeIdentity.IsZero()
}

func (r agentRuntime) selectRequestBackend(req RunRequest, ctx selector.Context, role string) (RouteSelection, AgentBackend, config.AgentBackend, error) {
	if !hasResumeIdentity(req) {
		return r.selectBackendForRole(req.Issue, ctx, role)
	}
	identity := req.ResumeState.RuntimeIdentity
	backend, ok := r.backends[identity.BackendID]
	backendConfig := r.backendConfigs[identity.BackendID]
	if !ok || backendConfig.Kind != identity.BackendKind {
		return RouteSelection{}, nil, config.AgentBackend{}, errors.New("resumed agent backend is no longer configured; restore the established backend or start a fresh attempt")
	}
	model := effectiveModel("", identity.RequestedModel.Value, identity.ResolvedModel.Value)
	return RouteSelection{BackendID: identity.BackendID, Model: model, RouteName: identity.Route}, backend, backendConfig, nil
}

func resolveRequestAgentSelection(ctx context.Context, req RunRequest, process AgentProcessRequest, baseModel, role string, cfg config.Config, backendConfig config.AgentBackend, backend AgentBackend) agentSelection {
	current := attemptSelectionFromContext(ctx)
	if current != nil && req.Execution != nil && current.execution == req.Execution && current.role == role {
		return current.selection
	}
	selected := resolveAttemptAgentSelection(ctx, req, process, baseModel, role, cfg, backendConfig, backend)
	if current != nil && req.Execution != nil && selected.Err == nil {
		if selected.Effort == "" {
			_, _, selected.Effort = agentTurnIdentityOptions(backendConfig)
		}
		*current = attemptAgentSelection{execution: req.Execution, role: role, selection: selected}
	}
	return selected
}

func resolveAttemptAgentSelection(ctx context.Context, req RunRequest, process AgentProcessRequest, baseModel, role string, cfg config.Config, backendConfig config.AgentBackend, backend AgentBackend) agentSelection {
	backend = capacitySelectionBackend(req, role, backend)
	if hasResumeIdentity(req) {
		identity := req.ResumeState.RuntimeIdentity
		model := effectiveModel("", identity.RequestedModel.Value, identity.ResolvedModel.Value)
		if req.Execution != nil {
			result := resolveAgentSelection(ctx, req.Issue, process, model, role, cfg, backendConfig, backend)
			projectEffort, _ := cfg.Agent.Effort.Resolve(role)
			_, _, backendEffort := agentTurnIdentityOptions(backendConfig)
			if result.Effort == "" && result.Model == model && projectEffort == "" && backendEffort == "" && len(result.Rejections) == 0 && result.Err == nil {
				result.Effort = identity.ReasoningEffort.Value
			}
			return result
		}
		result := agentSelection{resolvedAgentOverride: resolvedAgentOverride{Model: model, Effort: identity.ReasoningEffort.Value}, Selection: identity.Selection}
		policy := cfg.EffectiveModelSelection()
		if !modelSelectionAppliesToBackend(policy, role, backendConfig.Kind) {
			return result
		}
		override, rejections, err := selectionIssueOverride(req.Issue, role)
		result.Rejections = rejections
		if err != nil {
			return result.rejectIssue("block", "", err.Error())
		}
		effort, field := override.EffortForRole(role)
		roleEffort := effort != ""
		if effort == "" {
			effort, field = override.Effort, "effort"
		}
		if effort != "" && selectionEffortRank(effort) < selectionEffortRank(result.Effort) {
			result.Effort = effort
			result.Selection.EffortSource = "issue." + field
		}
		explicitModel, _ := override.ModelForRole(role)
		complexityEffort := effort
		if complexityEffort == "" {
			complexityEffort = result.Effort
		}
		level, _ := selectionComplexity(policy, req.Issue, role, complexityEffort, roleEffort, explicitModel == "")
		result = boundSelectionEffort(result, policy, level, role)
		if result.Effort == identity.ReasoningEffort.Value {
			return result
		}
		provider, ok := backend.(AgentModelCatalogProvider)
		if !ok {
			return result.reject("effort", result.Effort, "changed resume effort requires a backend model catalog")
		}
		models, err := provider.ListModels(ctx, process)
		if err != nil {
			result.Err = fmt.Errorf("changed resume effort validation: model catalog unavailable: %w", err)
			return result
		}
		selected, ok := findAgentModel(models, model)
		if !ok {
			return result.reject("model", model, "resumed model is unavailable while validating changed effort")
		}
		if effort, ok := supportedAgentEffort(selected, result.Effort); ok {
			result.Effort = effort
		} else {
			return result.reject("effort", result.Effort, "changed resume effort is unsupported by the resumed model")
		}
		return result
	}
	return resolveAgentSelection(ctx, req.Issue, process, baseModel, role, cfg, backendConfig, backend)
}

func modelSelectionAppliesToBackend(policy config.ModelSelection, role string, backendKind string) bool {
	if !policy.Active() {
		return false
	}
	if stage, ok := policy.Stages[normalizeRole(role)]; ok && stage.Backend != nil && strings.TrimSpace(*stage.Backend) != "" {
		return true
	}
	return policy.BackendKinds != nil && slices.Contains(*policy.BackendKinds, backendKind)
}

func resolveAgentSelection(ctx context.Context, issue connector.Issue, process AgentProcessRequest, baseModel, role string, cfg config.Config, backendConfig config.AgentBackend, backend AgentBackend) agentSelection {
	policy := cfg.EffectiveModelSelection()
	projectEffort, field := cfg.Agent.Effort.Resolve(role)
	if !modelSelectionAppliesToBackend(policy, role, backendConfig.Kind) {
		resolved, err := resolveAgentOverride(ctx, issue, process, baseModel, role, agentEffortCandidate{Field: field, Effort: projectEffort}, backend)
		return agentSelection{resolvedAgentOverride: resolved, Err: err}
	}
	override, rejections, err := selectionIssueOverride(issue, role)
	if err != nil {
		return (agentSelection{}).rejectIssue("block", "", err.Error())
	}
	result := configuredOverrideSelection(issue, baseModel, role, cfg, backendConfig, override)
	result.Rejections = rejections
	explicitModel, _ := override.ModelForRole(role)
	automaticModel := strings.TrimSpace(baseModel) == "" && explicitModel == ""
	provider, ok := backend.(AgentModelCatalogProvider)
	if !ok {
		return result
	}
	models, err := provider.ListModels(ctx, process)
	if err != nil {
		catalogErr := fmt.Errorf("automatic model selection: model catalog unavailable: %w", err)
		result.CatalogError = CatalogErrorDiagnostic(err)
		if !automaticModel || policy.Unavailable == nil || *policy.Unavailable != "fallback" || !normalModelFallbackConfigured(policy) {
			result.Err = catalogErr
			return result
		}
		result.Model = policy.Model("normal")
		result.Selection.ModelSource = selectionSource(policy, "normal_model", "")
		result.Selection.FallbackReason = "automatic model selection: model catalog unavailable: " + result.CatalogError
		return result
	}
	for {
		result = configuredOverrideSelection(issue, baseModel, role, cfg, backendConfig, override)
		result.Rejections = rejections
		explicitModel, modelField := override.ModelForRole(role)
		explicitEffort, effortField := override.EffortForRole(role)
		if explicitEffort == "" {
			explicitEffort, effortField = override.Effort, "effort"
		}
		model, available := availableSelectionModel(models, result.Model)
		if !available && explicitModel != "" {
			accepted := make([]string, 0, len(models))
			for _, candidate := range models {
				if strings.TrimSpace(candidate.Upgrade) == "" {
					accepted = append(accepted, canonicalAgentModel(candidate, ""))
				}
			}
			rejections = append(rejections, AgentOverrideRejection{Field: modelField, Value: explicitModel, Reason: fmt.Sprintf("model %q is unavailable or retired; available models: %s", explicitModel, strings.Join(accepted, ", "))})
			override = clearAgentOverrideField(override, modelField)
			continue
		}
		if !available && strings.TrimSpace(baseModel) != "" {
			result.Err = fmt.Errorf("configured model %q is unavailable or retired in the selected backend catalog", result.Model)
			return result
		}
		if !available && policy.Unavailable != nil && *policy.Unavailable == "fallback" && policy.FallbackOrder != nil {
			for _, candidate := range *policy.FallbackOrder {
				if fallback, ok := availableSelectionModel(models, policy.Model(candidate)); ok {
					model, available = fallback, true
					result.Selection.FallbackReason = "automatic model unavailable or retired"
					break
				}
			}
		}
		if !available {
			result.Err = errors.New("automatic model selection: no configured model is available; update agents.model_selection models or fallback_order after checking the backend catalog")
			return result
		}
		result.Model = canonicalAgentModel(model, result.Model)
		if effort, ok := supportedAgentEffort(model, result.Effort); ok {
			result.Effort = effort
			return result
		}
		if explicitEffort == "" {
			result.Err = fmt.Errorf("automatic model selection: effort default %q is unsupported by model %q; configure a supported effort", result.Effort, result.Model)
			return result
		}
		rejections = append(rejections, AgentOverrideRejection{Field: effortField, Value: explicitEffort, Reason: unsupportedAgentEffortReason(model, explicitEffort)})
		override = clearAgentOverrideField(override, effortField)
	}
}

// configuredAutomaticSelection chooses requested model and effort without launching a
// backend. Availability and effort support are validated in the attempt workspace.
func configuredAutomaticSelection(issue connector.Issue, baseModel, role string, cfg config.Config, backendConfig config.AgentBackend) agentSelection {
	override, rejections, err := selectionIssueOverride(issue, role)
	if err != nil {
		return (agentSelection{}).rejectIssue("block", "", err.Error())
	}
	result := configuredOverrideSelection(issue, baseModel, role, cfg, backendConfig, override)
	result.Rejections = rejections
	return result
}

func configuredOverrideSelection(issue connector.Issue, baseModel, role string, cfg config.Config, backendConfig config.AgentBackend, override agentoverride.Override) agentSelection {
	policy := cfg.EffectiveModelSelection()
	projectEffort, field := cfg.Agent.Effort.Resolve(role)
	result := agentSelection{Selection: agentidentity.Selection{Policy: "automatic", PolicySource: policy.Sources["enabled"]}}
	if policy.Preset != nil && *policy.Preset != "" {
		result.Selection.Policy = *policy.Preset
	}
	explicitModel, modelField := override.ModelForRole(role)
	explicitEffort, effortField := override.EffortForRole(role)
	roleEffort := explicitEffort != ""
	if explicitEffort == "" {
		explicitEffort, effortField = override.Effort, "effort"
	}
	level, reason := selectionComplexity(policy, issue, role, explicitEffort, roleEffort, explicitModel == "")
	defaults := policy.Levels[level]
	stage := policy.Stages[role]
	result.Model = strings.TrimSpace(baseModel)
	result.Selection.Reason = reason
	result.Selection.Level = level
	result.Selection.ModelSource = "route"
	if explicitModel != "" {
		result.Model = explicitModel
		result.Selection.ModelSource = "issue." + modelField
	}
	automaticModel := result.Model == ""
	if automaticModel {
		model := defaults.Model
		result.Selection.ModelSource = "levels." + level + ".model"
		if stage.Model != nil && *stage.Model != "" {
			model = stage.Model
			result.Selection.ModelSource = "stages." + role + ".model"
		}
		result.Model = policy.Model(selectionValue(model))
		result.Selection.ModelSource = selectionSource(policy, result.Selection.ModelSource, selectionValue(model))
	}
	result.Effort = explicitEffort
	result.Selection.EffortSource = "issue." + effortField
	if result.Effort == "" {
		result.Effort = projectEffort
		result.Selection.EffortSource = field
	}
	if result.Effort == "" {
		_, _, result.Effort = agentTurnIdentityOptions(backendConfig)
		result.Selection.EffortSource = "backend"
	}
	if result.Effort == "" {
		result.Effort = selectionValue(defaults.Effort)
		result.Selection.EffortSource = selectionSource(policy, "levels."+level+".effort", "")
		if stage.Effort != nil && *stage.Effort != "" {
			result.Effort = *stage.Effort
			result.Selection.EffortSource = selectionSource(policy, "stages."+role+".effort", "")
		}
	}
	result = boundSelectionEffort(result, policy, level, role)
	result.Selection.RequestedModel = result.Model
	return result
}

func normalModelFallbackConfigured(policy config.ModelSelection) bool {
	if policy.FallbackOrder == nil {
		return false
	}
	normal := policy.Model("normal")
	return slices.ContainsFunc(*policy.FallbackOrder, func(candidate string) bool {
		return policy.Model(candidate) == normal
	})
}

// CatalogErrorDiagnostic returns a bounded operator-facing catalog error that
// omits backend response bodies when the backend exposes a separate message.
func CatalogErrorDiagnostic(err error) string {
	const maxDiagnosticBytes = 512
	parts := catalogErrorDiagnosticParts(err)
	message := strings.Join(parts, "; ")
	if len(message) <= maxDiagnosticBytes || len(parts) < 2 {
		return boundCatalogErrorDiagnostic(message, maxDiagnosticBytes)
	}

	separatorBytes := 2 * (len(parts) - 1)
	if separatorBytes >= maxDiagnosticBytes {
		return boundCatalogErrorDiagnostic(message, maxDiagnosticBytes)
	}
	partBudget := (maxDiagnosticBytes - separatorBytes) / len(parts)
	remainder := (maxDiagnosticBytes - separatorBytes) % len(parts)
	for index := range parts {
		budget := partBudget
		if index < remainder {
			budget++
		}
		parts[index] = boundCatalogErrorDiagnostic(parts[index], budget)
	}
	return strings.Join(parts, "; ")
}

func catalogErrorDiagnosticParts(err error) []string {
	type joinedError interface {
		Unwrap() []error
	}
	if joined, ok := err.(joinedError); ok {
		parts := make([]string, 0, len(joined.Unwrap()))
		for _, cause := range joined.Unwrap() {
			parts = append(parts, catalogErrorDiagnosticParts(cause)...)
		}
		if len(parts) > 0 {
			return parts
		}
	}

	type backendErrorMessage interface {
		BackendErrorMessage() string
	}
	var backendErr backendErrorMessage
	message := ""
	if errors.As(err, &backendErr) {
		message = backendErr.BackendErrorMessage()
		if strings.TrimSpace(message) == "" {
			message = "backend returned a model catalog error without diagnostic detail"
		}
	} else if err != nil {
		message = err.Error()
	}
	return []string{strings.Join(strings.Fields(message), " ")}
}

func boundCatalogErrorDiagnostic(message string, maxBytes int) string {
	if len(message) <= maxBytes {
		return message
	}
	if maxBytes <= 3 {
		return strings.Repeat(".", maxBytes)
	}
	end := maxBytes - 3
	for end > 0 && !utf8.RuneStart(message[end]) {
		end--
	}
	return message[:end] + "..."
}

func (s agentSelection) reject(field, value, reason string) agentSelection {
	s.Rejections = append(s.Rejections, AgentOverrideRejection{Field: field, Value: value, Reason: reason})
	s.Err = fmt.Errorf("agent override rejected: %s: %s", field, reason)
	return s
}

func (s agentSelection) rejectIssue(field, value, reason string) agentSelection {
	s = s.reject(field, value, reason)
	s.Err = &IssueConfigurationError{Field: field, Reason: reason}
	return s
}

func boundSelectionEffort(result agentSelection, policy config.ModelSelection, level, role string) agentSelection {
	result.Selection.EffortClampedFrom = ""
	limit := selectionValue(policy.Levels[level].Effort)
	if stage := policy.Stages[role]; selectionValue(stage.Effort) != "" {
		limit = selectionValue(stage.Effort)
	}
	if selectionEffortRank(limit) < 0 || selectionEffortRank(result.Effort) <= selectionEffortRank(limit) {
		return result
	}
	result.Selection.EffortClampedFrom = result.Effort
	result.Effort = limit
	return result
}

func selectionEffortRank(effort string) int {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort == "ultracode" {
		effort = "max"
	}
	return slices.Index([]string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}, effort)
}

func selectionValue(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func availableSelectionModel(models []AgentModel, name string) (AgentModel, bool) {
	if strings.TrimSpace(name) == "" {
		return AgentModel{}, false
	}
	model, found := findAgentModel(models, name)
	return model, found && strings.TrimSpace(model.Upgrade) == ""
}

func selectionSource(policy config.ModelSelection, field, model string) string {
	if model == "normal" || model == "complex" {
		field = model + "_model"
	}
	return policy.Sources[field] + ":" + field
}

func selectionComplexity(policy config.ModelSelection, issue connector.Issue, role, effort string, roleEffort, modelOmitted bool) (string, string) {
	level := selectionValue(policy.DefaultLevel)
	stage := policy.Stages[role]
	if stage.Level != nil && *stage.Level != "" {
		return *stage.Level, "stage_complexity"
	}
	if policy.Rules != nil {
		for _, rule := range *policy.Rules {
			if rule.Disabled {
				continue
			}
			if len(rule.Roles) > 0 {
				if !slices.Contains(rule.Roles, role) {
					continue
				}
			} else if stage.IssueComplexity == nil || !*stage.IssueComplexity {
				if !roleEffort || len(rule.Efforts) == 0 {
					continue
				}
			}
			if len(rule.Efforts) > 0 && (!modelOmitted || !slices.Contains(rule.Efforts, strings.ToLower(effort))) {
				continue
			}
			if !selector.Match(issue, rule.Selector, selector.Context{}) {
				continue
			}
			return rule.Level, "rule:" + rule.Name
		}
	}
	return level, "default_complexity"
}

// Unknown effort words cannot influence policy selection, including catalog-outage
// fallback and resumed attempts. Model-specific support is checked with the catalog.
func selectionIssueOverride(issue connector.Issue, role string) (agentoverride.Override, []AgentOverrideRejection, error) {
	override, _, err := agentoverride.FromIssueBody(issue.Description)
	if err != nil {
		return override, nil, err
	}
	var rejections []AgentOverrideRejection
	for {
		effort, field := override.EffortForRole(role)
		if effort == "" {
			effort, field = override.Effort, "effort"
		}
		if effort == "" || selectionEffortRank(effort) >= 0 {
			return override, rejections, nil
		}
		rejections = append(rejections, AgentOverrideRejection{Field: field, Value: effort, Reason: fmt.Sprintf("effort %q is not one of low, medium, high, xhigh, max", effort)})
		override = clearAgentOverrideField(override, field)
	}
}
