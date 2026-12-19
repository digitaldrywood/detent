package progresscheck

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAttemptDiagnosticsRetainsFailureOutput(t *testing.T) {
	for _, test := range []struct {
		name string
		data tracker.NativeRunData
		want []string
	}{
		{name: "source finalization", data: tracker.NativeRunData{Runtime: &tracker.NativeRuntimeObservation{Validation: &gate.CommandResult{Command: "go test ./example", ExitCode: 2, Output: "TestExample: expected repaired value, got old value"}}}, want: []string{"go test ./example", "expected repaired value", `"exit_code":2`}},
		{name: "landing gate", data: tracker.NativeRunData{Runtime: &tracker.NativeRuntimeObservation{Landing: &tracker.NativeLandingReceipt{Gate: &gate.CommandResult{Output: "gate tool cannot load configuration", ExitCode: 2}}}}, want: []string{"landing gate", "cannot load configuration"}},
		{name: "validator findings and commands", data: tracker.NativeRunData{Steps: []tracker.NativeStepReceipt{{Step: "validator", Validator: &gate.ValidatorResult{Summary: "Assertion not repaired", Findings: []gate.Finding{{Body: "return value still violates TestExample", Path: "example.go"}}, Commands: []gate.CommandResult{{Command: "go test ./example", Output: "TestExample still fails"}}}}}}, want: []string{"Assertion not repaired", "return value still violates", "example.go", "TestExample still fails"}},
		{name: "bounded output keeps diagnostic tail", data: tracker.NativeRunData{Runtime: &tracker.NativeRuntimeObservation{Validation: &gate.CommandResult{Output: "command begins\n" + strings.Repeat("noise", MaxInputBytes) + "\nfailing assertion at end"}}}, want: []string{"command begins", "truncated", "failing assertion at end", `"output_truncated":true`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.data.AttemptID = "attempt_example"
			got := AttemptDiagnostics(tracker.NativeAttempt{NativeRunData: test.data})
			if len(got) > 13<<10 || !strings.Contains(got, "attempt_example") {
				t.Fatalf("diagnostic bounds or evidence identity lost: bytes=%d", len(got))
			}
			for _, want := range test.want {
				if !strings.Contains(got, want) {
					t.Fatalf("diagnostic missing %q: %s", want, got)
				}
			}
		})
	}
}

