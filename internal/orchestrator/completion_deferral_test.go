package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/forgeavailability"
	"github.com/digitaldrywood/detent/internal/policy"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type completionLaneObservationConnector struct {
	*completionDeferralConnector
	laneErr error
}

func (c *completionLaneObservationConnector) CurrentLaneEntry(context.Context, connector.Issue) (connector.IssueStateTransition, bool, error) {
	return connector.IssueStateTransition{}, false, c.laneErr
}

func TestCompletionFenceDeferralOutcomes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		fenceErr      error
		retired       bool
		rejected      bool
		canonicalRead bool
		workerOutput  string
	}{
		{name: "canonical lane read unavailable", fenceErr: errors.New("canonical lane history unavailable"), canonicalRead: true},
		{name: "503", fenceErr: completionDeferralAvailabilityError()},
		{name: "worker output matching merge control marker", fenceErr: completionDeferralAvailabilityError(), workerOutput: "merge_control_checked_head"},
		{name: "403", fenceErr: &github.StatusError{StatusCode: 403, Err: github.ErrAuthenticationFailed}},
		{name: "primary rate limit", fenceErr: &github.StatusError{StatusCode: 429, Err: github.ErrRateLimited}},
		{name: "secondary rate limit", fenceErr: &github.StatusError{StatusCode: 403, Err: github.ErrRateLimited, RateLimitKind: "secondary"}},
		{name: "GraphQL quota", fenceErr: &github.GraphQLErrorList{Err: github.ErrRateLimited, Errors: []github.GraphQLError{{Type: "RATE_LIMITED", Message: "API rate limit exceeded"}}}},
		{name: "reserve exhausted", fenceErr: fmt.Errorf("completion lane: %w", connector.ErrResourceExhausted)},
		{name: "timeout", fenceErr: context.DeadlineExceeded},
		{name: "canceled read", fenceErr: context.Canceled},
		{name: "transport", fenceErr: errors.New("connection reset by peer")},
		{name: "retired native fencing token", fenceErr: fmt.Errorf("%w: stale_fencing_token", runpkg.ErrExecutionAuthorityUnavailable), retired: true},
		{name: "event rejected", fenceErr: completionDeferralRejection{tracker.PublicationRejection{Category: "event_validation", Field: "data.outcome"}}, rejected: true},
		{name: "runtime rejected", fenceErr: completionDeferralRejection{tracker.PublicationRejection{Category: "runtime_validation", Field: "data.runtime.activity"}}, rejected: true},
		{name: "execution rejected", fenceErr: completionDeferralRejection{tracker.PublicationRejection{Category: "execution_validation", Field: "data.finalization"}}, rejected: true},
		{name: "owner rejected", fenceErr: completionDeferralRejection{tracker.PublicationRejection{Category: "owner_validation", Field: "data.finalization"}}, rejected: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Date(2026, 8, 17, 19, 0, 0, 0, time.UTC)
			issue := completionDeferralIssue("issue-fence", "In Progress")
			tracker := &completionDeferralConnector{
				backendCapacityTestConnector: backendCapacityTestConnector{},
				issue:                        issue,
				firstErr:                     tt.fenceErr,
			}
			runtimeStore := &completionAttemptRecorder{}
			cfg := completionDeferralConfig()
			if tt.workerOutput != "" {
				cfg.Claiming.Enabled = true
			}
			var source connector.Connector = tracker
			if tt.canonicalRead {
				tracker.firstErr = nil
				source = &completionLaneObservationConnector{completionDeferralConnector: tracker, laneErr: tt.fenceErr}
			}
			orch := Orchestrator{cfg: cfg, connector: source, workAttempts: runtimeStore, now: func() time.Time { return now }}
			state := newState(cfg)
			attemptID := startCompletionDeferralAttempt(t, runtimeStore, issue, now)
			state.Running[issue.ID] = completionDeferralRunning(issue, attemptID, now)
			state.Claimed[issue.ID] = Claimed{Issue: cloneIssue(issue), ClaimedAt: now.Add(-time.Minute)}

			event := completionDeferralEvent(issue, attemptID, now)
			event.Result.Output = firstNonBlank(tt.workerOutput, event.Result.Output)
			orch.handleQueuedRunResults(t.Context(), &state, event)
			if tt.rejected {
				if len(state.deferredCompletions) != 0 || len(state.Retry) != 0 || len(state.Running) != 0 || len(state.Claimed) != 0 {
					t.Fatal("rejected completion retained live state")
				}
				receipt, err := runtimeStore.WorkAttempt(t.Context(), attemptID)
				if err != nil || receipt.TerminalState != store.WorkAttemptTerminalFailure || receipt.ErrorClass != "event_publication" || receipt.ErrorMessage != tt.fenceErr.Error() {
					t.Fatalf("rejected completion receipt = %+v, %v", receipt, err)
				}
				orch.retryDeferredCompletions(t.Context(), &state, now.Add(time.Hour))
				if tracker.fetchCount() != 1 {
					t.Fatal("rejected completion retried")
				}
				return
			}
			if tt.retired {
				if len(state.deferredCompletions) != 0 || len(state.Retry) != 0 || len(state.Running) != 0 || len(state.Claimed) != 0 {
					t.Fatal("obsolete native completion retained live state")
				}
				receipt, err := runtimeStore.WorkAttempt(t.Context(), attemptID)
				if err != nil || receipt.TerminalState != store.WorkAttemptTerminalAbandoned {
					t.Fatalf("obsolete native completion receipt = %+v, %v", receipt, err)
				}
				orch.retryDeferredCompletions(t.Context(), &state, now.Add(time.Hour))
				if tracker.fetchCount() != 1 {
					t.Fatal("retired token was retried")
				}
				return
			}

			record, deferred := state.deferredCompletions[issue.ID]
			if !deferred {
				t.Fatal("fence read failure did not defer completion")
			}
			if got := tracker.fetchCount(); got != 1 {
				t.Fatalf("completion fence fetches = %d, want 1", got)
			}
			receipt, err := runtimeStore.WorkAttempt(t.Context(), attemptID)
			if err != nil {
				t.Fatal(err)
			}
			if receipt.Status != store.WorkAttemptStatusActive || receipt.Phase != deferredCompletionPhase || receipt.WaitReason != connector.TrackerUnavailableCondition || receipt.NextAction != deferredCompletionNextAction {
				t.Fatalf("deferred work attempt = %#v, want active tracker wait", receipt)
			}
			if !receipt.LeaseExpiresAt.After(now) {
				t.Fatal("completion persistence removed its lease expiry")
			}
			if strings.Contains(receipt.WorkerMetadataJSON, `"lane_revocation"`) || len(tracker.comments) != 0 {
				t.Fatalf("unreadable fence produced a revocation: %s", receipt.WorkerMetadataJSON)
			}
			if !strings.Contains(record.Availability.Message, tt.fenceErr.Error()) {
				t.Fatalf("fence error = %q, want original error %v", record.Availability.Message, tt.fenceErr)
			}
			if record.Result.Output != event.Result.Output || record.Result.Tokens.TotalTokens != 37 {
				t.Fatalf("preserved result = %#v", record.Result)
			}
			snapshot := state.Snapshot(now)
			if len(snapshot.Queue) != 1 || snapshot.Queue[0].QueueState != telemetry.QueueStateWaitingOnTracker {
				t.Fatalf("snapshot queue = %#v, want waiting_on_tracker", snapshot.Queue)
			}
			if reason := knownDispatchWaitReason(issue, &state, nil, cfg.TerminalStates); reason != dispatchSkipRetryPending {
				t.Fatalf("dispatch while completion deferred = %q, want pending replay", reason)
			}
		})
	}
}

type completionDeferralRejection struct {
	rejection tracker.PublicationRejection
}

func (e completionDeferralRejection) Error() string {
	return e.rejection.DiagnosticError()
}

func (e completionDeferralRejection) NativeTerminalFailure() tracker.NativeTerminalFailure {
	return tracker.NativeTerminalFailure{Rejection: &e.rejection}
}

