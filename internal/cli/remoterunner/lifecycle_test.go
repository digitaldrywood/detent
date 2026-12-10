package remoterunner

import (
	"context"
	"io"
	"net/http"
	"slices"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestLifecycleRetriesStartWithHubGeneration(t *testing.T) {
	var reports []runnerauth.LifecycleCommand
	owner := NewLifecycle("1.2.3", "revision", func(_ context.Context, command runnerauth.LifecycleCommand) error {
		reports = append(reports, command)
		if len(reports) == 1 {
			return &api.APIError{Status: http.StatusConflict, Code: runnerauth.LifecycleStartGenerationChanged, CurrentRevision: 7}
		}
		return nil
	})
	for _, state := range []runnerauth.LifecycleState{runnerauth.LifecycleStarting, runnerauth.LifecycleReady} {
		if err := owner.Report(t.Context(), state, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if len(reports) != 3 || reports[0].PreviousGeneration != 0 || reports[1].PreviousGeneration != 7 ||
		reports[0].LifecycleReport != reports[1].LifecycleReport || reports[1].Sequence != 1 ||
		reports[2].Sequence != 2 || reports[2].PreviousGeneration != 0 {
		t.Fatalf("generation negotiation reports = %+v", reports)
	}
}

func TestLifecycleReportsRoutingTransitions(t *testing.T) {
	for _, initial := range []string{"active", "draining"} {
		t.Run(initial, func(t *testing.T) {
			reports := []runnerauth.LifecycleReport{}
			owner := NewLifecycle("1.2.3", "revision", func(_ context.Context, command runnerauth.LifecycleCommand) error {
				report := command.LifecycleReport
				reports = append(reports, report)
				return nil
			})
			report := func(state runnerauth.LifecycleState) {
				t.Helper()
				if err := owner.Report(t.Context(), state, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			report(runnerauth.LifecycleStarting)
			if err := owner.ObserveRouting(t.Context(), initial); err != nil {
				t.Fatal(err)
			}
			if len(reports) != 1 {
				t.Fatal("routing replaced startup report before ready")
			}
			report(runnerauth.LifecycleReady)
			if err := owner.ObserveRouting(t.Context(), "draining"); err != nil {
				t.Fatal(err)
			}
			if err := owner.ObserveRouting(t.Context(), "draining"); err != nil {
				t.Fatal(err)
			}
			if err := owner.ObserveRouting(t.Context(), "active"); err != nil {
				t.Fatal(err)
			}
			if err := owner.ReportTransition(t.Context(), runnerauth.LifecycleDraining, "", "1.2.4", "update_example"); err != nil {
				t.Fatal(err)
			}
			if err := owner.ObserveRouting(t.Context(), "active"); err != nil {
				t.Fatal(err)
			}
			if err := owner.ReportTransition(t.Context(), runnerauth.LifecycleUpdating, "", "1.2.4", "update_example"); err != nil {
				t.Fatal(err)
			}
			report(runnerauth.LifecycleReady)
			if err := owner.Drain(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := owner.Drain(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := owner.ObserveRouting(t.Context(), "active"); err != nil {
				t.Fatal(err)
			}
			if err := owner.Shutdown(t.Context(), "drain_complete"); err != nil {
				t.Fatal(err)
			}
			states := []runnerauth.LifecycleState{}
			for i, r := range reports {
				states = append(states, r.State)
				if r.ProcessID != reports[0].ProcessID || r.Sequence != int64(i+1) {
					t.Fatalf("transition identity=%+v", r)
				}
			}
			if !slices.Equal(states, []runnerauth.LifecycleState{
				runnerauth.LifecycleStarting,
				runnerauth.LifecycleReady,
				runnerauth.LifecycleDraining,
				runnerauth.LifecycleReady,
				runnerauth.LifecycleDraining,
				runnerauth.LifecycleUpdating,
				runnerauth.LifecycleReady,
				runnerauth.LifecycleDraining,
				runnerauth.LifecycleShuttingDown,
			}) {
				t.Fatalf("routing transitions=%v", states)
			}
		})
	}
}

func TestLifecycleRechecksUpdateWithSameReceipt(t *testing.T) {
	var reports []runnerauth.LifecycleCommand
	owner := NewLifecycle("1.2.3", "revision", func(_ context.Context, command runnerauth.LifecycleCommand) error {
		reports = append(reports, command)
		if len(reports) == 2 {
			return &api.APIError{Status: http.StatusConflict}
		}
		return nil
	})
	for _, wantRefused := range []bool{false, true} {
		err := owner.ReportTransition(t.Context(), runnerauth.LifecycleUpdating, "", "1.2.4", "update_example")
		if (err != nil) != wantRefused {
			t.Fatalf("report error = %v, want refusal = %t", err, wantRefused)
		}
	}
	if err := owner.Report(t.Context(), runnerauth.LifecycleReady, "", ""); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 3 || reports[0] != reports[1] || reports[2].Sequence != reports[0].Sequence+1 {
		t.Fatalf("update authorization changed the transition sequence: %+v", reports)
	}
}

func TestLifecycleReportsShutdownOnce(t *testing.T) {
	for _, reason := range []string{"signal", "update"} {
		t.Run(reason, func(t *testing.T) {
			var reports []runnerauth.LifecycleReport
			owner := NewLifecycle("1.2.3", "revision", func(_ context.Context, command runnerauth.LifecycleCommand) error {
				report := command.LifecycleReport
				reports = append(reports, report)
				return nil
			})
			var target string
			if reason == "update" {
				target = "1.2.4"
				if err := owner.Report(t.Context(), runnerauth.LifecycleShuttingDown, reason, target); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := owner.Shutdown(t.Context(), reason); err != nil {
					t.Fatal(err)
				}
			}
			if len(reports) != 1 || reports[0].State != runnerauth.LifecycleShuttingDown || reports[0].Reason != reason || reports[0].TargetVersion != target {
				t.Fatalf("shutdown reports = %+v", reports)
			}
		})
	}
}

func TestLifecycleReconcilesUncertainTransitionBeforeNextReport(t *testing.T) {
	cases := []struct {
		name               string
		observeBeforeClose bool
		conflictOnReplay   bool
		wantStates         []runnerauth.LifecycleState
		wantSequences      []int64
	}{
		{
			name:          "drain response lost then shutdown replays drain first",
			wantStates:    []runnerauth.LifecycleState{runnerauth.LifecycleStarting, runnerauth.LifecycleReady, runnerauth.LifecycleDraining, runnerauth.LifecycleShuttingDown},
			wantSequences: []int64{1, 2, 3, 4},
		},
		{
			name:               "drain response lost then observe routing reconciles before shutdown",
			observeBeforeClose: true,
			wantStates:         []runnerauth.LifecycleState{runnerauth.LifecycleStarting, runnerauth.LifecycleReady, runnerauth.LifecycleDraining, runnerauth.LifecycleShuttingDown},
			wantSequences:      []int64{1, 2, 3, 4},
		},
		{
			name:             "drain response lost and replay refused still advances shutdown sequence",
			conflictOnReplay: true,
			wantStates:       []runnerauth.LifecycleState{runnerauth.LifecycleStarting, runnerauth.LifecycleReady, runnerauth.LifecycleShuttingDown},
			wantSequences:    []int64{1, 2, 4},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			committed := map[int64]runnerauth.LifecycleCommand{}
			var accepted []runnerauth.LifecycleCommand
			var sent []runnerauth.LifecycleCommand
			dropped := false
			owner := NewLifecycle("1.2.3", "revision", func(_ context.Context, command runnerauth.LifecycleCommand) error {
				sent = append(sent, command)
				if prev, ok := committed[command.Sequence]; ok {
					if prev == command {
						return nil
					}
					return &api.APIError{Status: http.StatusConflict}
				}
				if command.State == runnerauth.LifecycleDraining && !dropped {
					dropped = true
					if !tc.conflictOnReplay {
						committed[command.Sequence] = command
						accepted = append(accepted, command)
					}
					return io.ErrUnexpectedEOF
				}
				if command.State == runnerauth.LifecycleDraining && tc.conflictOnReplay {
					return &api.APIError{Status: http.StatusConflict}
				}
				committed[command.Sequence] = command
				accepted = append(accepted, command)
				return nil
			})
			if err := owner.Report(t.Context(), runnerauth.LifecycleStarting, "", ""); err != nil {
				t.Fatal(err)
			}
			if err := owner.Report(t.Context(), runnerauth.LifecycleReady, "", ""); err != nil {
				t.Fatal(err)
			}
			if err := owner.Drain(t.Context()); err == nil {
				t.Fatal("Drain() error = nil, want lost-response error")
			}
			if tc.observeBeforeClose {
				if err := owner.ObserveRouting(t.Context(), "active"); err != nil {
					t.Fatalf("ObserveRouting() error = %v", err)
				}
			}
			if err := owner.Shutdown(t.Context(), "drain_complete"); err != nil {
				t.Fatalf("Shutdown() error = %v", err)
			}
			var gotStates []runnerauth.LifecycleState
			var gotSequences []int64
			for _, cmd := range accepted {
				gotStates = append(gotStates, cmd.State)
				gotSequences = append(gotSequences, cmd.Sequence)
			}
			if !slices.Equal(gotStates, tc.wantStates) || !slices.Equal(gotSequences, tc.wantSequences) {
				t.Fatalf("accepted = %+v (states=%v sequences=%v), want states=%v sequences=%v; sent=%+v", accepted, gotStates, gotSequences, tc.wantStates, tc.wantSequences, sent)
			}
			last := accepted[len(accepted)-1]
			if last.State != runnerauth.LifecycleShuttingDown || last.Reason != "drain_complete" {
				t.Fatalf("final accepted = %+v, want shutting_down with reason drain_complete", last)
			}
			if len(sent) < 5 || sent[2] != sent[3] {
				t.Fatalf("expected exact replay of uncertain drain before shutdown, sent = %+v", sent)
			}
		})
	}
}