func TestNativeRequestBoundsAndAuditBindings(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		text string
	}{
		{"large text", strings.Repeat("evidence ", MaxInputBytes)},
		{"JSON escaped text", strings.Repeat("\x00", MaxInputBytes)},
	} {
		t.Run(test.name, func(t *testing.T) {
			recovery := tracker.NativeRecovery{Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "example-project", WorkItemID: "example-issue", Revision: 2}, Body: test.text}}
			for i := range 30 {
				recovery.Attempts = append(recovery.Attempts, tracker.NativeAttempt{NativeRunData: tracker.NativeRunData{AttemptID: fmt.Sprintf("attempt-%d", i), Outcome: "failed", TerminalFailure: &tracker.NativeTerminalFailure{Error: test.text, Stage: "publication", Attribution: "instance", ErrorClass: "publication"}}, Checkpoint: &tracker.NativeCheckpoint{HeadSHA: "head", BaseSHA: "base", CommitSHA: "checkpoint"}})
				recovery.Discussion = append(recovery.Discussion, tracker.NativeComment{ID: fmt.Sprintf("comment-%d", i), Revision: 1, Body: test.text, Actor: tracker.Actor{Kind: "human"}})
			}
			recovery.ChangeDetail = &tracker.ChangeDetail{Reviews: []tracker.ChangeReview{{ID: "audit", SecurityAudit: &tracker.SecurityAuditReview{Verdict: "pass", Run: securityaudit.Run{HeadSHA: "audited-head", BaseSHA: "audited-base"}}}}}
			request := NativeRequest(recovery, "policy", "instance")
			if len(request.Attempts) != MaxAttempts || request.Attempts[0].ID != "attempt-18" || len(request.Comments) != MaxComments {
				t.Fatalf("request bounds: attempts=%d comments=%d", len(request.Attempts), len(request.Comments))
			}
			if request.Attempts[0].Attribution != "instance" || request.Attempts[0].CheckpointSHA != "checkpoint" {
				t.Fatal("attribution or checkpoint lost")
			}
			if len(request.Receipts) != 1 || request.Receipts[0].Step != "security_audit" || request.Receipts[0].BaseSHA != "audited-base" || request.Receipts[0].HeadSHA != "audited-head" || request.Receipts[0].Outcome != "pass" {
				t.Fatalf("audit bindings=%+v", request.Receipts)
			}
			encoded, err := json.Marshal(request)
			if err != nil || len(encoded) > MaxInputBytes {
				t.Fatalf("input bytes=%d err=%v", len(encoded), err)
			}
			if _, err := request.ID(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNativeRequestActiveAttemptDoesNotRetryOlderFailure(t *testing.T) {
	t.Parallel()
	recovery := tracker.NativeRecovery{Attempts: []tracker.NativeAttempt{
		{NativeRunData: tracker.NativeRunData{AttemptID: "failed", Outcome: "failed"}, Status: "failed"},
		{NativeRunData: tracker.NativeRunData{AttemptID: "current"}, Status: "running"},
	}}
	if NativeRequest(recovery, "policy", "instance").NeedsCheck() {
		t.Fatal("active continuation prompted a progress check")
	}
}

func TestNativeEmptyLandingSuccessRequiresProgressCheck(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"succeeded", "failed"} {
		t.Run(outcome, func(t *testing.T) {
			recovery := tracker.NativeRecovery{
				Issue:    tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "example-project", WorkItemID: "example-issue", Revision: 1}},
				Attempts: []tracker.NativeAttempt{{NativeRunData: tracker.NativeRunData{AttemptID: "merge-attempt", Outcome: outcome, Identity: &tracker.NativeExecutionIdentity{Role: "merge"}, Runtime: &tracker.NativeRuntimeObservation{Landing: &tracker.NativeLandingReceipt{RefusalKind: "nothing_to_land", Refusal: "the published source has no deliverable to verify", BaseSHA: "base", HeadSHA: "head"}}}}},
			}
			if !NativeRequest(recovery, "policy", "instance").NeedsCheck() {
				t.Fatal("empty landing skipped progress check")
			}
		})
	}
}

func TestNativeCompletionAvailabilityUsesCurrentReviewedEmptySource(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		current string
		status  string
		empty   bool
		want    bool
	}{
		{name: "reviewed empty source", current: "empty", status: "reviewed", empty: true, want: true},
		{name: "review pending", current: "empty", status: "review_required", empty: true},
		{name: "audit rejected", current: "empty", status: "changes_requested", empty: true},
		{name: "older empty source", current: "current", status: "reviewed", empty: true},
		{name: "reviewed deliverable", current: "empty", status: "reviewed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			digest := tracker.ChangeSourceDigest([]byte("delta"))
			if test.empty {
				digest = tracker.ChangeSourceDigest(nil)
			}
			recovery := tracker.NativeRecovery{ChangeDetail: &tracker.ChangeDetail{Change: tracker.ChangeRequest{CurrentVersion: test.current}, Summary: tracker.ChangeSummary{Status: test.status}, Versions: []tracker.ChangeVersion{{ID: "empty", ChangeVersionInput: tracker.ChangeVersionInput{Source: &tracker.ChangeSource{DiffSHA256: digest}}}}}}
			request := NativeRequest(recovery, "policy", "instance")
			available := false
			for _, step := range request.AvailableSteps {
				available = available || step == CompleteStep
			}
			if available != test.want {
				t.Fatalf("completion available=%v want=%v request=%+v", available, test.want, request)
			}
		})
	}
}

