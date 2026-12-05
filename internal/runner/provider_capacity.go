package runner

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner/runworkspace"
)

type ProviderCapacityResolver interface {
	DispatchCapacity(context.Context, RunRequest) (providercapacity.Requirement, error)
}

func (req RunRequest) executionRole() string {
	role := runworkspace.RunRole(req.Mode, req.Issue)
	if runworkspace.NormalizeRunMode(req.Mode) != RunModeImplement || !isImplementationRole(role) {
		return role
	}
	if execution, ok := req.Execution.(ProviderCapacityExecution); ok {
		if reservation := execution.ProviderCapacity(); reservation != nil && isImplementationRole(reservation.Role) {
			return reservation.Role
		}
	}
	return role
}

func isImplementationRole(role string) bool {
	return role == RoleCode || role == RoleRework
}

func (r *Runner) DispatchCapacity(_ context.Context, req RunRequest) (providercapacity.Requirement, error) {
	workflow, runtime, _, _ := r.runtimeSnapshot()
	role := req.executionRole()
	var (
		selection     RouteSelection
		backend       AgentBackend
		backendConfig config.AgentBackend
		err           error
	)
	if runworkspace.NormalizeRunMode(req.Mode) == RunModeTriage {
		role, selection, backend, backendConfig, err = runtime.selectReadOnlyBackend(req.Issue, runworkspace.SelectorContext(req.SelectorContext, workflow), role)
	} else {
		selection, backend, backendConfig, err = runtime.selectRequestBackend(req, runworkspace.SelectorContext(req.SelectorContext, workflow), role)
	}
	if err != nil {
		return providercapacity.Requirement{}, err
	}
	baseModel := effectiveModel("", selection.Model, runtime.defaultModelForSelection(role, selection))
	model := baseModel
	// Capacity is resolved before a claim or workspace exists. Use the same
	// configured selection as the worker and the provider's advertised models;
	// catalog discovery belongs to the attempt, after workspace preparation.
	policy := workflow.Config.EffectiveModelSelection()
	automatic := modelSelectionAppliesToBackend(policy, role, backendConfig.Kind)
	override, _, overrideErr := selectionIssueOverride(req.Issue, role)
	explicitModel, _ := override.ModelForRole(role)
	var models []string
	found := false
	wantIdentity := config.ProviderIdentity(backendConfig)
	for _, report := range req.ProviderReports {
		if report.Backend != selection.BackendID {
			continue
		}
		if len(report.LocalBackends) > 0 {
			for _, local := range report.LocalBackends {
				if local.Identity == wantIdentity {
					found = true
					models = local.Models
					break
				}
			}
			break
		}
		found = true
		models = report.Models
		break
	}
	if !found {
		return providercapacity.Requirement{}, errors.New("selected provider backend is absent from the current runner report")
	}
	if !hasResumeIdentity(req) {
		_, hasCatalog := backend.(AgentModelCatalogProvider)
		if automatic {
			requested := configuredAutomaticSelection(req.Issue, baseModel, role, workflow.Config, backendConfig)
			if requested.Err != nil {
				return providercapacity.Requirement{}, requested.Err
			}
			if hasCatalog {
				// Remove unavailable issue models using the existing provider report;
				// the attempt publishes the rejection after catalog validation.
				for models != nil && explicitModel != "" && !slices.Contains(models, explicitModel) {
					_, field := override.ModelForRole(role)
					override = clearAgentOverrideField(override, field)
					explicitModel, _ = override.ModelForRole(role)
					requested = configuredOverrideSelection(req.Issue, baseModel, role, workflow.Config, backendConfig, override)
				}
			}
			model = requested.Model
			if hasCatalog && models != nil && !slices.Contains(models, model) && baseModel == "" && explicitModel == "" && policy.Unavailable != nil && *policy.Unavailable == "fallback" && policy.FallbackOrder != nil {
				for _, candidate := range *policy.FallbackOrder {
					if fallback := policy.Model(candidate); slices.Contains(models, fallback) {
						model = fallback
						break
					}
				}
			}
		} else if overrideErr == nil && explicitModel != "" && (models == nil || slices.Contains(models, explicitModel)) {
			if hasCatalog {
				model = explicitModel
			}
		}
	}
	model = providerCapacityModel(backend, models, model)
	result := providercapacity.Requirement{Role: role, Backend: selection.BackendID, Model: model}
	return result, result.Validate()
}

func providerCapacityModel(backend AgentBackend, models []string, model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return "provider_default"
	}
	if models != nil {
		if _, hasCatalog := backend.(AgentModelCatalogProvider); !hasCatalog && !slices.Contains(models, model) {
			return "provider_default"
		}
	}
	return model
}

func executionProviderModels(execution Execution, backendID string) []string {
	if owner, ok := execution.(ProviderCapacityExecution); ok {
		if reservation := owner.ProviderCapacity(); reservation != nil {
			if reservation.Report.Backend == backendID {
				return reservation.Report.Models
			}
			return []string{}
		}
	}
	return nil
}

// ProviderCapacityExecution exposes the existing reservation to model selection,
// so dispatch and attempt validation use the same advertised model scope.
type ProviderCapacityExecution interface {
	ProviderCapacity() *providercapacity.Reservation
}

func landingProviderReservation(execution Execution) *providercapacity.Reservation {
	if owner, ok := execution.(ProviderCapacityExecution); ok {
		return owner.ProviderCapacity()
	}
	return nil
}

func (r agentRuntime) selectReservedLandingBackend(reservation *providercapacity.Reservation) (RouteSelection, AgentBackend, config.AgentBackend, error) {
	model := reservation.Model
	if model == "provider_default" {
		model = ""
	}
	return r.backendForSelection(RouteSelection{BackendID: reservation.Backend, Model: model})
}

func capacitySelectionBackend(req RunRequest, role string, backend AgentBackend) AgentBackend {
	execution, ok := req.Execution.(ProviderCapacityExecution)
	if !ok {
		return backend
	}
	reservation := execution.ProviderCapacity()
	if reservation == nil || reservation.Role != role {
		return backend
	}
	provider, ok := backend.(AgentModelCatalogProvider)
	if !ok {
		return backend
	}
	catalog := &capacityModelCatalog{AgentBackend: backend, provider: provider, models: reservation.Report.Models}
	if defaults, ok := backend.(AgentDefaultModelProvider); ok {
		return &capacityDefaultModelCatalog{capacityModelCatalog: catalog, AgentDefaultModelProvider: defaults}
	}
	return catalog
}

type capacityModelCatalog struct {
	AgentBackend
	provider AgentModelCatalogProvider
	models   []string
}

func (c *capacityModelCatalog) ListModels(ctx context.Context, process AgentProcessRequest) ([]AgentModel, error) {
	models, err := c.provider.ListModels(ctx, process)
	if err != nil {
		return nil, err
	}
	available := make([]AgentModel, 0, len(models))
	for _, model := range models {
		if slices.Contains(c.models, canonicalAgentModel(model, model.ID)) {
			available = append(available, model)
		}
	}
	return available, nil
}

type capacityDefaultModelCatalog struct {
	*capacityModelCatalog
	AgentDefaultModelProvider
}
