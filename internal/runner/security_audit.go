package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner/agentselect"
	"github.com/digitaldrywood/detent/internal/runner/internal/runobserve"
	"github.com/digitaldrywood/detent/internal/runner/runworkspace"
	"github.com/digitaldrywood/detent/internal/runner/workergithub"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/serviceapi"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func (r *Runner) audit(ctx context.Context, req SecurityAuditRequest) (SecurityAuditExecution, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	workflow, _, _, _, backend := r.runtimeSnapshotWithWorkspace()
	if timeout := durationFromMillis(gateSecurityAuditConfig(workflow.Config).TurnTimeoutMS); timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if req.usageExecution != nil {
		if err := r.observeRuntimePhase(ctx, req.usageExecution, req.workAttemptID, req.generation, "security_audit", r.now()); errors.Is(err, ErrExecutionAuthorityUnavailable) {
			return SecurityAuditExecution{}, err
		} else if err != nil && r.logger != nil {
			r.logger.Warn("native runtime observation unavailable", "issue_id", req.Issue.ID, "error", err)
		}
		defer r.startRuntimeHeartbeat(ctx, RunRequest{Execution: req.usageExecution, WorkAttemptID: req.workAttemptID, Generation: req.generation})()
	}
	ctx, err := withNativePricing(ctx, workflow, backend, req.WorkspacePath)
	if err != nil {
		return SecurityAuditExecution{}, err
	}
	return r.auditSession(ctx, req)
}

