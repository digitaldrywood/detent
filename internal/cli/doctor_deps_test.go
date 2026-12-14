package cli

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/workpad"
)

func TestCheckDoctorDependencyAutoUnblock(t *testing.T) {
	t.Parallel()

	readyRef := "digitaldrywood/detent#387"
	unresolvedRef := "digitaldrywood/detent#9999"

	tests := []struct {
		name        string
		cfg         workflowconfig.Config
		connector   *fakeDoctorAutoPromoteConnector
		want        doctorStatus
		wantDetails []string
	}{
		{
			name: "disabled auto unblock warns with candidates and references",
			cfg:  validDoctorDependencyWorkflow(false),
			connector: &fakeDoctorAutoPromoteConnector{
				issues: []connector.Issue{
					doctorDependencyIssue("issue-blocked", []connector.BlockedRef{{Identifier: readyRef}}),
				},
			},
			want: doctorWarn,
			wantDetails: []string{
				"dependency_auto_unblock_disabled",
				"issue-blocked",
				"digitaldrywood/detent#blocked",
				readyRef,
				"tracker.dependency_auto_unblock.enabled: true",
			},
		},
		{
			name: "unresolved dependency reference warns with issue content fix",
			cfg:  validDoctorDependencyWorkflow(true),
			connector: &fakeDoctorAutoPromoteConnector{
				issues: []connector.Issue{
					func() connector.Issue {
						issue := doctorDependencyIssueWithBody("issue-unresolved", "Depends on: "+unresolvedRef)
						issue.BlockedBy = []connector.BlockedRef{{Identifier: unresolvedRef}}
						return issue
					}(),
				},
			},
			want: doctorWarn,
			wantDetails: []string{
				"dependency_reference_unresolved",
				"issue-unresolved",
				unresolvedRef,
				"Depends on:",
			},
		},
		{
			name: "prose only dependency refs warn with native dependency fix",
			cfg:  validDoctorDependencyWorkflow(true),
			connector: &fakeDoctorAutoPromoteConnector{
				issues: []connector.Issue{
					doctorDependencyIssue("issue-416", []connector.BlockedRef{
						{Identifier: "digitaldrywood/detent#415"},
						{Identifier: "digitaldrywood/detent#416"},
					}),
				},
				capabilities: []connector.DependencyCapability{{
					Repository:      "digitaldrywood/detent",
					NativeBlockedBy: "unavailable",
					Source:          workflowconfig.DependencySourceMerged,
					Detail:          "status 404",
				}},
			},
			want: doctorWarn,
			wantDetails: []string{
				"dependency_prose_only",
				"issue-416",
				"digitaldrywood/detent#415",
				"source=prose",
				"native GitHub issue dependencies",
				"dependency_capability repository=digitaldrywood/detent native_blocked_by=unavailable source=merged detail=status 404",
			},
		},
		{
			name: "dependency line without structured ref warns with issue content fix",
			cfg:  validDoctorDependencyWorkflow(true),
			connector: &fakeDoctorAutoPromoteConnector{
				issues: []connector.Issue{
					doctorDependencyIssueWithBody("issue-line", "Depends on: release train"),
				},
			},
			want: doctorWarn,
			wantDetails: []string{
				"dependency_reference_unresolved",
				"issue-line",
				"release train",
				"Depends on:",
			},
		},
		{
			name: "ready blockers still blocked warns with config fix",
			cfg:  validDoctorDependencyWorkflow(true),
			connector: &fakeDoctorAutoPromoteConnector{
				issues: []connector.Issue{
					func() connector.Issue {
						issue := doctorDependencyIssueWithBody("issue-ready", "Depends on: "+readyRef)
						issue.BlockedBy = []connector.BlockedRef{{Identifier: readyRef}}
						return issue
					}(),
				},
				resolvedIssues: []connector.Issue{
					doctorDependencyResolvedIssue("blocker-done", readyRef, "Done", false, nil),
				},
			},
			want: doctorWarn,
			wantDetails: []string{
				"dependency_terminal_but_still_blocked",
				"issue-ready",
				readyRef,
				"consumed-signature latch",
			},
		},
		{
			name: "hydrated body metadata is merged with connector refs",
			cfg:  validDoctorDependencyWorkflow(true),
			connector: &fakeDoctorAutoPromoteConnector{
				issues: []connector.Issue{
					doctorDependencyIssue("issue-416", []connector.BlockedRef{{Identifier: "digitaldrywood/detent#415"}}),
				},
				hydratedIssues: []connector.Issue{
					doctorDependencyIssueWithBody("issue-416", strings.Join([]string{
						"Depends on: #414",
						"Depends on: #415",
					}, "\n")),
				},
				resolvedIssues: []connector.Issue{
					doctorDependencyResolvedIssue("blocker-414", "digitaldrywood/detent#414", "Done", false, nil),
					doctorDependencyResolvedIssue("blocker-415", "digitaldrywood/detent#415", "Done", false, nil),
				},
			},
			want: doctorWarn,
			wantDetails: []string{
				"dependency_terminal_but_still_blocked",
				"issue-416",
				"digitaldrywood/detent#414",
				"digitaldrywood/detent#415",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			deps := doctorDeps{
				autoPromoteConnector: func(workflowconfig.Config) (doctorAutoPromoteConnector, error) {
					return tt.connector, nil
				},
			}
			got := checkDoctorDependencyAutoUnblock(context.Background(), "alpha", tt.cfg, deps)
			if got.Status != tt.want {
				t.Fatalf("Status = %s, want %s: %#v", got.Status, tt.want, got)
			}
			for _, want := range tt.wantDetails {
				if !strings.Contains(got.Detail, want) && !strings.Contains(got.Hint, want) {
					t.Fatalf("check missing %q:\nDetail: %s\nHint: %s", want, got.Detail, got.Hint)
				}
			}
			if tt.connector.limit != doctorDependencyAutoUnblockSampleLimit {
				t.Fatalf("FetchIssuesByStatesLimit limit = %d, want %d", tt.connector.limit, doctorDependencyAutoUnblockSampleLimit)
			}
			if !stringSliceContains(tt.connector.verifyStates, "Blocked") {
				t.Fatalf("VerifyStatusOptions states = %#v, want Blocked", tt.connector.verifyStates)
			}
			if tt.cfg.Tracker.DependencyAutoUnblock.Enabled && !stringSliceContains(tt.connector.verifyStates, "Todo") {
				t.Fatalf("VerifyStatusOptions states = %#v, want Todo", tt.connector.verifyStates)
			}
			if tt.cfg.Tracker.DependencyAutoUnblock.Enabled && !stringSliceContains(tt.connector.verifyStates, "Rework") {
				t.Fatalf("VerifyStatusOptions states = %#v, want Rework", tt.connector.verifyStates)
			}
		})
	}
}