func TestDeferredCompletionRestartAndRecovery(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		recoveredState     string
		retryCount         int
		wantDeferred       bool
		wantTerminal       store.WorkAttemptTerminalState
		wantAcceptedTokens int64
		forgeClass         string
		approvalDenied     bool
		intakeOff          bool
		native             bool
		mixed              bool
		nativeAuthority    bool
		restoreError       error
		restoreTransient   bool
		wantRestores       int
		resumedPolicy      bool
		restartPolicy      bool
		longRetry          bool
		expired            bool
		recoveryWriteFails bool
	}{
		{name: "native orphan continuation retains claim policy", nativeAuthority: true, resumedPolicy: true, wantRestores: 1, recoveredState: "In Progress", retryCount: 1, wantTerminal: store.WorkAttemptTerminalSuccess, wantAcceptedTokens: 37},
		{name: "native orphan continuation after another policy change", nativeAuthority: true, resumedPolicy: true, restartPolicy: true, wantRestores: 1, recoveredState: "In Progress", retryCount: 1, wantTerminal: store.WorkAttemptTerminalSuccess, wantAcceptedTokens: 37},
		{name: "native final checkpoint authority survives restart", nativeAuthority: true, wantRestores: 1, recoveredState: "In Progress", retryCount: 2, wantTerminal: store.WorkAttemptTerminalSuccess, wantAcceptedTokens: 37},
		{name: "expired completion cannot publish", expired: true},
		{name: "non-native renewal outlasts original lease", longRetry: true, recoveredState: "In Progress", retryCount: 2, wantTerminal: store.WorkAttemptTerminalSuccess, wantAcceptedTokens: 37},
		{name: "fresh heartbeat manager renews after failed recovery write", longRetry: true, recoveryWriteFails: true, recoveredState: "In Progress", retryCount: 2, wantTerminal: store.WorkAttemptTerminalSuccess, wantAcceptedTokens: 37},
		{name: "native completion waits for restoration transport", longRetry: true, nativeAuthority: true, wantRestores: 2, restoreTransient: true, recoveredState: "In Progress", retryCount: 2, wantTerminal: store.WorkAttemptTerminalSuccess, wantAcceptedTokens: 37},
		{name: "invalid restored authority cannot release another claim", nativeAuthority: true, wantRestores: 2, restoreError: runpkg.ErrExecutionAuthorityUnavailable, recoveredState: "In Progress", retryCount: 1, wantTerminal: store.WorkAttemptTerminalAbandoned},
		{name: "intake off preserves deferred completion through restart", intakeOff: true, recoveredState: "In Progress", retryCount: 1, wantTerminal: store.WorkAttemptTerminalSuccess, wantAcceptedTokens: 37},
		{
			name:           "deferral survives restart",
			recoveredState: "In Progress",
			wantDeferred:   true,
		},
		{
			name:               "retry after recovery accepts intact lane",
			recoveredState:     "In Progress",
			retryCount:         1,
			wantTerminal:       store.WorkAttemptTerminalSuccess,
			wantAcceptedTokens: 37,
		},
		{
			name:               "retry after recovery honors observed lane",
			recoveredState:     "Todo",
			retryCount:         1,
			wantTerminal:       store.WorkAttemptTerminalSuccess,
			wantAcceptedTokens: 37,
		},
		{
			name:               "completion cannot be accepted twice",
			recoveredState:     "In Progress",
			retryCount:         2,
			wantTerminal:       store.WorkAttemptTerminalSuccess,
			wantAcceptedTokens: 37,
		},
		{name: "canonical server wrapper", recoveredState: "In Progress", retryCount: 1, wantTerminal: store.WorkAttemptTerminalCapacity, forgeClass: forgeavailability.ClassServer},
		{name: "native server wrapper", recoveredState: "In Progress", retryCount: 1, wantTerminal: store.WorkAttemptTerminalCapacity, forgeClass: forgeavailability.ClassServer, native: true},
		{name: "canonical mixed wrapper", recoveredState: "In Progress", retryCount: 1, wantTerminal: store.WorkAttemptTerminalCapacity, forgeClass: forgeavailability.ClassServer, mixed: true},
		{name: "native mixed wrapper", recoveredState: "In Progress", retryCount: 1, wantTerminal: store.WorkAttemptTerminalCapacity, forgeClass: forgeavailability.ClassServer, mixed: true, native: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Date(2026, 8, 17, 19, 30, 0, 0, time.UTC)
			issue := completionDeferralIssue("issue-restart", "In Progress")
			tracker := &completionDeferralConnector{
				backendCapacityTestConnector: backendCapacityTestConnector{},
				issue:                        issue,
				firstErr:                     completionDeferralAvailabilityError(),
			}
			cfg := completionDeferralConfig()
			cfg.ForgeHost = "github.com"
			var trackerOwner connector.Connector = tracker
			var nativeTracker *nativeWorkflowConnector
			if tt.native {
				nativeTracker = &nativeWorkflowConnector{autoPromoteTickConnector: &autoPromoteTickConnector{}, states: []connector.WorkflowState{
					{Name: "In Progress", Dispatchable: true, Transitions: []string{"Blocked", "Done"}},
					{Name: "Blocked"}, {Name: "Done", Terminal: true},
				}}
				trackerOwner = nativeTracker
			}
			initialStore := newRuntimeFixture()
			attemptID := startCompletionDeferralAttempt(t, initialStore, issue, now)
			initialOrch := Orchestrator{cfg: cfg, connector: trackerOwner, workAttempts: initialStore, now: func() time.Time { return now }}
			var initialAuthority *completionRestartScheduling
			if tt.nativeAuthority {
				initialAuthority = &completionRestartScheduling{hubSchedulingSource: &hubSchedulingSource{}, restored: true}
				initialAuthority.execution = &completionRestartExecution{owner: initialAuthority}
				initialOrch.scheduling = initialAuthority
			}
			initialOrch.localIntakeDisabled.Store(tt.intakeOff)
			initialState := newState(cfg)
			initialState.Running[issue.ID] = completionDeferralRunning(issue, attemptID, now)
			var claimPolicy, continuationPolicy policy.Descriptor
			if tt.resumedPolicy {
				claimPolicy = orchestratorTestAuthoredPolicy("claim workflow")
				running := initialState.Running[issue.ID]
				continuationPolicy = orchestratorTestAuthoredPolicy("original workflow")
				running.Policy = continuationPolicy
				running.ClaimPolicy = claimPolicy
				initialState.Running[issue.ID] = running
				initialOrch.cfg.Policy = claimPolicy
				cfg.Policy = claimPolicy
				if tt.restartPolicy {
					cfg.Policy = orchestratorTestAuthoredPolicy("restart workflow")
				}
			}
			initialState.Claimed[issue.ID] = Claimed{Issue: cloneIssue(issue), ClaimedAt: now.Add(-time.Minute)}
			event := completionDeferralEvent(issue, attemptID, now)
			if tt.nativeAuthority {
				event.Result.NativeChange = &runpkg.NativeChange{Error: "publication unavailable"}
			}
			if tt.forgeClass != "" {
				message := "HTTP 503: upstream unavailable"
				if tt.approvalDenied {
					message = "tool approval declined"
				}
				delivery := &runpkg.DeliverableRecoveryError{Branch: "detent/1869", Err: &runpkg.DeliverableCommandError{
					OperationClass: "pull_request", Operation: "gh pr create", Message: message, ApprovalDenied: tt.approvalDenied,
					Command: "command-only-unrecorded", Arguments: `{"head":"detent/1869"}`, Body: "opaque backend detail",
				}}
				event.Err = forgeavailability.NewError(forgeavailability.Scope{Host: "forge.example.test", Operation: "gh pr create"}, tt.forgeClass, delivery)
				if tt.mixed {
					event.Err = errors.Join(event.Err, runpkg.ErrWorkspacePreparation)
				}
				event.Result.FinalState = runpkg.FinalStateNeedsHumanAttention
				event.Result.FinalMessage = "May I merge?"
				event.Result.PullRequestHeadPushed = true
				event.Result.WorkspaceBranch = "detent/1869"
			}
			if tt.recoveryWriteFails {
				tracker.firstErr = nil
				initialOrch.deferTrackerUnavailableCompletion(t.Context(), &initialState, event, initialState.Running[issue.ID], &github.StatusError{RetryAfter: 11 * time.Minute})
			} else if tt.nativeAuthority {
				tracker.firstErr = nil
				initialOrch.deferTrackerUnavailableCompletion(t.Context(), &initialState, event, initialState.Running[issue.ID], completionDeferralAvailabilityError())
			} else {
				initialOrch.handleRunResult(t.Context(), &initialState, event)
			}

			var restartedStore store.WorkAttemptStore = initialStore
			var recovering *transientRecoveryWriteStore
			var confirmedExpiry time.Time
			if tt.recoveryWriteFails {
				saved, err := initialStore.WorkAttempt(t.Context(), attemptID)
				if err != nil {
					t.Fatal(err)
				}
				confirmedExpiry = saved.LeaseExpiresAt
				recovering = &transientRecoveryWriteStore{WorkAttemptStore: initialStore}
				restartedStore = recovering
			}
			recoveredIssue := cloneIssue(issue)
			recoveredIssue.State = tt.recoveredState
			tracker.setIssue(recoveredIssue)
			if nativeTracker != nil {
				nativeTracker.stateIssues = []connector.Issue{recoveredIssue}
			}
			restartAt := now.Add(2 * time.Minute)
			if tt.expired {
				restartAt = now.Add(time.Hour)
			}
			restartedOrch := Orchestrator{cfg: cfg, connector: trackerOwner, workAttempts: restartedStore, now: func() time.Time { return restartAt }}
			var restoredAuthority *completionRestartScheduling
			if tt.nativeAuthority {
				restoredAuthority = &completionRestartScheduling{hubSchedulingSource: &hubSchedulingSource{}, restoreError: tt.restoreError, restoreTransient: tt.restoreTransient, policy: claimPolicy}
				restoredAuthority.execution = &completionRestartExecution{owner: restoredAuthority}
				restartedOrch.scheduling = restoredAuthority
			}
			restartedOrch.heartbeats = newHeartbeatManager(cfg, trackerOwner, restartedStore, restartedOrch.now, nil, restartedOrch.scheduling)
			restartedOrch.localIntakeDisabled.Store(tt.intakeOff)
			restartedState := newState(cfg)
			restartedOrch.recoverDurableWorkAttempts(t.Context(), &restartedState, restartAt)

			if tt.expired {
				restartedOrch.retryDeferredCompletions(t.Context(), &restartedState, restartAt)
				if len(restartedState.deferredCompletions) != 0 || len(restartedOrch.heartbeats.targets) != 0 || restartedState.TokenTotals.TotalTokens != 0 {
					t.Fatal("expired authority renewed or published")
				}
				return
			}

			if _, ok := restartedState.deferredCompletions[issue.ID]; !ok {
				t.Fatalf("deferred completion missing after restart: %#v", restartedState.deferredCompletions)
			}
			if tt.resumedPolicy {
				record := restartedState.deferredCompletions[issue.ID]
				if record.Running.Policy.ID != continuationPolicy.ID || record.completion().Request.Policy.ID != record.Running.Policy.ID {
					t.Fatal("restored completion lost the continuation policy")
				}
			}
			if restartedState.UnsettledWork() != 1 || len(restartedState.Snapshot(restartAt).Running) != 0 {
				t.Fatal("restored completion must remain unsettled without running a provider")
			}
			if tt.restoreError == nil && !tt.restoreTransient {
				if target, ok := restartedOrch.heartbeats.targets[issue.ID]; !ok || target.workAttemptHeartbeat.Phase != deferredCompletionPhase {
					t.Fatal("restored completion lost its existing lease heartbeat owner")
				}
			}
			if retry, ok := restartedState.Retry[issue.ID]; !ok || !retry.CompletionDeferred {
				t.Fatalf("Retry[%q] = %#v, want recovered completion deferral", issue.ID, retry)
			}
			if recovering != nil {
				target := restartedOrch.heartbeats.targets[issue.ID]
				if recovering.heartbeatCalls != 1 || !target.attemptDeadline.Equal(confirmedExpiry) ||
					!restartedState.Retry[issue.ID].DueAt.After(confirmedExpiry) {
					t.Fatalf("recovery writes=%d, heartbeat deadline=%s, completion due=%s, want one failed write and renewal before %s",
						recovering.heartbeatCalls, target.attemptDeadline, restartedState.Retry[issue.ID].DueAt, confirmedExpiry)
				}
			}
			if tt.forgeClass != "" {
				decoded := restartedState.deferredCompletions[issue.ID].completion()
				availability, typed := forgeavailability.As(decoded.Err)
				if !typed || availability.Scope.Host != "forge.example.test" || availability.Scope.Operation != "gh pr create" || availability.Class != tt.forgeClass {
					t.Fatalf("restored worker availability = %+v, want original forge scope/class", availability)
				}
			}
			if _, ok := restartedState.Claimed[issue.ID]; !ok {
				t.Fatalf("Claimed[%q] missing after restart", issue.ID)
			}
			if reason := knownDispatchWaitReason(recoveredIssue, &restartedState, nil, cfg.TerminalStates); reason != dispatchSkipRetryPending {
				t.Fatalf("dispatch after restart = %q, want pending completion replay", reason)
			}
			if tt.retryCount > 1 {
				fetchesBeforeDuplicate := tracker.fetchCount()
				restartedOrch.handleRunResult(t.Context(), &restartedState, completionDeferralEvent(issue, attemptID, restartAt))
				if tracker.fetchCount() != fetchesBeforeDuplicate {
					t.Fatalf("duplicate delivery retried completion fence")
				}
				receipt, err := restartedStore.WorkAttempt(t.Context(), attemptID)
				if err != nil {
					t.Fatalf("WorkAttempt() after duplicate delivery error = %v", err)
				}
				if receipt.Status != store.WorkAttemptStatusActive || receipt.Phase != deferredCompletionPhase {
					t.Fatalf("duplicate delivery changed deferred receipt = %#v", receipt)
				}
			}

			if tt.restoreError != nil && len(restartedOrch.heartbeats.targets) != 0 {
				t.Fatal("invalid authority registered heartbeat renewal")
			}
			if tt.longRetry {
				if tt.restoreTransient {
					tracker.firstErr = completionDeferralAvailabilityError()
					if restartedOrch.retryDeferredCompletions(t.Context(), &restartedState, restartAt) {
						t.Fatal("publication unexpectedly settled during tracker outage")
					}
				}
				for renewal := range 3 {
					restartAt = restartAt.Add(4 * time.Minute)
					targets := restartedOrch.heartbeats.due(restartAt)
					if len(targets) != 1 {
						t.Fatalf("heartbeat targets = %d, want one verified completion", len(targets))
					}
					for _, target := range targets {
						restartedOrch.heartbeats.execute(t.Context(), target)
					}
					if recovering != nil && renewal == 0 {
						result := <-restartedOrch.heartbeats.results
						if !result.workAttemptRenewed || !restartAt.Before(confirmedExpiry) || !result.heartbeat.LeaseExpiresAt.After(confirmedExpiry) || len(restartedState.Completed) != 0 {
							t.Fatalf("renewal=%+v at %s, want renewal before %s with completion still deferred", result, restartAt, confirmedExpiry)
						}
					}
					restartedOrch.expireOrphanedWorkAttempts(t.Context(), &restartedState, restartAt)
				}
				if tt.nativeAuthority && restoredAuthority.renewals != 3 {
					t.Fatalf("native authority renewals = %d, want 3", restoredAuthority.renewals)
				}
				receipt, err := restartedStore.WorkAttempt(t.Context(), attemptID)
				if err != nil || !receipt.LeaseExpiresAt.After(restartAt) || receipt.Status != store.WorkAttemptStatusActive {
					t.Fatalf("deferred lease did not survive original expiry: %+v, %v", receipt, err)
				}
			}

			fetchesAfterFirstRetry := 0
			for retryIndex := range tt.retryCount {
				if ok := restartedOrch.retryDeferredCompletions(t.Context(), &restartedState, restartAt); !ok {
					t.Fatal("retryDeferredCompletions() = false, want completed fence decision")
				}
				if retryIndex == 0 {
					fetchesAfterFirstRetry = tracker.fetchCount()
				}
			}
			if tt.retryCount > 1 && tracker.fetchCount() != fetchesAfterFirstRetry {
				t.Fatalf("completion fence fetches after duplicate retry = %d, want unchanged %d", tracker.fetchCount(), fetchesAfterFirstRetry)
			}

			receipt, err := restartedStore.WorkAttempt(t.Context(), attemptID)
			if err != nil {
				t.Fatalf("WorkAttempt() error = %v", err)
			}
			if tt.wantDeferred {
				if receipt.Status != store.WorkAttemptStatusActive || receipt.Phase != deferredCompletionPhase {
					t.Fatalf("restarted receipt = %#v, want active completion deferral", receipt)
				}
				return
			}
			if receipt.TerminalState != tt.wantTerminal {
				t.Fatalf("terminal state = %q, want %q", receipt.TerminalState, tt.wantTerminal)
			}
			if tt.forgeClass != "" {
				wantClass := tt.forgeClass
				if tt.approvalDenied {
					wantClass = forgeavailability.ClassWorkerGitHubCredentialUnavailable
				}
				retry := restartedState.Retry[issue.ID]
				condition := restartedState.ForgeUnavailable["forge.example.test"]
				if receipt.ErrorClass != forgeUnavailableErrorClass || !allowanceInfrastructureAttempt(receipt) || !retry.ForgeUnavailable || retry.Attempt != 2 || retry.ForgeRetry == nil || retry.ForgeRetry.Branch != "detent/1869" || !retry.ForgeRetry.WorkProductPushed || condition.Operation != "gh pr create" || condition.ErrorClass != wantClass {
					t.Fatalf("receipt = %+v, retry = %+v, condition = %+v, want same-attempt instance %s wait", receipt, retry, condition, wantClass)
				}
				if _, blocked := restartedState.Blocked[issue.ID]; blocked {
					t.Fatal("instance outage became a human hold")
				}
				if nativeTracker != nil && (len(nativeTracker.updates) != 0 || len(nativeTracker.comments) != 0) || len(tracker.updates) != 0 || len(tracker.comments) != 0 {
					t.Fatal("instance outage mutated tracker state")
				}
			}
			if _, ok := restartedState.deferredCompletions[issue.ID]; ok {
				t.Fatalf("deferred completion remains after fence decision")
			}
			if restartedState.TokenTotals.TotalTokens != tt.wantAcceptedTokens {
				t.Fatalf("accepted tokens = %d, want %d", restartedState.TokenTotals.TotalTokens, tt.wantAcceptedTokens)
			}
			if recovering != nil && recovering.completions != 1 {
				t.Fatalf("durable completions = %d, want one", recovering.completions)
			}
			if tt.nativeAuthority {
				wantPrepared, wantReleases := 1, 1
				if tt.restoreError != nil {
					wantPrepared, wantReleases = 0, 0
				}
				if restoredAuthority.restores != tt.wantRestores || restoredAuthority.prepared != wantPrepared || restoredAuthority.releases != wantReleases || restartedState.UnsettledWork() != 0 {
					t.Fatalf("native completion ownership: %+v", restoredAuthority)
				}
			}
		})
	}
}

