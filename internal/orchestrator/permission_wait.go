package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"

	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/workpad"
)

const permissionWaitReason = "permission_wait"

type permissionWaitRecord struct {
	Question      string `json:"question"`
	Kind          string `json:"kind"`
	Source        string `json:"source"`
	WorkAttemptID int64  `json:"work_attempt_id"`
	SessionID     string `json:"session_id,omitempty"`
}

func terminalPermissionWait(output string) (permissionWaitRecord, bool) {
	if signal, ok := workpad.SignalFromComment(output, "", ""); ok && signal != nil && signal.Invalid == nil && signal.Status == workpad.StatusBlocked && strings.TrimSpace(signal.HumanAction) != "" {
		return permissionWaitRecord{Question: strings.TrimSpace(signal.HumanAction), Kind: "approval_or_input", Source: "terminal_detent_status"}, true
	}
	return permissionWaitRecord{}, false
}

func permissionWaitCompletionAllowed(event runpkg.Completion) bool {
	if event.Result.FinalState != "" && event.Result.FinalState != runpkg.FinalStateCompleted && event.Result.FinalState != runpkg.FinalStateNeedsHumanAttention {
		return false
	}
	if event.Err != nil {
		commandErr, deliveryFailure := runpkg.PullRequestDeliverableFailure(event.Err)
		if event.Result.FinalState != runpkg.FinalStateNeedsHumanAttention || !deliveryFailure || commandErr == nil {
			return false
		}
	}
	return true
}

func (o *Orchestrator) handlePermissionWaitCompletion(ctx context.Context, state *State, event runpkg.Completion, running Running) bool {
	if !permissionWaitCompletionAllowed(event) {
		return false
	}
	if signal, ok := workpad.SignalFromComment(event.Result.FinalMessage, "", ""); ok && signal != nil {
		if signal.Invalid != nil && strings.Contains(signal.Invalid.Message, "decision_request") {
			o.retryMachineCompletion(ctx, state, event, running, nextAttempt(running.Attempt), "completion contract refused blocked human_action: "+signal.Invalid.Message)
			return true
		}
		if signal.Status == workpad.StatusBlocked && strings.TrimSpace(signal.HumanAction) != "" && signal.Fields["issue_contract_return_state"] == "" {
			if err := workpad.ValidateCompletionDecision(signal); err != nil {
				o.retryMachineCompletion(ctx, state, event, running, nextAttempt(running.Attempt), "completion contract refused blocked human_action: "+err.Error())
				return true
			}
		}
	}
	wait, ok := terminalPermissionWait(event.Result.FinalMessage)
	if !ok {
		return false
	}
	return o.parkPermissionWait(ctx, state, event, running, wait)
}

func (o *Orchestrator) parkPermissionWait(ctx context.Context, state *State, event runpkg.Completion, running Running, wait permissionWaitRecord) bool {
	wait.Question = o.operatorText(wait.Question)
	wait.WorkAttemptID = running.WorkAttemptID
	wait.SessionID = running.SessionID
	detail := fmt.Sprintf("%s (source: %s, work attempt: %d, session: %s, kind: %s)", wait.Question, wait.Source, wait.WorkAttemptID, wait.SessionID, wait.Kind)
	report, _ := workpad.SignalFromComment(event.Result.FinalMessage, "", "")
	detail = nativeCompletionReason(detail, report, event.Result.FinalMessage, nil)
	cause := permissionWaitReason
	if wait.Source == "terminal_detent_status" {
		cause = "human_action"
	}

	if diffStatsPresent(event.Result.DiffStats) {
		running.DiffStats = event.Result.DiffStats
	}
	parkEvent := event
	parkEvent.Err = errors.New(detail)
	if !o.blockHumanOwnedWorkerFailure(ctx, state, parkEvent, running, cause, detail, "worker_permission_wait") {
		o.deferTrackerUnavailableCompletion(ctx, state, event, running, errors.New("persist permission-wait hold failed"))
		return true
	}
	tokens := event.Result.Tokens
	if tokens == (TokenTotals{}) {
		tokens = running.Tokens
	}
	state.TokenTotals = addTokenTotals(state.TokenTotals, tokens)
	if event.Result.RateLimits != nil {
		state.RateLimits = mergeRateLimits(state.RateLimits, event.Result.RateLimits)
	}
	if diffStatsPresent(running.DiffStats) {
		state.DiffStats[event.IssueID] = running.DiffStats
	}
	metadata := nativeLandingMetadata(event.Result.NativeLanding)
	if metadata == nil {
		metadata = make(map[string]any)
	}
	metadata[cause] = wait
	o.completeDurableWorkAttemptWithMetadata(ctx, state, running, event.CompletedAt, store.WorkAttemptTerminalNoProgress, cause, detail, "blocked", wait.Question, metadata)
	return true
}