func TestNativeNoProgressSuccessRequiresCheck(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*tracker.NativeRecovery)
		want   bool
	}{
		{"finalization changed zero", func(r *tracker.NativeRecovery) { r.Attempts[1].Finalization.Changed = false }, true},
		{"no work product", func(r *tracker.NativeRecovery) {
			r.Attempts[1].Finalization = nil
			r.Attempts[1].Identity = &tracker.NativeExecutionIdentity{Role: "rework"}
		}, true},
		{"blocked source recovery", func(r *tracker.NativeRecovery) {
			r.Attempts[1].Disposition = &tracker.NativeDisposition{Status: "blocked", ReasonCode: "source_recovery_required"}
		}, true},
		{"repeated typed refusal", func(r *tracker.NativeRecovery) {
			for i := range r.Attempts {
				r.Attempts[i].Runtime = &tracker.NativeRuntimeObservation{Landing: &tracker.NativeLandingReceipt{RefusalKind: "source_missing", BaseSHA: "base", HeadSHA: "head"}}
			}
		}, true},
		{"productive success", func(*tracker.NativeRecovery) {}, false},
		{"same prose is not a refusal", func(r *tracker.NativeRecovery) {
			for i := range r.Attempts {
				r.Attempts[i].Runtime = &tracker.NativeRuntimeObservation{Landing: &tracker.NativeLandingReceipt{Refusal: "source missing", BaseSHA: "base", HeadSHA: "head"}}
			}
		}, false},
		{"changed source refusal", func(r *tracker.NativeRecovery) {
			for i := range r.Attempts {
				r.Attempts[i].Runtime = &tracker.NativeRuntimeObservation{Landing: &tracker.NativeLandingReceipt{RefusalKind: "source_missing", BaseSHA: "base", HeadSHA: "head"}}
			}
			r.Attempts[1].Runtime.Landing.HeadSHA = "new-head"
		}, false},
		{"changed base refusal", func(r *tracker.NativeRecovery) {
			for i := range r.Attempts {
				r.Attempts[i].Runtime = &tracker.NativeRuntimeObservation{Landing: &tracker.NativeLandingReceipt{RefusalKind: "source_missing", BaseSHA: "base", HeadSHA: "head"}}
			}
			r.Attempts[1].Runtime.Landing.BaseSHA = "new-base"
		}, false},
		{"different typed refusal", func(r *tracker.NativeRecovery) {
			for i := range r.Attempts {
				r.Attempts[i].Runtime = &tracker.NativeRuntimeObservation{Landing: &tracker.NativeLandingReceipt{RefusalKind: "source_missing", BaseSHA: "base", HeadSHA: "head"}}
			}
			r.Attempts[1].Runtime.Landing.RefusalKind = "audit_missing"
		}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := tracker.NativeRecovery{Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "project", WorkItemID: "issue", Revision: 1}}}
			for _, id := range []string{"prior", "latest"} {
				r.Attempts = append(r.Attempts, tracker.NativeAttempt{NativeRunData: tracker.NativeRunData{AttemptID: id, Outcome: "succeeded", Finalization: &tracker.NativeFinalization{Changed: true, BaseSHA: "base", HeadSHA: "head"}}})
			}
			test.mutate(&r)
			if needed := NativeRequest(r, "policy", "instance").NeedsCheck(); needed != test.want {
				t.Fatalf("NeedsCheck=%v, want %v", needed, test.want)
			}
		})
	}
}