type transientRecoveryWriteStore struct {
	store.WorkAttemptStore
	heartbeatCalls int
	completions    int
}

func (s *transientRecoveryWriteStore) RecordWorkAttemptHeartbeat(ctx context.Context, heartbeat store.WorkAttemptHeartbeat) error {
	s.heartbeatCalls++
	if s.heartbeatCalls == 1 {
		return errors.New("recovery persistence unavailable")
	}
	return s.WorkAttemptStore.RecordWorkAttemptHeartbeat(ctx, heartbeat)
}

func (s *transientRecoveryWriteStore) CompleteWorkAttempt(ctx context.Context, completion store.WorkAttemptCompletion) error {
	s.completions++
	return s.WorkAttemptStore.CompleteWorkAttempt(ctx, completion)
}

func TestNativeCompletionHandoffSurvivesRestart(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		humanReview bool
		runFailed   bool
		retryRead   bool
		output      string
	}{
		{name: "failed worker release", humanReview: true, runFailed: true},
		{name: "failed worker retry handoff", runFailed: true, retryRead: true},
		{name: "no product retry handoff with worker output matching merge control marker", retryRead: true, output: "merge_control_checked_head"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Date(2026, 10, 23, 5, 49, 19, 0, time.UTC)
			issue := connector.NewIssue()
			issue.ID, issue.Identifier, issue.State = "native-item", "example-org/example-project#1", "In Progress"
			cfg := completionDeferralConfig()
			cfg.ActiveStates = []string{"Todo", "In Progress", "Rework"}
			cfg.AutoPromote.HumanReview = &tt.humanReview
			cfg.AutoPromote.SourceState = "In Review"
			cfg = normalizeConfig(cfg)
			tick := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
			native := &nativeWorkflowConnector{autoPromoteTickConnector: tick, states: []connector.WorkflowState{
				{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "In Review"}},
				{Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "In Review"}},
				{Name: "In Review"}, {Name: "Done", Terminal: true},
			}}
			initialStore := newRuntimeFixture()
			attemptID := startCompletionDeferralAttempt(t, initialStore, issue, now)
			other := connector.NewIssue()
			other.ID = "unrelated-item"
			otherID := startCompletionDeferralAttempt(t, initialStore, other, now)
			if err := initialStore.CompleteWorkAttempt(t.Context(), store.WorkAttemptCompletion{AttemptID: otherID, CompletedAt: now, TerminalState: store.WorkAttemptTerminalSuccess}); err != nil {
				t.Fatal(err)
			}
			authority := &completionRestartScheduling{hubSchedulingSource: &hubSchedulingSource{}, restored: true}
			authority.execution = &completionRestartExecution{owner: authority}
			if tt.retryRead {
				reads := 0
				native.beforeStates = func() {
					reads++
					if reads == 2 {
						native.statesErr = completionDeferralAvailabilityError()
					}
				}
			} else {
				authority.releaseError = completionDeferralAvailabilityError()
			}
			orch := Orchestrator{cfg: cfg, connector: native, workAttempts: initialStore, scheduling: authority, now: func() time.Time { return now }}
			state := newState(cfg)
			state.Running[issue.ID] = completionDeferralRunning(issue, attemptID, now)
			state.Claimed[issue.ID] = Claimed{Issue: issue}
			event := completionDeferralEvent(issue, attemptID, now)
			event.Result.Output = firstNonBlank(tt.output, event.Result.Output)
			event.Result.TurnStarted = true
			if tt.runFailed {
				event.Err = errors.New("native worker interrupted")
				event.Result.FinalState = runpkg.FinalStateFailed
			}
			running := state.Running[issue.ID]
			running.TurnCount, running.Tokens = 1, event.Result.Tokens
			if !orch.completeNativeChangeRun(t.Context(), &state, event, running, event.Result.FinalState) {
				t.Fatal("native completion was not handled")
			}
			record, deferred := state.deferredCompletions[issue.ID]
			receipt, err := initialStore.WorkAttempt(t.Context(), attemptID)
			if err != nil {
				t.Fatal(err)
			}
			if !deferred || !record.Persisted {
				t.Fatalf("native handoff did not durably defer: deferred=%t persisted=%t receipt_status=%s completed_at=%s", deferred, record.Persisted, receipt.Status, receipt.CompletedAt)
			}
			if receipt.Status != store.WorkAttemptStatusActive || !receipt.CompletedAt.IsZero() || receipt.Phase != deferredCompletionPhase {
				t.Fatalf("still-deferable receipt was terminalized: %+v", receipt)
			}
			restartedStore := initialStore
			native.beforeStates, native.statesErr = nil, nil
			restored := &completionRestartScheduling{hubSchedulingSource: &hubSchedulingSource{}}
			restored.execution = &completionRestartExecution{owner: restored}
			restartAt := now.Add(time.Minute)
			restarted := Orchestrator{cfg: cfg, connector: native, workAttempts: restartedStore, scheduling: restored, now: func() time.Time { return restartAt }}
			recovered := newState(cfg)
			restarted.recoverDurableWorkAttempts(t.Context(), &recovered, restartAt)
			saved, ok := recovered.deferredCompletions[issue.ID]
			if !ok || len(recovered.deferredCompletions) != 1 || len(recovered.Running) != 0 {
				t.Fatal("restart lost pending completion or restored an unrelated terminal attempt")
			}
			if saved.Request.WorkAttemptID != attemptID || saved.Request.Generation != 7 || saved.Result.DiffStats.TreeSHA != "committed-tree" || saved.Running.CompletionSourceStart.Fingerprint.WorkspaceTree != "dispatch-tree" || !saved.CompletedAt.Equal(event.CompletedAt) || saved.Error != errorString(event.Err) {
				t.Fatalf("restart changed completion ownership or source: %+v", saved)
			}
			restartAt = now.Add(2 * time.Minute)
			for range 2 {
				if !restarted.retryDeferredCompletions(t.Context(), &recovered, restartAt) {
					t.Fatal("recovered handoff did not settle")
				}
			}
			receipt, err = restartedStore.WorkAttempt(t.Context(), attemptID)
			if err != nil {
				t.Fatal(err)
			}
			wantTerminal := store.WorkAttemptTerminalSuccess
			if tt.runFailed {
				wantTerminal = store.WorkAttemptTerminalFailure
			}
			if receipt.TerminalState != wantTerminal || !receipt.CompletedAt.Equal(event.CompletedAt) || receipt.Phase == deferredCompletionPhase || restored.restores != 1 || restored.releases != 1 || restored.prepared != 0 || len(recovered.deferredCompletions) != 0 || len(recovered.Running) != 0 || len(recovered.Completed) != 0 || recovered.TokenTotals.TotalTokens != 37 {
				t.Fatalf("completion did not settle once with original outcome: receipt=%+v restores=%d releases=%d prepared=%d deferred=%d running=%d completed=%d tokens=%d", receipt, restored.restores, restored.releases, restored.prepared, len(recovered.deferredCompletions), len(recovered.Running), len(recovered.Completed), recovered.TokenTotals.TotalTokens)
			}
			otherReceipt, err := restartedStore.WorkAttempt(t.Context(), otherID)
			if err != nil || otherReceipt.TerminalState != store.WorkAttemptTerminalSuccess || !otherReceipt.CompletedAt.Equal(now) {
				t.Fatalf("unrelated terminal history changed: %+v, %v", otherReceipt, err)
			}
			after := newState(cfg)
			restarted.recoverDurableWorkAttempts(t.Context(), &after, restartAt)
			if len(after.deferredCompletions) != 0 {
				t.Fatal("settled completion replayed after another restart")
			}
		})
	}
}

