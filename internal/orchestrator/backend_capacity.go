package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	backendCapacityResetJitter = providercapacity.OutageResetJitter
	backendCapacityProbeDelay  = providercapacity.OutageProbeDelay
	backendCapacityProbeMax    = providercapacity.OutageProbeMax
)

type providerOutageStore interface {
	ListProviderOutages(context.Context, string) (tracker.ProviderOutageList, error)
	MutateProviderOutage(context.Context, string, tracker.ProviderOutageMutation) (tracker.ProviderOutageMutationResponse, error)
}

type BackendOutage struct {
	Scope                backendcapacity.Scope
	Kind                 string
	Reason               string
	Trigger              string
	DetectedAt           time.Time
	LastObservedAt       time.Time
	ResetAt              time.Time
	ResumeAt             time.Time
	NextProbeAt          time.Time
	LastProbeAt          time.Time
	LastProbeResult      string
	LastProbeDetail      string
	ProbeAttempts        int
	ProbeClaimID         string
	ProbeIssueID         string
	ProbeRunnerID        string
	ProbeLeaseID         string
	ProbeFencingToken    int64
	ProbeClaimedAt       time.Time
	ProbeExpiresAt       time.Time
	ProbeDueReason       string
	ProbeExplanation     string
	QuotaReadUnsupported bool
	RunnerScoped         bool
	UpdatedAt            time.Time
	HubEvaluatedAt       time.Time
	LocalSyncedAt        time.Time
}

func (o BackendOutage) evaluationTime(now time.Time) time.Time {
	if !o.HubEvaluatedAt.IsZero() && !o.LocalSyncedAt.IsZero() {
		return o.HubEvaluatedAt.Add(now.Sub(o.LocalSyncedAt))
	}
	return now
}

func (o BackendOutage) localTimeForHubDeadline(hubTime time.Time) time.Time {
	if hubTime.IsZero() {
		return time.Time{}
	}
	if !o.HubEvaluatedAt.IsZero() && !o.LocalSyncedAt.IsZero() {
		return o.LocalSyncedAt.Add(hubTime.Sub(o.HubEvaluatedAt))
	}
	return hubTime
}

func (o BackendOutage) ProbeDecision(now time.Time) (bool, time.Time, string, string) {
	evaluated := providerOutageFromBackend(o).EvaluateProbe(o.evaluationTime(now))
	return evaluated.ProbeEligible, evaluated.ProbeDueAt, evaluated.ProbeDueReason, evaluated.ProbeExplanation
}

func providerScopeFromBackend(scope backendcapacity.Scope) providercapacity.OutageScope {
	scope = scope.Normalize()
	return providercapacity.OutageScope{
		BackendID:   scope.BackendID,
		BackendKind: scope.BackendKind,
		Provider:    scope.Provider,
	}.Normalize()
}

func providerOutageFromBackend(outage BackendOutage) providercapacity.Outage {
	return providercapacity.Outage{
		Scope:                providerScopeFromBackend(outage.Scope),
		Kind:                 outage.Kind,
		Reason:               outage.Reason,
		Trigger:              outage.Trigger,
		DetectedAt:           outage.DetectedAt,
		LastObservedAt:       outage.LastObservedAt,
		ResetAt:              outage.ResetAt,
		ResumeAt:             outage.ResumeAt,
		NextProbeAt:          outage.NextProbeAt,
		LastProbeAt:          outage.LastProbeAt,
		LastProbeResult:      outage.LastProbeResult,
		LastProbeDetail:      outage.LastProbeDetail,
		ProbeAttempts:        outage.ProbeAttempts,
		ProbeClaimID:         outage.ProbeClaimID,
		ProbeIssueID:         outage.ProbeIssueID,
		ProbeRunnerID:        outage.ProbeRunnerID,
		ProbeLeaseID:         outage.ProbeLeaseID,
		ProbeFencingToken:    outage.ProbeFencingToken,
		ProbeClaimedAt:       outage.ProbeClaimedAt,
		ProbeExpiresAt:       outage.ProbeExpiresAt,
		QuotaReadUnsupported: outage.QuotaReadUnsupported || outage.RunnerScoped,
		UpdatedAt:            outage.UpdatedAt,
	}
}

func backendOutageFromProvider(outage providercapacity.Outage) BackendOutage {
	scope := backendcapacity.Scope{
		BackendID:   outage.Scope.BackendID,
		BackendKind: outage.Scope.BackendKind,
		Provider:    outage.Scope.Provider,
	}.Normalize()
	return BackendOutage{
		Scope:                scope,
		Kind:                 outage.Kind,
		Reason:               outage.Reason,
		Trigger:              outage.Trigger,
		DetectedAt:           outage.DetectedAt,
		LastObservedAt:       outage.LastObservedAt,
		ResetAt:              outage.ResetAt,
		ResumeAt:             outage.ResumeAt,
		NextProbeAt:          outage.NextProbeAt,
		LastProbeAt:          outage.LastProbeAt,
		LastProbeResult:      outage.LastProbeResult,
		LastProbeDetail:      outage.LastProbeDetail,
		ProbeAttempts:        outage.ProbeAttempts,
		ProbeClaimID:         outage.ProbeClaimID,
		ProbeIssueID:         outage.ProbeIssueID,
		ProbeRunnerID:        outage.ProbeRunnerID,
		ProbeLeaseID:         outage.ProbeLeaseID,
		ProbeFencingToken:    outage.ProbeFencingToken,
		ProbeClaimedAt:       outage.ProbeClaimedAt,
		ProbeExpiresAt:       outage.ProbeExpiresAt,
		ProbeDueReason:       outage.ProbeDueReason,
		ProbeExplanation:     outage.ProbeExplanation,
		QuotaReadUnsupported: outage.QuotaReadUnsupported,
		UpdatedAt:            outage.UpdatedAt,
	}
}

func backendOutageFromHub(outage providercapacity.Outage, serverTime time.Time, localNow time.Time) BackendOutage {
	converted := backendOutageFromProvider(outage)
	if !serverTime.IsZero() && !localNow.IsZero() {
		converted.HubEvaluatedAt = serverTime.UTC()
		converted.LocalSyncedAt = localNow
	}
	return converted
}

func isGitHubCapacityOutage(outage BackendOutage) bool {
	return outage.Scope.Matches(githubRESTCapacityScope) ||
		outage.Scope.Matches(githubLookupBackoffScope) ||
		outage.Kind == githubRESTCapacityKind ||
		outage.Kind == githubLookupBackoffKind
}

func (o *Orchestrator) providerOutageClient() providerOutageStore {
	if o == nil || o.scheduling == nil {
		return nil
	}
	store, ok := o.scheduling.(providerOutageStore)
	if !ok {
		return nil
	}
	return store
}

func (s *State) recordProviderOutageClock(serverTime time.Time, localNow time.Time) {
	if s == nil || serverTime.IsZero() || localNow.IsZero() {
		return
	}
	s.providerOutageHubTime = serverTime.UTC()
	s.providerOutageLocalSync = localNow
}

func bindMutationObservedAt(state *State, mutation *tracker.ProviderOutageMutation, observedAt time.Time, localNow time.Time) {
	if mutation == nil || observedAt.IsZero() {
		return
	}
	if state != nil && !state.providerOutageHubTime.IsZero() && !state.providerOutageLocalSync.IsZero() {
		hubObservedAt := state.providerOutageHubTime.Add(observedAt.Sub(state.providerOutageLocalSync)).UTC()
		mutation.ObservedAt = &hubObservedAt
		return
	}
	obs := observedAt.UTC()
	mutation.ObservedAt = &obs
	if localNow.IsZero() {
		localNow = obs
	}
	rep := localNow.UTC()
	mutation.ReportedAt = &rep
}

func (o *Orchestrator) syncProviderOutagesFromHub(ctx context.Context, state *State) bool {
	client := o.providerOutageClient()
	if client == nil || state == nil {
		return false
	}
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	list, err := client.ListProviderOutages(readCtx, o.cfg.Project.ID)
	cancel()
	state.providerOutagesSynced = err == nil
	if err != nil {
		if o.logger != nil {
			o.logger.Warn("provider outage hub sync failed", "project_id", o.cfg.Project.ID, "error", err)
		}
		return false
	}
	syncNow := o.clockNow()
	state.recordProviderOutageClock(list.ServerTime, syncNow)
	if state.BackendOutages == nil {
		state.BackendOutages = map[string]BackendOutage{}
	}
	seen := make(map[string]bool, len(list.Items))
	for _, item := range list.Items {
		outage := backendOutageFromHub(item, list.ServerTime, syncNow)
		if o.subscriptionQuotaOutage(outage) {
			continue
		}
		key := outage.Scope.Key()
		seen[key] = true
		if existing, exists := state.BackendOutages[key]; exists && existing.RunnerScoped {
			continue
		}
		state.BackendOutages[key] = outage
	}
	for key, existing := range state.BackendOutages {
		if isGitHubCapacityOutage(existing) || existing.RunnerScoped {
			continue
		}
		if !seen[key] {
			delete(state.BackendOutages, key)
			releaseBackendCapacityRetries(state, existing.Scope, syncNow)
		}
	}
	return true
}

