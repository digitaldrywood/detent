package agentselect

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
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type attemptAgentSelectionKey struct{}

type attemptAgentSelection struct {
	execution    any
	role         string
	selection    Selection
	identity     *tracker.NativeExecutionIdentity
	requestModel string
}

func WithAttemptSelection(ctx context.Context) context.Context {
	return WithAttemptSelectionFor(ctx, nil, "")
}

func WithAttemptSelectionFor(ctx context.Context, execution any, role string) context.Context {
	return context.WithValue(ctx, attemptAgentSelectionKey{}, &attemptAgentSelection{execution: execution, role: role})
}

func attemptSelectionFromContext(ctx context.Context) *attemptAgentSelection {
	if current, ok := ctx.Value(attemptAgentSelectionKey{}).(*attemptAgentSelection); ok {
		return current
	}
	return nil
}

func ProviderCapacityModel(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return "provider_default"
	}
	return model
}

func NativeAttemptIdentity(ctx context.Context, execution any, role, backendID string, model, reasoningEffort *string) tracker.NativeExecutionIdentity {
	identity := tracker.NativeExecutionIdentity{
		Role:            role,
		Backend:         backendID,
		Model:           ProviderCapacityModel(*model),
		ReasoningEffort: *reasoningEffort,
	}
	current := attemptSelectionFromContext(ctx)
	if current == nil || execution == nil || current.execution != execution {
		return identity
	}
	if current.identity == nil {
		current.identity = &identity
		current.requestModel = *model
	} else {
		identity = *current.identity
		*model = current.requestModel
		*reasoningEffort = identity.ReasoningEffort
	}
	return identity
}

type Selection struct {
	ResolvedOverride
	Selection    agentidentity.Selection
	CatalogError string
	Err          error
}

type SelectionRequest struct {
	Issue       connector.Issue
	Execution   any
	Resume      bool
	ResumeState store.AgentResumeState
}

type IssueConfigurationError struct {
	Field  string
	Reason string
}

func (e *IssueConfigurationError) Error() string {
	return fmt.Sprintf("agent override rejected: %s: %s", e.Field, e.Reason)
}

type ResolveRequest[P any] struct {
	SelectionRequest
	Process       P
	BaseModel     string
	Role          string
	Config        config.Config
	BackendConfig config.AgentBackend
	Backend       any
	CacheAttempt  bool
}

type ConfiguredRequest struct {
	Issue         connector.Issue
	BaseModel     string
	Role          string
	Config        config.Config
	BackendConfig config.AgentBackend
	Override      *agentoverride.Override
}

func Resolve[P any](ctx context.Context, req ResolveRequest[P]) Selection {
	current := attemptSelectionFromContext(ctx)
	if req.CacheAttempt && current != nil && req.Execution != nil && current.execution == req.Execution && current.role == req.Role {
		return current.selection
	}
	req.Backend = capacitySelectionBackend[P](req.Execution, req.Role, req.Backend)
	var selected Selection
	if HasResumeIdentity(req.Resume, req.ResumeState) {
		selected = resolveResumeSelection(ctx, req)
	} else {
		selected = resolveFreshSelection(ctx, req)
	}
	if req.CacheAttempt && current != nil && req.Execution != nil && selected.Err == nil {
		if selected.Effort == "" {
			_, _, selected.Effort = AgentTurnIdentityOptions(req.BackendConfig)
		}
		*current = attemptAgentSelection{execution: req.Execution, role: req.Role, selection: selected}
	}
	return selected
}