type completionRestartScheduling struct {
	*hubSchedulingSource
	restored         bool
	restores         int
	prepared         int
	renewals         int
	restoreError     error
	restoreTransient bool
	policy           policy.Descriptor
}

func (s *completionRestartScheduling) RenewClaim(_ context.Context, _ string, _ time.Time) (Claimed, error) {
	if !s.restored {
		return Claimed{}, ErrSchedulingClaimLost
	}
	s.renewals++
	return Claimed{}, nil
}

func (s *completionRestartScheduling) RestoreCompletion(_ context.Context, request SchedulingRequest, issue connector.Issue, saved json.RawMessage) (Claimed, error) {
	s.restores++
	if s.policy.ID != "" && request.Policy.ID != s.policy.ID {
		return Claimed{}, runpkg.ErrExecutionAuthorityUnavailable
	}
	if s.restoreError != nil {
		return Claimed{}, s.restoreError
	}
	if s.restoreTransient && s.restores == 1 {
		return Claimed{}, completionDeferralAvailabilityError()
	}
	if string(saved) != `{"attempt":"native-attempt","checkpoint":"final","diff_sequence":3}` {
		return Claimed{}, runpkg.ErrExecutionAuthorityUnavailable
	}
	s.restored = true
	return Claimed{Issue: issue}, nil
}