func TestDoctorDependencyTextBlockedRefsAcceptsSharedDependencyLines(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
		want []string
	}{
		{
			name: "depends on no colon",
			body: "Depends on #414",
			want: []string{"digitaldrywood/detent#414 source=prose"},
		},
		{
			name: "blocked by no colon",
			body: "Blocked by #415",
			want: []string{"digitaldrywood/detent#415 source=prose"},
		},
		{
			name: "depends on colon",
			body: "Depends on: #416",
			want: []string{"digitaldrywood/detent#416 source=prose"},
		},
		{
			name: "depends hyphen owner repo",
			body: "depends-on digitaldrywood/agent-runtime#27",
			want: []string{"digitaldrywood/agent-runtime#27 source=prose"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := doctorBlockedRefLabels(doctorDependencyTextBlockedRefs(doctorDependencyIssueWithBody("issue-416", tt.body)))
			if !slices.Equal(got, tt.want) {
				t.Fatalf("doctorDependencyTextBlockedRefs() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestCheckDoctorDependencyAutoUnblockRequiresActiveRework(t *testing.T) {
	t.Parallel()

	cfg := validDoctorDependencyWorkflow(true)
	cfg.Tracker.ActiveStates = []string{"Todo", "In Progress"}

	got := checkDoctorDependencyAutoUnblock(context.Background(), "alpha", cfg, doctorDeps{})
	if got.Status != doctorFail {
		t.Fatalf("Status = %s, want %s: %#v", got.Status, doctorFail, got)
	}
	for _, want := range []string{"tracker.active_states", "Rework"} {
		if !strings.Contains(got.Detail, want) && !strings.Contains(got.Hint, want) {
			t.Fatalf("check missing %q:\nDetail: %s\nHint: %s", want, got.Detail, got.Hint)
		}
	}
}

func TestCheckDoctorBlockedRecovery(t *testing.T) {
	t.Parallel()

	prNumber := 426
	humanPRNumber := 427
	recoverable := doctorDependencyIssue("issue-recoverable", nil)
	recoverable.PRNumber = &prNumber
	recoverable.PullRequest = &connector.PullRequest{
		Number:         prNumber,
		State:          "OPEN",
		HeadSHA:        "head-current",
		MergeableState: "dirty",
	}
	recoverable.BlockerReason = "PR #426 conflicts with main and needs agent maintenance."
	recoverable.WorkpadSignal = &workpad.Signal{
		Source:     workpad.SourceStructured,
		Status:     workpad.StatusBlocked,
		ReasonCode: "merge_conflict",
	}
	humanOnly := doctorDependencyIssue("issue-human", nil)
	humanOnly.PRNumber = &humanPRNumber
	humanOnly.PullRequest = &connector.PullRequest{
		Number:         humanPRNumber,
		State:          "OPEN",
		HeadSHA:        "head-current",
		MergeableState: "dirty",
	}
	humanOnly.BlockerReason = "Waiting on explicit human approval."
	humanOnly.WorkpadSignal = &workpad.Signal{
		Source:      workpad.SourceStructured,
		Status:      workpad.StatusBlocked,
		HumanAction: "Approve the work",
	}
	manualPRNumber := 429
	manual := doctorDependencyIssue("issue-manual", nil)
	manual.PRNumber = &manualPRNumber
	manual.PullRequest = &connector.PullRequest{
		Number:         manualPRNumber,
		State:          "OPEN",
		HeadSHA:        "head-current",
		MergeableState: "dirty",
	}
	fake := &fakeDoctorAutoPromoteConnector{
		issues: []connector.Issue{recoverable, humanOnly, manual},
	}
	cfg := validDoctorDependencyWorkflow(true)
	cfg.Tracker.BlockedRecovery.Enabled = true

	got := checkDoctorBlockedRecovery(context.Background(), "alpha", cfg, doctorDeps{
		autoPromoteConnector: func(workflowconfig.Config) (doctorAutoPromoteConnector, error) {
			return fake, nil
		},
	})

	if got.Status != doctorWarn {
		t.Fatalf("Status = %s, want %s: %#v", got.Status, doctorWarn, got)
	}
	for _, want := range []string{
		"pr_condition_match_pending_timeline_authorization",
		"issue-recoverable",
		"merge_conflicts",
		"Rework",
	} {
		if !strings.Contains(got.Detail, want) && !strings.Contains(got.Hint, want) {
			t.Fatalf("check missing %q:\nDetail: %s\nHint: %s", want, got.Detail, got.Hint)
		}
	}
	if len(got.BlockedRecoveryCandidates) != 1 || got.BlockedRecoveryCandidates[0].IssueID != recoverable.ID {
		t.Fatalf("BlockedRecoveryCandidates = %#v, want only %q", got.BlockedRecoveryCandidates, recoverable.ID)
	}
	if len(got.PermanentlyHeldRecoveries) != 1 || got.PermanentlyHeldRecoveries[0].IssueID != humanOnly.ID {
		t.Fatalf("human hold diagnostics = %#v", got.PermanentlyHeldRecoveries)
	}
	if !stringSliceContains(fake.verifyStates, "Blocked") || !stringSliceContains(fake.verifyStates, "Rework") {
		t.Fatalf("VerifyStatusOptions states = %#v, want Blocked and Rework", fake.verifyStates)
	}
}

func TestDoctorBlockedRecoveryDistinguishesHeldFromDeferred(t *testing.T) {
	t.Parallel()

	held := doctorDependencyIssue("issue-held", nil)
	held.Identifier = "digitaldrywood/detent#6"
	held.WorkpadSignal = &workpad.Signal{
		Source:      workpad.SourceStructured,
		Status:      workpad.StatusBlocked,
		HumanAction: "Approve the external deployment.",
	}
	dependent := doctorDependencyIssue("issue-dependent", []connector.BlockedRef{{ID: held.ID, Identifier: held.Identifier}})
	deferred := doctorDependencyIssue("issue-deferred", []connector.BlockedRef{{Identifier: "digitaldrywood/detent#999"}})

	tests := []struct {
		name       string
		issues     []connector.Issue
		wantStatus doctorStatus
		wantHeld   int
	}{
		{
			name:       "held root is reported once while dependent is attributed to it",
			issues:     []connector.Issue{dependent, held},
			wantStatus: doctorWarn,
			wantHeld:   1,
		},
		{
			name:       "deferred dependency is not human attention",
			issues:     []connector.Issue{deferred},
			wantStatus: doctorOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			check := checkDoctorBlockedRecoveryLive(
				t.Context(),
				"Project alpha blocked recovery",
				&fakeDoctorAutoPromoteConnector{issues: tt.issues},
				validDoctorDependencyWorkflow(true),
			)

			if check.Status != tt.wantStatus || len(check.PermanentlyHeldRecoveries) != tt.wantHeld {
				t.Fatalf("check = %#v", check)
			}
			if tt.wantHeld == 0 {
				if strings.Contains(check.Detail, "needs human attention") {
					t.Fatalf("Detail = %q", check.Detail)
				}
				return
			}
			diagnostic := check.PermanentlyHeldRecoveries[0]
			if diagnostic.IssueIdentifier != held.Identifier || diagnostic.Action != "hold" || diagnostic.Reason != "human_action" || !diagnostic.NeedsHumanAttention {
				t.Fatalf("diagnostic = %#v", diagnostic)
			}
			if !strings.Contains(diagnostic.Remedy, "Approve the external deployment.") {
				t.Fatalf("Remedy = %q", diagnostic.Remedy)
			}
			if strings.Contains(check.Detail, dependent.ID) {
				t.Fatalf("Detail = %q, dependent must not appear as a second symptom", check.Detail)
			}
		})
	}
}

func TestDoctorBlockedRecoveryClassifiesHumanHolds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		configure  func(*workflowconfig.Config)
		issue      connector.Issue
		wantReason string
		wantRemedy string
	}{
		{
			name: "structured human action",
			issue: func() connector.Issue {
				issue := doctorDependencyIssue("issue-human-action", nil)
				issue.WorkpadSignal = &workpad.Signal{
					Source:      workpad.SourceStructured,
					Status:      workpad.StatusBlocked,
					HumanAction: "Approve the external deployment.",
				}
				return issue
			}(),
			wantReason: "human_action",
			wantRemedy: "Approve the external deployment.",
		},
		{
			name: "configured optout label",
			configure: func(cfg *workflowconfig.Config) {
				cfg.Agent.AutoPromote.OptoutLabel = "operator-review"
			},
			issue: func() connector.Issue {
				issue := doctorDependencyIssue("issue-optout", nil)
				issue.Labels = []string{"operator-review"}
				return issue
			}(),
			wantReason: "human_action",
			wantRemedy: "Complete the requested human action",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := validDoctorDependencyWorkflow(true)
			if tt.configure != nil {
				tt.configure(&cfg)
			}
			check := checkDoctorBlockedRecoveryLive(
				t.Context(),
				"Project alpha blocked recovery",
				&fakeDoctorAutoPromoteConnector{issues: []connector.Issue{tt.issue}},
				cfg,
			)

			if check.Status != doctorWarn || len(check.PermanentlyHeldRecoveries) != 1 {
				t.Fatalf("check = %#v", check)
			}
			diagnostic := check.PermanentlyHeldRecoveries[0]
			if diagnostic.Reason != tt.wantReason || !diagnostic.NeedsHumanAttention || !strings.Contains(diagnostic.Remedy, tt.wantRemedy) {
				t.Fatalf("diagnostic = %#v", diagnostic)
			}
		})
	}
}