func resolveResumeSelection[P any](ctx context.Context, req ResolveRequest[P]) Selection {
	identity := req.ResumeState.RuntimeIdentity
	model := EffectiveModel("", identity.RequestedModel.Value, identity.ResolvedModel.Value)
	if req.Execution != nil {
		req.BaseModel = model
		result := resolveFreshSelection(ctx, req)
		projectEffort, _ := req.Config.Agent.Effort.Resolve(req.Role)
		_, _, backendEffort := AgentTurnIdentityOptions(req.BackendConfig)
		if result.Effort == "" && result.Model == model && projectEffort == "" && backendEffort == "" && len(result.Rejections) == 0 && result.Err == nil {
			result.Effort = identity.ReasoningEffort.Value
		}
		return result
	}
	result := Selection{ResolvedOverride: ResolvedOverride{Model: model, Effort: identity.ReasoningEffort.Value}, Selection: identity.Selection}
	policy := req.Config.EffectiveModelSelection()
	if !ModelSelectionAppliesToBackend(policy, req.Role, req.BackendConfig.Kind) {
		return result
	}
	override, rejections, err := SelectionIssueOverride(req.Issue, req.Role)
	result.Rejections = rejections
	if err != nil {
		return result.rejectIssue("block", "", err.Error())
	}
	effort, field := override.EffortForRole(req.Role)
	if effort == "" {
		effort, field = override.Effort, "effort"
	}
	if effort != "" && selectionEffortRank(effort) < selectionEffortRank(result.Effort) {
		result.Effort = effort
		result.Selection.EffortSource = "issue." + field
	}
	result = boundSelectionEffort(result, policy, req.Role)
	if result.Effort == identity.ReasoningEffort.Value {
		return result
	}
	provider, ok := req.Backend.(ModelCatalogProvider[P])
	if !ok {
		return result.reject("effort", result.Effort, "changed resume effort requires a backend model catalog")
	}
	models, err := provider.ListModels(ctx, req.Process)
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

type providerCapacityExecution interface {
	ProviderCapacity() *providercapacity.Reservation
}

func capacitySelectionBackend[P any](execution any, role string, backend any) any {
	owner, ok := execution.(providerCapacityExecution)
	if !ok {
		return backend
	}
	reservation := owner.ProviderCapacity()
	if reservation == nil || reservation.Role != role {
		return backend
	}
	provider, ok := backend.(ModelCatalogProvider[P])
	if !ok {
		return backend
	}
	catalog := &capacityModelCatalog[P]{provider: provider, models: reservation.Report.Models}
	if defaults, ok := backend.(DefaultModelProvider[P]); ok {
		return &capacityDefaultModelCatalog[P]{capacityModelCatalog: catalog, DefaultModelProvider: defaults}
	}
	return catalog
}

type capacityModelCatalog[P any] struct {
	provider ModelCatalogProvider[P]
	models   []string
}

func (c *capacityModelCatalog[P]) ListModels(ctx context.Context, process P) ([]AgentModel, error) {
	models, err := c.provider.ListModels(ctx, process)
	if err != nil {
		return nil, err
	}
	available := make([]AgentModel, 0, len(models))
	for _, model := range models {
		if slices.Contains(c.models, CanonicalAgentModel(model, model.ID)) {
			available = append(available, model)
		}
	}
	return available, nil
}

type capacityDefaultModelCatalog[P any] struct {
	*capacityModelCatalog[P]
	DefaultModelProvider[P]
}

func ModelSelectionAppliesToBackend(policy config.ModelSelection, role string, backendKind string) bool {
	if !policy.Active() {
		return false
	}
	stageName := normalizeRole(role)
	stage, ok := policy.Stages[stageName]
	if !ok {
		return false
	}
	if stageBackend := selectionValue(stage.Backend); stageBackend != "" {
		if config.ValidModelSelectionBackend(stageBackend) {
			return strings.EqualFold(stageBackend, strings.TrimSpace(backendKind))
		}
		return true
	}
	if selectionValue(stage.Model) == "" && selectionValue(stage.Effort) == "" {
		return false
	}
	return policy.AppliesToStageBackendKind(stageName, backendKind)
}

func resolveFreshSelection[P any](ctx context.Context, req ResolveRequest[P]) Selection {
	policy := req.Config.EffectiveModelSelection()
	projectEffort, field := req.Config.Agent.Effort.Resolve(req.Role)
	if !ModelSelectionAppliesToBackend(policy, req.Role, req.BackendConfig.Kind) {
		resolved, err := resolveAgentOverride(ctx, req.Issue, req.Process, req.BaseModel, req.Role, effortCandidate{Field: field, Effort: projectEffort}, req.Backend)
		return Selection{ResolvedOverride: resolved, Err: err}
	}
	override, rejections, err := SelectionIssueOverride(req.Issue, req.Role)
	if err != nil {
		return (Selection{}).rejectIssue("block", "", err.Error())
	}
	cfgReq := ConfiguredRequest{Issue: req.Issue, BaseModel: req.BaseModel, Role: req.Role, Config: req.Config, BackendConfig: req.BackendConfig, Override: &override}
	result := ConfiguredSelection(cfgReq)
	result.Rejections = rejections
	provider, ok := req.Backend.(ModelCatalogProvider[P])
	if !ok {
		for {
			explicitModel, modelField := override.ModelForRole(req.Role)
			if explicitModel == "" {
				break
			}
			rejections = append(rejections, AgentOverrideRejection{
				Field:  modelField,
				Value:  explicitModel,
				Reason: "selected backend does not advertise a model catalog",
			})
			override = ClearAgentOverrideField(override, modelField)
		}
		result = ConfiguredSelection(cfgReq)
		result.Rejections = rejections
		return result
	}
	models, err := provider.ListModels(ctx, req.Process)
	if err != nil {
		result.CatalogError = CatalogErrorDiagnostic(err)
		result.Err = fmt.Errorf("automatic model selection: model catalog unavailable: %w", err)
		return result
	}
	for {
		result = ConfiguredSelection(cfgReq)
		result.Rejections = rejections
		explicitModel, modelField := override.ModelForRole(req.Role)
		explicitEffort, effortField := override.EffortForRole(req.Role)
		if explicitEffort == "" {
			explicitEffort, effortField = override.Effort, "effort"
		}
		if strings.TrimSpace(result.Model) == "" {
			return result
		}
		model, available := AvailableSelectionModel(models, result.Model)
		if !available && explicitModel != "" {
			accepted := make([]string, 0, len(models))
			for _, candidate := range models {
				if strings.TrimSpace(candidate.Upgrade) == "" {
					accepted = append(accepted, CanonicalAgentModel(candidate, ""))
				}
			}
			rejections = append(rejections, AgentOverrideRejection{Field: modelField, Value: explicitModel, Reason: fmt.Sprintf("model %q is unavailable or retired; available models: %s", explicitModel, strings.Join(accepted, ", "))})
			override = ClearAgentOverrideField(override, modelField)
			continue
		}
		if !available && strings.TrimSpace(req.BaseModel) != "" {
			result.Err = fmt.Errorf("configured model %q is unavailable or retired in the selected backend catalog", result.Model)
			return result
		}
		if !available {
			result.Err = fmt.Errorf("automatic model selection: model %q is unavailable or retired in the selected backend catalog", result.Model)
			return result
		}
		result.Model = CanonicalAgentModel(model, result.Model)
		if effort, ok := supportedAgentEffort(model, result.Effort); ok {
			result.Effort = effort
			return result
		}
		if explicitEffort == "" {
			result.Err = fmt.Errorf("automatic model selection: effort default %q is unsupported by model %q; configure a supported effort", result.Effort, result.Model)
			return result
		}
		rejections = append(rejections, AgentOverrideRejection{Field: effortField, Value: explicitEffort, Reason: unsupportedAgentEffortReason(model, explicitEffort)})
		override = ClearAgentOverrideField(override, effortField)
	}
}

func PreviewSelection(req ConfiguredRequest) Selection {
	policy := req.Config.EffectiveModelSelection()
	if ModelSelectionAppliesToBackend(policy, req.Role, req.BackendConfig.Kind) {
		return ConfiguredSelection(req)
	}
	override, _, err := agentoverride.FromIssueBody(req.Issue.Description)
	if err != nil {
		override = agentoverride.Override{}
	}
	model, _ := override.ModelForRole(req.Role)
	effort, field := req.Config.Agent.Effort.Resolve(req.Role)
	efforts := effortCandidates(override, req.Role, effortCandidate{Field: field, Effort: effort})
	selected := Selection{ResolvedOverride: ResolvedOverride{Model: EffectiveModel(model, req.BaseModel)}}
	if len(efforts) > 0 {
		selected.Effort = efforts[0].Effort
	}
	return selected
}

func ConfiguredSelection(req ConfiguredRequest) Selection {
	var override agentoverride.Override
	var rejections []AgentOverrideRejection
	if req.Override != nil {
		override = *req.Override
	} else {
		var err error
		if override, rejections, err = SelectionIssueOverride(req.Issue, req.Role); err != nil {
			return (Selection{}).rejectIssue("block", "", err.Error())
		}
	}
	policy := req.Config.EffectiveModelSelection()
	projectEffort, field := req.Config.Agent.Effort.Resolve(req.Role)
	normalizedRole := normalizeRole(req.Role)
	stage := policy.Stages[normalizedRole]
	result := Selection{ResolvedOverride: ResolvedOverride{Rejections: rejections}, Selection: agentidentity.Selection{Policy: "stage", PolicySource: policy.Sources["enabled"]}}
	explicitModel, modelField := override.ModelForRole(req.Role)
	explicitEffort, effortField := override.EffortForRole(req.Role)
	if explicitEffort == "" {
		explicitEffort, effortField = override.Effort, "effort"
	}
	result.Model = strings.TrimSpace(req.BaseModel)
	result.Selection.Reason = "stage"
	result.Selection.ModelSource = "route"
	if explicitModel != "" {
		result.Model = explicitModel
		result.Selection.ModelSource = "issue." + modelField
	}
	if result.Model == "" {
		if selectionValue(stage.Model) != "" {
			result.Model = selectionValue(stage.Model)
			result.Selection.ModelSource = SelectionSource(policy, "stages."+normalizedRole+".model")
		} else {
			result.Selection.ModelSource = "backend"
		}
	}
	result.Effort = explicitEffort
	result.Selection.EffortSource = "issue." + effortField
	if result.Effort == "" {
		result.Effort = projectEffort
		result.Selection.EffortSource = field
	}
	if result.Effort == "" {
		_, _, result.Effort = AgentTurnIdentityOptions(req.BackendConfig)
		result.Selection.EffortSource = "backend"
	}
	if result.Effort == "" && selectionValue(stage.Effort) != "" {
		result.Effort = selectionValue(stage.Effort)
		result.Selection.EffortSource = SelectionSource(policy, "stages."+normalizedRole+".effort")
	}
	result = boundSelectionEffort(result, policy, normalizedRole)
	result.Selection.RequestedModel = result.Model
	return result
}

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

func (s Selection) reject(field, value, reason string) Selection {
	s.Rejections = append(s.Rejections, AgentOverrideRejection{Field: field, Value: value, Reason: reason})
	s.Err = fmt.Errorf("agent override rejected: %s: %s", field, reason)
	return s
}

func (s Selection) rejectIssue(field, value, reason string) Selection {
	s = s.reject(field, value, reason)
	s.Err = &IssueConfigurationError{Field: field, Reason: reason}
	return s
}

func boundSelectionEffort(result Selection, policy config.ModelSelection, role string) Selection {
	result.Selection.EffortClampedFrom = ""
	limit := selectionValue(policy.Stages[normalizeRole(role)].Effort)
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

func AvailableSelectionModel(models []AgentModel, name string) (AgentModel, bool) {
	if strings.TrimSpace(name) == "" {
		return AgentModel{}, false
	}
	model, found := findAgentModel(models, name)
	return model, found && strings.TrimSpace(model.Upgrade) == ""
}

func SelectionSource(policy config.ModelSelection, field string) string {
	return policy.Sources[field] + ":" + field
}

func SelectionIssueOverride(issue connector.Issue, role string) (agentoverride.Override, []AgentOverrideRejection, error) {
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
		override = ClearAgentOverrideField(override, field)
	}
}
