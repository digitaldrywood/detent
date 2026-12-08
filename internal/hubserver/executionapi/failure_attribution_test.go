package executionapi

import (
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/healthsignals"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestPreProviderFailureDecisionRetainsUsage(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	for _, test := range []struct {
		name, outcome string
		allow         bool
	}{
		{"instance", "instance", true}, {"issue", "issue", true}, {"unknown", "unknown", true}, {"invalid", "park", false}, {"absent", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			failure := &tracker.NativeTerminalFailure{ObservedAt: now}
			if test.outcome != "" {
				failure.Decision = &tracker.FailureAttribution{Outcome: test.outcome, Reason: "recorded decision", Evidence: tracker.FailureEvidence{Step: "checkout"}}
			}
			data := tracker.NativeRunData{Sequence: 1, Outcome: "failed", TerminalFailure: failure, Runtime: &tracker.NativeRuntimeObservation{LocalAttemptID: 1, Generation: 1, HeartbeatAt: now, Phase: "completed"}, Usage: []tracker.NativeUsage{{Provider: "example", Model: "example", Input: 10, Output: 1}}}
			err := ValidateNativeExecution(func(err error, _, _ string) error { return err }, nil, data, "run.finished")
			if (err == nil) != test.allow {
				t.Fatalf("allowed=%v error=%v", test.allow, err)
			}
			if test.allow && (failure.Stage != "pre_provider" || failure.Attribution != test.outcome) {
				t.Fatalf("attribution lost: %+v", failure)
			}
		})
	}
}

func TestApplyHealthAttemptDataSetupRefusalClassification(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		status    string
		data      tracker.NativeRunData
		wantSetup bool
		wantSig   bool
	}{
		{
			name:   "pre_provider model mismatch without instance attribution",
			status: "failed",
			data: tracker.NativeRunData{
				TerminalFailure: &tracker.NativeTerminalFailure{
					Stage:      "pre_provider",
					ErrorClass: "provider_identity_mismatch_model",
					Error:      "runner refused start: model mismatch",
				},
			},
			wantSetup: true,
			wantSig:   true,
		},
		{
			name:   "workspace_preparation hook failure",
			status: "failed",
			data: tracker.NativeRunData{
				TerminalFailure: &tracker.NativeTerminalFailure{
					Stage:       "workspace_preparation",
					Attribution: "instance",
					ErrorClass:  "workspace_hook",
					Error:       "workspace hook after_create failed (exit status 1)",
				},
			},
			wantSetup: true,
			wantSig:   true,
		},
		{
			name:   "review preparation cancellation with instance attribution",
			status: "cancelled",
			data: tracker.NativeRunData{
				TerminalFailure: &tracker.NativeTerminalFailure{
					Stage:       "review",
					Attribution: "instance",
					ErrorClass:  "workspace_hook",
					Error:       "review preparation failed: worktree sync refused",
				},
			},
			wantSetup: true,
			wantSig:   true,
		},
		{
			name:   "review cancellation with error unrelated to setup is not a setup refusal",
			status: "cancelled",
			data: tracker.NativeRunData{
				TerminalFailure: &tracker.NativeTerminalFailure{
					Stage: "review",
					Error: "review cancelled by operator",
				},
			},
			wantSetup: false,
			wantSig:   false,
		},
		{
			name:   "review cancellation after provider start is not a setup refusal",
			status: "cancelled",
			data: tracker.NativeRunData{
				Identity: &tracker.NativeExecutionIdentity{Role: "review"},
				TerminalFailure: &tracker.NativeTerminalFailure{
					Stage:       "review",
					Attribution: "instance",
					ErrorClass:  "workspace_hook",
					Error:       "review cancelled after provider start",
				},
			},
			wantSetup: false,
			wantSig:   false,
		},
		{
			name:      "normal cancellation without terminal failure",
			status:    "cancelled",
			data:      tracker.NativeRunData{},
			wantSetup: false,
			wantSig:   false,
		},
		{
			name:   "lease_released cancellation is not a setup refusal",
			status: "cancelled",
			data: tracker.NativeRunData{
				TerminalFailure: &tracker.NativeTerminalFailure{
					Stage:      "pre_provider",
					ErrorClass: "lease_released",
					Error:      "attempt cancelled before provider start; release reason: dispatch_deferred",
				},
			},
			wantSetup: false,
			wantSig:   false,
		},
		{
			name:   "issue attributed pre_provider failure is not a setup refusal",
			status: "failed",
			data: tracker.NativeRunData{
				TerminalFailure: &tracker.NativeTerminalFailure{
					Stage:       "pre_provider",
					Attribution: "issue",
					ErrorClass:  "source_recovery",
					Error:       "native checkpoint requires recovery",
				},
			},
			wantSetup: false,
			wantSig:   true,
		},
		{
			name:   "unclassified pre_provider failure is not a setup refusal",
			status: "failed",
			data: tracker.NativeRunData{
				TerminalFailure: &tracker.NativeTerminalFailure{
					Stage: "pre_provider",
					Error: "unknown setup error",
				},
			},
			wantSetup: false,
			wantSig:   true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			attempt := healthsignals.RateAttempt{Status: test.status}
			ApplyHealthAttemptData(&attempt, test.data)
			if attempt.InstanceSetupFailure != test.wantSetup {
				t.Fatalf("InstanceSetupFailure = %t, want %t (attempt=%+v)", attempt.InstanceSetupFailure, test.wantSetup, attempt)
			}
			if (attempt.Signature != "") != test.wantSig {
				t.Fatalf("Signature = %q, want non-empty=%t", attempt.Signature, test.wantSig)
			}
		})
	}
}