type BackendRecovery struct {
	Outage           BackendOutage
	RecoveredAt      time.Time
	SuppressedIssues map[string]string
}

type validatorCapacityEvent struct {
	Scope         backendcapacity.Scope
	CapacityErr   *backendcapacity.Error
	ProbeErr      error
	CapacityProbe bool
	ProbeClaimID  string
	ProbeIssueID  string
	ProbeAttempt  int
	CompletedAt   time.Time
}

func (o *Orchestrator) handleBackendCapacityError(
	ctx context.Context,
	state *State,
	event runpkg.Completion,
	running Running,
	capacityErr *backendcapacity.Error,
) {
	running = effectiveCapacityProbeRunning(running)
	running = o.restoreBackendCapacityIssueState(ctx, state, running, event.CompletedAt)
	outage := o.registerBackendOutageWithProbe(ctx, state, capacityErr, event.CompletedAt, running)
	statusMessage := backendCapacityStatusMessage(outage)
	if outage.Scope.Normalize() == (backendcapacity.Scope{}) {
		statusMessage = strings.TrimSpace(capacityErr.Error())
	}
	o.completeDurableWorkAttemptWithMetadata(
		ctx,
		state,
		running,
		event.CompletedAt,
		store.WorkAttemptTerminalCapacity,
		backendcapacity.ErrorClass,
		event.Err.Error(),
		"waiting",
		statusMessage,
		nil,
	)
	if workspaceIssueTerminal(running.Issue, o.cfg.TerminalStates) {
		o.releaseTerminalAttemptClaim(ctx, state, running.Issue, event.CompletedAt)
		o.releaseClaim(state, running.Issue.ID)
		return
	}
	running.Issue, _ = o.demoteTerminalAttemptRetry(ctx, state, running.Issue, running.WorkProductPushed, event.CompletedAt)
	o.releaseTerminalAttemptClaim(ctx, state, running.Issue, event.CompletedAt)
	if outage.Scope.Normalize() == (backendcapacity.Scope{}) {
		o.releaseClaim(state, running.Issue.ID)
		return
	}
	o.scheduleBackendCapacityRetry(state, running, outage)
	recordStateEvent(state, telemetry.ActivityEvent{
		At:      event.CompletedAt,
		Event:   "backend_capacity_paused",
		Message: backendCapacityStatusMessage(outage),
	})
	if o.logger != nil {
		telemetry.LogLifecycleMessage(o.logger, slog.LevelWarn, telemetry.LifecycleSafetyControl, "backend_capacity_paused", "backend capacity paused", o.runningLifecycleCorrelation(running.Issue, running),
			"backend_id", outage.Scope.BackendID,
			"backend_kind", outage.Scope.BackendKind,
			"provider", outage.Scope.Provider,
			"capacity_kind", outage.Kind,
			"capacity_reason", outage.Reason,
			"capacity_trigger", outage.Trigger,
			"reset_at", outage.ResetAt,
			"resume_at", outage.ResumeAt,
			"error", event.Err,
		)
	}
}

func (o *Orchestrator) registerBackendOutage(
	ctx context.Context,
	state *State,
	capacityErr *backendcapacity.Error,
	observedAt time.Time,
	capacityProbe bool,
) BackendOutage {
	return o.registerBackendOutageWithProbe(ctx, state, capacityErr, observedAt, Running{CapacityProbe: capacityProbe})
}

func (o *Orchestrator) registerBackendOutageWithProbe(
	ctx context.Context,
	state *State,
	capacityErr *backendcapacity.Error,
	observedAt time.Time,
	running Running,
) BackendOutage {
	capacityProbe := running.CapacityProbe
	if capacityErr == nil || capacityErr.Details.Type == backendcapacity.ErrorTypeTransientOverload {
		return BackendOutage{}
	}
	if observedAt.IsZero() {
		observedAt = o.clockNow()
	}
	if state.BackendOutages == nil {
		state.BackendOutages = map[string]BackendOutage{}
	}
	runnerScoped := o.cfg.subscriptionBilling() && capacityErr.Details.Type == backendcapacity.ErrorTypeUsageLimit
	if runnerScoped && capacityProbe {
		if _, claimed, ok := o.claimedBackendOutage(state, running); ok && !claimed.RunnerScoped {
			o.releaseBackendCapacityProbe(ctx, state, running)
			capacityProbe = false
		}
	}
	scope := capacityErr.Scope.Normalize()
	if capacityProbe {
		if probeScope := running.CapacityProbeScope.Normalize(); probeScope != (backendcapacity.Scope{}) {
			scope = probeScope
		}
	}
	if scope.Account == "" && running.CapacityScope.Account != "" && backendScopeMatchesIgnoringAccount(scope, running.CapacityScope) {
		scope.Account = running.CapacityScope.Normalize().Account
	}
	_, existing, ok := matchingBackendOutageWithOwnership(state.BackendOutages, scope, runnerScoped)
	if !ok {
		existing = BackendOutage{Scope: scope, DetectedAt: observedAt}
	}
	existing.Scope = scope
	existing.RunnerScoped = runnerScoped
	existing.Kind = strings.TrimSpace(capacityErr.Details.Kind)
	existing.Reason = strings.TrimSpace(capacityErr.Details.Reason)
	existing.Trigger = strings.TrimSpace(capacityErr.Details.Trigger)
	existing.LastObservedAt = observedAt
	existing.ResetAt = time.Time{}
	if capacityErr.Details.ResetAt != nil {
		existing.ResetAt = capacityErr.Details.ResetAt.UTC()
	}
	existing.ResumeAt = backendCapacityResumeAt(existing.ResetAt, observedAt)
	if capacityProbe {
		existing.ProbeClaimID = ""
		existing.ProbeIssueID = ""
		existing.ProbeRunnerID = ""
		existing.ProbeLeaseID = ""
		existing.ProbeFencingToken = 0
		existing.ProbeClaimedAt = time.Time{}
		existing.ProbeExpiresAt = time.Time{}
		if existing.ProbeAttempts == 0 {
			existing.ProbeAttempts = 1
		}
		existing.LastProbeAt = observedAt
		existing.LastProbeResult = "capacity_exhausted"
		existing.LastProbeDetail = existing.Reason
	}
	if strings.TrimSpace(existing.ProbeIssueID) == "" {
		if existing.RunnerScoped {
			existing.NextProbeAt = existing.ResumeAt
		} else {
			delay := backendCapacityProbeDelay
			if backendCapacityProviderOutage(existing) {
				delay = backendCapacityProbeDelayForAttempt(existing.ProbeAttempts)
				existing.ResumeAt = observedAt.Add(delay)
			}
			existing.NextProbeAt = backendCapacityBoundedProbeAt(existing.ResumeAt, observedAt.Add(delay), observedAt)
			if existing.QuotaReadUnsupported && existing.NextProbeAt.Before(existing.ResumeAt) {
				existing.NextProbeAt = existing.ResumeAt
			}
		}
	}
	if client := o.providerOutageClient(); client != nil && !isGitHubCapacityOutage(existing) && !existing.RunnerScoped {
		mutation := tracker.ProviderOutageMutation{
			Action:          "report",
			Scope:           providerScopeFromBackend(existing.Scope),
			Kind:            existing.Kind,
			ErrorType:       string(capacityErr.Details.Type),
			Billing:         o.cfg.BillingMode,
			Reason:          existing.Reason,
			Trigger:         existing.Trigger,
			CapacityProbe:   capacityProbe,
			LastProbeResult: existing.LastProbeResult,
			LastProbeDetail: existing.LastProbeDetail,
		}
		bindMutationObservedAt(state, &mutation, observedAt, o.clockNow())
		if capacityProbe {
			mutation.ProbeClaimID = strings.TrimSpace(running.CapacityProbeClaimID)
			mutation.ProbeIssueID = strings.TrimSpace(running.Issue.ID)
			mutation.LeaseID = tracker.LeaseID(strings.TrimSpace(running.CapacityProbeLeaseID))
			mutation.FencingToken = running.CapacityProbeFencingToken
			mutation.ProbeAttempt = running.CapacityProbeAttempt
		}
		if !existing.ResetAt.IsZero() {
			resetAt := existing.ResetAt
			mutation.ResetAt = &resetAt
		}
		if !existing.ResumeAt.IsZero() {
			resumeAt := existing.ResumeAt
			mutation.ResumeAt = &resumeAt
		}
		if !existing.NextProbeAt.IsZero() {
			nextProbeAt := existing.NextProbeAt
			mutation.NextProbeAt = &nextProbeAt
		}
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		response, err := client.MutateProviderOutage(writeCtx, o.cfg.Project.ID, mutation)
		cancel()
		syncNow := o.clockNow()
		if err != nil {
			if o.logger != nil {
				o.logger.Warn("provider outage hub report failed", "project_id", o.cfg.Project.ID, "backend_id", existing.Scope.BackendID, "error", err)
			}
			o.syncProviderOutagesFromHub(context.WithoutCancel(ctx), state)
			if _, current, exists := matchingBackendOutage(state.BackendOutages, scope); exists {
				return current
			}
			return BackendOutage{}
		}
		if response.Outage == nil {
			if _, current, exists := matchingBackendOutage(state.BackendOutages, scope); exists {
				return current
			}
			return BackendOutage{}
		}
		state.recordProviderOutageClock(response.ServerTime, syncNow)
		confirmed := backendOutageFromHub(*response.Outage, response.ServerTime, syncNow)
		confirmedKey := confirmed.Scope.Normalize().Key()
		state.BackendOutages[confirmedKey] = confirmed
		delete(state.BackendRecoveries, confirmedKey)
		return confirmed
	}
	targetKey := existing.Scope.Normalize().Key()
	state.BackendOutages[targetKey] = existing
	delete(state.BackendRecoveries, targetKey)
	return existing
}