type completionRestartExecution struct {
	nativeCompletionPublisher
	owner *completionRestartScheduling
}

func (e *completionRestartExecution) Validate(context.Context) error {
	if !e.owner.restored {
		return runpkg.ErrExecutionAuthorityUnavailable
	}
	return nil
}

func (e *completionRestartExecution) CompletionState() json.RawMessage {
	return json.RawMessage(`{"attempt":"native-attempt","checkpoint":"final","diff_sequence":3}`)
}

func (e *completionRestartExecution) PrepareFinish(ctx context.Context, _, _ string, _ *tracker.NativeTerminalFailure) error {
	if err := e.Validate(ctx); err != nil {
		return err
	}
	e.owner.prepared++
	return nil
}

type completionDeferralConnector struct {
	backendCapacityTestConnector
	mu       sync.Mutex
	issue    connector.Issue
	firstErr error
	fetches  int
}

func (c *completionDeferralConnector) FetchIssueStatesByIDs(context.Context, []string) ([]connector.Issue, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fetches++
	if c.fetches == 1 && c.firstErr != nil {
		return nil, c.firstErr
	}
	return []connector.Issue{cloneIssue(c.issue)}, nil
}

func (c *completionDeferralConnector) fetchCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fetches
}

func (c *completionDeferralConnector) setIssue(issue connector.Issue) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.issue = cloneIssue(issue)
}

func completionDeferralAvailabilityError() error {
	return connector.NewTrackerAvailabilityError(connector.TrackerAvailabilityScope{
		Connector:          "github",
		Endpoint:           "https://api.github.test/graphql",
		Operation:          "issue_lookup",
		CredentialIdentity: "github-rest:test",
	}, connector.TrackerAvailabilityClassServer, errors.New("upstream returned status 503"))
}

func completionDeferralConfig() Config {
	return normalizeConfig(Config{
		Project:                scheduler.ProjectCandidate{ID: "detent"},
		PollInterval:           time.Minute,
		ContinuationRetryDelay: time.Minute,
		ActiveStates:           []string{"In Progress"},
		TerminalStates:         []string{"Done"},
		MaxConcurrentAgents:    1,
		FailureRetryBaseDelay:  time.Minute,
		MaxRetryBackoff:        time.Minute,
		OverloadRetryDelay:     time.Minute,
	})
}

func completionDeferralIssue(id string, state string) connector.Issue {
	issue := connector.NewIssue()
	issue.ID = id
	issue.Identifier = "digitaldrywood/detent#1869"
	issue.Title = "Defer completion fence"
	issue.URL = "https://github.com/digitaldrywood/detent/issues/1869"
	issue.State = state
	return issue
}

func completionDeferralRunning(issue connector.Issue, attemptID int64, now time.Time) Running {
	return Running{
		Issue:                 cloneIssue(issue),
		CompletionSourceStart: completionSourceStartRecord{Captured: true, Fingerprint: completionSourceFingerprint{WorkspaceTree: "dispatch-tree"}},
		Attempt:               2,
		WorkAttemptID:         attemptID,
		Generation:            7,
		Mode:                  runpkg.RunModeImplement,
		StartedAt:             now.Add(-time.Minute),
		WorkerHost:            "worker-a",
	}
}

func completionDeferralEvent(issue connector.Issue, attemptID int64, now time.Time) runpkg.Completion {
	return runpkg.Completion{
		IssueID: issue.ID,
		Request: runpkg.RunRequest{
			ProjectID:     "detent",
			Issue:         cloneIssue(issue),
			Attempt:       2,
			WorkAttemptID: attemptID,
			Generation:    7,
			Mode:          runpkg.RunModeImplement,
			StartedAt:     now.Add(-time.Minute),
			WorkerHost:    "worker-a",
		},
		Result: runpkg.RunResult{
			FinalState: runpkg.FinalStateCompleted,
			Output:     "validated completion",
			Tokens:     runpkg.TokenTotals{InputTokens: 25, OutputTokens: 12, TotalTokens: 37},
			DiffStats:  runpkg.DiffStats{TreeSHA: "committed-tree", FilesChanged: 2, AddedLines: 8, RemovedLines: 3, Status: "clean"},
		},
		CompletedAt: now,
	}
}

func startCompletionDeferralAttempt(t *testing.T, runtimeStore store.WorkAttemptStore, issue connector.Issue, now time.Time) int64 {
	t.Helper()
	attemptID, err := runtimeStore.StartWorkAttempt(t.Context(), store.WorkAttemptStart{
		ProjectID:      "detent",
		IssueID:        issue.ID,
		Identifier:     issue.Identifier,
		IssueURL:       issue.URL,
		WorkerType:     "implement",
		WorkerHost:     "worker-a",
		Lane:           issue.State,
		AttemptNumber:  2,
		StartedAt:      now.Add(-time.Minute),
		LeaseExpiresAt: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("StartWorkAttempt() error = %v", err)
	}
	return attemptID
}

func TestCompletionFenceUnchangedOrUnknownLaneDefers(t *testing.T) {
	t.Parallel()
	for _, lane := range []string{""} {
		t.Run(lane, func(t *testing.T) {
			now := time.Now().UTC()
			issue := completionDeferralIssue("unchanged", lane)
			cfg := completionDeferralConfig()
			tracker := &completionDeferralConnector{issue: issue}
			attempts := &recordingWorkAttemptStore{}
			orch := Orchestrator{cfg: cfg, connector: tracker, workAttempts: attempts, now: func() time.Time { return now }}
			state := newState(cfg)
			state.Running[issue.ID] = completionDeferralRunning(issue, 2297, now)
			orch.handleRunResult(t.Context(), &state, completionDeferralEvent(issue, 2297, now))
			if len(state.deferredCompletions) != 1 || len(attempts.completions) != 0 || len(tracker.comments) != 0 {
				t.Fatal("unchanged or unknown lane finalized as revoked")
			}
		})
	}
}

func TestCompletionFenceRateLimitDeadlineSurvivesRestart(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		after time.Duration
		reset time.Duration
		want  time.Duration
	}{
		{name: "reset", reset: time.Hour, want: time.Hour},
		{name: "secondary backoff", after: 10 * time.Minute, want: 10 * time.Minute},
		{name: "later reset", after: time.Minute, reset: time.Hour, want: time.Hour},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now().UTC()
			issue := completionDeferralIssue("quota", "In Progress")
			cfg := completionDeferralConfig()
			tracker := &completionDeferralConnector{issue: issue, firstErr: &github.StatusError{Err: github.ErrRateLimited, StatusCode: 429, RetryAfter: tt.after, ResetAt: now.Add(tt.reset)}}
			backend := newRuntimeFixture()
			id := startCompletionDeferralAttempt(t, backend, issue, now)
			orch := Orchestrator{cfg: cfg, connector: tracker, workAttempts: backend, now: func() time.Time { return now }}
			state := newState(cfg)
			state.Running[issue.ID] = completionDeferralRunning(issue, id, now)
			orch.handleRunResult(t.Context(), &state, completionDeferralEvent(issue, id, now))
			recovered := newState(cfg)
			orch.recoverDurableWorkAttempts(t.Context(), &recovered, now.Add(time.Second))
			if got := recovered.Retry[issue.ID].DueAt; !got.Equal(now.Add(tt.want)) {
				t.Fatalf("retry = %s, want %s", got, now.Add(tt.want))
			}
			orch.retryDeferredCompletions(t.Context(), &recovered, now.Add(tt.want-time.Second))
			if tracker.fetchCount() != 1 {
				t.Fatal("fence retried before quota recovered")
			}
		})
	}
}

