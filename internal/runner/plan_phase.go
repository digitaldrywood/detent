package runner

import (
	"context"
	"errors"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/knowledge"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner/agentselect"
	"github.com/digitaldrywood/detent/internal/runner/planphase"
	"github.com/digitaldrywood/detent/internal/runner/runworkspace"
	"github.com/digitaldrywood/detent/internal/runner/workergithub"
	"github.com/digitaldrywood/detent/internal/serviceapi"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func (r *Runner) runPlanPhase(ctx context.Context, req RunRequest, workflow config.Workflow, runtime agentRuntime, backend workspace.Backend, info workspace.Info, issue workspace.Issue, checker BudgetChecker, estimator DispatchEstimator, useResolvedKnowledge bool, resolvedKnowledge []knowledge.ResolvedSource) (string, string, RunResult, error) {
	if !workflow.Config.Plan.Enabled {
		return "", "", RunResult{}, errors.New("native plan state requires planning to be enabled")
	}
	execution, ok := req.Execution.(planphase.Execution)
	if !ok {
		return "", "", RunResult{}, errors.New("native planning requires phase and step receipts")
	}
	planConfig := gate.EffectivePlan(workflow.Config.Plan)
	review := planConfig.Review
	var admission RunResult
	plan, wait, err := planphase.Run(ctx, planphase.Request{
		Execution: execution, Continuation: req.phaseContinuation, Backend: backend, Info: info, Issue: issue,
		PublishedSource: req.publishedPhaseSource,
		Description:     req.Issue.Description, HumanReview: review != gate.PlanReviewAutomated, AutomatedReview: review != gate.PlanReviewHuman, Now: r.now,
		Prompt: func() (string, error) {
			return buildRunPrompt(workflow, &req, RunModePlan, PromptOptions{
				PlanOnly:             true,
				WorkspacePath:        info.Path,
				Branch:               info.Branch,
				UseResolvedKnowledge: useResolvedKnowledge,
				ResolvedKnowledge:    resolvedKnowledge,
			}, workspace.MergePrepareResult{})
		},
		OpenAgent: func() (func(context.Context, string) (string, error), error) {
			var generate func(context.Context, string) (string, error)
			var err error
			generate, admission, err = r.planPhaseAgent(ctx, req, workflow, runtime, info, checker, estimator)
			return generate, err
		},
	})
	return plan, wait, admission, err
}

func (req RunRequest) setPhaseProvider(ctx context.Context, requirement providercapacity.Requirement) error {
	execution, ok := req.Execution.(phasedProviderExecution)
	if !ok {
		return ErrExecutionAuthorityUnavailable
	}
	return execution.SetPhaseProvider(ctx, requirement)
}

func (r *Runner) planPhaseAgent(ctx context.Context, req RunRequest, workflow config.Workflow, runtime agentRuntime, info workspace.Info, checker BudgetChecker, estimator DispatchEstimator) (func(context.Context, string) (string, error), RunResult, error) {
	req.Mode, req.ResumeState = RunModePlan, store.AgentResumeState{}
	selection, backend, provider, err := agentselect.SelectRequestBackend(runtime.backendSet(), req.selectionRequest(), runworkspace.SelectorContext(req.SelectorContext, workflow), RolePlan)
	if err != nil {
		return nil, RunResult{}, err
	}
	environment := procgroup.Environment{Variables: serviceapi.RestrictedEnvironment()}
	process := AgentProcessRequest{Workspace: info.Path, Environment: environment}
	process, cleanup, err := prepareAgentProcessRequest(ctx, process, workergithub.Policy{})
	if err != nil {
		return nil, RunResult{}, err
	}
	base := agentselect.EffectiveModel("", selection.Model, agentselect.DefaultModelForSelection(runtime.router, RolePlan, selection))
	selected := agentselect.Resolve(ctx, agentselect.ResolveRequest[AgentProcessRequest]{SelectionRequest: req.selectionRequest(), Process: process, BaseModel: base, Role: RolePlan, Config: workflow.Config, BackendConfig: provider, Backend: backend})
	if err := errors.Join(selected.Err, cleanup()); err != nil {
		return nil, RunResult{}, err
	}
	modelProvider, tier, effort := agentselect.AgentTurnIdentityOptions(provider)
	if selected.Effort != "" {
		effort = selected.Effort
	}
	model := agentselect.EffectiveModel("", selected.Model, base)
	requirement := providercapacity.Requirement{Role: RolePlan, Backend: selection.BackendID, Model: agentselect.ProviderCapacityModel(model)}
	budgetModel := agentselect.EffectiveModel("", model, "provider_default")
	var projection *dispatchBudgetProjection
	if workflow.Config.Budget.EffectiveBillingMode() != config.BillingModeSubscription {
		admission, refused, err := r.checkDispatchBudget(ctx, checker, estimator, req.Issue, budgetModel, r.now())
		if err != nil {
			return nil, RunResult{}, err
		}
		if refused {
			return nil, admission, errors.New("planner budget refused")
		}
		projection = admission.budgetProjection
	}
	if err := req.setPhaseProvider(ctx, requirement); err != nil {
		return nil, RunResult{}, err
	}
	agentConfig := workflow.Config.EffectiveModelSelection().SessionAgent(workflow.Config.Agent, selected.Selection.Level)
	timeout := durationFromMillis(workflow.Config.Agent.MaxTurnDurationMS)
	if timeout <= 0 {
		timeout = sessiontimeout.DefaultTurn
	}
	turn := AgentTurnRequest{Workspace: info.Path, ReadOnly: true, MaxTurns: agentConfig.MaxTurns, MaxDuration: timeout,
		Model: model, ModelProvider: modelProvider, ServiceTier: tier, ReasoningEffort: effort, Environment: environment,
		MaxRSSBytes: r.maxAgentRSSBytes, RSSPollInterval: r.rssPollInterval, processRSS: r.processRSS}
	var totalTokens int64
	var totalCost float64
	generate := func(ctx context.Context, prompt string) (string, error) {
		if err := req.Execution.Validate(ctx); err != nil {
			return "", err
		}
		request := turn
		request.Prompt = prompt
		var turnTokens AgentTokenUsage
		text, err := r.generateTextTurn(ctx, backend, request, req.Execution, provider.Kind, 24<<10, func(update AgentUpdate) error {
			if update.Type != AgentUpdateTokenUsage {
				return nil
			}
			turnTokens = update.Tokens
			update.Tokens.TotalTokens += totalTokens
			if err := r.enforceSessionTokenCeiling(agentConfig, req.Issue, update); err != nil {
				return err
			}
			return r.enforceSessionBudgetProjection(ctx, projection, totalCost, budgetModel, provider.Kind, update)
		})
		totalTokens += turnTokens.TotalTokens
		if projection != nil {
			totalCost += r.usageCostUSDForContext(ctx, budgetModel, turnTokens.InputTokens, turnTokens.CachedInputTokens, turnTokens.OutputTokens, provider.Kind)
		}
		return text, err
	}
	return generate, RunResult{}, nil
}

type phasedProviderExecution interface {
	StartPhased(context.Context, tracker.NativeExecutionIdentity) error
	SetPhaseProvider(context.Context, providercapacity.Requirement) error
}