func backendCapacityProviderOutage(outage BackendOutage) bool {
	return outage.Kind == "http_404" || (len(outage.Kind) == len("http_500") && strings.HasPrefix(outage.Kind, "http_5"))
}

func (o *Orchestrator) subscriptionQuotaOutage(outage BackendOutage) bool {
	if outage.RunnerScoped {
		return false
	}
	switch outage.Scope.BackendKind {
	case workflowconfig.AgentBackendCodex, workflowconfig.AgentBackendClaudeCode, workflowconfig.AgentBackendPiAgent, workflowconfig.AgentBackendOpenCode, workflowconfig.AgentBackendAntigravity:
		return o.cfg.subscriptionBilling() && outage.Scope.Hosted() && !backendCapacityProviderOutage(outage)
	default:
		return false
	}
}

func backendCapacityCanary(outage BackendOutage) bool {
	return backendCapacityProviderOutage(outage) || outage.QuotaReadUnsupported || outage.RunnerScoped
}

func (o *Orchestrator) refreshBackendCapacity(ctx context.Context, state *State, now time.Time) {
	if o.providerOutageClient() != nil {
		if !o.syncProviderOutagesFromHub(ctx, state) {
			return
		}
		now = o.clockNow()
	}
	if o.cfg.subscriptionBilling() {
		clearedQuota := false
		for key, outage := range state.BackendOutages {
			if o.subscriptionQuotaOutage(outage) {
				clearedQuota = true
				delete(state.BackendOutages, key)
				delete(state.DispatchRecoveries, dispatchRecoveryBackendCapacity+":"+outage.Scope.Key())
				releaseBackendCapacityRetries(state, outage.Scope, now)
			}
		}
		for key, recovery := range state.BackendRecoveries {
			if o.subscriptionQuotaOutage(recovery.Outage) {
				clearedQuota = true
				delete(state.BackendRecoveries, key)
				delete(state.DispatchRecoveries, dispatchRecoveryBackendCapacity+":"+recovery.Outage.Scope.Key())
				releaseBackendCapacityRetries(state, recovery.Outage.Scope, now)
			}
		}
		if clearedQuota {
			if key, outage, held := githubLookupBackoff(state.BackendOutages); held && outage.Trigger == githubLookupTriggerProvider {
				delete(state.BackendOutages, key)
				delete(state.DispatchRecoveries, dispatchRecoveryGitHubLookup)
			}
		}
		return
	}
	if o.capacityReader == nil {
		return
	}
	const maxCapacityStatusReadsPerTick = 4
	keys := sortedKeys(state.BackendOutages)
	if len(keys) == 0 {
		return
	}
	start := 0
	if state.backendOutageRefreshCursor >= 0 {
		start = state.backendOutageRefreshCursor % len(keys)
	}
	statusReads := 0
	for offset := range keys {
		if statusReads >= maxCapacityStatusReadsPerTick {
			break
		}
		index := (start + offset) % len(keys)
		key := keys[index]
		state.backendOutageRefreshCursor = (index + 1) % len(keys)
		outage := state.BackendOutages[key]
		if outage.Scope.BackendKind != workflowconfig.AgentBackendCodex && outage.Scope.BackendKind != workflowconfig.AgentBackendClaudeCode && outage.Scope.BackendKind != workflowconfig.AgentBackendPiAgent && outage.Scope.BackendKind != workflowconfig.AgentBackendOpenCode && outage.Scope.BackendKind != workflowconfig.AgentBackendAntigravity {
			continue
		}
		evalNow := outage.evaluationTime(now)
		probeActive := providerOutageFromBackend(outage).ProbeClaimActive(evalNow)
		probeExpired := providerOutageFromBackend(outage).ProbeClaimExpired(evalNow)
		if backendCapacityProviderOutage(outage) || !outage.Scope.Hosted() || probeActive ||
			(!probeExpired && !outage.QuotaReadUnsupported && evalNow.Before(outage.NextProbeAt)) ||
			(!probeExpired && !outage.LastProbeAt.IsZero() && evalNow.Before(outage.LastProbeAt.Add(backendCapacityProbeDelay))) {
			continue
		}
		observedBefore := outage
		readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		observation, err := o.capacityReader.ReadBackendCapacity(readCtx, outage.Scope, now)
		cancel()
		if errors.Is(err, runpkg.ErrCapacityReadInapplicable) {
			continue
		}
		statusReads++
		outage.LastProbeAt = now
		outage.QuotaReadUnsupported = errors.Is(err, runpkg.ErrCapacityReadUnsupported)
		if outage.QuotaReadUnsupported {
			if outage.NextProbeAt.Before(outage.ResumeAt) {
				outage.NextProbeAt = outage.ResumeAt
			}
		} else {
			outage.NextProbeAt = now.Add(backendCapacityProbeDelay)
		}
		outage.ProbeIssueID = ""
		outage.ProbeAttempts++
		outage.LastProbeResult = "status_unknown"
		if err == nil {
			outage.LastProbeDetail = observation.Status.Detail
			if observation.Status.Available && !observation.Status.Exhausted {
				outage.LastProbeResult = "status_available"
				o.completeBackendCapacityRecovery(ctx, state, key, outage, observedBefore, Running{}, now, "live_status")
				continue
			}
			if observation.Status.Exhausted {
				outage.LastProbeResult = "status_exhausted"
			}
		} else {
			outage.LastProbeDetail = "provider capacity read unavailable"
		}
		if client := o.providerOutageClient(); client != nil && !isGitHubCapacityOutage(outage) {
			mutation := tracker.ProviderOutageMutation{
				Action:               "observe_status",
				Scope:                providerScopeFromBackend(outage.Scope),
				QuotaReadUnsupported: outage.QuotaReadUnsupported,
				LastProbeResult:      outage.LastProbeResult,
				LastProbeDetail:      outage.LastProbeDetail,
			}
			bindObservedOutage(&mutation, observedBefore)
			writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			response, mutateErr := client.MutateProviderOutage(writeCtx, o.cfg.Project.ID, mutation)
			cancel()
			syncNow := o.clockNow()
			if mutateErr != nil {
				if o.logger != nil {
					o.logger.Warn("provider outage hub status observation failed", "project_id", o.cfg.Project.ID, "backend_id", outage.Scope.BackendID, "error", mutateErr)
				}
				o.syncProviderOutagesFromHub(context.WithoutCancel(ctx), state)
				continue
			}
			if response.Outage == nil {
				delete(state.BackendOutages, key)
				releaseBackendCapacityRetries(state, outage.Scope, syncNow)
				continue
			}
			state.recordProviderOutageClock(response.ServerTime, syncNow)
			state.BackendOutages[key] = backendOutageFromHub(*response.Outage, response.ServerTime, syncNow)
			continue
		}
		state.BackendOutages[key] = outage
	}
}

func backendCapacityProbeDelayForAttempt(attempt int) time.Duration {
	delay := backendCapacityProbeDelay
	for range max(attempt, 0) {
		if delay >= backendCapacityProbeMax/2 {
			return backendCapacityProbeMax
		}
		delay *= 2
	}
	return min(delay, backendCapacityProbeMax)
}

func backendCapacityBoundedProbeAt(resumeAt time.Time, probeAt time.Time, now time.Time) time.Time {
	if resumeAt.After(now) && resumeAt.Before(probeAt) {
		return resumeAt
	}
	return probeAt
}