func TestCompletionFenceMissingLaneDefers(t *testing.T) {
	t.Parallel()
	for _, returnedID := range []string{"", "missing-lane"} {
		t.Run(returnedID, func(t *testing.T) {
			now := time.Now().UTC()
			issue := completionDeferralIssue("missing-lane", "In Progress")
			cfg := completionDeferralConfig()
			tracker := &completionDeferralConnector{issue: connector.Issue{ID: returnedID}}
			attempts := &recordingWorkAttemptStore{}
			orch := Orchestrator{cfg: cfg, connector: tracker, workAttempts: attempts, now: func() time.Time { return now }}
			state := newState(cfg)
			state.Running[issue.ID] = completionDeferralRunning(issue, 2297, now)
			orch.handleRunResult(t.Context(), &state, completionDeferralEvent(issue, 2297, now))
			if len(state.deferredCompletions) != 1 || len(attempts.completions) != 0 {
				t.Fatal("missing tracker lane did not defer completion")
			}
		})
	}
}

func TestDeferredCompletionsRetryIndependently(t *testing.T) {
	t.Parallel()

	unavailable := completionDeferralAvailabilityError()
	superseded := runpkg.ErrExecutionAuthorityUnavailable
	tests := []struct {
		name        string
		restore     map[string]error
		wantSettled bool
		wantPending []string
	}{
		{name: "unavailable first record does not starve a superseded one", restore: map[string]error{"issue-a": unavailable, "issue-b": superseded}, wantPending: []string{"issue-a"}},
		{name: "superseded first record does not stop later records", restore: map[string]error{"issue-a": superseded, "issue-b": superseded}, wantSettled: true},
		{name: "every unavailable record backs off on its own", restore: map[string]error{"issue-a": unavailable, "issue-b": unavailable}, wantPending: []string{"issue-a", "issue-b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 10, 8, 8, 0, 0, 0, time.UTC)
			cfg := completionDeferralConfig()
			source := &perIssueRestoreScheduling{hubSchedulingSource: &hubSchedulingSource{}, errs: tt.restore}
			orch := Orchestrator{cfg: cfg, connector: &backendCapacityTestConnector{}, scheduling: source, now: func() time.Time { return now }}
			state := newState(cfg)
			for id := range tt.restore {
				issue := completionDeferralIssue(id, "In Progress")
				state.deferredCompletions[id] = deferredCompletion{Schema: deferredCompletionSchema, Running: completionDeferralRunning(issue, 0, now), Persisted: true}
				state.Retry[id] = Retry{Issue: issue, DueAt: now, CompletionDeferred: true, TrackerUnavailable: true}
			}

			if settled := orch.retryDeferredCompletions(t.Context(), &state, now); settled != tt.wantSettled {
				t.Fatalf("retryDeferredCompletions() = %t, want %t", settled, tt.wantSettled)
			}
			if len(source.restored) != len(tt.restore) {
				t.Fatalf("restored %v, want every due record attempted once", source.restored)
			}
			pending := sortedKeys(state.deferredCompletions)
			if strings.Join(pending, ",") != strings.Join(tt.wantPending, ",") {
				t.Fatalf("pending deferrals = %v, want %v", pending, tt.wantPending)
			}
			for _, id := range tt.wantPending {
				if due := state.Retry[id].DueAt; !due.Equal(now.Add(cfg.PollInterval)) {
					t.Fatalf("Retry[%q].DueAt = %v, want one poll interval later", id, due)
				}
			}
		})
	}
}

type perIssueRestoreScheduling struct {
	*hubSchedulingSource
	errs     map[string]error
	restored []string
}

func (s *perIssueRestoreScheduling) RestoreCompletion(_ context.Context, _ SchedulingRequest, issue connector.Issue, _ json.RawMessage) (Claimed, error) {
	s.restored = append(s.restored, issue.ID)
	return Claimed{}, s.errs[issue.ID]
}

type completionAttemptRecorder struct {
	recordingWorkAttemptStore
	attempt store.WorkAttempt
}

func (s *completionAttemptRecorder) StartWorkAttempt(ctx context.Context, start store.WorkAttemptStart) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.attempt.ID != 0 {
		return 0, errors.New("unexpected additional fixture attempt")
	}
	id, err := s.recordingWorkAttemptStore.StartWorkAttempt(ctx, start)
	if err != nil {
		return 0, err
	}
	s.attempt = store.WorkAttempt{
		ID: id, ProjectID: start.ProjectID, IssueID: start.IssueID, Identifier: start.Identifier,
		IssueURL: start.IssueURL, WorkerType: start.WorkerType, WorkerHost: start.WorkerHost,
		Lane: start.Lane, AttemptNumber: start.AttemptNumber, StartedAt: start.StartedAt,
		Status: store.WorkAttemptStatusActive, HeartbeatAt: start.StartedAt, LeaseExpiresAt: start.LeaseExpiresAt,
	}
	return id, nil
}

func (s *completionAttemptRecorder) WorkAttempt(ctx context.Context, id int64) (store.WorkAttempt, error) {
	if err := ctx.Err(); err != nil {
		return store.WorkAttempt{}, err
	}
	if id <= 0 || id != s.attempt.ID {
		return store.WorkAttempt{}, store.ErrNotFound
	}
	return s.attempt, nil
}

func (s *completionAttemptRecorder) RecordWorkAttemptHeartbeat(ctx context.Context, heartbeat store.WorkAttemptHeartbeat) error {
	if _, err := s.WorkAttempt(ctx, heartbeat.AttemptID); err != nil {
		return err
	}
	if err := s.recordingWorkAttemptStore.RecordWorkAttemptHeartbeat(ctx, heartbeat); err != nil {
		return err
	}
	s.attempt.HeartbeatAt, s.attempt.LeaseExpiresAt = heartbeat.HeartbeatAt, heartbeat.LeaseExpiresAt
	s.attempt.Phase, s.attempt.WaitReason, s.attempt.NextAction = heartbeat.Phase, heartbeat.WaitReason, heartbeat.NextAction
	s.attempt.ErrorClass, s.attempt.ErrorMessage = heartbeat.ErrorClass, heartbeat.ErrorMessage
	s.attempt.WorkerMetadataJSON = heartbeat.WorkerMetadataJSON
	return nil
}

func (s *completionAttemptRecorder) CompleteWorkAttempt(ctx context.Context, completion store.WorkAttemptCompletion) error {
	if _, err := s.WorkAttempt(ctx, completion.AttemptID); err != nil {
		return err
	}
	if err := s.recordingWorkAttemptStore.CompleteWorkAttempt(ctx, completion); err != nil {
		return err
	}
	s.attempt.Status, s.attempt.TerminalState = completion.Status, completion.TerminalState
	s.attempt.CompletedAt, s.attempt.Phase = completion.CompletedAt, completion.Phase
	s.attempt.ErrorClass, s.attempt.ErrorMessage = completion.ErrorClass, completion.ErrorMessage
	s.attempt.WaitReason, s.attempt.NextAction = completion.WaitReason, completion.NextAction
	s.attempt.WorkerMetadataJSON = completion.WorkerMetadataJSON
	return nil
}

type deferredUsageExecution struct {
	mu          sync.Mutex
	outage      bool
	recordErr   error
	attempts    []tracker.NativeUsage
	charges     map[string]tracker.NativeUsage
	chargeCount int
	finishCalls int
}

