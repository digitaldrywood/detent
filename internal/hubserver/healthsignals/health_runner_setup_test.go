package healthsignals

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// TestHealthRunnerSetupFindings is #1408. Repeated pre-provider failures that
// the runner attributes to the instance surface as a Diagnostics finding on
// that runner, with no baseline required, while issue-attributed, older and
// other runners' failures do not.
func TestHealthRunnerSetupFindings(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 18, 14, 0, 0, 0, time.UTC)
	setup := func(runner, sig string, age time.Duration, n int, instance bool) []RateAttempt {
		out := []RateAttempt{}
		for i := range n {
			out = append(out, RateAttempt{ID: fmt.Sprint(runner, "-", age, "-", i), Item: fmt.Sprint("item-", i), Status: "failed", Runner: runner, Signature: sig, InstanceSetupFailure: instance, At: now.Add(-age)})
		}
		return out
	}
	const defaultSig = "workspace hook after_create failed (exit status <n>)"
	for _, test := range []struct {
		name     string
		attempts []RateAttempt
		want     map[string]int
	}{
		{name: "repeated instance setup failures on one runner", attempts: setup("runner-air", defaultSig, 10*time.Minute, 3, true), want: map[string]int{"runner-air": 3}},
		{name: "each failing runner with distinct signature is reported", attempts: append(setup("runner-air", defaultSig, 5*time.Minute, 4, true), setup("runner-mini", "provider_identity_mismatch_model", 20*time.Minute, 3, true)...), want: map[string]int{"runner-air": 4, "runner-mini": 3}},
		{name: "below threshold is quiet", attempts: setup("runner-air", defaultSig, 10*time.Minute, 2, true), want: map[string]int{}},
		{name: "older failures are quiet", attempts: setup("runner-air", defaultSig, 2*time.Hour, 6, true), want: map[string]int{}},
		{name: "issue attributed failures are quiet", attempts: setup("runner-air", defaultSig, 10*time.Minute, 6, false), want: map[string]int{}},
		{name: "unattributed runner is quiet", attempts: setup("", defaultSig, 10*time.Minute, 6, true), want: map[string]int{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := map[string]int{}
			for _, f := range EvaluateRates(now, []RateProject{{ID: "project", Attempts: test.attempts}}) {
				if f.Signal != "runner_setup_failures" || f.Subject.Kind != "runner" {
					continue
				}
				if f.Class != "instance" || len(f.Evidence.AttemptIDs) == 0 || len(f.Evidence.Signatures) != 1 {
					t.Fatalf("finding = %#v, want an instance runner finding with attempt and signature evidence", f)
				}
				got[f.Subject.ID] = f.Evidence.Counts["failures_1h"]
			}
			if fmt.Sprint(got) != fmt.Sprint(test.want) {
				t.Fatalf("runner setup findings = %v, want %v", got, test.want)
			}
		})
	}

	t.Run("failures below threshold in each project aggregate per runner", func(t *testing.T) {
		t.Parallel()
		findings := EvaluateRates(now, []RateProject{{ID: "first", Attempts: setup("runner-air", defaultSig, 10*time.Minute, 2, true)}, {ID: "second", Attempts: setup("runner-air", defaultSig, 20*time.Minute, 2, true)}, {ID: "third", Attempts: setup("runner-mini", defaultSig, 10*time.Minute, 2, true)}})
		got := map[string]string{}
		for _, f := range findings {
			if f.Signal == "runner_setup_failures" {
				got[f.Subject.ID] = fmt.Sprint(f.Projects, f.Evidence.Counts["failures_1h"])
			}
		}
		if fmt.Sprint(got) != "map[runner-air:[first second] 4]" {
			t.Fatalf("runner setup findings = %v, want only runner-air across first and second with 4 failures", got)
		}
	})

	t.Run("one finding per runner across projects", func(t *testing.T) {
		t.Parallel()
		findings := EvaluateRates(now, []RateProject{{ID: "first", Attempts: setup("runner-air", defaultSig, 10*time.Minute, 3, true)}, {ID: "second", Attempts: setup("runner-air", defaultSig, 10*time.Minute, 4, true)}})
		var matched []Finding
		for _, f := range findings {
			if f.Signal == "runner_setup_failures" {
				matched = append(matched, f)
			}
		}
		if len(matched) != 1 || fmt.Sprint(matched[0].Projects) != "[first second]" || matched[0].Evidence.Counts["failures_1h"] != 7 {
			t.Fatalf("findings = %#v, want one runner finding covering both projects", matched)
		}
	})

	t.Run("unrelated signatures and recovery suppress finding while normal cancel keeps it", func(t *testing.T) {
		t.Parallel()
		unrelated := []RateAttempt{
			{ID: "u1", Item: "item-1", Status: "failed", Runner: "runner-air", Signature: "sig-a", Stage: "pre_provider", InstanceSetupFailure: true, At: now.Add(-15 * time.Minute)},
			{ID: "u2", Item: "item-2", Status: "failed", Runner: "runner-air", Signature: "sig-b", Stage: "pre_provider", InstanceSetupFailure: true, At: now.Add(-10 * time.Minute)},
			{ID: "u3", Item: "item-3", Status: "failed", Runner: "runner-air", Signature: "sig-c", Stage: "pre_provider", InstanceSetupFailure: true, At: now.Add(-5 * time.Minute)},
		}
		if got := RunnerSetupFindings(now, []RateProject{{ID: "p", Attempts: unrelated}}); len(got) != 0 {
			t.Fatalf("unrelated signatures raised finding: %#v", got)
		}

		recovered := append(setup("runner-air", defaultSig, 15*time.Minute, 3, true), RateAttempt{ID: "ok-1", Item: "item-ok", Status: "succeeded", Runner: "runner-air", At: now.Add(-5 * time.Minute)})
		if got := RunnerSetupFindings(now, []RateProject{{ID: "p", Attempts: recovered}}); len(got) != 0 {
			t.Fatalf("recovered runner kept finding: %#v", got)
		}

		progressed := []RateAttempt{
			{ID: "p1", Item: "item-1", Status: "failed", Runner: "runner-air", Signature: "sig-a", Stage: "pre_provider", InstanceSetupFailure: true, At: now.Add(-20 * time.Minute)},
			{ID: "p2", Item: "item-1", Status: "failed", Runner: "runner-air", Signature: "sig-a", Stage: "pre_provider", InstanceSetupFailure: true, At: now.Add(-15 * time.Minute)},
			{ID: "p3", Item: "item-1", Status: "failed", Runner: "runner-air", SourceVersion: "ver_2", At: now.Add(-10 * time.Minute)},
			{ID: "p4", Item: "item-1", Status: "failed", Runner: "runner-air", Signature: "sig-a", Stage: "pre_provider", InstanceSetupFailure: true, At: now.Add(-5 * time.Minute)},
		}
		if got := RunnerSetupFindings(now, []RateProject{{ID: "p", Attempts: progressed}}); len(got) != 0 {
			t.Fatalf("verified source progress did not reset setup streak: %#v", got)
		}

		withNormalCancel := append(setup("runner-air", defaultSig, 15*time.Minute, 3, true), RateAttempt{ID: "cancel-1", Item: "item-c", Status: "cancelled", Runner: "runner-air", At: now.Add(-2 * time.Minute)})
		got := RunnerSetupFindings(now, []RateProject{{ID: "p", Attempts: withNormalCancel}})
		if len(got) != 1 || got[0].Evidence.Counts["failures_1h"] != 3 || got[0].Evidence.Counts["affected_items"] != 3 || got[0].Evidence.Productivity == nil {
			t.Fatalf("normal cancellation cleared active setup finding or lost evidence: %#v", got)
		}
	})

	t.Run("cross-machine workspace_preparation refusals consolidate into one project finding", func(t *testing.T) {
		t.Parallel()
		attempts := []RateAttempt{
			{ID: "w1", EventID: "ev1", Item: "item-1", Status: "failed", Runner: "runner-a", Stage: "workspace_preparation", Signature: defaultSig, InstanceSetupFailure: true, At: now.Add(-12 * time.Minute)},
			{ID: "w2", EventID: "ev2", Item: "item-2", Status: "failed", Runner: "runner-a", Stage: "workspace_preparation", Signature: defaultSig, InstanceSetupFailure: true, At: now.Add(-8 * time.Minute)},
			{ID: "w3", EventID: "ev3", Item: "item-3", Status: "failed", Runner: "runner-b", Stage: "workspace_preparation", Signature: defaultSig, InstanceSetupFailure: true, At: now.Add(-4 * time.Minute)},
		}
		got := RunnerSetupFindings(now, []RateProject{{ID: "proj-1", Attempts: attempts}})
		if len(got) != 1 || got[0].Subject.Kind != "project" || got[0].Subject.ID != "proj-1" {
			t.Fatalf("cross-machine findings = %#v, want 1 project finding", got)
		}
		ev := got[0].Evidence
		if ev.Counts["failures_1h"] != 3 || ev.Counts["affected_runners"] != 2 || ev.Counts["affected_items"] != 3 || len(ev.EventIDs) != 3 || len(ev.WorkItemIDs) != 3 || ev.Productivity == nil || ev.Productivity.LatestFailureStage != "workspace_preparation" {
			t.Fatalf("cross-machine evidence = %#v", ev)
		}

		escalated := append(slices.Clone(attempts),
			RateAttempt{ID: "w4", EventID: "ev4", Item: "item-4", Status: "failed", Runner: "runner-a", Stage: "workspace_preparation", Signature: defaultSig, InstanceSetupFailure: true, At: now.Add(-3 * time.Minute)},
			RateAttempt{ID: "w5", EventID: "ev5", Item: "item-5", Status: "failed", Runner: "runner-b", Stage: "workspace_preparation", Signature: defaultSig, InstanceSetupFailure: true, At: now.Add(-2 * time.Minute)},
			RateAttempt{ID: "w6", EventID: "ev6", Item: "item-6", Status: "failed", Runner: "runner-b", Stage: "workspace_preparation", Signature: defaultSig, InstanceSetupFailure: true, At: now.Add(-1 * time.Minute)},
		)
		afterEscalation := RunnerSetupFindings(now, []RateProject{{ID: "proj-1", Attempts: escalated}})
		if len(afterEscalation) != 1 || afterEscalation[0].Subject.Kind != "project" || afterEscalation[0].Subject.ID != "proj-1" || afterEscalation[0].Evidence.Counts["failures_1h"] != 6 || afterEscalation[0].Evidence.Counts["affected_runners"] != 2 {
			t.Fatalf("escalated cross-machine findings = %#v, want single consolidated project finding with 6 failures across 2 runners", afterEscalation)
		}
	})

	t.Run("reservation start refusal receipts with no attempt row open and clear findings", func(t *testing.T) {
		t.Parallel()
		refusals := []RateStartRefusal{}
		for i := range 5 {
			refusals = append(refusals, RateStartRefusal{
				LeaseID:    fmt.Sprintf("lease-%d", i+1),
				EvidenceID: fmt.Sprintf("refusal-ev-%d", i+1),
				Item:       fmt.Sprintf("item-%d", i+1),
				Runner:     "runner-air",
				Stage:      "provider_start",
				Signature:  "provider_identity_mismatch_model",
				At:         now.Add(-time.Duration(10-i) * time.Minute),
			})
		}
		all := EvaluateRates(now, []RateProject{{ID: "proj-1", StartRefusals: refusals}})
		if len(all) != 1 || all[0].Signal != "runner_setup_failures" || all[0].Subject.Kind != "runner" || all[0].Subject.ID != "runner-air" {
			t.Fatalf("receipt-only findings = %#v, want 1 runner_setup_failures finding", all)
		}
		ev := all[0].Evidence
		if ev.Counts["failures_1h"] != 5 || ev.Counts["affected_items"] != 5 || len(ev.AttemptIDs) != 0 || len(ev.EventIDs) != 5 || len(ev.WorkItemIDs) != 5 || len(ev.Signatures) != 1 || ev.Productivity == nil || ev.Productivity.LatestFailureStage != "provider_start" {
			t.Fatalf("receipt-only evidence = %+v", ev)
		}

		recovered := RunnerSetupFindings(now, []RateProject{{
			ID:            "proj-1",
			StartRefusals: refusals,
			Attempts:      []RateAttempt{{ID: "ok-1", Item: "item-ok", Status: "succeeded", Runner: "runner-air", At: now.Add(-time.Minute)}},
		}})
		if len(recovered) != 0 {
			t.Fatalf("recovered receipt-only findings = %#v, want none", recovered)
		}
	})

	t.Run("global capacity contention start refusals never raise runner_setup_failures", func(t *testing.T) {
		t.Parallel()
		for _, sig := range []string{"global_slot_unavailable", "global_capacity_full"} {
			refusals := []RateStartRefusal{}
			for i := range 6 {
				runner := "runner-air"
				if i%2 == 1 {
					runner = "runner-mini"
				}
				refusals = append(refusals, RateStartRefusal{
					LeaseID:    fmt.Sprintf("lease-%s-%d", sig, i),
					EvidenceID: fmt.Sprintf("refusal-%s-%d", sig, i),
					Item:       fmt.Sprintf("item-%d", i),
					Runner:     runner,
					Stage:      "dispatch",
					Signature:  sig,
					At:         now.Add(-time.Duration(10-i) * time.Minute),
				})
			}
			if got := RunnerSetupFindings(now, []RateProject{{ID: "proj-1", StartRefusals: refusals}}); len(got) != 0 {
				t.Fatalf("capacity contention %s raised runner_setup_failures: %#v", sig, got)
			}
		}
	})
}
