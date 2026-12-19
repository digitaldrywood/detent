package orchestrator

import (
	"context"
	"log/slog"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type backendCredentialChangeReply struct {
	scheduled bool
	err       error
}

type backendCredentialChangeRequest struct {
	scope backendcapacity.Scope
	at    time.Time
	reply chan backendCredentialChangeReply
}

func (o *Orchestrator) BackendCredentialChanged(ctx context.Context, scope backendcapacity.Scope) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	request := backendCredentialChangeRequest{
		scope: scope.Normalize(),
		at:    o.clockNow(),
		reply: make(chan backendCredentialChangeReply, 1),
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-o.done:
		return false, ErrStopped
	case o.credentialChanges <- request:
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-o.done:
		return false, ErrStopped
	case result := <-request.reply:
		return result.scheduled, result.err
	}
}

func (o *Orchestrator) scheduleBackendCredentialProbe(ctx context.Context, state *State, scope backendcapacity.Scope, changedAt time.Time) (bool, error) {
	if state == nil {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if changedAt.IsZero() {
		changedAt = o.clockNow()
	}
	scope = scope.Normalize()
	clearedRunnerScoped := false
	for _, k := range sortedKeys(state.BackendOutages) {
		candidate := state.BackendOutages[k]
		if !candidate.RunnerScoped || !backendScopeMatchesIgnoringAccount(candidate.Scope, scope) {
			continue
		}
		delete(state.BackendOutages, k)
		delete(state.DispatchRecoveries, dispatchRecoveryBackendCapacity+":"+candidate.Scope.Key())
		releaseBackendCapacityRetries(state, candidate.Scope, changedAt)
		clearedRunnerScoped = true
		recordStateEvent(state, telemetry.ActivityEvent{
			At:      changedAt,
			Event:   "backend_capacity_credential_changed",
			Message: "backend " + candidate.Scope.BackendID + " credentials changed; runner-scoped outage cleared",
		})
		if o.logger != nil {
			telemetry.LogLifecycleMessage(o.logger, slog.LevelInfo, telemetry.LifecycleSafetyControl, "backend_capacity_credential_changed", "backend credentials changed during runner-scoped capacity outage", telemetry.LifecycleCorrelation{ProjectID: o.cfg.Project.ID},
				"backend_id", candidate.Scope.BackendID,
				"backend_kind", candidate.Scope.BackendKind,
				"provider", candidate.Scope.Provider,
			)
		}
	}
	var (
		key    string
		outage BackendOutage
		ok     bool
	)
	if client := o.providerOutageClient(); client != nil && !isGitHubCapacityOutage(BackendOutage{Scope: scope}) {
		writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		response, err := client.MutateProviderOutage(writeCtx, o.cfg.Project.ID, tracker.ProviderOutageMutation{
			Action: "credential_changed",
			Scope:  providerScopeFromBackend(scope),
		})
		cancel()
		if err != nil {
			return clearedRunnerScoped, err
		}
		if response.Outage == nil {
			o.syncProviderOutagesFromHub(ctx, state)
			return clearedRunnerScoped, nil
		}
		outage = backendOutageFromHub(*response.Outage, response.ServerTime, changedAt)
		key = outage.Scope.Normalize().Key()
		if state.BackendOutages == nil {
			state.BackendOutages = map[string]BackendOutage{}
		}
		state.BackendOutages[key] = outage
	} else {
		key, outage, ok = matchingBackendOutage(state.BackendOutages, scope)
		if !ok || providerOutageFromBackend(outage).ProbeClaimActive(outage.evaluationTime(changedAt)) {
			return clearedRunnerScoped, nil
		}
		outage.NextProbeAt = changedAt
		outage.ProbeAttempts = 0
		outage.ProbeClaimID = ""
		outage.ProbeIssueID = ""
		outage.ProbeRunnerID = ""
		outage.ProbeLeaseID = ""
		outage.ProbeFencingToken = 0
		outage.ProbeClaimedAt = time.Time{}
		outage.ProbeExpiresAt = time.Time{}
		state.BackendOutages[key] = outage
	}
	releaseBackendCapacityRetries(state, outage.Scope, changedAt)
	recordStateEvent(state, telemetry.ActivityEvent{
		At:      changedAt,
		Event:   "backend_capacity_credential_changed",
		Message: "backend " + outage.Scope.BackendID + " credentials changed; capacity probe scheduled",
	})
	if o.logger != nil {
		telemetry.LogLifecycleMessage(o.logger, slog.LevelInfo, telemetry.LifecycleSafetyControl, "backend_capacity_credential_changed", "backend credentials changed during capacity outage", telemetry.LifecycleCorrelation{ProjectID: o.cfg.Project.ID},
			"backend_id", outage.Scope.BackendID,
			"backend_kind", outage.Scope.BackendKind,
			"provider", outage.Scope.Provider,
			"probe_at", outage.NextProbeAt,
		)
	}
	return true, nil
}