func TestNativePreStartAndReviewSetupRefusals(t *testing.T) {
	t.Parallel()
	const (
		baseSHA  = "1111111111111111111111111111111111111111"
		head1SHA = "2222222222222222222222222222222222222222"
		head2SHA = "3333333333333333333333333333333333333333"
		treeSHA  = "4444444444444444444444444444444444444444"
		policyID = "policy-1"
	)
	preStartRefusal := func(id, machine, reason string) tracker.NativeAttempt {
		return tracker.NativeAttempt{
			Status: "cancelled",
			NativeRunData: tracker.NativeRunData{
				AttemptID: id, MachineID: tracker.MachineID(machine), Outcome: "cancelled",
				TerminalFailure: &tracker.NativeTerminalFailure{
					Stage: "pre_provider", ErrorClass: "lease_released", Attribution: "instance",
					Error: "attempt cancelled before provider start; release reason: " + reason,
				},
			},
		}
	}
	reviewSetupCancel := func(id, machine, stage, class, msg string) tracker.NativeAttempt {
		return tracker.NativeAttempt{
			Status: "cancelled",
			NativeRunData: tracker.NativeRunData{
				AttemptID: id, MachineID: tracker.MachineID(machine), Outcome: "cancelled",
				TerminalFailure: &tracker.NativeTerminalFailure{
					Stage: stage, ErrorClass: class, Attribution: "instance", Error: msg,
				},
			},
		}
	}
	publishedSuccess := func(id, role, head string) tracker.NativeAttempt {
		return tracker.NativeAttempt{
			Status: "succeeded",
			NativeRunData: tracker.NativeRunData{
				AttemptID: id, Outcome: "succeeded",
				Identity:     &tracker.NativeExecutionIdentity{Role: role},
				Finalization: &tracker.NativeFinalization{Changed: true, BaseSHA: baseSHA, HeadSHA: head},
			},
		}
	}
	publishedDetail := func(head string, reviews ...tracker.ChangeReview) *tracker.ChangeDetail {
		return &tracker.ChangeDetail{
			Change:  tracker.ChangeRequest{CurrentVersion: "ver_1"},
			Summary: tracker.ChangeSummary{Status: "review_required"},
			Versions: []tracker.ChangeVersion{{
				ID: "ver_1",
				ChangeVersionInput: tracker.ChangeVersionInput{
					BaseSHA: baseSHA, HeadSHA: head, PolicyID: policyID,
					Validation: &gate.CommandResult{
						Stage: gate.StageSourceFinalization, Command: "go test ./example",
						HeadSHA: head, TreeSHA: treeSHA, ExitCode: 0,
					},
				},
			}},
			Reviews: reviews,
		}
	}

	startRefusal := func(id, runner, stage, sig string, gen tracker.FencingToken, at time.Time) tracker.NativeStartRefusalReceipt {
		return tracker.NativeStartRefusalReceipt{
			EvidenceID: id, RunnerID: runner, Stage: stage, Signature: sig, Generation: gen, RefusedAt: at,
		}
	}
	baseTime := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)

	for _, test := range []struct {
		name             string
		recovery         tracker.NativeRecovery
		want             bool
		wantStep         string
		wantIDs          int
		wantStartRefusal int
	}{
		{
			name: "ordinary cancellations and scheduling deferrals do not trigger check",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{
					{Status: "cancelled", NativeRunData: tracker.NativeRunData{AttemptID: "att-1", Outcome: "cancelled"}},
					preStartRefusal("att-2", "machine-a", "cancelled"),
					preStartRefusal("att-3", "machine-a", "released"),
					preStartRefusal("att-4", "machine-a", "dispatch_deferred"),
					preStartRefusal("att-5", "machine-a", "dispatch_deferred"),
				},
			},
			want: false, wantIDs: 5,
		},
		{
			name: "operator_stopped failed interrupted and lost pre-provider releases do not trigger check",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{
					preStartRefusal("att-1", "machine-a", "operator_stopped"),
					preStartRefusal("att-2", "machine-a", "operator_stopped"),
					preStartRefusal("att-3", "machine-a", "failed"),
					preStartRefusal("att-4", "machine-a", "failed"),
					preStartRefusal("att-5", "machine-a", "interrupted"),
					preStartRefusal("att-6", "machine-a", "interrupted"),
					preStartRefusal("att-7", "machine-a", "lost"),
					preStartRefusal("att-8", "machine-a", "lost"),
				},
			},
			want: false, wantIDs: 8,
		},
		{
			name: "zero-attempt repeated fenced start refusals trigger check",
			recovery: tracker.NativeRecovery{
				StartRefusals: []tracker.NativeStartRefusalReceipt{
					startRefusal("dispatch_refusal:org_1:prj_1:lease_2:2", "runner_1", tracker.StartRefusalStageDispatch, "memory_pressure_high", 2, baseTime.Add(2*time.Minute)),
					startRefusal("dispatch_refusal:org_1:prj_1:lease_1:1", "runner_1", tracker.StartRefusalStageDispatch, "memory_pressure_high", 1, baseTime.Add(time.Minute)),
				},
			},
			want: true, wantIDs: 0, wantStartRefusal: 2,
		},
		{
			name: "zero-attempt single or replayed fenced start refusal does not trigger check",
			recovery: tracker.NativeRecovery{
				StartRefusals: []tracker.NativeStartRefusalReceipt{
					startRefusal("dispatch_refusal:org_1:prj_1:lease_1:1", "runner_1", tracker.StartRefusalStageDispatch, "memory_pressure_high", 1, baseTime.Add(time.Minute)),
					startRefusal("dispatch_refusal:org_1:prj_1:lease_1:1", "runner_1", tracker.StartRefusalStageDispatch, "memory_pressure_high", 1, baseTime.Add(time.Minute)),
				},
			},
			want: false, wantIDs: 0, wantStartRefusal: 1,
		},
		{
			name: "later productive attempt resolves prior fenced start refusals",
			recovery: tracker.NativeRecovery{
				StartRefusals: []tracker.NativeStartRefusalReceipt{
					startRefusal("dispatch_refusal:org_1:prj_1:lease_1:1", "runner_1", tracker.StartRefusalStageDispatch, "memory_pressure_high", 1, baseTime.Add(time.Minute)),
					startRefusal("dispatch_refusal:org_1:prj_1:lease_2:2", "runner_1", tracker.StartRefusalStageDispatch, "memory_pressure_high", 2, baseTime.Add(2*time.Minute)),
				},
				Attempts: []tracker.NativeAttempt{
					{
						Status: "succeeded",
						NativeRunData: tracker.NativeRunData{
							AttemptID: "att-1", FencingToken: 3, Outcome: "succeeded",
							Identity:     &tracker.NativeExecutionIdentity{Role: "implement"},
							Finalization: &tracker.NativeFinalization{Changed: true, BaseSHA: baseSHA, HeadSHA: head1SHA},
						},
					},
				},
			},
			want: false, wantIDs: 1, wantStartRefusal: 0,
		},
		{
			name: "single pre-start reservation refusal does not trigger check",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{
					preStartRefusal("att-1", "machine-a", "provider_capacity_unavailable"),
				},
			},
			want: false, wantIDs: 1,
		},
		{
			name: "duplicate delivery of one pre-start refusal does not count as distinct",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{
					preStartRefusal("att-1", "machine-a", "provider_capacity_unavailable"),
					preStartRefusal("att-1", "machine-a", "provider_capacity_unavailable"),
				},
			},
			want: false, wantIDs: 1,
		},
		{
			name: "repeated distinct pre-start reservation refusals trigger check",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{
					preStartRefusal("att-1", "machine-a", "provider_capacity_unavailable"),
					preStartRefusal("att-2", "machine-a", "cancelled"),
					preStartRefusal("att-3", "machine-a", "provider_capacity_unavailable"),
				},
			},
			want: true, wantIDs: 3,
		},
		{
			name: "unchanged published head alternating with review-setup cancellation and rework triggers check",
			recovery: tracker.NativeRecovery{
				ChangeDetail: publishedDetail(head1SHA),
				Attempts: []tracker.NativeAttempt{
					publishedSuccess("att-1", "implement", head1SHA),
					reviewSetupCancel("att-2", "machine-a", "validator", "validator", "acceptance review session setup refused"),
					publishedSuccess("att-3", "rework", head1SHA),
					reviewSetupCancel("att-4", "machine-b", "validator", "validator", "acceptance review session setup refused"),
				},
			},
			want: true, wantStep: "acceptance", wantIDs: 4,
		},
		{
			name: "rework on unchanged head after repeated review-setup cancellations stays flagged",
			recovery: tracker.NativeRecovery{
				ChangeDetail: publishedDetail(head1SHA),
				Attempts: []tracker.NativeAttempt{
					publishedSuccess("att-1", "implement", head1SHA),
					reviewSetupCancel("att-2", "machine-a", "validator", "validator", "acceptance review session setup refused"),
					reviewSetupCancel("att-3", "machine-b", "validator", "validator", "acceptance review session setup refused"),
					publishedSuccess("att-4", "rework", head1SHA),
				},
			},
			want: true, wantStep: "acceptance", wantIDs: 4,
		},
		{
			name: "real source repair resets prior review-setup refusal loop",
			recovery: tracker.NativeRecovery{
				ChangeDetail: publishedDetail(head2SHA),
				Attempts: []tracker.NativeAttempt{
					publishedSuccess("att-1", "implement", head1SHA),
					reviewSetupCancel("att-2", "machine-a", "validator", "validator", "acceptance review session setup refused"),
					reviewSetupCancel("att-3", "machine-b", "validator", "validator", "acceptance review session setup refused"),
					publishedSuccess("att-4", "rework", head2SHA),
				},
			},
			want: false, wantIDs: 4,
		},
		{
			name: "completed review on current head resolves review-setup refusal loop",
			recovery: tracker.NativeRecovery{
				ChangeDetail: publishedDetail(head1SHA, tracker.ChangeReview{
					ID: "rev-1", VersionID: "ver_1", Decision: "approved",
					Validator: &gate.ValidatorResult{Verdict: gate.ValidatorVerdictPass, Summary: "All criteria verified"},
				}),
				Attempts: []tracker.NativeAttempt{
					publishedSuccess("att-1", "implement", head1SHA),
					reviewSetupCancel("att-2", "machine-a", "validator", "validator", "acceptance review session setup refused"),
					reviewSetupCancel("att-3", "machine-b", "validator", "validator", "acceptance review session setup refused"),
				},
			},
			want: false, wantIDs: 3,
		},
		{
			name: "later successful attempt on unchanged head clears prior pre-start refusals",
			recovery: tracker.NativeRecovery{
				ChangeDetail: publishedDetail(head1SHA),
				Attempts: []tracker.NativeAttempt{
					publishedSuccess("att-1", "implement", head1SHA),
					preStartRefusal("att-2", "machine-a", "provider_capacity_unavailable"),
					preStartRefusal("att-3", "machine-b", "provider_capacity_unavailable"),
					publishedSuccess("att-4", "validator", head1SHA),
				},
			},
			want: false, wantIDs: 4,
		},
		{
			name: "later successful attempt clears prior setup-class failures",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{
					{Status: "failed", NativeRunData: tracker.NativeRunData{AttemptID: "att-1", Outcome: "failed", Identity: &tracker.NativeExecutionIdentity{Role: "code"}, TerminalFailure: &tracker.NativeTerminalFailure{Stage: "code", ErrorClass: "protocol", Error: "stream reset"}}},
					{Status: "failed", NativeRunData: tracker.NativeRunData{AttemptID: "att-2", Outcome: "failed", Identity: &tracker.NativeExecutionIdentity{Role: "code"}, TerminalFailure: &tracker.NativeTerminalFailure{Stage: "code", ErrorClass: "protocol", Error: "stream reset"}}},
					publishedSuccess("att-3", "code", head1SHA),
				},
			},
			want: false, wantIDs: 3,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.recovery.Issue = tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "example-project", WorkItemID: "example-issue", Revision: 1}}
			request := NativeRequest(test.recovery, policyID, "machine-a")
			if len(request.Attempts) != test.wantIDs {
				t.Fatalf("len(Attempts)=%d, want %d", len(request.Attempts), test.wantIDs)
			}
			if len(request.StartRefusals) != test.wantStartRefusal {
				t.Fatalf("len(StartRefusals)=%d, want %d", len(request.StartRefusals), test.wantStartRefusal)
			}
			if got := request.NeedsCheck(); got != test.want {
				t.Fatalf("NeedsCheck()=%v, want %v", got, test.want)
			}
			if test.wantStep != "" {
				found := false
				for _, step := range request.AvailableSteps {
					found = found || step == test.wantStep
				}
				if !found {
					t.Fatalf("AvailableSteps=%v missing %q", request.AvailableSteps, test.wantStep)
				}
			}
			if _, err := request.ID(); err != nil {
				t.Fatalf("request.ID() error = %v", err)
			}
		})
	}

	t.Run("non-terminal request without repeated refusal omits version validation receipt for ID stability", func(t *testing.T) {
		recovery := tracker.NativeRecovery{
			Issue:        tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "example-project", WorkItemID: "example-issue", Revision: 1}},
			ChangeDetail: publishedDetail(head1SHA),
			Attempts:     []tracker.NativeAttempt{{Status: "failed", NativeRunData: tracker.NativeRunData{AttemptID: "att-1", Outcome: "failed"}}},
		}
		request := NativeRequest(recovery, policyID, "machine-a")
		for _, receipt := range request.Receipts {
			if receipt.ID == "ver_1:validation" {
				t.Fatalf("unexpected version validation receipt on non-refusal request: %+v", request.Receipts)
			}
		}
	})
}

