package executionapi

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestReadNativeRuntimeCallerContext(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cancelAt time.Duration
		elapsed  time.Duration
		wantErr  error
	}{
		{name: "read completes past old cutoff", elapsed: 20 * time.Second},
		{name: "caller cancellation interrupts read", cancelAt: time.Second, elapsed: time.Second, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				started := time.Now()
				if tc.cancelAt > 0 {
					timer := time.AfterFunc(tc.cancelAt, cancel)
					defer timer.Stop()
				}
				identity := func(ctx context.Context) context.Context { return ctx }
				d := RuntimeDeps{
					DetailContext:  identity,
					RequestDetails: identity,
					ReadWorkItem: func(ctx context.Context, _ hubscope.NativeScope, _ string) (corestore.WorkItem, eventstore.CollaborationVersion, error) {
						timer := time.NewTimer(20 * time.Second)
						defer timer.Stop()
						select {
						case <-ctx.Done():
							return corestore.WorkItem{}, eventstore.CollaborationVersion{}, ctx.Err()
						case <-timer.C:
							return corestore.WorkItem{}, eventstore.CollaborationVersion{}, nil
						}
					},
					HydrateWorkItem: func(context.Context, corestore.WorkItem, eventstore.CollaborationVersion) (tracker.NativeIssue, error) {
						return tracker.NativeIssue{}, nil
					},
					HydrateRelationships: func(context.Context, hubscope.NativeScope, *tracker.NativeIssue) error { return nil },
					ReadOperatorEvidence: func(context.Context, hubscope.NativeScope, tracker.NativeIssue, bool) (tracker.NativeRuntimeEvidence, error) {
						return tracker.NativeRuntimeEvidence{Attempt: &tracker.NativeAttempt{}}, nil
					},
					ReadAdmission: func(context.Context, hubscope.NativeScope, tracker.NativeIssue, *tracker.NativeRuntimeEvidence, []tracker.NativeAdmissionContext) error {
						return nil
					},
				}
				if _, err := d.ReadNativeRuntime(ctx, hubscope.NativeScope{}, "wi_example", ""); !errors.Is(err, tc.wantErr) {
					t.Fatalf("runtime read error = %v, want %v", err, tc.wantErr)
				}
				if elapsed := time.Since(started); elapsed != tc.elapsed {
					t.Errorf("runtime read took %s, want %s", elapsed, tc.elapsed)
				}
			})
		})
	}
}

func TestValidateNativeRuntimePostImplementationPhases(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	reject := func(err error, _, _ string) error { return err }
	validGitHub := func(*tracker.NativeGitHubScope) error { return nil }

	for _, tc := range []struct {
		name    string
		phase   string
		wantErr bool
	}{
		{name: "finalizing", phase: "finalizing"},
		{name: "security_audit", phase: "security_audit"},
		{name: "review", phase: "review"},
		{name: "validation", phase: "validation"},
		{name: "unknown rejected", phase: "unknown_phase", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			obs := &tracker.NativeRuntimeObservation{
				LocalAttemptID: 1,
				Phase:          tc.phase,
				HeartbeatAt:    now,
				Phases:         []tracker.NativePhase{{Name: tc.phase, StartedAt: now}},
			}
			err := ValidateNativeRuntime(reject, validGitHub, obs)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateNativeRuntime(%q) error = %v, wantErr=%v", tc.phase, err, tc.wantErr)
			}
		})
	}
}
