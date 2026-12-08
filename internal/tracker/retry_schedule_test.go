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
}