func TestNativeTerminalRouteValidationReceiptWithDiscussion(t *testing.T) {
	t.Parallel()
	const (
		baseSHA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		headSHA  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		treeSHA  = "cccccccccccccccccccccccccccccccccccccccc"
		policyID = "policy-1"
	)
	versionAt := time.Date(2026, 8, 17, 19, 0, 0, 0, time.UTC)

	makeRecovery := func(body string, discussion []tracker.NativeComment) tracker.NativeRecovery {
		base := tracker.NativeRecovery{
			Issue: tracker.NativeIssue{
				NativeReference: tracker.NativeReference{ProjectID: "example-project", WorkItemID: "example-issue", Revision: 1},
				Title:           "Example issue",
				Body:            "Original acceptance criteria",
			},
			Discussion: discussion,
			ChangeDetail: &tracker.ChangeDetail{
				Change: tracker.ChangeRequest{ID: "chg_1", CurrentVersion: "ver_1"},
				Summary: tracker.ChangeSummary{
					Status:       "reviewed",
					NativeReview: "approved",
					Checks:       "success",
				},
				Versions: []tracker.ChangeVersion{{
					ID:        "ver_1",
					CreatedAt: versionAt,
					ChangeVersionInput: tracker.ChangeVersionInput{
						BaseSHA:  baseSHA,
						HeadSHA:  headSHA,
						PolicyID: policyID,
						Source:   &tracker.ChangeSource{DiffSHA256: "non-empty-diff"},
					},
				}},
				Reviews: []tracker.ChangeReview{
					{
						ID:                   "rev-impl",
						VersionID:            "ver_1",
						Decision:             "approved",
						ImplementationReview: &gate.ValidatorResult{Verdict: gate.ValidatorVerdictPass, Summary: "Implementation looks good"},
					},
					{
						ID:        "rev-acc",
						VersionID: "ver_1",
						Decision:  "approved",
						Validator: &gate.ValidatorResult{Verdict: gate.ValidatorVerdictPass, Summary: "Acceptance verified"},
					},
				},
			},
		}
		receipt := tracker.NativeStepReceipt{
			Step:        "validation",
			PolicyID:    policyID,
			ReviewState: tracker.NativeStepReviewStateFor("validation", base),
			ReviewEpoch: tracker.NativeStepReviewEpoch(base),
			Source:      tracker.NativeCheckpoint{BaseSHA: baseSHA, HeadSHA: headSHA, TreeSHA: treeSHA},
			Validation: &gate.CommandResult{
				Stage:    gate.StageSourceFinalization,
				Command:  "make check",
				HeadSHA:  headSHA,
				TreeSHA:  treeSHA,
				ExitCode: 0,
			},
		}
		base.Issue.Body = body
		base.Attempts = []tracker.NativeAttempt{{
			Status: "succeeded",
			NativeRunData: tracker.NativeRunData{
				AttemptID: "att-1",
				Outcome:   "succeeded",
				PolicyID:  policyID,
				Steps:     []tracker.NativeStepReceipt{receipt},
			},
		}}
		return base
	}

	for _, tc := range []struct {
		name       string
		body       string
		discussion []tracker.NativeComment
		wantStep   string
	}{
		{
			name:     "no discussion routes to merge",
			body:     "Original acceptance criteria",
			wantStep: "merge",
		},
		{
			name: "human comment before reviewed version retains validation receipt and routes to merge",
			body: "Original acceptance criteria",
			discussion: []tracker.NativeComment{{
				ID:        "cmt-1",
				Actor:     tracker.Actor{Kind: "human"},
				Body:      "Looks good so far",
				CreatedAt: versionAt.Add(-time.Minute),
				UpdatedAt: versionAt.Add(-time.Minute),
			}},
			wantStep: "merge",
		},
		{
			name: "human comment after reviewed version routes to implement",
			body: "Original acceptance criteria",
			discussion: []tracker.NativeComment{{
				ID:        "cmt-2",
				Actor:     tracker.Actor{Kind: "human"},
				Body:      "Please also handle empty input",
				CreatedAt: versionAt.Add(time.Minute),
				UpdatedAt: versionAt.Add(time.Minute),
			}},
			wantStep: "implement",
		},
		{
			name:     "criteria edit after validation receipt invalidates source gate and routes to project_gate",
			body:     "Updated acceptance criteria requiring extra edge case",
			wantStep: "project_gate",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			recovery := makeRecovery(tc.body, tc.discussion)
			gotStep, _ := NativeTerminalRoute(recovery, recovery.Attempts[0], policyID, false)
			if gotStep != tc.wantStep {
				t.Fatalf("NativeTerminalRoute() step = %q, want %q", gotStep, tc.wantStep)
			}
		})
	}
}