func (e *deferredUsageExecution) Guard(ctx context.Context) (context.Context, func(), error) {
	return ctx, func() {}, nil
}
func (e *deferredUsageExecution) Validate(context.Context) error { return nil }
func (e *deferredUsageExecution) Start(context.Context, tracker.NativeExecutionIdentity) error {
	return nil
}
func (e *deferredUsageExecution) Checkpoint(context.Context, tracker.NativeCheckpoint) error {
	return nil
}
func (e *deferredUsageExecution) Recovery() tracker.NativeRecovery { return tracker.NativeRecovery{} }
func (e *deferredUsageExecution) PrepareFinish(context.Context, string, string, *tracker.NativeTerminalFailure) error {
	return nil
}
func (e *deferredUsageExecution) Finish(context.Context, string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.finishCalls++
	return nil
}
func (e *deferredUsageExecution) RecordUsage(_ context.Context, entry tracker.NativeUsage) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.attempts = append(e.attempts, entry)
	if e.outage {
		return io.ErrUnexpectedEOF
	}
	if e.recordErr != nil {
		return e.recordErr
	}
	if e.charges == nil {
		e.charges = make(map[string]tracker.NativeUsage)
	}
	key := entry.Provider + "\x00" + entry.Model + "\x00" + entry.SourceID
	if _, exists := e.charges[key]; !exists {
		e.chargeCount++
	}
	e.charges[key] = entry
	return nil
}

type deferredUsageScheduling struct {
	execution *deferredUsageExecution
}

func (s *deferredUsageScheduling) HeartbeatInterval() time.Duration { return time.Minute }
func (s *deferredUsageScheduling) FetchCandidateIssues(context.Context, SchedulingRequest) ([]connector.Issue, error) {
	return nil, nil
}
func (s *deferredUsageScheduling) AdoptClaim(_ context.Context, issue connector.Issue, at time.Time) (Claimed, error) {
	return Claimed{Issue: issue, ClaimedAt: at}, nil
}
func (s *deferredUsageScheduling) RenewClaim(_ context.Context, _ string, at time.Time) (Claimed, error) {
	return Claimed{ClaimedAt: at}, nil
}
func (s *deferredUsageScheduling) ReleaseClaim(ctx context.Context, _ string, _ string) error {
	return s.execution.Finish(ctx, "succeeded")
}
func (s *deferredUsageScheduling) RunExecution(string) runpkg.Execution {
	return s.execution
}

