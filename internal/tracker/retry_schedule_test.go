package tracker

import (
	"testing"
	"time"
)

func TestFailureRetryScheduleAndSignature(t *testing.T) {
	t.Parallel()
	jitter := func(maxOffset time.Duration) time.Duration {
		return maxOffset * 4 / 5
	}
	want := []time.Duration{
		9 * time.Second,
		18 * time.Second,
		36 * time.Second,
		72 * time.Second,
		144 * time.Second,
		270 * time.Second,
		270 * time.Second,
	}
	for i, w := range want {
		got := JitteredFailureRetryDelay(FailureRetryDelay(i+1, DefaultFailureRetryBaseDelay, DefaultMaxRetryBackoff), jitter)
		if got != w {
			t.Fatalf("attempt %d: delay = %s, want %s", i+1, got, w)
		}
	}

	if sig := PreProviderFailureSignature(&NativeTerminalFailure{Stage: "pre_provider", ErrorClass: "provider_identity_mismatch_model"}); sig != "pre_provider:provider_identity_mismatch_model" {
		t.Fatalf("signature = %q", sig)
	}
	if sig := PreProviderFailureSignature(&NativeTerminalFailure{Stage: "pre_provider", ErrorClass: "lease_released"}); sig != "" {
		t.Fatalf("lease_released signature = %q, want empty", sig)
	}
	if sig := PreProviderFailureSignature(&NativeTerminalFailure{Stage: "finalization", ErrorClass: "publication"}); sig != "" {
		t.Fatalf("non-pre_provider signature = %q, want empty", sig)
	}

	for _, tc := range []struct {
		name      string
		failure   *NativeTerminalFailure
		runnerID  string
		wantSig   string
		wantScope string
	}{
		{
			name:      "pre_provider stays runner scoped",
			failure:   &NativeTerminalFailure{Stage: "pre_provider", ErrorClass: "checkout"},
			runnerID:  "runner_a",
			wantSig:   "pre_provider:checkout",
			wantScope: "runner_a",
		},
		{
			name:      "instance attributed protocol failure stays runner scoped",
			failure:   &NativeTerminalFailure{Stage: "implement", Attribution: "instance", ErrorClass: "protocol"},
			runnerID:  "runner_a",
			wantSig:   "implement:protocol",
			wantScope: "runner_a",
		},
		{
			name:      "workspace resource exhaustion stays runner scoped",
			failure:   &NativeTerminalFailure{Stage: "workspace_preparation", ErrorClass: WorkspaceSharedMemoryExhausted},
			runnerID:  "runner_a",
			wantSig:   "workspace_preparation:workspace_shared_memory_exhausted",
			wantScope: "runner_a",
		},
		{
			name:      "provider refusal stays runner scoped",
			failure:   &NativeTerminalFailure{Stage: "security_audit", ErrorClass: "provider_refusal"},
			runnerID:  "runner_a",
			wantSig:   "security_audit:provider_refusal",
			wantScope: "runner_a",
		},
		{
			name:      "security_audit failure is issue wide",
			failure:   &NativeTerminalFailure{Stage: "security_audit", ErrorClass: "infrastructure"},
			runnerID:  "runner_a",
			wantSig:   "security_audit:infrastructure",
			wantScope: IssueWideRetryRunnerID,
		},
		{
			name:      "validator timeout without class uses provider code",
			failure:   &NativeTerminalFailure{Stage: "validator", ProviderCode: "rate_limit_exceeded"},
			runnerID:  "runner_a",
			wantSig:   "validator:rate_limit_exceeded",
			wantScope: IssueWideRetryRunnerID,
		},
		{
			name:      "lease_released is not backed off",
			failure:   &NativeTerminalFailure{Stage: "validator", ErrorClass: "lease_released"},
			runnerID:  "runner_a",
			wantSig:   "",
			wantScope: "",
		},
		{
			name:      "cancelled is not backed off",
			failure:   &NativeTerminalFailure{Stage: "review", ErrorClass: "cancelled"},
			runnerID:  "runner_a",
			wantSig:   "",
			wantScope: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sig, scope := MachineFailureRetryTarget(tc.failure, tc.runnerID)
			if sig != tc.wantSig || scope != tc.wantScope {
				t.Fatalf("MachineFailureRetryTarget() = (%q, %q), want (%q, %q)", sig, scope, tc.wantSig, tc.wantScope)
			}
		})
	}
}
