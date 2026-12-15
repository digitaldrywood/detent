package runtimeevidence_test

import (
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/scenariotest"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/testsupport"
	"github.com/digitaldrywood/detent/internal/hubclient/nativechange"
	"github.com/digitaldrywood/detent/internal/hubclient/runtimeevidence"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
)

func TestMain(m *testing.M) { os.Exit(testsupport.RunMain(m)) }

func TestNativeRuntimeCheckpointsDoNotGrowHistory(t *testing.T) {
	runNativeRuntimeCheckpointsDoNotGrowHistory(t, scenariotest.Constructors{New: nativechange.NewExecution, Recovered: nativechange.NewRecoveredExecution})
}

func TestNativeAttemptTerminalActivityReceipts(t *testing.T) {
	runNativeAttemptTerminalActivityReceipts(t, scenariotest.Constructors{New: nativechange.NewExecution, Recovered: nativechange.NewRecoveredExecution})
}

func TestMergeValidationObservationDoesNotInventPhase(t *testing.T) {
	validation := gate.CommandResult{Command: "go test internal/example"}
	observation := runtimeevidence.Merge(nil, tracker.NativeRuntimeObservation{Validation: &validation})
	if observation.Phase != "" || !observation.HeartbeatAt.IsZero() || len(observation.Phases) != 0 || observation.Validation == nil {
		t.Fatalf("merged validation runtime = %+v, want no fabricated phase", observation)
	}

	at := time.Date(2026, time.November, 3, 12, 0, 0, 0, time.UTC)
	previous := &tracker.NativeRuntimeObservation{Phase: "implementation", HeartbeatAt: at,
		Phases: []tracker.NativePhase{{Name: "implementation", StartedAt: at}}}
	observation = runtimeevidence.Merge(previous, tracker.NativeRuntimeObservation{Validation: &validation})
	if observation.Phase != previous.Phase || !reflect.DeepEqual(observation.Phases, previous.Phases) || observation.Validation == nil {
		t.Fatalf("merged existing runtime = %+v, want prior phase history and validation", observation)
	}
}

func TestMergeKeepsNativeSessionCorrelation(t *testing.T) {
	for _, test := range []struct {
		name           string
		previous       *tracker.NativeRuntimeObservation
		observation    tracker.NativeRuntimeObservation
		wantAttempt    int64
		wantGeneration uint64
	}{
		{name: "native session replaces legacy correlation", observation: tracker.NativeRuntimeObservation{Activity: &workflowmetrics.ActivityProfile{Schema: 1, SessionID: 9}}, wantAttempt: 0, wantGeneration: 0},
		{name: "native generation replaces legacy correlation", observation: tracker.NativeRuntimeObservation{Generation: 3, Activity: &workflowmetrics.ActivityProfile{Schema: 1, SessionID: 9, Generation: 3}}, wantAttempt: 0, wantGeneration: 3},
		{name: "conflicting generation remains distinct", observation: tracker.NativeRuntimeObservation{Generation: 4, Activity: &workflowmetrics.ActivityProfile{Schema: 1, SessionID: 9, Generation: 3}}, wantAttempt: 0, wantGeneration: 4},
		{name: "local session retains explicit correlation", observation: tracker.NativeRuntimeObservation{LocalAttemptID: 8, Generation: 3, Activity: &workflowmetrics.ActivityProfile{Schema: 1, SessionID: 9, AttemptID: 8, Generation: 3}}, wantAttempt: 8, wantGeneration: 3},
		{name: "sparse heartbeat retains correlation", wantAttempt: 7, wantGeneration: 2},
		{name: "sparse heartbeat retains native generation", previous: &tracker.NativeRuntimeObservation{Generation: 3, Activity: &workflowmetrics.ActivityProfile{Schema: 1, SessionID: 9, Generation: 3}}, wantAttempt: 0, wantGeneration: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			previous := &tracker.NativeRuntimeObservation{LocalAttemptID: 7, Generation: 2}
			if test.previous != nil {
				previous = test.previous
			}
			merged := runtimeevidence.Merge(previous, test.observation)
			if merged.LocalAttemptID != test.wantAttempt || merged.Generation != test.wantGeneration {
				t.Fatalf("merged correlation = %d/%d, want %d/%d", merged.LocalAttemptID, merged.Generation, test.wantAttempt, test.wantGeneration)
			}
			wantActivity := test.observation.Activity
			if wantActivity == nil {
				wantActivity = previous.Activity
			}
			if !reflect.DeepEqual(merged.Activity, wantActivity) {
				t.Fatalf("merged activity = %+v, want %+v", merged.Activity, wantActivity)
			}
		})
	}
}