func (r *Runner) auditSession(ctx context.Context, req SecurityAuditRequest) (execution SecurityAuditExecution, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	workflow, agentRuntime, _, _ := r.runtimeSnapshot()
	if req.Issue.IsolationPolicy != nil {
		ctx = isolation.WithPolicy(ctx, *req.Issue.IsolationPolicy)
	} else if workflow.Config.Tracker.Kind == config.TrackerHubNative {
		ctx = isolation.WithPolicy(ctx, isolation.Policy{})
	}
	auditConfig := gateSecurityAuditConfig(workflow.Config)
	hasCheckout := false
	checkoutPath := strings.TrimSpace(req.WorkspacePath)
	headSHA := strings.TrimSpace(req.Snapshot.HeadSHA)
	if checkoutPath != "" && headSHA != "" {
		if info, statErr := os.Stat(checkoutPath); statErr == nil && info.IsDir() {
			hasCheckout = true
		}
	}
	req.Snapshot.CheckoutAvailable = hasCheckout
	plan, err := securityaudit.BuildPlan(req.Snapshot, securityAuditMaxDiffBytes(auditConfig))
	if err != nil {
		return execution, err
	}
	reservation := landingProviderReservation(req.usageExecution)
	if !req.landing || agentselect.HasExplicitStageSelection(workflow.Config.EffectiveModelSelection(), RoleSecurityAudit) {
		reservation = nil
	}
	var selection agentselect.RouteSelection
	var backend AgentBackend
	var backendConfig config.AgentBackend
	if reservation != nil {
		selection, backend, backendConfig, err = agentRuntime.selectReservedLandingBackend(reservation)
	} else {
		selection, backend, backendConfig, err = agentselect.SelectBackendForRole(agentRuntime.backendSet(), req.Issue, runworkspace.SelectorContext(req.SelectorContext, workflow), RoleSecurityAudit)
	}
	if err != nil {
		return execution, err
	}

	auditWorkspace, err := r.prepareSecurityAuditWorkspace()
	if err != nil {
		return execution, err
	}
	var auditTools []AgentTool
	var auditToolHandler AgentToolHandler
	auditToolBudget := NewAgentToolBudget(0, 0)
	if hasCheckout {
		auditTools, auditToolHandler = securityAuditRepoTools(checkoutPath, headSHA)
		auditToolBudget = NewAgentToolBudget(securityAuditMaxToolCalls, securityAuditMaxToolBytes)
	}
	removeAuditWorkspace := true
	defer func() {
		if err == nil && req.complete != nil {
			err = req.complete(ctx, execution)
			if err != nil {
				diagnosticErr := r.publishSecurityAuditDiagnostic(ctx, req, execution, auditWorkspace, err)
				if diagnosticErr != nil {
					removeAuditWorkspace = false
					err = errors.Join(err, fmt.Errorf("security audit diagnostics retained at %s: %w", auditWorkspace, diagnosticErr))
				}
			} else if req.retainWorkspaceOnSuccess != nil {
				removeAuditWorkspace = false
				req.retainWorkspaceOnSuccess(auditWorkspace)
			}
		}
		if !removeAuditWorkspace {
			return
		}
		if cleanupErr := os.RemoveAll(auditWorkspace); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove security audit workspace: %w", cleanupErr))
		}
	}()

	startedAt := req.StartedAt.UTC()
	if startedAt.IsZero() {
		startedAt = r.now().UTC()
	}
	execution.InvocationID = uuid.NewString()
	execution.StartedAt = startedAt
	baseModel := selection.Model
	if reservation == nil {
		baseModel = agentselect.EffectiveModel("", baseModel, agentselect.DefaultModelForSelection(agentRuntime.router, RoleSecurityAudit, selection))
	}
	selectionIssue := req.Issue
	selectionIssue.Description = ""
	baseEnvironment := r.withGoBudget(ctx, auditWorkspace, workerEnvironment(map[string]string{
		"GH_TOKEN":                             "",
		"GITHUB_TOKEN":                         "",
		serviceapi.AddressEnvironment:          "",
		serviceapi.TokenEnvironment:            "",
		serviceapi.DispositionTokenEnvironment: "",
	}, workspace.Info{Path: auditWorkspace}, runworkspace.Issue(r.projectID, req.Issue)))
	processRequest, cleanupPreflight, err := prepareAgentProcessRequest(ctx, AgentProcessRequest{
		Workspace:   auditWorkspace,
		Environment: baseEnvironment,
	}, workergithub.Policy{})
	if err != nil {
		return execution, err
	}
	resolvedSelection := agentselect.Selection{ResolvedOverride: agentselect.ResolvedOverride{Model: baseModel}}
	if reservation == nil {
		resolvedSelection = agentselect.Resolve(ctx, agentselect.ResolveRequest[AgentProcessRequest]{SelectionRequest: agentselect.SelectionRequest{Issue: selectionIssue}, Process: processRequest, BaseModel: baseModel, Role: RoleSecurityAudit, Config: workflow.Config, BackendConfig: backendConfig, Backend: backend})
	}
	if err := r.agentPreflightError(resolvedSelection.Err, cleanupPreflight()); err != nil {
		return execution, r.classifyCapacityError(backend, selection, backendConfig, agentidentity.Identity{}, err, nil, startedAt)
	}
	selectedModel := resolvedSelection.Model
	sessionModel := selectedModel
	if reservation == nil {
		sessionModel = agentselect.EffectiveModel("", selectedModel, agentselect.DefaultModelForSelection(agentRuntime.router, RoleSecurityAudit, selection))
	}
	runtimeIdentity := agentselect.ConfiguredRuntimeIdentity(selection, backendConfig, RoleSecurityAudit, sessionModel, startedAt)
	runtimeIdentity.Selection = resolvedSelection.Selection
	if resolvedSelection.Effort != "" {
		runtimeIdentity.ReasoningEffort = agentidentity.NewValue(resolvedSelection.Effort, agentidentity.ProvenanceConfigured)
	}
	runReq := RunRequest{Issue: req.Issue, StartedAt: startedAt, SelectorContext: req.SelectorContext}
	cacheCtx, release, err := toolcache.UseFromContext(ctx)
	if err != nil {
		return execution, fmt.Errorf("%w: acquire managed Go build cache: %w", ErrValidatorInfrastructure, err)
	}
	defer func() { err = errors.Join(err, release()) }()
	sessionID, sessionStarted, err := r.startSession(ctx, runReq, startedAt, runtimeIdentity, store.AgentResumeState{}, "", "")
	if err != nil {
		return execution, err
	}

	const auditPhase = "security_audit"
	if obsErr := r.observeRuntimePhase(cacheCtx, req.usageExecution, req.workAttemptID, req.generation, auditPhase, r.now(), runtimeIdentity); errors.Is(obsErr, ErrExecutionAuthorityUnavailable) {
		return execution, obsErr
	} else if obsErr != nil && r.logger != nil {
		r.logger.Warn("native runtime observation unavailable", "issue_id", req.Issue.ID, "error", obsErr)
	}
	runResult := RunResult{FinalState: FinalStateCompleted, RuntimeIdentity: runtimeIdentity}
	modelProvider, serviceTier, effort := agentselect.AgentTurnIdentityOptions(backendConfig)
	if resolvedSelection.Effort != "" {
		effort = resolvedSelection.Effort
	}
	var turnResult AgentTurnResult
	var turns int64
	var resume AgentResume
	resumeUnsupported := false
	requireObserved := agentselect.HasExplicitStageSelection(workflow.Config.EffectiveModelSelection(), RoleSecurityAudit)
	usage := runobserve.NewSessionTokenUsage(false)
	outputs := make([]securityaudit.ChunkOutput, 0, plan.Len())
	for index := range plan.Len() {
		if err = ctx.Err(); err != nil {
			break
		}
		if err = os.MkdirAll(auditWorkspace, 0o700); err != nil {
			break
		}
		if index > 0 {
			if resumeUnsupported {
				resume = AgentResume{}
			} else {
				if agentResumeEmpty(resume) {
					err = errors.New("security audit chunk conversation identity is unavailable")
					break
				}
				resumeProcess, cleanupResume, prepareErr := prepareAgentProcessRequest(ctx, AgentProcessRequest{Workspace: auditWorkspace, Environment: baseEnvironment}, workergithub.Policy{})
				if prepareErr != nil {
					err = prepareErr
					break
				}
				verifyErr := r.agentPreflightError(verifyAgentResume(ctx, backend, resumeProcess, resume), cleanupResume())
				if errors.Is(verifyErr, ErrAgentResumeUnsupported) {
					resumeUnsupported = true
					resume = AgentResume{}
				} else if verifyErr != nil {
					err = verifyErr
					break
				}
			}
		}
		identity, prompt := plan.Chunk(index)
		var output strings.Builder
		lastOutputTurn := ""
		lastOutputItem := ""
		previousUsage := runResult.Tokens
		turnStarted := false
		runResult.ReportedCostMicros, runResult.CostSource = nil, ""
		usageReport := &turnUsageReporter{baseline: previousUsage, startedAt: r.now(), sourceID: fmt.Sprintf("session_%d_chunk_%d", sessionID, index)}
		if reconcileErr := reconcilePendingUsage(cacheCtx, req.usageExecution); reconcileErr != nil {
			err = fmt.Errorf("run security audit turn: %w", reconcileErr)
			break
		}
		chunkIdentity := runtimeIdentity
		var chunkIdentityErr error
		removeAuditWorkspace = false
		turns++
		execution.WorkerProcess = procgroup.Identity{}
		worker := &sessionWorkerRegistration{sessionID: sessionID, cleanupRoot: r.securityAuditRoot}
		if index > 0 {
			if obsErr := r.observeRuntimePhase(cacheCtx, req.usageExecution, req.workAttemptID, req.generation, auditPhase, r.now(), runResult.RuntimeIdentity); obsErr != nil {
				if errors.Is(obsErr, ErrExecutionAuthorityUnavailable) {
					err = fmt.Errorf("run security audit turn: %w", obsErr)
					break
				}
				if r.logger != nil {
					r.logger.Warn("native runtime observation unavailable", "issue_id", req.Issue.ID, "error", obsErr)
				}
			}
		}
		currentTurn, cleanupScratch, turnErr := runAgentBackendTurnWithToolsUsingLimitPreservingScratch(cacheCtx, backend, AgentTurnRequest{
			acknowledgeProcess: r.acknowledgeProviderProcess(cacheCtx, worker, auditWorkspace),
			Workspace:          auditWorkspace,
			Prompt:             prompt,
			Resume:             resume,
			ToolInstructions:   securityaudit.ToolInstructionsForCheckout(hasCheckout),
			ReadOnly:           true,
			IsolatedTools:      true,
			ToolBudget:         auditToolBudget,
			Model:              selectedModel,
			ModelProvider:      modelProvider,
			ServiceTier:        serviceTier,
			ReasoningEffort:    effort,
			TurnTimeout:        durationFromMillis(auditConfig.TurnTimeoutMS),
			MaxDuration:        durationFromMillis(auditConfig.TurnTimeoutMS),
			Environment:        baseEnvironment,
			MaxRSSBytes:        r.maxAgentRSSBytes,
			RSSPollInterval:    r.rssPollInterval,
			processRSS:         r.processRSS,
			reserveScratch:     r.reserveSessionWorkerScratch(sessionID, r.securityAuditRoot, auditWorkspace),
		}, auditTools, auditToolHandler, func(updateCtx context.Context, update AgentUpdate) error {
			r.providerUsage.ObserveUpdateForIdentity(runtimeIdentity.BackendID, config.ProviderIdentity(backendConfig), update)
			if update.Type == AgentUpdateToolStarted || update.Type == AgentUpdateToolOutput || update.Type == AgentUpdateToolCompleted {
				if !hasCheckout {
					return ErrSecurityAuditToolUse
				}
				if !update.AuxiliaryTurn {
					output.Reset()
					lastOutputTurn = ""
					lastOutputItem = ""
				}
			}
			if update.WorkerProcess.PID > 0 {
				execution.WorkerProcess = update.WorkerProcess
			}
			if err := turnObservationError(updateCtx, r.persistSessionWorkerProcess(updateCtx, worker, update.WorkerProcess, auditWorkspace)); err != nil {
				return err
			}
			if req.usageExecution == nil {
				r.persistSessionProviderIdentity(updateCtx, sessionID, update)
			}
			if !update.AuxiliaryTurn && update.Type == AgentUpdateMessageDelta && update.Delta != "" {
				turnID := strings.TrimSpace(update.TurnID)
				itemID := strings.TrimSpace(update.ItemID)
				if turnID != "" && lastOutputTurn != "" && turnID != lastOutputTurn {
					output.Reset()
					lastOutputItem = ""
				} else if itemID != "" && lastOutputItem != "" && itemID != lastOutputItem {
					output.Reset()
				}
				if turnID != "" {
					lastOutputTurn = turnID
				}
				if itemID != "" {
					lastOutputItem = itemID
				}
				output.WriteString(update.Delta)
			}
			previousIdentity := runResult.RuntimeIdentity
			if update.Type == AgentUpdateTokenUsage {
				update.Tokens = usage.Normalize(update.Tokens)
			}
			applyAgentUpdate(&runResult, update)
			chunkUpdate := RunResult{RuntimeIdentity: chunkIdentity}
			applyAgentUpdate(&chunkUpdate, update)
			chunkIdentity = chunkUpdate.RuntimeIdentity
			if chunkIdentityErr == nil && (chunkIdentity.ResolvedModel.Value != "" || chunkIdentity.BackendID != selection.BackendID || !strings.EqualFold(chunkIdentity.BackendKind, backendConfig.Kind)) {
				chunkIdentityErr = agentselect.VerifyStageExecutionIdentity(RoleSecurityAudit, selection.BackendID, backendConfig.Kind, sessionModel, chunkIdentity, false)
			}
			if !update.AuxiliaryTurn && (update.Type == AgentUpdateTurnStarted || strings.TrimSpace(update.TurnID) != "") {
				turnStarted = true
			}
			if update.Type == AgentUpdateTokenUsage && update.Tokens.ThreadTotal == nil {
				runResult.Tokens = addAgentTokenTotals(previousUsage, runResult.Tokens)
			}
			if providerUpdateIsActivity(update) {
				if err := turnObservationError(updateCtx, r.observeRuntimePhase(updateCtx, req.usageExecution, req.workAttemptID, req.generation, auditPhase, r.now(), runResult.RuntimeIdentity)); err != nil {
					return err
				}
			}
			if req.OnUsageUpdate != nil {
				if err := turnObservationError(updateCtx, req.OnUsageUpdate(UsageUpdate{ProviderIdentity: config.ProviderIdentity(backendConfig), DetentSessionID: sessionID, Tokens: runResult.Tokens, RuntimeIdentity: runResult.RuntimeIdentity, RateLimits: runResult.RateLimits})); err != nil {
					return err
				}
			}
			if req.usageExecution == nil && !previousIdentity.MateriallyEqual(runResult.RuntimeIdentity) {
				if err := turnObservationError(updateCtx, r.persistSessionIdentity(updateCtx, sessionID, runResult.RuntimeIdentity)); err != nil {
					return err
				}
			}
			return nil
		}, r.turnLimit)
		finalizeCtx, finalizeCancel := r.completionContext(ctx)
		if obsErr := r.observeRuntimePhase(finalizeCtx, req.usageExecution, req.workAttemptID, req.generation, "finalizing", r.now(), runResult.RuntimeIdentity); obsErr != nil {
			if errors.Is(obsErr, ErrExecutionAuthorityUnavailable) {
				turnErr = errors.Join(turnErr, obsErr)
			} else if r.logger != nil {
				r.logger.Warn("native runtime observation unavailable", "issue_id", req.Issue.ID, "error", obsErr)
			}
		}
		finalizeCancel()
		reapErr := r.reapSessionWorkerProcess(ctx, sessionID, req.Issue, workerProcessReapReason(ctx, turnErr))
		removeAuditWorkspace = reapErr == nil
		turnErr = errors.Join(turnErr, cleanupWorkerScratchAfterProcessReap(cleanupScratch, reapErr))
		if reapErr != nil {
			turnErr = errors.Join(turnErr, fmt.Errorf("%w: %w", ErrWorkerProcessReap, reapErr))
		}
		turnResult = currentTurn
		runResult.ReportedCostMicros, runResult.CostSource = turnResult.ReportedCostMicros, turnResult.CostSource
		usageCtx, usageCancel := r.completionContext(ctx)
		usageResult := runResult
		usageResult.TurnStarted = turnStarted
		turnErr = errors.Join(turnErr, r.reportCompletedTurnUsage(usageCtx, req.usageExecution, usageReport, usageResult, sessionModel, backendConfig.Kind, r.usagePricerForContext(ctx), true))
		usageCancel()
		execution.RuntimeIdentity = runResult.RuntimeIdentity
		execution.SessionID = sessionID
		execution.AuthenticationMode = turnResult.AuthenticationMode
		execution.ProviderThreadID = turnResult.ThreadID
		execution.ProviderSessionID = turnResult.SessionID
		execution.Output = output.String()
		if turnErr != nil {
			err = fmt.Errorf("run security audit turn: %w", turnErr)
			break
		}
		if chunkIdentityErr != nil {
			err = fmt.Errorf("%w: %w", ErrValidatorInfrastructure, chunkIdentityErr)
			break
		}
		if identityErr := agentselect.VerifyStageExecutionIdentity(RoleSecurityAudit, selection.BackendID, backendConfig.Kind, sessionModel, chunkIdentity, requireObserved); identityErr != nil {
			err = fmt.Errorf("%w: %w", ErrValidatorInfrastructure, identityErr)
			break
		}
		if plan.Len() > 1 && (execution.WorkerProcess.PID <= 0 || execution.WorkerProcess.GroupID <= 0 || execution.WorkerProcess.StartedAt.IsZero()) {
			err = errors.New("security audit chunk worker identity is unavailable")
			break
		}
		if index > 0 && !resumeUnsupported && ((resume.ThreadID != "" && turnResult.ThreadID != resume.ThreadID) || (resume.ThreadID == "" && resume.SessionID != "" && turnResult.SessionID != resume.SessionID)) {
			err = errors.New("security audit chunk conversation identity changed")
			break
		}
		chunkResult, parseErr := securityaudit.ParseOutput(execution.Output)
		if parseErr == nil {
			parseErr = securityaudit.ValidateSnapshotContinuation(req.Snapshot, chunkResult)
		}
		if parseErr != nil {
			err = parseErr
			break
		}
		outputs = append(outputs, securityaudit.ChunkOutput{Identity: identity, Output: execution.Output})
		if !resumeUnsupported {
			resume = AgentResume{ThreadID: turnResult.ThreadID, SessionID: turnResult.SessionID}
		}
	}
	execution.CompletedAt = r.now().UTC()
	runResult.Tokens.RuntimeSeconds = runtimeSeconds(startedAt, execution.CompletedAt)
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		execution.Result, execution.Output, err = plan.Aggregate(outputs)
		if err == nil {
			securityaudit.AttributeFindings(req.Snapshot.BaseSHA, req.Snapshot.HeadSHA, execution.Result.Findings, req.Snapshot.Checks)
			if identityErr := agentselect.VerifyStageExecutionIdentity(RoleSecurityAudit, selection.BackendID, backendConfig.Kind, sessionModel, runResult.RuntimeIdentity, requireObserved); identityErr != nil {
				err = fmt.Errorf("%w: %w", ErrValidatorInfrastructure, identityErr)
			}
		}
	}
	if err != nil {
		runResult.FinalState = finalStateForTurnError(err)
	}

	finishErr := r.finishSession(context.WithoutCancel(ctx), sessionID, sessionStarted, 0, req.Issue, startedAt, execution.CompletedAt, runResult, sessionModel, backendConfig.Kind, turns, turnResult, 0)
	if err != nil {
		err = r.classifyCapacityError(backend, selection, backendConfig, runResult.RuntimeIdentity, err, runResult.RateLimits, startedAt)
		return execution, errors.Join(err, finishErr)
	}
	return execution, finishErr
}

