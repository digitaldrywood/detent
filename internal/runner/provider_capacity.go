package runner

import (
	"context"
	"slices"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner/agentselect"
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
		selection     agentselect.RouteSelection
		backend       AgentBackend
		backendConfig config.AgentBackend
		err           error
	)
	if runworkspace.NormalizeRunMode(req.Mode) == RunModeTriage {
		role, selection, backend, backendConfig, err = agentselect.SelectReadOnlyBackend(runtime.backendSet(), req.Issue, runworkspace.SelectorContext(req.SelectorContext, workflow), role)
	} else {
		selection, backend, backendConfig, err = agentselect.SelectRequestBackend(runtime.backendSet(), req.selectionRequest(), runworkspace.SelectorContext(req.SelectorContext, workflow), role)
	}
	if err != nil {
		return providercapacity.Requirement{}, err
	}
	baseModel := agentselect.EffectiveModel("", selection.Model, agentselect.DefaultModelForSelection(runtime.router, role, selection))
	model := baseModel
	// Capacity is resolved before a claim or workspace exists. Use the same
	// configured selection as the worker and the provider's advertised models;
	// catalog discovery belongs to the attempt, after workspace preparation.
	policy := workflow.Config.EffectiveModelSelection()
	automatic := agentselect.ModelSelectionAppliesToBackend(policy, role, backendConfig.Kind)
	override, _, overrideErr := agentselect.SelectionIssueOverride(req.Issue, role)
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
		return providercapacity.Requirement{}, providercapacity.ErrBackendAbsent
	}
	if !agentselect.HasResumeIdentity(req.RetryMode == RetryModeResume, req.ResumeState) {
		_, hasCatalog := backend.(AgentModelCatalogProvider)
		if automatic {
			cfgReq := agentselect.ConfiguredRequest{Issue: req.Issue, BaseModel: baseModel, Role: role, Config: workflow.Config, BackendConfig: backendConfig}
			if !hasCatalog && overrideErr == nil {
				for explicitModel != "" {
					_, field := override.ModelForRole(role)
					override = agentselect.ClearAgentOverrideField(override, field)
					explicitModel, _ = override.ModelForRole(role)
				}
				cfgReq.Override = &override
			}
			requested := agentselect.ConfiguredSelection(cfgReq)
			if requested.Err != nil {
				return providercapacity.Requirement{}, requested.Err
			}
			if hasCatalog {
				// Remove unavailable issue models using the existing provider report;
				// the attempt publishes the rejection after catalog validation.
				for models != nil && explicitModel != "" && !slices.Contains(models, explicitModel) {
					_, field := override.ModelForRole(role)
					override = agentselect.ClearAgentOverrideField(override, field)
					explicitModel, _ = override.ModelForRole(role)
					cfgReq.Override = &override
					requested = agentselect.ConfiguredSelection(cfgReq)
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
	model = agentselect.ProviderCapacityModel(model)
	result := providercapacity.Requirement{Role: role, Backend: selection.BackendID, Model: model}
	return result, result.Validate()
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

func (r agentRuntime) selectReservedLandingBackend(reservation *providercapacity.Reservation) (agentselect.RouteSelection, AgentBackend, config.AgentBackend, error) {
	model := reservation.Model
	if model == "provider_default" {
		model = ""
	}
	return agentselect.BackendForSelection(r.backendSet(), agentselect.RouteSelection{BackendID: reservation.Backend, Model: model})
}
