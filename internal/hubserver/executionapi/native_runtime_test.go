package executionapi

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
)

func TestValidateNativeRuntimePreservesLandingRefusalKinds(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"checks_pending", "checks_failed", "hook_declined", "security_audit_findings"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			observation := tracker.NativeRuntimeObservation{
				Phase:   "merging",
				Landing: &tracker.NativeLandingReceipt{RefusalKind: kind, Waiting: kind == "checks_pending"},
			}
			if err := ValidateNativeRuntime(func(err error, _, _ string) error { return err }, func(*tracker.NativeGitHubScope) error { return nil }, &observation); err != nil {
				t.Fatal(err)
			}
			if observation.Landing.Landed || observation.Landing.Refusal != kind {
				t.Fatalf("receipt = %+v", observation.Landing)
			}
		})
	}
}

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

type fakeRuntimeDetailStore struct {
	attachment.DetailStore
	read func(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error)
}

func (f fakeRuntimeDetailStore) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	return f.read(ctx, organization, ref)
}

func TestHydrateNativeAttemptTenantDegradesCorruptCheckpointForExplanationRead(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	run := tracker.NativeRunData{
		RunID:        "run_example",
		AttemptID:    "attempt_example",
		LeaseID:      "lease_example",
		FencingToken: 1,
		PolicyID:     "policy_example",
	}
	runRaw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	runRef := attachment.ArchiveReference{Key: "run-key", UncompressedSize: int64(len(runRaw))}
	checkpointKey := "checkpoint-key"
	checkpointRef := attachment.ArchiveReference{Key: checkpointKey, UncompressedSize: 32}
	snapshot := hubrecords.TenantAttemptSnapshot{
		Attempt: leasestore.Attempt{
			ID:                  "attempt_example",
			OrganizationID:      "org_example",
			IssueID:             1,
			LeaseID:             "lease_example",
			FencingToken:        1,
			RunID:               "run_example",
			Status:              "failed",
			CheckpointObjectKey: &checkpointKey,
			StartedAt:           now.Add(-time.Minute),
			UpdatedAt:           now,
		},
		Lease: leasestore.Lease{
			LeaseID:      "lease_example",
			FencingToken: 1,
			RenewedAt:    now.Add(-time.Minute),
			ExpiresAt:    now.Add(time.Minute),
		},
		Event:             eventstore.Event{OrganizationID: "org_example", ProjectID: "proj_example", WorkItemID: "wi_example", AttemptID: "attempt_example"},
		Payload:           &runRef,
		CheckpointPayload: &checkpointRef,
	}

	for _, tc := range []struct {
		name          string
		explanation   bool
		checkpointErr error
		wantErr       error
	}{
		{
			name:          "explanation read degrades corrupt checkpoint",
			explanation:   true,
			checkpointErr: artifact.ErrIntegrity,
		},
		{
			name:          "explanation read degrades missing checkpoint",
			explanation:   true,
			checkpointErr: artifact.ErrMissing,
		},
		{
			name:          "explanation read still fails on storage outage",
			explanation:   true,
			checkpointErr: artifact.ErrStorage,
			wantErr:       artifact.ErrStorage,
		},
		{
			name:          "non-explanation read still fails on corrupt checkpoint",
			explanation:   false,
			checkpointErr: artifact.ErrIntegrity,
			wantErr:       artifact.ErrIntegrity,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := fakeRuntimeDetailStore{
				read: func(_ context.Context, _ string, ref attachment.ArchiveReference) ([]byte, error) {
					if ref.Key == checkpointKey {
						return nil, tc.checkpointErr
					}
					return runRaw, nil
				},
			}
			deps := AttemptDeps{
				Details:    func() attachment.DetailStore { return store },
				DetailsFor: func(context.Context) attachment.DetailStore { return store },
				Now:        func() time.Time { return now },
			}
			ctx := t.Context()
			if tc.explanation {
				ctx = context.WithValue(ctx, hubcontent.ExplanationReadKey{}, true)
			}
			attempt, err := deps.HydrateNativeAttemptTenant(ctx, snapshot, now)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("HydrateNativeAttemptTenant error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && (attempt.AttemptID != "attempt_example" || attempt.Checkpoint != nil) {
				t.Fatalf("HydrateNativeAttemptTenant = %+v, want attempt_example with nil checkpoint", attempt)
			}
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

func TestValidateNativeRuntimeSanitizesIdentity(t *testing.T) {
	t.Parallel()
	obs := &tracker.NativeRuntimeObservation{
		Phase: "implementation",
		Identity: agentidentity.Identity{
			BackendID:       "sentinel-private\ninvalid",
			BackendKind:     "claude",
			Route:           "route-private",
			Role:            "implementer",
			Selection:       agentidentity.Selection{Policy: "default"},
			Provider:        agentidentity.NewValue("anthropic", agentidentity.ProvenanceRuntime),
			RequestedModel:  agentidentity.NewValue("claude-opus-4-6@2026", agentidentity.ProvenanceConfigured),
			ResolvedModel:   agentidentity.NewValue("claude-opus-4-6[1m]", agentidentity.ProvenanceRuntime),
			ReasoningEffort: agentidentity.NewValue("high", agentidentity.ProvenanceRuntime),
			ServiceTier:     agentidentity.NewValue("priority (beta)", agentidentity.ProvenanceRuntime),
		},
	}
	if err := ValidateNativeRuntime(func(err error, _, _ string) error { return err }, func(*tracker.NativeGitHubScope) error { return nil }, obs); err != nil {
		t.Fatalf("ValidateNativeRuntime error = %v", err)
	}
	if obs.Identity.BackendID != "" {
		t.Errorf("BackendID = %q, want empty", obs.Identity.BackendID)
	}
	if obs.Identity.BackendKind != "claude" || obs.Identity.Role != "implementer" {
		t.Errorf("BackendKind/Role = (%q, %q), want (claude, implementer)", obs.Identity.BackendKind, obs.Identity.Role)
	}
	if obs.Identity.Route != "" || obs.Identity.Selection != (agentidentity.Selection{}) {
		t.Errorf("Route/Selection not cleared: %+v", obs.Identity)
	}
	if obs.Identity.RequestedModel.Value != "claude-opus-4-6@2026" {
		t.Errorf("RequestedModel = %+v, want claude-opus-4-6@2026", obs.Identity.RequestedModel)
	}
	if obs.Identity.ResolvedModel.Value != "claude-opus-4-6[1m]" {
		t.Errorf("ResolvedModel = %+v, want claude-opus-4-6[1m]", obs.Identity.ResolvedModel)
	}
	if obs.Identity.ServiceTier != (agentidentity.Value{}) {
		t.Errorf("ServiceTier = %+v, want zero", obs.Identity.ServiceTier)
	}
}

func TestValidateNativeRuntimeSanitizesOptionalObservations(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	validTiming := gate.Interval("finalization", now.Add(-time.Second), now, "clean")
	validTiming.Command = "go test ./..."
	validTiming.ReceiptID = validTiming.ID()
	invalidTiming := gate.PipelineTiming{Command: "sentinel-private"}
	reject := func(err error, _, _ string) error { return err }
	rejectGitHub := func(*tracker.NativeGitHubScope) error { return errors.New("invalid github scope") }

	t.Run("malformed optional observations with valid completion are sanitized and accepted", func(t *testing.T) {
		t.Parallel()
		obs := &tracker.NativeRuntimeObservation{
			LocalAttemptID:  4,
			Generation:      2,
			Phase:           "completed",
			HeartbeatAt:     now,
			Completion:      &tracker.NativeCompletionObservation{ObservedAt: now},
			PipelineDropped: -3,
			Pipeline:        []gate.PipelineTiming{validTiming, invalidTiming},
			Activity:        &workflowmetrics.ActivityProfile{Schema: 2, AttemptID: 99, Generation: 99},
			Landing: &tracker.NativeLandingReceipt{
				RefusalKind:     "checks_pending",
				Waiting:         true,
				PipelineDropped: -1,
				Pipeline:        []gate.PipelineTiming{validTiming, invalidTiming},
			},
			REST: &tracker.NativeRESTEvidence{
				Requests:           5,
				WindowsDropped:     -2,
				DivergencesDropped: -1,
				Windows: []tracker.NativeRESTWindow{
					{CredentialIdentity: "github-rest:0123456789ab", Resource: "core", EndpointFamily: "pull requests", Requests: 2},
					{CredentialIdentity: "sentinel-private", EndpointFamily: "sentinel-private", Requests: -1},
				},
				Divergences: []tracker.NativeRESTDivergence{
					{CredentialIdentity: "github-rest:0123456789ab", Resource: "core", Attribution: "unattributed", ObservedRequests: 2, DetentRequests: 1, UnattributedRequests: 1},
					{CredentialIdentity: "sentinel-private", Attribution: "sentinel-private", ObservedRequests: -1},
				},
			},
			GitHub: &tracker.NativeGitHubScope{Scope: "sentinel-private"},
		}
		if err := ValidateNativeRuntime(reject, rejectGitHub, obs); err != nil {
			t.Fatalf("ValidateNativeRuntime error = %v", err)
		}
		if obs.Completion == nil || obs.Completion.Source != "host_native_completion" {
			t.Fatalf("Completion = %+v, want preserved host completion", obs.Completion)
		}
		if len(obs.Pipeline) != 1 || obs.Pipeline[0].ReceiptID != validTiming.ReceiptID || obs.PipelineDropped != 1 {
			t.Fatalf("Pipeline = %+v (dropped=%d), want 1 valid timing and dropped=1", obs.Pipeline, obs.PipelineDropped)
		}
		if obs.Activity != nil {
			t.Fatalf("Activity = %+v, want nil for mismatched profile", obs.Activity)
		}
		if obs.Landing == nil || len(obs.Landing.Pipeline) != 1 || obs.Landing.PipelineDropped != 1 {
			t.Fatalf("Landing.Pipeline = %+v, want 1 valid timing and dropped=1", obs.Landing)
		}
		if obs.REST == nil || len(obs.REST.Windows) != 1 || obs.REST.WindowsDropped != 1 || obs.REST.Windows[0].BudgetScope != "native_landing" {
			t.Fatalf("REST.Windows = %+v, want 1 valid window and dropped=1", obs.REST)
		}
		if len(obs.REST.Divergences) != 1 || obs.REST.DivergencesDropped != 1 {
			t.Fatalf("REST.Divergences = %+v, want 1 valid divergence and dropped=1", obs.REST)
		}
		if obs.GitHub != nil {
			t.Fatalf("GitHub = %+v, want nil when invalid", obs.GitHub)
		}
	})

	t.Run("oversized valid activity profile is bounded instead of rejected", func(t *testing.T) {
		t.Parallel()
		spans := make([]workflowmetrics.ActivitySpan, 1026)
		for i := range spans {
			spans[i] = workflowmetrics.ActivitySpan{
				ID:        "span",
				Kind:      "implementation",
				StartedAt: now.Add(time.Duration(i) * time.Millisecond),
			}
		}
		obs := &tracker.NativeRuntimeObservation{
			LocalAttemptID: 4,
			Generation:     2,
			Phase:          "implementation",
			HeartbeatAt:    now,
			Activity: &workflowmetrics.ActivityProfile{
				Schema:     1,
				AttemptID:  4,
				Generation: 2,
				StartedAt:  now,
				AsOf:       now.Add(2 * time.Second),
				Spans:      spans,
			},
		}
		if err := ValidateNativeRuntime(reject, func(*tracker.NativeGitHubScope) error { return nil }, obs); err != nil {
			t.Fatalf("ValidateNativeRuntime error = %v", err)
		}
		if obs.Activity == nil || len(obs.Activity.Spans) > 1024 || obs.Activity.ProjectionOmitted < 2 {
			t.Fatalf("Activity = %+v, want bounded spans with projection omitted >= 2", obs.Activity)
		}
	})
}
