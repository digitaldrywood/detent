package scenariotest

import (
	"errors"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func hubserverPlanStates() []tracker.NativeState {
	return []tracker.NativeState{
		{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Human Review", "Done"}},
		{Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Human Review", "Done"}},
		{Name: "Human Review", Transitions: []string{"In Progress", "Merging", "Done"}},
		{Name: "Merging", Dispatchable: true, Transitions: []string{"Human Review", "Done"}},
		{Name: "Done", Terminal: true},
	}
}

func assertSetupRefusalReceipt(t *testing.T, attempts []tracker.NativeAttempt) {
	t.Helper()
	if len(attempts) == 0 {
		t.Fatal("setup refusal receipt absent")
	}
	a := attempts[len(attempts)-1]
	if a.Identity != nil || len(a.Usage) != 0 || a.Status != "interrupted" || a.Checkpoint != nil || a.TerminalFailure == nil || a.TerminalFailure.Stage != "pre_provider" || a.TerminalFailure.Attribution != "instance" || a.TerminalFailure.ErrorClass != "source_recovery" || !strings.Contains(a.TerminalFailure.Error, "native checkpoint requires recovery:") {
		t.Fatalf("setup refusal replaced source or lost diagnostic: %+v failure=%+v", a, a.TerminalFailure)
	}
}

func assertInstanceRecoveryRetry(t *testing.T, h *NativeChangeHub, orch *orchestrator.Orchestrator, issueID string) {
	t.Helper()
	if candidates := h.Candidates(t); len(candidates) != 1 || candidates[0].ID != issueID {
		t.Errorf("instance recovery refusal not reclaimable in its lane: candidates=%d", len(candidates))
	}
	testenv.WaitUntil(t, t.Context(), func() error {
		state, err := orch.State(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, retried := state.Retry[issueID]; !retried {
			return errors.New("recovery refusal retry is not published yet")
		}
		return nil
	})
	state, err := orch.State(t.Context())
	retry, retried := state.Retry[issueID]
	if err != nil || len(state.Retry) != 1 || !retried || !strings.Contains(retry.Error, "native checkpoint requires recovery") {
		t.Errorf("instance recovery refusal charged failures or skipped its retry: retry=%d error=%v", len(state.Retry), err)
	}
}