func TestCheckDoctorBlockedRecoveryUsesConfiguredStates(t *testing.T) {
	t.Parallel()

	prNumber := 428
	recoverable := doctorDependencyIssue("issue-configured", nil)
	recoverable.State = "Parked"
	recoverable.PRNumber = &prNumber
	recoverable.PullRequest = &connector.PullRequest{
		Number:         prNumber,
		State:          "OPEN",
		HeadSHA:        "head-current",
		MergeableState: "dirty",
	}
	recoverable.WorkpadSignal = &workpad.Signal{
		Source:     workpad.SourceStructured,
		Status:     workpad.StatusBlocked,
		ReasonCode: "merge_conflict",
	}
	fake := &fakeDoctorAutoPromoteConnector{
		issues: []connector.Issue{recoverable},
	}
	cfg := validDoctorDependencyWorkflow(true)
	cfg.Tracker.BlockedRecovery.Enabled = true
	cfg.Tracker.BlockedRecovery.SourceStates = []string{"Parked"}
	cfg.Tracker.BlockedRecovery.TargetState = "Repair"

	got := checkDoctorBlockedRecovery(context.Background(), "alpha", cfg, doctorDeps{
		autoPromoteConnector: func(workflowconfig.Config) (doctorAutoPromoteConnector, error) {
			return fake, nil
		},
	})

	if got.Status != doctorWarn {
		t.Fatalf("Status = %s, want %s: %#v", got.Status, doctorWarn, got)
	}
	for _, want := range []string{"issue-configured", "Repair"} {
		if !strings.Contains(got.Detail, want) && !strings.Contains(got.Hint, want) {
			t.Fatalf("check missing %q:\nDetail: %s\nHint: %s", want, got.Detail, got.Hint)
		}
	}
	if !stringSliceContains(fake.verifyStates, "Parked") || !stringSliceContains(fake.verifyStates, "Repair") {
		t.Fatalf("VerifyStatusOptions states = %#v, want Parked and Repair", fake.verifyStates)
	}
}

func TestCheckDoctorBlockedRecoveryScansEveryBlockedIssue(t *testing.T) {
	t.Parallel()

	issues := make([]connector.Issue, 0, 7)
	for index := range 7 {
		issues = append(issues, doctorDependencyIssue("issue-full-scan-"+strconv.Itoa(index), nil))
	}
	tracker := &fakeDoctorAutoPromoteConnector{issues: issues}
	cfg := validDoctorDependencyWorkflow(true)

	check := checkDoctorBlockedRecoveryLive(
		t.Context(),
		"Project alpha blocked recovery",
		tracker,
		cfg,
	)

	if check.Status != doctorOK || !strings.Contains(check.Detail, "scanned 7 blocked-recovery source candidate(s)") {
		t.Fatalf("check = %#v, want every blocked issue scanned", check)
	}
	if tracker.limit != 0 {
		t.Fatalf("FetchIssuesByStatesLimit limit = %d, want full scan", tracker.limit)
	}
}