func backendCapacityResumeAt(resetAt time.Time, now time.Time) time.Time {
	if resetAt.IsZero() {
		return now.Add(backendCapacityProbeDelay)
	}
	resumeAt := resetAt.Add(backendCapacityResetJitter)
	minimum := now.Add(backendCapacityResetJitter)
	if resumeAt.Before(minimum) {
		return minimum
	}
	return resumeAt
}

func backendCapacityStatusMessage(outage BackendOutage) string {
	backend := strings.TrimSpace(outage.Scope.BackendID)
	if backend == "" {
		backend = strings.TrimSpace(outage.Scope.BackendKind)
	}
	if backend == "" {
		backend = "agent backend"
	}
	reason := strings.TrimSpace(outage.Reason)
	message := "backend " + backend + " at usage limit"
	if reason != "" {
		message = "backend " + backend + ": " + reason
	}
	if !outage.ResumeAt.IsZero() {
		message += ", resumes ~" + outage.ResumeAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	if !outage.NextProbeAt.IsZero() {
		message += "; next probe ~" + outage.NextProbeAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	return message
}

func (o *Orchestrator) scheduleBackendCapacityRetry(state *State, running Running, outage BackendOutage) {
	issue := cloneIssue(running.Issue)
	dueAt := outage.NextProbeAt
	if dueAt.IsZero() {
		dueAt = outage.ResumeAt
	}
	dueAt = outage.localTimeForHubDeadline(dueAt)
	state.Retry[issue.ID] = Retry{
		Issue:         issue,
		Attempt:       running.Attempt,
		DueAt:         dueAt,
		Error:         backendCapacityStatusMessage(outage),
		WorkerHost:    running.WorkerHost,
		CapacityScope: outage.Scope,
	}
}

func (o *Orchestrator) restoreBackendCapacityIssueState(
	ctx context.Context,
	state *State,
	running Running,
	now time.Time,
) Running {
	source := strings.TrimSpace(running.DispatchSourceState)
	target := strings.TrimSpace(running.DispatchTargetState)
	if source == "" || target == "" || normalizeState(running.Issue.State) != normalizeState(target) {
		return running
	}
	issue := cloneIssue(running.Issue)
	if err := o.updateIssueState(ctx, state, issue, source, now, "backend_capacity_pause"); err != nil {
		if o.logger != nil {
			o.logger.Warn("backend capacity state restore failed", "issue_id", issue.ID, "source_state", source, "error", err)
		}
		return running
	}
	issue.State = source
	running.Issue = issue
	return running
}

func backendScopeMatchesIgnoringAccount(a, b backendcapacity.Scope) bool {
	a = a.Normalize()
	b = b.Normalize()
	a.Account = ""
	b.Account = ""
	return a.Matches(b)
}

func (o *Orchestrator) clearRunnerScopedOutagesForAccountSwitch(state *State, scope backendcapacity.Scope, now time.Time) {
	if state == nil || len(state.BackendOutages) == 0 {
		return
	}
	scope = scope.Normalize()
	if scope.Account == "" {
		return
	}
	for _, key := range sortedKeys(state.BackendOutages) {
		outage := state.BackendOutages[key]
		if !outage.RunnerScoped {
			continue
		}
		outageScope := outage.Scope.Normalize()
		if outageScope.Account == "" || strings.EqualFold(outageScope.Account, scope.Account) {
			continue
		}
		if !backendScopeMatchesIgnoringAccount(outageScope, scope) {
			continue
		}
		delete(state.BackendOutages, key)
		delete(state.DispatchRecoveries, dispatchRecoveryBackendCapacity+":"+outage.Scope.Key())
		releaseBackendCapacityRetries(state, outage.Scope, now)
		recordStateEvent(state, telemetry.ActivityEvent{
			At:      now,
			Event:   "backend_capacity_account_changed",
			Message: "backend " + outage.Scope.BackendID + " account changed; runner-scoped outage cleared",
		})
		if o.logger != nil {
			telemetry.LogLifecycleMessage(o.logger, slog.LevelInfo, telemetry.LifecycleSafetyControl, "backend_capacity_account_changed", "backend account changed during runner-scoped capacity outage", telemetry.LifecycleCorrelation{ProjectID: o.cfg.Project.ID},
				"backend_id", outage.Scope.BackendID,
				"backend_kind", outage.Scope.BackendKind,
				"provider", outage.Scope.Provider,
			)
		}
	}
}

func (o *Orchestrator) backendCapacityDispatch(
	state *State,
	request runpkg.RunRequest,
	now time.Time,
) (backendcapacity.Scope, string, bool) {
	scope, ok := o.backendCapacityScope(request)
	if !ok {
		return backendcapacity.Scope{}, "", false
	}
	o.clearRunnerScopedOutagesForAccountSwitch(state, scope, now)
	var key string
	var outage BackendOutage
	if o.providerOutageClient() == nil {
		key, outage, ok = matchingBackendOutage(state.BackendOutages, scope)
	} else {
		key, outage, ok = matchingBackendOutageForReport(state.BackendOutages, scope)
	}
	if !ok || o.subscriptionQuotaOutage(outage) {
		return scope, "", false
	}
	if !backendCapacityCanary(outage) {
		return scope, "", true
	}
	if eligible, _, _, _ := outage.ProbeDecision(now); !eligible {
		return scope, "", true
	}
	return scope, key, false
}

func (o *Orchestrator) backendCapacityScope(request runpkg.RunRequest) (backendcapacity.Scope, bool) {
	if o.capacityController != nil {
		return o.capacityController.CapacityScope(request)
	}
	return backendcapacity.Scope{}, false
}

func (o *Orchestrator) validatorCapacityDispatch(
	state *State,
	issue connector.Issue,
	now time.Time,
) (backendcapacity.Scope, string, bool) {
	if state == nil || o.validatorCapacity == nil {
		return backendcapacity.Scope{}, "", false
	}
	scope, ok := o.validatorCapacity.ValidatorCapacityScope(runpkg.ValidatorRequest{
		Issue:           issue,
		StartedAt:       now,
		SelectorContext: o.selectorContext(),
	})
	if !ok {
		return backendcapacity.Scope{}, "", false
	}
	o.clearRunnerScopedOutagesForAccountSwitch(state, scope, now)
	var key string
	var outage BackendOutage
	if o.providerOutageClient() == nil {
		key, outage, ok = matchingBackendOutage(state.BackendOutages, scope)
	} else {
		if !state.providerOutagesSynced {
			return scope, "", true
		}
		key, outage, ok = matchingBackendOutageForReport(state.BackendOutages, scope)
	}
	if !ok || o.subscriptionQuotaOutage(outage) {
		return scope, "", false
	}
	if !backendCapacityCanary(outage) {
		return scope, "", true
	}
	if eligible, _, _, _ := outage.ProbeDecision(now); !eligible {
		return scope, "", true
	}
	return scope, key, false
}

func matchingBackendOutageForReport(outages map[string]BackendOutage, scope backendcapacity.Scope) (string, BackendOutage, bool) {
	scope = scope.Normalize()
	normalized := providerScopeFromBackend(scope)
	report := providercapacity.Report{Backend: cmp.Or(normalized.BackendID, normalized.BackendKind), Provider: normalized.Provider}
	var (
		bestKey    string
		bestScope  providercapacity.OutageScope
		bestOutage BackendOutage
		matched    bool
	)
	for key, outage := range outages {
		outageScope := outage.Scope.Normalize()
		if outageScope.Account != "" && scope.Account != "" && !strings.EqualFold(outageScope.Account, scope.Account) {
			continue
		}
		match := providerScopeFromBackend(outageScope)
		if !match.MatchesReport(report) {
			continue
		}
		if !matched {
			bestKey, bestScope, bestOutage, matched = key, match, outage, true
			continue
		}
		if diff := providercapacity.CompareOutageScopeForReport(match, bestScope, report); diff < 0 || (diff == 0 && backendOutageMoreSpecific(outage, key, bestOutage, bestKey)) {
			bestKey, bestScope, bestOutage = key, match, outage
		}
	}
	return bestKey, bestOutage, matched
}

func (o *Orchestrator) publishValidatorCapacityEvent(ctx context.Context, event validatorCapacityEvent) {
	if o.validatorCapacityEvents == nil {
		return
	}
	select {
	case o.validatorCapacityEvents <- event:
	case <-ctx.Done():
	case <-o.done:
	}
}

func (o *Orchestrator) handleValidatorCapacityEvent(state *State, event validatorCapacityEvent) {
	probeRunning := Running{
		Issue:                connector.Issue{ID: event.ProbeIssueID},
		CapacityScope:        event.Scope,
		CapacityProbe:        event.CapacityProbe,
		CapacityProbeClaimID: event.ProbeClaimID,
		CapacityProbeAttempt: event.ProbeAttempt,
	}
	if event.CapacityErr != nil {
		if event.CapacityErr.Details.Type == backendcapacity.ErrorTypeTransientOverload {
			if event.CapacityProbe {
				o.releaseBackendCapacityProbe(context.Background(), state, probeRunning)
			}
			return
		}
		capacityErr := *event.CapacityErr
		if event.CapacityProbe {
			capacityErr.Scope = event.Scope
		}
		outage := o.registerBackendOutageWithProbe(context.Background(), state, &capacityErr, event.CompletedAt, probeRunning)
		if outage.Scope.Normalize() == (backendcapacity.Scope{}) {
			return
		}
		recordStateEvent(state, telemetry.ActivityEvent{
			At:      event.CompletedAt,
			Event:   "backend_capacity_paused",
			Message: backendCapacityStatusMessage(outage),
		})
		if o.logger != nil {
			telemetry.LogLifecycleMessage(o.logger, slog.LevelWarn, telemetry.LifecycleSafetyControl, "backend_capacity_paused", "validator backend capacity paused", telemetry.LifecycleCorrelation{ProjectID: o.cfg.Project.ID},
				"backend_id", outage.Scope.BackendID,
				"provider", outage.Scope.Provider,
				"capacity_kind", outage.Kind,
				"capacity_reason", outage.Reason,
				"capacity_trigger", outage.Trigger,
				"resume_at", outage.ResumeAt,
				"error", event.CapacityErr,
			)
		}
		return
	}
	if event.CapacityProbe {
		if event.ProbeErr != nil {
			o.deferBackendCapacityProbe(context.Background(), state, probeRunning, event.CompletedAt, event.ProbeErr)
			return
		}
		o.recoverBackendCapacity(context.Background(), state, probeRunning, event.CompletedAt)
	}
}

type phaseCapacityProbeExecution interface {
	PhaseCapacityProbe() (*providercapacity.Outage, bool)
}

func effectiveCapacityProbeRunning(running Running) Running {
	owner, ok := running.execution.(phaseCapacityProbeExecution)
	if !ok {
		return running
	}
	probe, changed := owner.PhaseCapacityProbe()
	if !changed {
		return running
	}
	if probe == nil {
		running.CapacityProbe = false
		running.CapacityProbeScope = backendcapacity.Scope{}
		running.CapacityProbeClaimID = ""
		running.CapacityProbeLeaseID = ""
		running.CapacityProbeFencingToken = 0
		running.CapacityProbeAttempt = 0
		return running
	}
	running.CapacityProbe = true
	running.CapacityProbeScope = backendcapacity.Scope{
		BackendID:   probe.Scope.BackendID,
		BackendKind: probe.Scope.BackendKind,
		Provider:    probe.Scope.Provider,
	}.Normalize()
	running.CapacityProbeClaimID = strings.TrimSpace(probe.ProbeClaimID)
	running.CapacityProbeLeaseID = strings.TrimSpace(probe.ProbeLeaseID)
	running.CapacityProbeFencingToken = probe.ProbeFencingToken
	running.CapacityProbeAttempt = probe.ProbeAttempts
	return running
}

func probeFailureDetail(probeErr error) string {
	switch {
	case probeErr == nil:
		return "provider probe failed"
	case errors.Is(probeErr, context.DeadlineExceeded):
		return "provider probe timed out"
	case errors.Is(probeErr, context.Canceled):
		return "provider probe canceled"
	case errors.Is(probeErr, runpkg.ErrExecutionAuthorityUnavailable):
		return "provider probe execution authority unavailable"
	default:
		return "provider probe failed"
	}
}

func (o *Orchestrator) releaseBackendCapacityProbe(ctx context.Context, state *State, running Running) {
	running = effectiveCapacityProbeRunning(running)
	if state == nil || !running.CapacityProbe {
		return
	}
	key, outage, ok := o.claimedBackendOutage(state, running)
	if !ok {
		return
	}
	if client := o.providerOutageClient(); client != nil && !isGitHubCapacityOutage(outage) && !outage.RunnerScoped {
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		response, err := client.MutateProviderOutage(writeCtx, o.cfg.Project.ID, tracker.ProviderOutageMutation{
			Action:       "release_probe",
			Scope:        providerScopeFromBackend(outage.Scope),
			ProbeClaimID: strings.TrimSpace(running.CapacityProbeClaimID),
			ProbeIssueID: strings.TrimSpace(running.Issue.ID),
			LeaseID:      tracker.LeaseID(strings.TrimSpace(running.CapacityProbeLeaseID)),
			FencingToken: running.CapacityProbeFencingToken,
			ProbeAttempt: running.CapacityProbeAttempt,
		})
		cancel()
		if err != nil {
			if o.logger != nil {
				o.logger.Warn("provider outage hub release probe failed", "project_id", o.cfg.Project.ID, "backend_id", outage.Scope.BackendID, "error", err)
			}
			o.syncProviderOutagesFromHub(ctx, state)
			return
		}
		if response.Outage != nil {
			syncNow := o.clockNow()
			state.recordProviderOutageClock(response.ServerTime, syncNow)
			state.BackendOutages[key] = backendOutageFromHub(*response.Outage, response.ServerTime, syncNow)
			return
		}
	}
	outage.ProbeClaimID = ""
	outage.ProbeIssueID = ""
	outage.ProbeRunnerID = ""
	outage.ProbeLeaseID = ""
	outage.ProbeFencingToken = 0
	outage.ProbeClaimedAt = time.Time{}
	outage.ProbeExpiresAt = time.Time{}
	state.BackendOutages[key] = outage
}

func backendOutageMoreSpecific(candidate BackendOutage, candidateKey string, current BackendOutage, currentKey string) bool {
	candidateAccount := candidate.Scope.Normalize().Account != ""
	currentAccount := current.Scope.Normalize().Account != ""
	if candidateAccount != currentAccount {
		return candidateAccount
	}
	if candidate.RunnerScoped != current.RunnerScoped {
		return candidate.RunnerScoped
	}
	return candidateKey < currentKey
}

func matchingBackendOutage(outages map[string]BackendOutage, scope backendcapacity.Scope) (string, BackendOutage, bool) {
	var (
		bestKey      string
		bestOutage   BackendOutage
		bestProvider string
		matched      bool
	)
	for key, outage := range outages {
		if !outage.Scope.Matches(scope) {
			continue
		}
		provider := strings.ToLower(strings.TrimSpace(outage.Scope.Provider))
		if !matched || provider > bestProvider || (provider == bestProvider && backendOutageMoreSpecific(outage, key, bestOutage, bestKey)) {
			bestKey = key
			bestOutage = outage
			bestProvider = provider
			matched = true
		}
	}
	return bestKey, bestOutage, matched
}

func matchingBackendOutageWithOwnership(outages map[string]BackendOutage, scope backendcapacity.Scope, runnerScoped bool) (string, BackendOutage, bool) {
	var (
		bestKey      string
		bestOutage   BackendOutage
		bestProvider string
		matched      bool
	)
	for key, outage := range outages {
		if outage.RunnerScoped != runnerScoped || !outage.Scope.Matches(scope) {
			continue
		}
		provider := strings.ToLower(strings.TrimSpace(outage.Scope.Provider))
		if !matched || provider > bestProvider || (provider == bestProvider && key < bestKey) {
			bestKey = key
			bestOutage = outage
			bestProvider = provider
			matched = true
		}
	}
	return bestKey, bestOutage, matched
}

func (o *Orchestrator) claimedBackendOutage(state *State, running Running) (string, BackendOutage, bool) {
	probeScope := running.CapacityProbeScope.Normalize()
	if probeScope == (backendcapacity.Scope{}) {
		probeScope = running.CapacityScope.Normalize()
	}
	if o.providerOutageClient() != nil {
		key := probeScope.Key()
		if outage, ok := state.BackendOutages[key]; ok {
			return key, outage, true
		}
		if matchedKey, matchedOutage, ok := matchingBackendOutageForReport(state.BackendOutages, probeScope); ok {
			return matchedKey, matchedOutage, true
		}
		if owner, ok := running.execution.(phaseCapacityProbeExecution); ok {
			if probe, changed := owner.PhaseCapacityProbe(); changed && probe != nil {
				now := o.clockNow()
				converted := backendOutageFromHub(*probe, now, now)
				return converted.Scope.Key(), converted, true
			}
		}
		return "", BackendOutage{}, false
	}
	return matchingBackendOutage(state.BackendOutages, probeScope)
}

func (o *Orchestrator) markBackendCapacityProbe(ctx context.Context, state *State, key string, issueID string, startedAt time.Time) bool {
	_, ok := o.markBackendCapacityProbeWithLease(ctx, state, key, issueID, "", 0, startedAt)
	return ok
}

func hubProbeGrantActive(raw providercapacity.Outage, converted BackendOutage, issueID string, leaseID string, fencingToken int64, syncNow time.Time) bool {
	if raw.ProbeEligible || strings.TrimSpace(raw.ProbeDueReason) == "probe_claim_expired" {
		return false
	}
	trimmedIssueID := strings.TrimSpace(issueID)
	if trimmedIssueID != "" && strings.TrimSpace(converted.ProbeIssueID) != trimmedIssueID {
		return false
	}
	trimmedLeaseID := strings.TrimSpace(leaseID)
	if strings.TrimSpace(converted.ProbeLeaseID) != trimmedLeaseID || converted.ProbeFencingToken != fencingToken {
		return false
	}
	return providerOutageFromBackend(converted).ProbeClaimActive(converted.evaluationTime(syncNow))
}

func (o *Orchestrator) markBackendCapacityProbeWithLease(ctx context.Context, state *State, key string, issueID string, leaseID string, fencingToken int64, startedAt time.Time) (BackendOutage, bool) {
	if key == "" {
		return BackendOutage{}, true
	}
	outage, ok := state.BackendOutages[key]
	if !ok {
		return BackendOutage{}, false
	}
	if client := o.providerOutageClient(); client != nil && !isGitHubCapacityOutage(outage) && !outage.RunnerScoped {
		requestStarted := o.clockNow()
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		response, err := client.MutateProviderOutage(writeCtx, o.cfg.Project.ID, tracker.ProviderOutageMutation{
			Action:       "claim_probe",
			Scope:        providerScopeFromBackend(outage.Scope),
			ProbeIssueID: strings.TrimSpace(issueID),
			LeaseID:      tracker.LeaseID(strings.TrimSpace(leaseID)),
			FencingToken: fencingToken,
		})
		cancel()
		if err != nil {
			if o.logger != nil {
				o.logger.Warn("provider outage hub probe claim failed", "project_id", o.cfg.Project.ID, "backend_id", outage.Scope.BackendID, "issue_id", issueID, "error", err)
			}
			return BackendOutage{}, false
		}
		if response.Outage == nil {
			return BackendOutage{}, false
		}
		syncNow := o.clockNow()
		state.recordProviderOutageClock(response.ServerTime, requestStarted)
		outage = backendOutageFromHub(*response.Outage, response.ServerTime, requestStarted)
		state.BackendOutages[key] = outage
		if !hubProbeGrantActive(*response.Outage, outage, issueID, leaseID, fencingToken, syncNow) {
			return BackendOutage{}, false
		}
	} else {
		outage.ProbeIssueID = strings.TrimSpace(issueID)
		outage.ProbeLeaseID = strings.TrimSpace(leaseID)
		outage.ProbeFencingToken = fencingToken
		outage.NextProbeAt = time.Time{}
		outage.LastProbeAt = startedAt
		outage.LastProbeResult = "in_progress"
		outage.LastProbeDetail = "canary dispatch started"
		outage.ProbeAttempts++
		state.BackendOutages[key] = outage
	}
	o.recordBackendCapacityProbeStarted(state, outage, issueID, startedAt)
	return outage, true
}

func (o *Orchestrator) recordBackendCapacityProbeStarted(state *State, outage BackendOutage, issueID string, startedAt time.Time) {
	recordStateEvent(state, telemetry.ActivityEvent{
		At:      startedAt,
		Event:   "backend_capacity_probe_started",
		Message: "backend " + outage.Scope.BackendID + " capacity probe started with " + strings.TrimSpace(issueID),
	})
	if o.logger != nil {
		telemetry.LogLifecycleMessage(o.logger, slog.LevelInfo, telemetry.LifecycleSafetyControl, "backend_capacity_probe_started", "backend capacity probe started", telemetry.LifecycleCorrelation{
			ProjectID: o.cfg.Project.ID,
			IssueID:   issueID,
		},
			"backend_id", outage.Scope.BackendID,
			"backend_kind", outage.Scope.BackendKind,
			"provider", outage.Scope.Provider,
			"probe_attempt", outage.ProbeAttempts,
			"provider_resume_at", outage.ResumeAt,
		)
	}
}

func findLeaseClaimedBackendOutage(outages map[string]BackendOutage, issueID string, leaseID string, fencingToken int64, now time.Time) (string, BackendOutage, bool, bool) {
	issueID = strings.TrimSpace(issueID)
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" || fencingToken <= 0 {
		return "", BackendOutage{}, false, false
	}
	matchedExpired := false
	for _, key := range sortedKeys(outages) {
		outage := outages[key]
		if strings.TrimSpace(outage.ProbeLeaseID) != leaseID || outage.ProbeFencingToken != fencingToken {
			continue
		}
		if issueID != "" && strings.TrimSpace(outage.ProbeIssueID) != issueID {
			continue
		}
		if providerOutageFromBackend(outage).ProbeClaimActive(outage.evaluationTime(now)) {
			return key, outage, true, false
		}
		matchedExpired = true
	}
	return "", BackendOutage{}, false, matchedExpired
}

func (o *Orchestrator) adoptLeaseClaimedBackendOutage(ctx context.Context, state *State, claim Claimed, issueID string) (string, BackendOutage, bool, bool) {
	if state == nil {
		return "", BackendOutage{}, false, false
	}
	leaseID := strings.TrimSpace(claim.LeaseID)
	issueID = strings.TrimSpace(issueID)
	if claim.CapacityProbe != nil {
		syncNow := o.clockNow()
		receivedAt := claim.ServerTimeLocal
		if receivedAt.IsZero() {
			if !claim.LocalLeaseDeadline.IsZero() && !claim.LeaseExpiresAt.IsZero() && !claim.ServerTime.IsZero() {
				receivedAt = claim.LocalLeaseDeadline.Add(-claim.LeaseExpiresAt.Sub(claim.ServerTime))
			} else {
				receivedAt = syncNow
			}
		}
		adopted := backendOutageFromHub(*claim.CapacityProbe, claim.ServerTime, receivedAt)
		if key := adopted.Scope.Normalize().Key(); key != "" {
			state.recordProviderOutageClock(claim.ServerTime, receivedAt)
			if state.BackendOutages == nil {
				state.BackendOutages = map[string]BackendOutage{}
			}
			state.BackendOutages[key] = adopted
			if leaseID != "" && claim.FencingToken > 0 &&
				hubProbeGrantActive(*claim.CapacityProbe, adopted, issueID, leaseID, claim.FencingToken, syncNow) {
				o.recordBackendCapacityProbeStarted(state, adopted, issueID, syncNow)
				return key, adopted, true, false
			}
		}
		return "", BackendOutage{}, false, true
	}
	if o.providerOutageClient() == nil || leaseID == "" || claim.FencingToken <= 0 {
		return "", BackendOutage{}, false, false
	}
	adoptNow := o.clockNow()
	if key, outage, active, matchedExpired := findLeaseClaimedBackendOutage(state.BackendOutages, issueID, leaseID, claim.FencingToken, adoptNow); active {
		o.recordBackendCapacityProbeStarted(state, outage, issueID, adoptNow)
		return key, outage, true, false
	} else if matchedExpired {
		return "", BackendOutage{}, false, true
	}
	if !state.providerOutagesSynced && o.syncProviderOutagesFromHub(ctx, state) {
		syncNow := o.clockNow()
		if key, outage, active, matchedExpired := findLeaseClaimedBackendOutage(state.BackendOutages, issueID, leaseID, claim.FencingToken, syncNow); active {
			o.recordBackendCapacityProbeStarted(state, outage, issueID, syncNow)
			return key, outage, true, false
		} else if matchedExpired {
			return "", BackendOutage{}, false, true
		}
	}
	return "", BackendOutage{}, false, false
}

func (o *Orchestrator) recoverBackendCapacity(ctx context.Context, state *State, running Running, recoveredAt time.Time) {
	running = effectiveCapacityProbeRunning(running)
	if !running.CapacityProbe {
		return
	}
	key, outage, ok := o.claimedBackendOutage(state, running)
	if !ok || !backendCapacityCanary(outage) {
		return
	}
	outage.LastProbeAt = recoveredAt
	outage.LastProbeResult = "capacity_available"
	outage.LastProbeDetail = "canary dispatch reached the provider"
	outage.NextProbeAt = time.Time{}
	o.completeBackendCapacityRecovery(ctx, state, key, outage, outage, running, recoveredAt, "canary")
}

func (o *Orchestrator) recoverBackendCapacityFromStatus(
	state *State,
	running Running,
	rateLimits *telemetry.RateLimits,
	observedAt time.Time,
) {
	if o.cfg.subscriptionBilling() || o.capacityStatus == nil || rateLimits == nil || !running.CapacityScope.Hosted() {
		return
	}
	status, ok := o.capacityStatus.BackendCapacityStatus(running.CapacityScope, rateLimits)
	if !ok {
		return
	}
	if observedAt.IsZero() {
		observedAt = o.clockNow()
	}
	key, outage, active := matchingBackendOutage(state.BackendOutages, running.CapacityScope)
	if active && backendCapacityProviderOutage(outage) {
		return
	}
	if status.Exhausted {
		wasActive := active
		details := status.Details
		if details.Type == "" {
			details.Type = backendcapacity.ErrorTypeUsageLimit
		}
		if strings.TrimSpace(details.Kind) == "" {
			details.Kind = "subscription_window_exhausted"
		}
		if strings.TrimSpace(details.Reason) == "" {
			details.Reason = "subscription window exhausted"
		}
		detail := strings.TrimSpace(status.Detail)
		if detail == "" {
			detail = details.Reason
		}
		capacityErr, classified := backendcapacity.As(backendcapacity.NewError(
			running.CapacityScope,
			details,
			errors.New(detail),
		))
		if !classified {
			return
		}
		o.registerBackendOutageWithProbe(context.Background(), state, capacityErr, observedAt, running)
		key, outage, active = matchingBackendOutage(state.BackendOutages, running.CapacityScope)
		if !active {
			return
		}
		outage.LastProbeAt = observedAt
		outage.LastProbeResult = "status_exhausted"
		outage.LastProbeDetail = strings.TrimSpace(status.Detail)
		state.BackendOutages[key] = outage
		if !wasActive {
			recordStateEvent(state, telemetry.ActivityEvent{
				At:      observedAt,
				Event:   "backend_capacity_paused",
				Message: backendCapacityStatusMessage(outage),
			})
			telemetry.LogLifecycleMessage(o.logger, slog.LevelWarn, telemetry.LifecycleSafetyControl, "backend_capacity_paused", "backend capacity paused from provider status", o.runningLifecycleCorrelation(running.Issue, running),
				"backend_id", outage.Scope.BackendID,
				"backend_kind", outage.Scope.BackendKind,
				"provider", outage.Scope.Provider,
				"reset_at", outage.ResetAt,
				"resume_at", outage.ResumeAt,
			)
		}
		return
	}
	if !active {
		return
	}
	outage.LastProbeAt = observedAt
	outage.LastProbeDetail = strings.TrimSpace(status.Detail)
	if !status.Available {
		outage.LastProbeResult = "status_exhausted"
		state.BackendOutages[key] = outage
		return
	}
	observedBefore := outage
	outage.LastProbeResult = "status_available"
	outage.NextProbeAt = time.Time{}
	o.completeBackendCapacityRecovery(context.Background(), state, key, outage, observedBefore, running, observedAt, "live_status")
}

func bindObservedOutage(mutation *tracker.ProviderOutageMutation, observed BackendOutage) {
	if !observed.DetectedAt.IsZero() {
		detectedAt := observed.DetectedAt.UTC()
		attempts := observed.ProbeAttempts
		mutation.ExpectedDetectedAt = &detectedAt
		mutation.ExpectedProbeAttempts = &attempts
	}
	if !observed.UpdatedAt.IsZero() {
		updatedAt := observed.UpdatedAt.UTC()
		mutation.ExpectedUpdatedAt = &updatedAt
	}
}

func (o *Orchestrator) completeBackendCapacityRecovery(
	ctx context.Context,
	state *State,
	key string,
	outage BackendOutage,
	observedBefore BackendOutage,
	running Running,
	recoveredAt time.Time,
	source string,
) {
	if client := o.providerOutageClient(); client != nil && !isGitHubCapacityOutage(outage) && !outage.RunnerScoped {
		mutation := tracker.ProviderOutageMutation{
			Action:        "recover",
			Scope:         providerScopeFromBackend(outage.Scope),
			CapacityProbe: source == "canary",
		}
		if mutation.CapacityProbe {
			bindMutationObservedAt(state, &mutation, recoveredAt, o.clockNow())
		} else {
			bindObservedOutage(&mutation, observedBefore)
		}
		if running.CapacityProbe {
			mutation.ProbeClaimID = strings.TrimSpace(running.CapacityProbeClaimID)
			mutation.ProbeIssueID = strings.TrimSpace(running.Issue.ID)
			mutation.LeaseID = tracker.LeaseID(strings.TrimSpace(running.CapacityProbeLeaseID))
			mutation.FencingToken = running.CapacityProbeFencingToken
			mutation.ProbeAttempt = running.CapacityProbeAttempt
		}
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		_, err := client.MutateProviderOutage(writeCtx, o.cfg.Project.ID, mutation)
		cancel()
		if err != nil {
			if o.logger != nil {
				o.logger.Warn("provider outage hub recovery failed", "project_id", o.cfg.Project.ID, "backend_id", outage.Scope.BackendID, "error", err)
			}
			if !o.syncProviderOutagesFromHub(context.WithoutCancel(ctx), state) {
				return
			}
			if _, stillActive := state.BackendOutages[key]; stillActive {
				return
			}
		}
	}
	delete(state.BackendOutages, key)
	if state.BackendRecoveries == nil {
		state.BackendRecoveries = map[string]BackendRecovery{}
	}
	state.BackendRecoveries[key] = BackendRecovery{Outage: outage, RecoveredAt: recoveredAt}
	delete(state.DispatchRecoveries, dispatchRecoveryBackendCapacity+":"+outage.Scope.Key())
	releaseBackendCapacityRetries(state, outage.Scope, recoveredAt)
	recordStateEvent(state, telemetry.ActivityEvent{
		At:      recoveredAt,
		Event:   "backend_capacity_recovered",
		Message: "backend " + outage.Scope.BackendID + " capacity recovered via " + source,
	})
	if o.logger != nil {
		telemetry.LogLifecycleMessage(o.logger, slog.LevelInfo, telemetry.LifecycleSafetyControl, "backend_capacity_recovered", "backend capacity recovered", telemetry.LifecycleCorrelation{ProjectID: o.cfg.Project.ID},
			"backend_id", outage.Scope.BackendID,
			"backend_kind", outage.Scope.BackendKind,
			"provider", outage.Scope.Provider,
			"detected_at", outage.DetectedAt,
			"recovered_at", recoveredAt,
			"source", source,
		)
	}
}

func (o *Orchestrator) deferBackendCapacityProbe(ctx context.Context, state *State, running Running, failedAt time.Time, probeErr error) {
	running = effectiveCapacityProbeRunning(running)
	if !running.CapacityProbe {
		return
	}
	key, outage, ok := o.claimedBackendOutage(state, running)
	if !ok {
		return
	}
	if failedAt.IsZero() {
		failedAt = o.clockNow()
	}
	outage.ProbeClaimID = ""
	outage.ProbeIssueID = ""
	if outage.ProbeAttempts == 0 {
		outage.ProbeAttempts = 1
	}
	outage.LastProbeAt = failedAt
	outage.LastProbeResult = "failed"
	outage.LastProbeDetail = probeFailureDetail(probeErr)
	delay := backendCapacityProbeDelayForAttempt(outage.ProbeAttempts)
	outage.NextProbeAt = backendCapacityBoundedProbeAt(outage.ResumeAt, failedAt.Add(delay), failedAt)
	if client := o.providerOutageClient(); client != nil && !isGitHubCapacityOutage(outage) && !outage.RunnerScoped {
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		response, err := client.MutateProviderOutage(writeCtx, o.cfg.Project.ID, tracker.ProviderOutageMutation{
			Action:          "defer_probe",
			Scope:           providerScopeFromBackend(outage.Scope),
			ObservedAt:      &failedAt,
			ProbeClaimID:    strings.TrimSpace(running.CapacityProbeClaimID),
			ProbeIssueID:    strings.TrimSpace(running.Issue.ID),
			LeaseID:         tracker.LeaseID(strings.TrimSpace(running.CapacityProbeLeaseID)),
			FencingToken:    running.CapacityProbeFencingToken,
			ProbeAttempt:    running.CapacityProbeAttempt,
			LastProbeResult: outage.LastProbeResult,
			LastProbeDetail: outage.LastProbeDetail,
		})
		cancel()
		syncNow := o.clockNow()
		if err != nil {
			if o.logger != nil {
				o.logger.Warn("provider outage hub defer probe failed", "project_id", o.cfg.Project.ID, "backend_id", outage.Scope.BackendID, "error", err)
			}
			o.syncProviderOutagesFromHub(ctx, state)
			return
		}
		if response.Outage != nil {
			state.recordProviderOutageClock(response.ServerTime, syncNow)
			outage = backendOutageFromHub(*response.Outage, response.ServerTime, syncNow)
		}
	}
	state.BackendOutages[key] = outage
	recordStateEvent(state, telemetry.ActivityEvent{
		At:      failedAt,
		Event:   "backend_capacity_probe_deferred",
		Message: "backend " + outage.Scope.BackendID + " capacity probe failed; retrying at " + outage.NextProbeAt.Format(time.RFC3339),
	})
	if o.logger != nil {
		telemetry.LogLifecycleMessage(o.logger, slog.LevelWarn, telemetry.LifecycleSafetyControl, "backend_capacity_probe_deferred", "backend capacity probe deferred", o.runningLifecycleCorrelation(running.Issue, running),
			"backend_id", outage.Scope.BackendID,
			"backend_kind", outage.Scope.BackendKind,
			"provider", outage.Scope.Provider,
			"retry_at", outage.NextProbeAt,
			"provider_resume_at", outage.ResumeAt,
			"error", probeErr,
		)
	}
}

func releaseBackendCapacityRetries(state *State, scope backendcapacity.Scope, releasedAt time.Time) {
	outageScope := providerScopeFromBackend(scope)
	for issueID, retry := range state.Retry {
		normalized := providerScopeFromBackend(retry.CapacityScope)
		report := providercapacity.Report{
			Backend:  cmp.Or(normalized.BackendID, normalized.BackendKind),
			Provider: normalized.Provider,
		}
		if !retry.CapacityScope.Matches(scope) && !outageScope.MatchesReport(report) {
			continue
		}
		retry.DueAt = releasedAt
		state.Retry[issueID] = retry
	}
}

func (o *Orchestrator) clearBackendCapacity(state *State, scopeFilter string, clearedAt time.Time, immediate ...bool) []BackendOutage {
	full := len(immediate) > 0 && immediate[0]
	if clearedAt.IsZero() {
		clearedAt = o.clockNow()
	}
	client := o.providerOutageClient()
	localKeys := []string{}
	hubCandidates := map[string]BackendOutage{}
	for _, key := range sortedKeys(state.BackendOutages) {
		outage := state.BackendOutages[key]
		if !backendCapacityScopeMatchesFilter(outage.Scope, scopeFilter) {
			continue
		}
		if client != nil && !isGitHubCapacityOutage(outage) && !outage.RunnerScoped {
			hubCandidates[key] = outage
			continue
		}
		localKeys = append(localKeys, key)
	}
	applyCleared := func(key string, outage BackendOutage, cleared *[]BackendOutage) {
		outage.LastProbeResult = "operator_cleared"
		outage.LastProbeDetail = "operator cleared the recorded outage"
		outage.NextProbeAt = time.Time{}
		delete(state.BackendOutages, key)
		if state.BackendRecoveries == nil {
			state.BackendRecoveries = map[string]BackendRecovery{}
		}
		state.BackendRecoveries[key] = BackendRecovery{Outage: outage, RecoveredAt: clearedAt}
		if !full {
			o.activateBackendDispatchRecovery(state, outage, clearedAt)
		}
		releaseBackendCapacityRetries(state, outage.Scope, clearedAt)
		*cleared = append(*cleared, outage)
		recordStateEvent(state, telemetry.ActivityEvent{
			At:      clearedAt,
			Event:   "backend_capacity_operator_cleared",
			Message: "operator cleared backend " + outage.Scope.BackendID + " capacity outage",
		})
		if o.logger != nil {
			telemetry.LogLifecycleMessage(o.logger, slog.LevelInfo, telemetry.LifecycleSafetyControl, "backend_capacity_operator_cleared", "operator cleared backend capacity outage", telemetry.LifecycleCorrelation{ProjectID: o.cfg.Project.ID},
				"backend_id", outage.Scope.BackendID,
				"backend_kind", outage.Scope.BackendKind,
				"provider", outage.Scope.Provider,
				"cleared_at", clearedAt,
			)
		}
	}
	cleared := []BackendOutage{}
	hubConfirmed := true
	hubSynced := false
	if client != nil {
		writeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		response, err := client.MutateProviderOutage(writeCtx, o.cfg.Project.ID, tracker.ProviderOutageMutation{
			Action:      "clear",
			ScopeFilter: scopeFilter,
		})
		cancel()
		if err != nil {
			hubConfirmed = false
			if o.logger != nil {
				o.logger.Warn("provider outage hub clear failed", "project_id", o.cfg.Project.ID, "scope", scopeFilter, "error", err)
			}
			hubSynced = o.syncProviderOutagesFromHub(context.Background(), state)
			if hubSynced {
				for _, key := range sortedKeys(hubCandidates) {
					if _, stillActive := state.BackendOutages[key]; stillActive {
						continue
					}
					applyCleared(key, hubCandidates[key], &cleared)
				}
			}
		} else {
			for _, item := range response.Cleared {
				outage := backendOutageFromProvider(item)
				key := outage.Scope.Key()
				if _, exists := hubCandidates[key]; !exists {
					hubCandidates[key] = outage
				}
			}
			for _, key := range sortedKeys(hubCandidates) {
				applyCleared(key, hubCandidates[key], &cleared)
			}
		}
	}
	for _, key := range localKeys {
		applyCleared(key, state.BackendOutages[key], &cleared)
	}
	if full {
		for key, recovery := range state.DispatchRecoveries {
			if recovery.Kind != dispatchRecoveryBackendCapacity || !backendCapacityScopeMatchesFilter(recovery.BackendScope, scopeFilter) {
				continue
			}
			if client != nil && !isGitHubCapacityOutage(BackendOutage{Scope: recovery.BackendScope}) && !hubConfirmed {
				if !hubSynced {
					continue
				}
				if _, _, stillActive := matchingBackendOutage(state.BackendOutages, recovery.BackendScope); stillActive {
					continue
				}
			}
			delete(state.DispatchRecoveries, key)
		}
	}
	if o.logger != nil {
		mode := "ramping"
		if full {
			mode = "immediate"
		}
		o.logger.Info("backend capacity clear applied", "scope", scopeFilter, "recovery_requested", mode, "recovery_applied", mode, "cleared", len(cleared))
	}
	return cleared
}

func backendCapacityScopeMatchesFilter(scope backendcapacity.Scope, filter string) bool {
	filter = strings.TrimSpace(filter)
	if filter == "" {
		return true
	}
	scope = scope.Normalize()
	return strings.EqualFold(filter, scope.BackendID) ||
		strings.EqualFold(filter, scope.BackendKind) ||
		strings.EqualFold(filter, scope.Provider) ||
		strings.EqualFold(filter, scope.BackendID+"/"+scope.Provider)
}

func backendOutagesCapacitySnapshot(outages map[string]BackendOutage) []map[string]any {
	rows := make([]map[string]any, 0, len(outages))
	for _, key := range sortedKeys(outages) {
		outage := outages[key]
		row := map[string]any{
			"backend_id":        outage.Scope.BackendID,
			"backend_kind":      outage.Scope.BackendKind,
			"provider":          outage.Scope.Provider,
			"kind":              outage.Kind,
			"reason":            outage.Reason,
			"trigger":           outage.Trigger,
			"detected_at":       outage.DetectedAt,
			"last_observed_at":  outage.LastObservedAt,
			"reset_at":          outage.ResetAt,
			"resume_at":         outage.ResumeAt,
			"next_probe_at":     outage.NextProbeAt,
			"last_probe_at":     outage.LastProbeAt,
			"last_probe_result": outage.LastProbeResult,
			"last_probe_detail": outage.LastProbeDetail,
			"probe_attempts":    outage.ProbeAttempts,
			"probe_issue_id":    outage.ProbeIssueID,
		}
		if outage.Scope.Account != "" {
			row["account"] = outage.Scope.Account
		}
		if outage.RunnerScoped {
			row["runner_scoped"] = true
		}
		if outage.ProbeRunnerID != "" {
			row["probe_runner_id"] = outage.ProbeRunnerID
		}
		if !outage.ProbeExpiresAt.IsZero() {
			row["probe_expires_at"] = outage.ProbeExpiresAt
		}
		if outage.ProbeDueReason != "" {
			row["probe_due_reason"] = outage.ProbeDueReason
		}
		if outage.ProbeExplanation != "" {
			row["probe_explanation"] = outage.ProbeExplanation
		}
		rows = append(rows, row)
	}
	return rows
}

func cloneBackendRecoveries(recoveries map[string]BackendRecovery) map[string]BackendRecovery {
	cloned := make(map[string]BackendRecovery, len(recoveries))
	for key, recovery := range recoveries {
		if recovery.SuppressedIssues != nil {
			recovery.SuppressedIssues = make(map[string]string, len(recovery.SuppressedIssues))
			for issueID, reason := range recoveries[key].SuppressedIssues {
				recovery.SuppressedIssues[issueID] = reason
			}
		}
		cloned[key] = recovery
	}
	return cloned
}
