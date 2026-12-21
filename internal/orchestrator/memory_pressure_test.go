package orchestrator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hostpressure"
)

func TestObserveMemoryPressureControlsAdmission(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		avg60         float64
		readErr       error
		wantSupported bool
		wantHeld      bool
	}{
		{name: "below threshold admits", avg60: 9.99, wantSupported: true},
		{name: "at threshold admits", avg60: 10, wantSupported: true},
		{name: "above threshold holds", avg60: 10.01, wantSupported: true, wantHeld: true},
		{name: "unsupported platform admits", readErr: hostpressure.ErrUnsupported},
		{name: "read failure admits", readErr: errors.New("pressure unavailable")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			now := time.Date(2026, 8, 18, 17, 0, 0, 0, time.UTC)
			orch := &Orchestrator{
				cfg: Config{MemoryPressureSomeAvg60Max: 10, MemoryPressurePollInterval: time.Second},
				readMemoryPressure: func(context.Context) (hostpressure.Sample, error) {
					return hostpressure.Sample{Some: hostpressure.Pressure{Avg60: tt.avg60}, ObservedAt: now}, tt.readErr
				},
				now: func() time.Time { return now },
			}
			state := newState(normalizeConfig(orch.cfg))
			orch.observeMemoryPressure(t.Context(), &state, now)
			if state.MemoryPressure.Supported != tt.wantSupported || state.MemoryPressure.DispatchHeld != tt.wantHeld {
				t.Fatalf("MemoryPressure = %#v, want supported %v held %v", state.MemoryPressure, tt.wantSupported, tt.wantHeld)
			}
			if tt.wantSupported && state.MemoryPressure.Some.Avg60 != tt.avg60 {
				t.Fatalf("Some.Avg60 = %v, want %v", state.MemoryPressure.Some.Avg60, tt.avg60)
			}
		})
	}
}

func TestObserveMemoryPressureResumesAfterPressureFalls(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 18, 17, 0, 0, 0, time.UTC)
	avg60 := 11.0
	orch := &Orchestrator{
		cfg: Config{MemoryPressureSomeAvg60Max: 10, MemoryPressurePollInterval: time.Second},
		readMemoryPressure: func(context.Context) (hostpressure.Sample, error) {
			return hostpressure.Sample{Some: hostpressure.Pressure{Avg60: avg60}}, nil
		},
		now: func() time.Time { return now },
	}
	state := newState(normalizeConfig(orch.cfg))
	orch.observeMemoryPressure(t.Context(), &state, now)
	if !state.MemoryPressure.DispatchHeld {
		t.Fatal("DispatchHeld = false above threshold")
	}
	outcome := orch.dispatchIssueWithAdmission(
		t.Context(),
		&state,
		connector.Issue{ID: "issue-1899"},
		0,
		now,
		"",
		false,
		nil,
	)
	if outcome.dispatched || outcome.reason != dispatchIssueFailureMemoryPressure {
		t.Fatalf("dispatch outcome = %#v, want memory pressure hold", outcome)
	}
	avg60 = 9
	now = now.Add(time.Second)
	orch.observeMemoryPressure(t.Context(), &state, now)
	if state.MemoryPressure.DispatchHeld {
		t.Fatal("DispatchHeld = true after pressure fell below threshold")
	}
}

func TestDarwinMemoryPressureAdmission(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	level := hostpressure.MemoryCritical
	var readErr error
	orch := &Orchestrator{
		cfg:                Config{MemoryPressureSomeAvg60Max: 10, MemoryPressurePollInterval: time.Second},
		readMemoryPressure: func(context.Context) (hostpressure.Sample, error) { return hostpressure.Sample{Level: level}, readErr },
		now:                func() time.Time { return now },
	}
	state := newState(normalizeConfig(orch.cfg))
	orch.observeMemoryPressure(t.Context(), &state, now)
	result := orch.dispatchIssueWithAdmission(t.Context(), &state, connector.Issue{ID: "darwin"}, 0, now, "", false, nil)
	if result.dispatched || result.reason != dispatchIssueFailureMemoryPressure || state.MemoryPressure.Some.Avg60 != 0 {
		t.Fatalf("critical dispatch = %#v, pressure = %#v", result, state.MemoryPressure)
	}
	refreshCachedMemoryPressure(&state.MemoryPressure, 10, 30)
	if !state.MemoryPressure.DispatchHeld {
		t.Fatal("PSI threshold change lost critical state")
	}
	for _, tc := range []struct {
		level hostpressure.MemoryLevel
		err   error
		held  bool
	}{
		{hostpressure.MemoryWarning, nil, false},
		{hostpressure.MemoryCritical, nil, true},
		{hostpressure.MemoryNormal, nil, false},
		{hostpressure.MemoryCritical, nil, true},
		{0, errors.New("sysctl unavailable"), false},
	} {
		level, readErr = tc.level, tc.err
		now = now.Add(time.Second)
		orch.observeMemoryPressure(t.Context(), &state, now)
		if state.MemoryPressure.DispatchHeld != tc.held || state.MemoryPressure.Level != level || state.MemoryPressure.Supported != (readErr == nil) {
			t.Fatalf("level %v: %#v", level, state.MemoryPressure)
		}
	}
}