func TestMergeRetainsRecentPhasesWhenHistoryIsFull(t *testing.T) {
	at := time.Date(2026, time.November, 3, 12, 0, 0, 0, time.UTC)
	var current *tracker.NativeRuntimeObservation
	for i := range 128 {
		phase := "implementation"
		if i%2 == 1 {
			phase = "waiting_cache_consumers"
		}
		merged := runtimeevidence.Merge(current, tracker.NativeRuntimeObservation{
			Phase:       phase,
			HeartbeatAt: at,
		})
		current = &merged
		at = at.Add(time.Second)
	}
	if len(current.Phases) != 128 || current.PhasesDropped != 0 {
		t.Fatalf("before overflow: len=%d dropped=%d, want 128/0", len(current.Phases), current.PhasesDropped)
	}
	for _, phase := range []string{"merging", "security_audit", "finalizing"} {
		merged := runtimeevidence.Merge(current, tracker.NativeRuntimeObservation{
			Phase:       phase,
			HeartbeatAt: at,
		})
		current = &merged
		at = at.Add(time.Second)
	}
	if len(current.Phases) != 128 || current.PhasesDropped != 3 {
		t.Fatalf("after overflow: len=%d dropped=%d, want 128/3", len(current.Phases), current.PhasesDropped)
	}
	tail := current.Phases[len(current.Phases)-3:]
	if tail[0].Name != "merging" || tail[0].FinishedAt.IsZero() || tail[1].Name != "security_audit" || tail[1].FinishedAt.IsZero() || tail[2].Name != "finalizing" || !tail[2].FinishedAt.IsZero() {
		t.Fatalf("tail phases = %+v, want closed merging, closed security_audit, open finalizing", tail)
	}
	if !current.LandingEntered {
		t.Fatal("LandingEntered = false after merging phase, want true")
	}
	for i := range 128 {
		phase := "security_audit"
		if i%2 == 1 {
			phase = "finalizing"
		}
		merged := runtimeevidence.Merge(current, tracker.NativeRuntimeObservation{
			Phase:       phase,
			HeartbeatAt: at,
		})
		current = &merged
		at = at.Add(time.Second)
	}
	if !current.LandingEntered {
		t.Fatal("LandingEntered = false after merging phase was evicted, want true")
	}
	for _, phase := range current.Phases {
		if phase.Name == "merging" {
			t.Fatalf("expected merging to be evicted after 128 transitions: %+v", current.Phases)
		}
	}
}

func TestMergeStaleTimestampDoesNotRevertPhase(t *testing.T) {
	t0 := time.Date(2026, time.November, 3, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(5 * time.Second)
	previous := runtimeevidence.Merge(nil, tracker.NativeRuntimeObservation{Phase: "implementation", HeartbeatAt: t0})
	previous = runtimeevidence.Merge(&previous, tracker.NativeRuntimeObservation{Phase: "finalizing", HeartbeatAt: t1})

	merged := runtimeevidence.Merge(&previous, tracker.NativeRuntimeObservation{Phase: "implementation", HeartbeatAt: t0})
	if merged.Phase != "finalizing" {
		t.Fatalf("merged.Phase = %q, want finalizing", merged.Phase)
	}
	if !merged.HeartbeatAt.Equal(t1) {
		t.Fatalf("merged.HeartbeatAt = %v, want %v", merged.HeartbeatAt, t1)
	}
	if !reflect.DeepEqual(merged.Phases, previous.Phases) {
		t.Fatalf("merged.Phases = %+v, want unchanged %+v", merged.Phases, previous.Phases)
	}

	sameTime := runtimeevidence.Merge(&merged, tracker.NativeRuntimeObservation{Phase: "review", HeartbeatAt: t1})
	if sameTime.Phase != "review" {
		t.Fatalf("sameTime.Phase = %q, want review", sameTime.Phase)
	}
}