func TestDeferredCompletionReconcilesPendingUsage(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 17, 19, 0, 0, 0, time.UTC)
	issue := completionDeferralIssue("issue-usage-defer", "In Progress")
	source := &completionDeferralConnector{issue: issue}
	runtimeStore := &completionAttemptRecorder{}
	cfg := completionDeferralConfig()
	exec := &deferredUsageExecution{outage: true}
	sched := &deferredUsageScheduling{execution: exec}
	orch := Orchestrator{cfg: cfg, connector: source, scheduling: sched, workAttempts: runtimeStore, now: func() time.Time { return now }}
	state := newState(cfg)
	attemptID := startCompletionDeferralAttempt(t, runtimeStore, issue, now)
	state.Running[issue.ID] = completionDeferralRunning(issue, attemptID, now)
	state.Claimed[issue.ID] = Claimed{Issue: cloneIssue(issue), ClaimedAt: now.Add(-time.Minute)}

	pendingEntry := tracker.NativeUsage{
		Provider:  "codex",
		Model:     "model-a",
		SourceID:  "session_42",
		UsageKind: "incremental",
		Revision:  1,
		Input:     120,
		Output:    30,
		Currency:  "USD",
	}
	event := completionDeferralEvent(issue, attemptID, now)
	event.Request.Execution = exec
	event.Request.DeferExecutionFinish = true
	event.Result.FinalMessage = "implemented cleanly"
	event.Result.PendingUsage = []tracker.NativeUsage{pendingEntry}
	event.Err = &runpkg.PendingUsageError{Err: io.ErrUnexpectedEOF}

	orch.handleQueuedRunResults(t.Context(), &state, event)

	record, deferred := state.deferredCompletions[issue.ID]
	if !deferred {
		t.Fatal("expected completion to be deferred during sustained usage outage")
	}
	if record.Error != "" {
		t.Fatalf("deferred record.Error = %q, want empty", record.Error)
	}
	if record.Result.FinalMessage != "implemented cleanly" || len(record.Result.PendingUsage) != 1 {
		t.Fatalf("deferred record.Result = %+v, want preserved output and 1 pending usage", record.Result)
	}
	if exec.finishCalls != 0 || exec.chargeCount != 0 {
		t.Fatalf("during outage: finishCalls=%d chargeCount=%d, want 0/0", exec.finishCalls, exec.chargeCount)
	}

	exec.mu.Lock()
	exec.outage = false
	exec.mu.Unlock()

	orch.retryDeferredCompletions(t.Context(), &state, now.Add(time.Minute))

	if len(state.deferredCompletions) != 0 {
		t.Fatalf("deferred completions remaining = %d, want 0", len(state.deferredCompletions))
	}
	if exec.chargeCount != 1 || exec.finishCalls != 1 {
		t.Fatalf("after recovery: chargeCount=%d finishCalls=%d, want 1/1", exec.chargeCount, exec.finishCalls)
	}
	got := exec.charges["codex\x00model-a\x00session_42"]
	if got.Input != 120 || got.Output != 30 || got.Revision != 1 {
		t.Fatalf("reconciled charge = %+v, want input=120 output=30 revision=1", got)
	}

	t.Run("plan mode reconciles pending usage before preserving plan disposition", func(t *testing.T) {
		t.Parallel()
		planIssue := completionDeferralIssue("issue-usage-plan", "In Progress")
		planSource := &completionDeferralConnector{issue: planIssue}
		planStore := &completionAttemptRecorder{}
		planCfg := completionDeferralConfig()
		planExec := &deferredUsageExecution{outage: true}
		planSched := &deferredUsageScheduling{execution: planExec}
		planOrch := Orchestrator{cfg: planCfg, connector: planSource, scheduling: planSched, workAttempts: planStore, now: func() time.Time { return now }}
		planState := newState(planCfg)
		planAttemptID := startCompletionDeferralAttempt(t, planStore, planIssue, now)
		planRunning := completionDeferralRunning(planIssue, planAttemptID, now)
		planRunning.Mode = runpkg.RunModePlan
		planState.Running[planIssue.ID] = planRunning
		planState.Claimed[planIssue.ID] = Claimed{Issue: cloneIssue(planIssue), ClaimedAt: now.Add(-time.Minute)}

		planEvent := completionDeferralEvent(planIssue, planAttemptID, now)
		planEvent.Request.Mode = runpkg.RunModePlan
		planEvent.Request.Execution = planExec
		planEvent.Request.DeferExecutionFinish = true
		planEvent.Result.FinalMessage = "planned cleanly"
		planEvent.Result.PendingUsage = []tracker.NativeUsage{pendingEntry}
		planEvent.Err = &runpkg.PendingUsageError{Err: io.ErrUnexpectedEOF}

		planOrch.handleQueuedRunResults(t.Context(), &planState, planEvent)

		if _, ok := planState.deferredCompletions[planIssue.ID]; !ok {
			t.Fatal("expected plan completion to be deferred during usage outage")
		}
		if planExec.chargeCount != 0 || planExec.finishCalls != 0 {
			t.Fatalf("during outage: chargeCount=%d finishCalls=%d, want 0/0", planExec.chargeCount, planExec.finishCalls)
		}

		planExec.mu.Lock()
		planExec.outage = false
		planExec.mu.Unlock()

		if !planOrch.retryDeferredCompletions(t.Context(), &planState, now.Add(time.Minute)) {
			t.Fatal("expected plan deferred completion to settle after recovery")
		}
		if len(planState.deferredCompletions) != 0 {
			t.Fatalf("deferred completions remaining = %d, want 0", len(planState.deferredCompletions))
		}
		if planExec.chargeCount != 1 || planExec.finishCalls != 1 {
			t.Fatalf("after plan recovery: chargeCount=%d finishCalls=%d, want 1/1", planExec.chargeCount, planExec.finishCalls)
		}
		if len(planStore.completions) != 1 || planStore.completions[0].TerminalState != store.WorkAttemptTerminalAbandoned {
			t.Fatalf("plan completions = %+v, want 1 abandoned completion", planStore.completions)
		}
	})

	t.Run("plan mode permanent billing refusal preserves pending usage evidence on abandonment", func(t *testing.T) {
		t.Parallel()
		billingErr := errors.New("billing account rejected usage")
		planIssue := completionDeferralIssue("issue-usage-plan-refused", "In Progress")
		planSource := &completionDeferralConnector{issue: planIssue}
		planStore := &completionAttemptRecorder{}
		planCfg := completionDeferralConfig()
		planExec := &deferredUsageExecution{outage: true}
		planSched := &deferredUsageScheduling{execution: planExec}
		planOrch := Orchestrator{cfg: planCfg, connector: planSource, scheduling: planSched, workAttempts: planStore, now: func() time.Time { return now }}
		planState := newState(planCfg)
		planAttemptID := startCompletionDeferralAttempt(t, planStore, planIssue, now)
		planRunning := completionDeferralRunning(planIssue, planAttemptID, now)
		planRunning.Mode = runpkg.RunModePlan
		planState.Running[planIssue.ID] = planRunning
		planState.Claimed[planIssue.ID] = Claimed{Issue: cloneIssue(planIssue), ClaimedAt: now.Add(-time.Minute)}

		planEvent := completionDeferralEvent(planIssue, planAttemptID, now)
		planEvent.Request.Mode = runpkg.RunModePlan
		planEvent.Request.Execution = planExec
		planEvent.Request.DeferExecutionFinish = true
		planEvent.Result.FinalMessage = "planned cleanly"
		planEvent.Result.PendingUsage = []tracker.NativeUsage{pendingEntry}
		planEvent.Err = &runpkg.PendingUsageError{Err: io.ErrUnexpectedEOF}

		planOrch.handleQueuedRunResults(t.Context(), &planState, planEvent)
		if _, ok := planState.deferredCompletions[planIssue.ID]; !ok {
			t.Fatal("expected plan completion to be deferred during usage outage")
		}

		planExec.mu.Lock()
		planExec.outage = false
		planExec.recordErr = billingErr
		planExec.mu.Unlock()

		if !planOrch.retryDeferredCompletions(t.Context(), &planState, now.Add(time.Minute)) {
			t.Fatal("expected plan deferred completion to settle on permanent refusal")
		}
		if len(planState.deferredCompletions) != 0 {
			t.Fatalf("deferred completions remaining = %d, want 0", len(planState.deferredCompletions))
		}
		if len(planState.Retry) != 0 {
			t.Fatalf("retries scheduled = %d, want 0", len(planState.Retry))
		}
		if planExec.chargeCount != 0 || planExec.finishCalls != 1 {
			t.Fatalf("after plan permanent refusal: chargeCount=%d finishCalls=%d, want 0/1", planExec.chargeCount, planExec.finishCalls)
		}
		if len(planStore.completions) != 1 || planStore.completions[0].TerminalState != store.WorkAttemptTerminalAbandoned {
			t.Fatalf("plan completions = %+v, want 1 abandoned completion", planStore.completions)
		}
		if !strings.Contains(planStore.completions[0].ErrorMessage, billingErr.Error()) {
			t.Fatalf("error message = %q, want %q", planStore.completions[0].ErrorMessage, billingErr.Error())
		}
		if !strings.Contains(planStore.completions[0].WorkerMetadataJSON, "session_42") {
			t.Fatalf("worker metadata = %q, want preserved pending usage evidence", planStore.completions[0].WorkerMetadataJSON)
		}
	})

	t.Run("permanent billing refusal fails closed without deferring indefinitely", func(t *testing.T) {
		t.Parallel()
		billingErr := errors.New("billing account rejected usage")

		t.Run("after transient outage clears", func(t *testing.T) {
			t.Parallel()
			refusedIssue := completionDeferralIssue("issue-usage-refused-retry", "In Progress")
			refusedSource := &completionDeferralConnector{issue: refusedIssue}
			refusedStore := &completionAttemptRecorder{}
			refusedCfg := completionDeferralConfig()
			refusedExec := &deferredUsageExecution{outage: true}
			refusedSched := &deferredUsageScheduling{execution: refusedExec}
			refusedOrch := Orchestrator{cfg: refusedCfg, connector: refusedSource, scheduling: refusedSched, workAttempts: refusedStore, now: func() time.Time { return now }}
			refusedState := newState(refusedCfg)
			refusedAttemptID := startCompletionDeferralAttempt(t, refusedStore, refusedIssue, now)
			refusedState.Running[refusedIssue.ID] = completionDeferralRunning(refusedIssue, refusedAttemptID, now)
			refusedState.Claimed[refusedIssue.ID] = Claimed{Issue: cloneIssue(refusedIssue), ClaimedAt: now.Add(-time.Minute)}

			refusedEvent := completionDeferralEvent(refusedIssue, refusedAttemptID, now)
			refusedEvent.Request.Execution = refusedExec
			refusedEvent.Request.DeferExecutionFinish = true
			refusedEvent.Result.FinalMessage = "implemented cleanly"
			refusedEvent.Result.PendingUsage = []tracker.NativeUsage{pendingEntry}
			refusedEvent.Err = &runpkg.PendingUsageError{Err: io.ErrUnexpectedEOF}

			refusedOrch.handleQueuedRunResults(t.Context(), &refusedState, refusedEvent)
			if _, ok := refusedState.deferredCompletions[refusedIssue.ID]; !ok {
				t.Fatal("expected completion to be deferred during initial transient outage")
			}

			refusedExec.mu.Lock()
			refusedExec.outage = false
			refusedExec.recordErr = billingErr
			refusedExec.mu.Unlock()

			if !refusedOrch.retryDeferredCompletions(t.Context(), &refusedState, now.Add(time.Minute)) {
				t.Fatal("expected permanent billing refusal to settle without deferring indefinitely")
			}
			if _, stillDeferred := refusedState.deferredCompletions[refusedIssue.ID]; stillDeferred {
				t.Fatal("permanent billing refusal was re-deferred")
			}
			if refusedExec.chargeCount != 0 {
				t.Fatalf("chargeCount = %d, want 0", refusedExec.chargeCount)
			}
			if len(refusedStore.completions) != 1 {
				t.Fatalf("completions = %d, want 1", len(refusedStore.completions))
			}
			comp := refusedStore.completions[0]
			if comp.TerminalState != store.WorkAttemptTerminalFailure {
				t.Fatalf("terminal state = %q, want %q", comp.TerminalState, store.WorkAttemptTerminalFailure)
			}
			if !strings.Contains(comp.ErrorMessage, billingErr.Error()) {
				t.Fatalf("error message = %q, want %q", comp.ErrorMessage, billingErr.Error())
			}
			if !strings.Contains(comp.WorkerMetadataJSON, "session_42") {
				t.Fatalf("worker metadata = %q, want preserved pending usage evidence", comp.WorkerMetadataJSON)
			}
		})

		t.Run("on initial completion", func(t *testing.T) {
			t.Parallel()
			refusedIssue := completionDeferralIssue("issue-usage-refused-initial", "In Progress")
			refusedSource := &completionDeferralConnector{issue: refusedIssue}
			refusedStore := &completionAttemptRecorder{}
			refusedCfg := completionDeferralConfig()
			refusedExec := &deferredUsageExecution{recordErr: billingErr}
			refusedSched := &deferredUsageScheduling{execution: refusedExec}
			refusedOrch := Orchestrator{cfg: refusedCfg, connector: refusedSource, scheduling: refusedSched, workAttempts: refusedStore, now: func() time.Time { return now }}
			refusedState := newState(refusedCfg)
			refusedAttemptID := startCompletionDeferralAttempt(t, refusedStore, refusedIssue, now)
			refusedState.Running[refusedIssue.ID] = completionDeferralRunning(refusedIssue, refusedAttemptID, now)
			refusedState.Claimed[refusedIssue.ID] = Claimed{Issue: cloneIssue(refusedIssue), ClaimedAt: now.Add(-time.Minute)}

			refusedEvent := completionDeferralEvent(refusedIssue, refusedAttemptID, now)
			refusedEvent.Request.Execution = refusedExec
			refusedEvent.Request.DeferExecutionFinish = true
			refusedEvent.Result.FinalMessage = "implemented cleanly"
			refusedEvent.Result.PendingUsage = []tracker.NativeUsage{pendingEntry}

			refusedOrch.handleQueuedRunResults(t.Context(), &refusedState, refusedEvent)
			if _, stillDeferred := refusedState.deferredCompletions[refusedIssue.ID]; stillDeferred {
				t.Fatal("initial permanent billing refusal was deferred")
			}
			if len(refusedStore.completions) != 1 || refusedStore.completions[0].TerminalState != store.WorkAttemptTerminalFailure {
				t.Fatalf("completions = %+v, want 1 terminal failure", refusedStore.completions)
			}
			if !strings.Contains(refusedStore.completions[0].ErrorMessage, billingErr.Error()) {
				t.Fatalf("error message = %q, want %q", refusedStore.completions[0].ErrorMessage, billingErr.Error())
			}
			if !strings.Contains(refusedStore.completions[0].WorkerMetadataJSON, "session_42") {
				t.Fatalf("worker metadata = %q, want preserved pending usage evidence", refusedStore.completions[0].WorkerMetadataJSON)
			}
		})
	})
}
