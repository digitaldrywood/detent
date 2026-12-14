package scenariotest

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hubclient/checkpoint"
	"github.com/digitaldrywood/detent/internal/hubclient/dispatch"
	executioncontract "github.com/digitaldrywood/detent/internal/hubclient/execution"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type Constructors struct {
	New       executioncontract.ExecutionFactory
	Recovered func(executioncontract.ExecutionHost, context.Context, executioncontract.ExecutionClaim, checkpoint.State) (executioncontract.Execution, error)
}
type Checks struct {
	DirtyArtifacts func(*testing.T, runner.Execution) bool
}
type OwnedExecution struct {
	Lifecycle
	Claim NativeClaim
}
type NativeClaim struct {
	Source   *NativeConnector
	Lease    tracker.NativeLease
	Recovery tracker.NativeRecovery
}
type NativeCompletionState = checkpoint.State

func Wrap(actual executioncontract.Execution, view executioncontract.ExecutionClaim) *OwnedExecution {
	return &OwnedExecution{Lifecycle: actual.(Lifecycle), Claim: NativeClaim{Source: view.Source, Lease: view.Lease, Recovery: view.Recovery}}
}
func Underlying(execution runner.Execution) runner.Execution {
	if owner, ok := execution.(*OwnedExecution); ok {
		return owner.Lifecycle
	}
	return execution
}
func (e *OwnedExecution) Settled() bool {
	state := e.CompletionSnapshot()
	return state.Settled
}
func SameCompletionLease(current, original tracker.NativeLease) bool {
	return checkpoint.SameLease(current, original)
}
func ReplaceRecovery(t *testing.T, h *NativeChangeHub, execution runner.Execution, delivery *tracker.ReleaseDelivery, constructors Constructors) runner.Execution {
	t.Helper()
	item := string(execution.Recovery().Lease.WorkItemID)
	view, ok := h.Scheduler.ExecutionClaim(item)
	if !ok {
		t.Fatal("fixture lost its claim")
	}
	view.Recovery.Issue.ReleaseDelivery = delivery
	saved, ok := SchedulerFixtures.Load(h.Scheduler)
	if !ok {
		t.Fatal("fixture lost scheduler configuration")
	}
	config := saved.(*SchedulerFixture).Config
	replacementHost, err := NewTestScheduler(h.Scheduler.Transport(), config)
	if err != nil {
		t.Fatal(err)
	}
	h.Scheduler = replacementHost
	view.Source = h.Scheduler.ExecutionSource("local")
	replacement := Wrap(constructors.New(h.Scheduler, view), view)
	if err := h.Scheduler.RegisterExecution(t.Context(), orchestrator.SchedulingRequest{ProjectID: "local", Policy: h.Descriptor}, connector.Issue{ID: item}, view, replacement); err != nil {
		t.Fatal(err)
	}
	return replacement
}

var _ dispatch.Execution = (*OwnedExecution)(nil)
var _ interface{ CompletionState() json.RawMessage } = (*OwnedExecution)(nil)

func ReplaceSourceRecovery(t *testing.T, h *NativeChangeHub, original *OwnedExecution, recovery tracker.NativeRecovery, factories Constructors) *OwnedExecution {
	t.Helper()
	item := string(original.Claim.Lease.WorkItemID)
	view, ok := h.Scheduler.ExecutionClaim(item)
	if !ok {
		t.Fatal("fixture lost its claim")
	}
	view.Recovery = recovery
	saved, ok := SchedulerFixtures.Load(h.Scheduler)
	if !ok {
		t.Fatal("fixture lost scheduler configuration")
	}
	replacementHost, err := NewTestScheduler(h.Scheduler.Transport(), saved.(*SchedulerFixture).Config)
	if err != nil {
		t.Fatal(err)
	}
	h.Scheduler = replacementHost
	view.Source = h.Scheduler.ExecutionSource("local")
	actual, err := factories.Recovered(h.Scheduler, t.Context(), view, original.CompletionSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	replacement := Wrap(actual, view)
	if err := h.Scheduler.RegisterExecution(t.Context(), orchestrator.SchedulingRequest{ProjectID: "local", Policy: h.Descriptor}, connector.Issue{ID: item}, view, replacement); err != nil {
		t.Fatal(err)
	}
	return replacement
}