func (r *Runner) prepareSecurityAuditWorkspace() (string, error) {
	root := filepath.Clean(r.securityAuditRoot)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("create security audit root: %w", err)
	}
	path, err := os.MkdirTemp(root, "run-")
	if err != nil {
		return "", fmt.Errorf("create security audit workspace: %w", err)
	}
	return path, nil
}

func securityAuditMaxDiffBytes(cfg gate.SecurityAuditConfig) int {
	if cfg.MaxDiffBytes == nil {
		return securityaudit.DefaultMaxDiffBytes
	}
	return *cfg.MaxDiffBytes
}

func gateSecurityAuditConfig(cfg config.Config) gate.SecurityAuditConfig {
	return gate.Effective(cfg.Gate).SecurityAudit
}

func (r *Runner) publishSecurityAuditDiagnostic(ctx context.Context, req SecurityAuditRequest, execution SecurityAuditExecution, directory string, failure error) error {
	content, err := json.MarshalIndent(struct {
		Run    securityaudit.Run
		Output string
		Error  string
	}{Run: execution.auditRun(req.Snapshot), Output: execution.Output, Error: failure.Error()}, "", "  ")
	if err != nil {
		return err
	}
	name := "security-audit-" + execution.InvocationID + ".json"
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(directory, name), content, 0o600); err != nil {
		return err
	}
	if req.evidence == nil {
		return errors.New("security audit evidence publisher is unavailable")
	}
	publishCtx, cancel := r.completionContext(ctx)
	defer cancel()
	return req.evidence.PublishValidationEvidence(publishCtx, []ValidationEvidence{{Name: name, ContentType: "application/json", Content: content}})
}
