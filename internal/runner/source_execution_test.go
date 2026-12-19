package runner

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runner/internal/gitfixture"
	"github.com/digitaldrywood/detent/internal/runner/runworkspace"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type existingReviewTestWorkspace struct {
	*fakeWorkspaceBackend
	info     workspace.Info
	attempt  workspace.AttemptWorkspace
	used     bool
	released bool
}

func (w *existingReviewTestWorkspace) Existing(issue workspace.Issue) (workspace.Info, error) {
	w.attempt = issue.AttemptWorkspace
	return w.info, nil
}

func (w *existingReviewTestWorkspace) Use(context.Context, workspace.Issue) (func(), error) {
	w.used = true
	return func() { w.released = true }, nil
}

func (w *existingReviewTestWorkspace) ItemPhaseHead(context.Context, workspace.Info, workspace.Issue) (string, string, error) {
	return "review-head", "review-tree", nil
}

func (*existingReviewTestWorkspace) VerifyReviewTree(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}

func TestReviewContinuationReusesOnlyTheExactHeldPhase(t *testing.T) {
	for _, test := range []struct {
		name     string
		mismatch func(*tracker.NativePhaseReceipt)
		opened   bool
	}{
		{name: "current attempt and fence", opened: true},
		{name: "lost fence", mismatch: func(phase *tracker.NativePhaseReceipt) { phase.FencingToken-- }},
		{name: "different attempt", mismatch: func(phase *tracker.NativePhaseReceipt) { phase.AttemptID = "attempt_other" }},
		{name: "different version head", mismatch: func(phase *tracker.NativePhaseReceipt) { phase.HeadSHA = "other-head" }},
		{name: "different checkout tree", mismatch: func(phase *tracker.NativePhaseReceipt) { phase.TreeSHA = "other-tree" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			attempt := workspace.AttemptWorkspace{Organization: "org_fixture", Project: "prj_fixture", Attempt: "attempt_11111111111111111111111111111111"}
			lease := tracker.NativeLease{ID: "lease_fixture", FencingToken: 14, PolicyID: "policy_fixture"}
			phase := tracker.NativePhaseReceipt{Phase: "project_gate", AttemptID: attempt.Attempt, PolicyID: lease.PolicyID,
				Mutation: tracker.Mutation{LeaseID: lease.ID, FencingToken: lease.FencingToken},
				Branch:   "detent/item", HeadSHA: "review-head", TreeSHA: "review-tree"}
			if test.mismatch != nil {
				test.mismatch(&phase)
			}
			backend := &existingReviewTestWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{}, info: workspace.Info{PublicationBranch: "detent/item"}}
			req := RunRequest{Issue: connector.Issue{ID: "wi_fixture"}, AttemptWorkspace: attempt,
				Execution: &testExecution{recovery: tracker.NativeRecovery{Lease: lease}}, RetainItemWorkspace: true,
				phaseReceipts: true, phaseContinuation: &tracker.NativePhaseContinuation{LastPushed: &phase},
				NativeReviewContinuation: &NativeReviewContinuation{Source: tracker.NativeChangeReference{VersionID: "version_fixture", HeadSHA: "review-head"}}}
			runner := &Runner{}
			retained, release := runner.existingReviewWorkspace(t.Context(), req, backend)
			if (retained != nil) != test.opened || test.opened && (backend.attempt != attempt || backend.released) || backend.created {
				t.Fatalf("retained=%t, attempt=%+v, released=%t, created=%t", retained != nil, backend.attempt, backend.released, backend.created)
			}
			release()
			if backend.used != backend.released {
				t.Fatal("worktree use was not released")
			}
		})
	}
}

func TestNativeSourceRework(t *testing.T) {
	t.Parallel()
	complete := "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
	for _, test := range []struct {
		name    string
		change  func(*NativeChange)
		message string
		want    bool
	}{
		{name: "validator rework", want: true},
		{name: "implementation rework", want: true, change: func(c *NativeChange) { c.ImplementationReview, c.Validator = c.Validator, nil }},
		{name: "audit rework", want: true, change: func(c *NativeChange) {
			c.Validator = nil
			c.SecurityAudit = &tracker.SecurityAuditReview{VersionID: "v2", Verdict: "rework", Run: securityaudit.Run{HeadSHA: "head2",
				Findings: []securityaudit.Finding{{ID: "finding_example", Severity: "high", Path: "example.go", Body: "Correct the authorization check"}},
			}}
		}},
		{name: "current audit verdict without details requests another review", want: true, change: func(c *NativeChange) {
			c.Validator = nil
			c.SecurityAudit = &tracker.SecurityAuditReview{VersionID: "v2", Verdict: "rework", Run: securityaudit.Run{HeadSHA: "head2"}}
		}},
		{name: "wait", change: func(c *NativeChange) { c.Validator.Verdict = "wait" }},
		{name: "infrastructure without findings", change: func(c *NativeChange) { c.Validator = nil; c.Error = "provider unavailable" }},
		{name: "review infrastructure without findings", change: func(c *NativeChange) { c.Validator = nil; c.ImplementationReviewError = "provider unavailable" }},
		{name: "review infrastructure does not suppress confirmed findings", want: true, change: func(c *NativeChange) { c.ImplementationReviewError = "provider unavailable" }},
		{name: "source custody unpublished", change: func(c *NativeChange) { c.VersionID = ""; c.VersionError = "source unavailable" }},
		{name: "stale policy", change: func(c *NativeChange) { c.VersionError, c.VersionCode = "stale policy", "policy_mismatch" }},
		{name: "landing failure", change: func(c *NativeChange) { c.Landing = &NativeLanding{GateFailed: true} }},
		{name: "blocked", message: "```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: Supply access\n```"},
		{name: "human action", message: strings.Replace(complete, "human_action: null", "human_action: Supply access", 1)},
		{name: "unfinished", message: strings.Replace(complete, "status: complete", "status: in_progress", 1)},
		{name: "older head", change: func(c *NativeChange) { c.Validator.HeadSHA = "head1" }},
		{name: "older version", change: func(c *NativeChange) { c.Validator.VersionID = "v1" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			change := &NativeChange{Changed: true, VersionID: "v2", HeadSHA: "head2", Validator: &gate.ValidatorResult{VersionID: "v2", HeadSHA: "head2", Verdict: "rework", Summary: "Repair the defect"}}
			if test.change != nil {
				test.change(change)
			}
			message := complete
			if test.message != "" {
				message = test.message
			}
			if got := nativeSourceRework(change, message); (got != "") != test.want {
				t.Fatalf("feedback=%q want repair=%v", got, test.want)
			}
		})
	}
}

type phaseCheckoutExecution struct {
	*testExecution
	PhaseReceiptExecution
	continuation    tracker.NativePhaseContinuation
	publishedSource workspace.ChangeSource
	recoveryCalls   int
}

func (*phaseCheckoutExecution) SetChangeSource(func(context.Context, string, string) (tracker.ChangeSourceCapture, error)) {
}

func (e *phaseCheckoutExecution) RecoverChangeSource(context.Context) (workspace.ChangeSource, error) {
	e.recoveryCalls++
	return e.publishedSource, nil
}

func (e *phaseCheckoutExecution) PhaseReceipts(context.Context, string) (*tracker.NativePhaseContinuation, error) {
	return &e.continuation, nil
}

type phaseCompletionExecution struct {
	phaseCheckoutExecution
	publication          tracker.NativePhaseReceipt
	reconciledCheckpoint *tracker.NativeCheckpoint
	reconcileCalls       int
}

func (e *phaseCompletionExecution) VerifyPhaseAuthority(ctx context.Context) error {
	return e.Validate(ctx)
}

func (e *phaseCompletionExecution) RecordPhaseReceipt(_ context.Context, phase, branch, head, tree, _ string) error {
	e.publication = tracker.NativePhaseReceipt{Phase: phase, Branch: branch, HeadSHA: head, TreeSHA: tree}
	return nil
}

func (e *phaseCompletionExecution) ReconcilePublication(_ context.Context, checkpoint tracker.NativeCheckpoint) error {
	e.reconcileCalls++
	cp := checkpoint
	e.reconciledCheckpoint = &cp
	return nil
}

type phaseCheckoutWorkspace struct {
	*fakeWorkspaceBackend
	itemPhaseWorkspace
	issue workspace.Issue
	stop  error
}

func (w *phaseCheckoutWorkspace) Create(_ context.Context, issue workspace.Issue) (workspace.Info, error) {
	w.issue = issue
	return workspace.Info{}, w.stop
}

func TestReplacementImplementationSelectsAuthorizedSource(t *testing.T) {
	for _, tc := range []struct {
		name                                                                                   string
		change, selected, phase, matching, live, currentAttempt, released, staleFence, missing bool
	}{
		{name: "lease loss discards local work"},
		{name: "live lease keeps work before first receipt", live: true},
		{name: "current phase execution retains work when history omits its attempt", currentAttempt: true},
		{name: "released attempt cannot keep work", live: true, released: true},
		{name: "stale fence cannot keep work", live: true, staleFence: true},
		{name: "resume newer receipt over an older receipted Change", change: true, phase: true, matching: true},
		{name: "pre-upgrade published Change without a receipt", change: true},
		{name: "merge resolution newer than the receipt", change: true, phase: true},
		{name: "explicit published version without a current reference", selected: true},
		{name: "unavailable published Change refuses checkout", change: true, missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_22222222222222222222222222222222"}
			head := strings.Repeat("a", 40)
			change := tracker.NativeChangeReference{VersionID: "published-version", HeadSHA: strings.Repeat("b", 40)}
			lease := tracker.NativeLease{ID: "replacement-lease", MachineID: "same-runner", FencingToken: 2}
			attempt := tracker.NativeAttempt{
				NativeRunData: tracker.NativeRunData{AttemptID: scope.Attempt, LeaseID: "old-lease", MachineID: lease.MachineID, FencingToken: 1},
				Checkpoint:    &tracker.NativeCheckpoint{Storage: "local_only", Availability: "available", WorktreeState: "dirty", HeadSHA: change.HeadSHA},
			}
			if tc.live {
				attempt.LeaseID = lease.ID
				if !tc.staleFence {
					attempt.FencingToken = lease.FencingToken
				}
				if tc.released {
					now := time.Now()
					attempt.ClaimReleasedAt = &now
				}
			}
			recovery := tracker.NativeRecovery{Lease: lease, Attempts: []tracker.NativeAttempt{attempt}}
			if tc.change {
				recovery.Change = &change
			}
			if tc.selected {
				recovery.SourceVersionID = change.VersionID
			}
			execution := &phaseCheckoutExecution{testExecution: &testExecution{recovery: recovery}}
			if tc.currentAttempt {
				execution.recovery.Attempts = nil
				execution.continuation.ActiveAttemptID = scope.Attempt
			}
			if tc.phase {
				execution.continuation.LastPushed = &tracker.NativePhaseReceipt{Mutation: tracker.Mutation{LeaseID: "old-lease"}, HeadSHA: head, Phase: "implement"}
				execution.continuation.NextPhase = "project_gate"
			}
			if tc.matching {
				execution.continuation.PublishedChangeReceipt = &tracker.NativePhaseReceipt{HeadSHA: change.HeadSHA, Phase: "implement"}
			}
			if !tc.missing {
				execution.publishedSource.Version = tracker.ChangeVersion{ID: change.VersionID, ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: change.HeadSHA}}
			}
			backend := &phaseCheckoutWorkspace{stop: errors.New("stop at checkout")}
			r, err := NewRunner(Dependencies{
				Workflow:  config.Workflow{Config: config.Default(), Prompt: "Complete the issue"},
				Workspace: backend, AgentBackend: &releaseDeliveryAgent{}, ProcessSource: emptyProcessSource, Logger: slog.New(slog.DiscardHandler),
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = r.Run(t.Context(), RunRequest{Mode: RunModeImplement, Execution: execution, Issue: connector.Issue{ID: "1", Identifier: "EX-1"}, AttemptWorkspace: scope})
			issue := backend.issue
			if tc.missing {
				if !errors.Is(err, ErrNativeRecoveryRequired) || issue.ID != "" || execution.recoveryCalls != 1 {
					t.Fatalf("missing published source reached checkout: issue=%+v calls=%d error=%v", issue, execution.recoveryCalls, err)
				}
				return
			}
			if !errors.Is(err, backend.stop) {
				t.Fatalf("run did not reach checkout: %v", err)
			}
			if (tc.change || tc.selected) && !tc.matching {
				if issue.Source == nil || issue.Source.Version.HeadSHA != change.HeadSHA || issue.PhaseSource != nil ||
					issue.VerifyPhaseBranch || !issue.FreshCheckout || execution.recoveryCalls != 1 {
					t.Fatalf("published Change was not recovered: issue=%+v calls=%d", issue, execution.recoveryCalls)
				}
			} else {
				wantLive := tc.currentAttempt || tc.live && !tc.released && !tc.staleFence
				if issue.PhaseSource != execution.continuation.LastPushed || !issue.VerifyPhaseBranch || issue.FreshCheckout == wantLive ||
					issue.RetainPhaseCheckout != wantLive || issue.Source != nil || execution.recoveryCalls != 0 {
					t.Fatalf("checkout did not select the live lease or receipt: issue=%+v calls=%d", issue, execution.recoveryCalls)
				}
			}
			if tc.matching && issue.PublishedChangeHeadSHA != change.HeadSHA {
				t.Fatalf("phase checkout omitted published Change head: %+v", issue)
			}
			if issue.Checkpoint != nil || issue.RetainedCheckpoint != nil || issue.LocalCheckpoint != nil {
				t.Fatalf("checkout selected a local recovery source: %+v", issue)
			}
		})
	}
}

func TestReplacementImplementationVerifiesCheckoutAfterHook(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping slow checkout hook verification test in -short mode")
	}
	t.Parallel()
	for _, tc := range []struct {
		name      string
		hook      string
		movesHead bool
		advanced  bool
		wantStart bool
		live      bool
	}{
		{name: "unchanged", wantStart: true},
		{name: "advance without a receipt", advanced: true, wantStart: true},
		{name: "hook edited the recovered source", advanced: true, hook: "printf 'changed\\n' >> README.md"},
		{name: "live lease retains staged and unstaged work", live: true, wantStart: true},
		{name: "live lease hook removed the published Change from ancestry", live: true, hook: "git update-ref HEAD ", movesHead: true},
		{name: "unchanged with index flags", hook: "git update-index --assume-unchanged README.md && git update-index --skip-worktree README.md", wantStart: true},
		{name: "hook changed HEAD", hook: "git switch --detach ", movesHead: true},
		{name: "hook detached the same HEAD", hook: "git switch --detach HEAD"},
		{name: "hook changed tracked contents", hook: "printf 'changed\\n' >> README.md"},
		{name: "hook changed only the staged contents", hook: "printf 'staged\\n' >> README.md && git add README.md && git show HEAD:README.md > README.md"},
		{name: "hook hid an assume-unchanged edit", hook: "git update-index --assume-unchanged README.md && printf 'hidden\\n' >> README.md"},
		{name: "hook hid a skip-worktree edit", hook: "git update-index --skip-worktree README.md && printf 'hidden\\n' >> README.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := initRunnerSourceRepo(t)
			remote := gitfixture.AddOrigin(t, source, runRunnerGit)
			base := strings.TrimSpace(runRunnerGit(t, source, "rev-parse", "HEAD"))
			hooks := workspace.Hooks{BeforeRun: tc.hook}
			if tc.movesHead {
				hooks.BeforeRun += base
			}
			backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{
				ProcessSource: emptyProcessSource, Root: filepath.Join(t.TempDir(), "workspaces"),
				SourceRoot: source, AutoBranch: true, Hooks: hooks,
			})
			if err != nil {
				t.Fatal(err)
			}
			prior := workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"}
			replacement := prior
			replacement.Attempt = "attempt_22222222222222222222222222222222"
			issue := connector.Issue{ID: "wi_example", Identifier: "prj_example#1", State: "In Progress"}
			target := runworkspace.Issue(prior.Project, issue)
			target.AttemptWorkspace = prior
			seed, err := backend.Create(t.Context(), target)
			if err != nil {
				t.Fatal(err)
			}
			runRunnerGit(t, seed.Path, "commit", "--allow-empty", "-m", "complete phase")
			head := strings.TrimSpace(runRunnerGit(t, seed.Path, "rev-parse", "HEAD"))
			tree := strings.TrimSpace(runRunnerGit(t, seed.Path, "rev-parse", "HEAD^{tree}"))
			branch := seed.PublishBranch()
			runRunnerGit(t, seed.Path, "push", "origin", "HEAD:refs/heads/"+branch)
			wantHead := head
			if tc.advanced {
				runRunnerGit(t, seed.Path, "commit", "--allow-empty", "-m", "push before recording receipt")
				wantHead = strings.TrimSpace(runRunnerGit(t, seed.Path, "rev-parse", "HEAD"))
				runRunnerGit(t, seed.Path, "push", "origin", "HEAD:refs/heads/"+branch)
			}

			execution := &phaseCheckoutExecution{
				testExecution: &testExecution{recovery: tracker.NativeRecovery{Lease: tracker.NativeLease{ID: "replacement-lease"}}},
				continuation: tracker.NativePhaseContinuation{
					RepositoryURL: remote, NextPhase: "implement",
					LastPushed: &tracker.NativePhaseReceipt{Mutation: tracker.Mutation{LeaseID: "old-lease"}, Branch: branch, HeadSHA: head, TreeSHA: tree, Phase: "implement"},
				},
			}
			if tc.live {
				replacement = prior
				execution.recovery.Lease = tracker.NativeLease{ID: "old-lease", FencingToken: 1}
				execution.recovery.Change = &tracker.NativeChangeReference{VersionID: "version_published", HeadSHA: head}
				execution.continuation.ActiveAttemptID = prior.Attempt
				path := filepath.Join(seed.Path, "retry.txt")
				if err := os.WriteFile(path, []byte("staged work\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runRunnerGit(t, seed.Path, "add", "retry.txt")
				if err := os.WriteFile(path, []byte("unstaged work\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			agent := &fakeCodexClient{
				updates: []AgentUpdate{{Type: AgentUpdateTurnStarted, TurnID: "implementation-turn"}},
				err:     errors.New("stop after starting the verified turn"),
			}
			cfg := config.Default()
			cfg.Tracker.Kind = config.TrackerHubNative
			r, err := NewRunner(Dependencies{
				Workflow: config.Workflow{Config: cfg, Prompt: "Complete the issue"}, ProjectID: prior.Project,
				Workspace: backend, AgentBackend: agent, ProcessSource: emptyProcessSource,
				Store: newNativeSessionOwner(policy.Descriptor{}).client(replacement.Attempt), Logger: slog.New(slog.DiscardHandler),
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := r.Run(t.Context(), RunRequest{ProjectID: prior.Project, Mode: RunModeImplement, Execution: execution, Issue: issue, AttemptWorkspace: replacement})
			if tc.wantStart {
				if agent.calls != 1 || !result.TurnStarted {
					t.Fatalf("verified phase checkout did not reach execution: calls=%d error=%v", agent.calls, err)
				}
			} else if !errors.Is(err, ErrNativeRecoveryRequired) || agent.calls != 0 || agent.failureCalls != 0 || result.TurnStarted {
				t.Fatalf("changed phase checkout reached execution: calls=%d failure calls=%d error=%v", agent.calls, agent.failureCalls, err)
			}
			target.AttemptWorkspace = replacement
			info, err := backend.Existing(target)
			if err != nil {
				t.Fatal(err)
			}
			if tc.movesHead {
				wantHead = base
			}
			if observed, err := backend.Head(t.Context(), info, target); err != nil || observed != wantHead {
				t.Fatalf("hook checkout = %s, error = %v, want %s", observed, err, wantHead)
			}
			if tc.live && tc.wantStart {
				if staged := strings.TrimSpace(runRunnerGit(t, info.Path, "show", ":retry.txt")); staged != "staged work" {
					t.Fatalf("retained index = %q", staged)
				}
				got, err := os.ReadFile(filepath.Join(info.Path, "retry.txt"))
				if err != nil || string(got) != "unstaged work\n" {
					t.Fatalf("retained worktree = %q, error=%v", got, err)
				}
			}
		})
	}
}

func TestColdRecoveryFromCurrentHubReceipts(t *testing.T) {
	t.Parallel()
	const policyID = "pol-cold-recovery"

	for _, tc := range []struct {
		name               string
		omitReceipts       bool
		moveBase           bool
		humanComment       bool
		ambiguousGitPush   bool
		omittedRead        []string
		wantAgentCalls     int
		wantReconcileCalls int
	}{
		{
			name:           "bound receipt with partial history resumes without local files or coding",
			wantAgentCalls: 0,
		},
		{
			name:           "moved base invalidates stale bound receipt and re-implements on new base",
			moveBase:       true,
			wantAgentCalls: 1,
		},
		{
			name:           "partial history without bound receipt does not infer approval",
			omitReceipts:   true,
			wantAgentCalls: 1,
		},
		{
			name:           "new human direction invalidates bound receipt",
			humanComment:   true,
			wantAgentCalls: 1,
		},
		{
			name:           "omitted feedback does not infer approval from bound receipt",
			omittedRead:    []string{"discussion"},
			wantAgentCalls: 1,
		},
		{
			name:               "ambiguous git push checkpoint retains publication reconciliation priority over bound receipt",
			ambiguousGitPush:   true,
			wantAgentCalls:     1,
			wantReconcileCalls: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := initRunnerSourceRepo(t)
			remote := gitfixture.AddOrigin(t, source, runRunnerGit)
			originBackend, err := workspace.NewLocalGit(workspace.LocalGitOptions{
				ProcessSource: emptyProcessSource,
				Root:          filepath.Join(t.TempDir(), "runner-a"),
				SourceRoot:    source,
				AutoBranch:    true,
			})
			if err != nil {
				t.Fatal(err)
			}
			prior := workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"}
			replacement := workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_22222222222222222222222222222222"}
			issue := connector.Issue{ID: "wi_cold", Identifier: "prj_example#42", State: "In Progress", Description: "## Acceptance Criteria\n- Preserve cold recovery\n"}
			seedIssue := runworkspace.Issue(prior.Project, issue)
			seedIssue.AttemptWorkspace = prior
			seed, err := originBackend.Create(t.Context(), seedIssue)
			if err != nil {
				t.Fatal(err)
			}
			writeLocalProgressFile(t, seed.Path, "cold-work.txt", "implemented on runner A\n")
			runRunnerGit(t, seed.Path, "add", "cold-work.txt")
			runRunnerGit(t, seed.Path, "commit", "-m", "implement work on runner A")
			head := strings.TrimSpace(runRunnerGit(t, seed.Path, "rev-parse", "HEAD"))
			tree := strings.TrimSpace(runRunnerGit(t, seed.Path, "rev-parse", "HEAD^{tree}"))
			branch := seed.PublishBranch()
			runRunnerGit(t, seed.Path, "push", "origin", "HEAD:refs/heads/"+branch)

			var newBase string
			if tc.moveBase {
				writeLocalProgressFile(t, source, "base-update.txt", "moved base\n")
				runRunnerGit(t, source, "add", "base-update.txt")
				runRunnerGit(t, source, "commit", "-m", "advance target base")
				runRunnerGit(t, source, "push", "origin", "main")
				newBase = strings.TrimSpace(runRunnerGit(t, remote, "rev-parse", "refs/heads/main"))
			}

			coldBackend, err := workspace.NewLocalGit(workspace.LocalGitOptions{
				ProcessSource: emptyProcessSource,
				Root:          filepath.Join(t.TempDir(), "runner-b-empty"),
				SourceRoot:    source,
				AutoBranch:    true,
			})
			if err != nil {
				t.Fatal(err)
			}

			recovery := tracker.NativeRecovery{
				Lease: tracker.NativeLease{ID: "lease_runner_b", MachineID: "runner-b", FencingToken: 2, PolicyID: policyID},
				Issue: tracker.NativeIssue{Title: issue.Title, Body: issue.Description},
			}
			digest := tracker.PhaseInputDigest("implement", head, tree, policyID, tracker.NativeStepReviewState(recovery), "")
			if tc.moveBase {
				recovery.Change = &tracker.NativeChangeReference{ChangeID: "chg_1", VersionID: "ver_1", HeadSHA: head}
				recovery.Attempts = []tracker.NativeAttempt{
					{
						Status: "succeeded",
						NativeRunData: tracker.NativeRunData{
							AttemptID:    "attempt_landing_refusal",
							FencingToken: 1,
							Runtime: &tracker.NativeRuntimeObservation{
								Landing: &tracker.NativeLandingReceipt{
									ChangeID:    "chg_1",
									VersionID:   "ver_1",
									HeadSHA:     head,
									RefusalKind: workspace.LandRefusalBaseMoved,
									BaseSHA:     newBase,
								},
							},
						},
					},
				}
			}
			if tc.humanComment {
				recovery.Discussion = []tracker.NativeComment{
					{
						ID:        "comment_human",
						Actor:     tracker.Actor{Kind: "human", PrincipalID: "user_1"},
						Body:      "Please also add an edge-case check.",
						CreatedAt: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
					},
				}
			}
			if tc.ambiguousGitPush {
				recovery.Attempts = append(recovery.Attempts, tracker.NativeAttempt{
					Status: "interrupted",
					NativeRunData: tracker.NativeRunData{
						AttemptID:    prior.Attempt,
						FencingToken: 1,
					},
					Checkpoint: &tracker.NativeCheckpoint{
						HeadSHA:        head,
						ExternalEffect: "git_push",
						EffectID:       "eff_ambiguous_push",
						EffectState:    "ambiguous",
					},
				})
			}
			if len(tc.omittedRead) > 0 {
				recovery.Read = &tracker.NativeRecoveryRead{Omitted: tc.omittedRead}
			}

			receipt := tracker.NativePhaseReceipt{
				Mutation:    tracker.Mutation{LeaseID: "lease_runner_a", FencingToken: 1},
				Phase:       "implement",
				AttemptID:   prior.Attempt,
				Branch:      branch,
				HeadSHA:     head,
				TreeSHA:     tree,
				PolicyID:    policyID,
				InputDigest: digest,
			}
			continuation := tracker.NativePhaseContinuation{
				RepositoryURL: remote,
				NextPhase:     "project_gate",
				LastPushed:    &receipt,
			}
			if !tc.omitReceipts {
				continuation.Receipts = []tracker.NativePhaseReceipt{receipt}
			}
			if tc.moveBase {
				continuation.PublishedChangeReceipt = &receipt
			}

			execution := &phaseCompletionExecution{
				phaseCheckoutExecution: phaseCheckoutExecution{
					testExecution: &testExecution{recovery: recovery},
					continuation:  continuation,
				},
			}
			agent := &resolvingReworkAgent{staged: true, t: t}
			cfg := config.Default()
			cfg.Tracker.Kind = config.TrackerHubNative
			cfg.Policy.ID = policyID
			r, err := NewRunner(Dependencies{
				Workflow:      config.Workflow{Config: cfg, Prompt: "Complete the issue"},
				ProjectID:     prior.Project,
				Workspace:     coldBackend,
				AgentBackend:  agent,
				ProcessSource: emptyProcessSource,
				Store:         newNativeSessionOwner(policy.Descriptor{}).client(replacement.Attempt),
				Logger:        slog.New(slog.DiscardHandler),
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := r.Run(t.Context(), RunRequest{
				ProjectID:        prior.Project,
				Mode:             RunModeImplement,
				Execution:        execution,
				Issue:            issue,
				AttemptWorkspace: replacement,
			})
			if err != nil || result.FinalState != FinalStateCompleted {
				t.Fatalf("Run() result=%+v err=%v", result, err)
			}
			if agent.calls != tc.wantAgentCalls {
				t.Fatalf("agent calls = %d, want %d", agent.calls, tc.wantAgentCalls)
			}
			if execution.reconcileCalls != tc.wantReconcileCalls {
				t.Fatalf("reconcile calls = %d, want %d", execution.reconcileCalls, tc.wantReconcileCalls)
			}
			if tc.ambiguousGitPush && (execution.reconciledCheckpoint == nil || execution.reconciledCheckpoint.ExternalEffect != "git_push" || execution.reconciledCheckpoint.EffectState != "ambiguous") {
				t.Fatalf("reconciled checkpoint = %+v, want ambiguous git_push", execution.reconciledCheckpoint)
			}
			if tc.moveBase {
				gotBase := strings.TrimSpace(runRunnerGit(t, agent.request.Workspace, "merge-base", "HEAD", newBase))
				if gotBase != newBase {
					t.Fatalf("rebased merge-base = %s, want %s", gotBase, newBase)
				}
			}
		})
	}
}

func TestMustScheduleImplementationForContinuationInvalidation(t *testing.T) {
	t.Parallel()
	const policyID = "pol-1"
	head := strings.Repeat("1", 40)
	tree := strings.Repeat("2", 40)
	baseSHA := strings.Repeat("3", 40)
	baseTime := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	completeBody := "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"

	tests := []struct {
		name         string
		mutate       func(*tracker.NativeRecovery, *tracker.NativePhaseContinuation)
		wantMustImpl bool
	}{
		{
			name:         "valid bound receipt allows review continuation without re-implementing",
			mutate:       func(*tracker.NativeRecovery, *tracker.NativePhaseContinuation) {},
			wantMustImpl: false,
		},
		{
			name: "contradictory receipt input digest invalidates continuation despite matching step history",
			mutate: func(_ *tracker.NativeRecovery, cont *tracker.NativePhaseContinuation) {
				cont.Receipts[0].InputDigest = "obsolete"
			},
			wantMustImpl: true,
		},
		{
			name: "contradictory receipt tree SHA invalidates continuation despite matching step history",
			mutate: func(_ *tracker.NativeRecovery, cont *tracker.NativePhaseContinuation) {
				cont.Receipts[0].TreeSHA = baseSHA
			},
			wantMustImpl: true,
		},
		{
			name: "contradictory receipt policy ID invalidates continuation despite matching step history",
			mutate: func(_ *tracker.NativeRecovery, cont *tracker.NativePhaseContinuation) {
				cont.Receipts[0].PolicyID = "old"
			},
			wantMustImpl: true,
		},
		{
			name: "ambiguous git push checkpoint invalidates continuation so publication reconciliation runs",
			mutate: func(r *tracker.NativeRecovery, _ *tracker.NativePhaseContinuation) {
				r.Attempts[0].Checkpoint = &tracker.NativeCheckpoint{
					HeadSHA:        head,
					ExternalEffect: "git_push",
					EffectID:       "eff-1",
					EffectState:    "ambiguous",
				}
			},
			wantMustImpl: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			recovery := tracker.NativeRecovery{
				Lease: tracker.NativeLease{ID: "lease-2", FencingToken: 2, PolicyID: policyID},
				Issue: tracker.NativeIssue{Title: "Example issue", Body: "## Acceptance Criteria\n- A\n"},
				ChangeDetail: &tracker.ChangeDetail{
					Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
					Versions: []tracker.ChangeVersion{
						{
							ID:        "ver-1",
							CreatedAt: baseTime,
							ChangeVersionInput: tracker.ChangeVersionInput{
								HeadSHA:   head,
								AttemptID: "att-1",
								PolicyID:  policyID,
							},
						},
					},
				},
			}
			reviewState := tracker.NativeStepReviewState(recovery)
			recovery.Attempts = []tracker.NativeAttempt{
				{
					Status: "interrupted",
					NativeRunData: tracker.NativeRunData{
						AttemptID: "att-1",
						Steps: []tracker.NativeStepReceipt{
							{
								Step:           "agent_turn",
								PolicyID:       policyID,
								CompletedAt:    baseTime,
								CompletionBody: completeBody,
								ReviewState:    reviewState,
								Source:         tracker.NativeCheckpoint{HeadSHA: head, WorkspaceDigest: "digest-1"},
							},
						},
					},
				},
			}
			digest := tracker.PhaseInputDigest("implement", head, tree, policyID, reviewState, "")
			receipt := tracker.NativePhaseReceipt{
				Mutation:    tracker.Mutation{LeaseID: "lease-1", FencingToken: 1},
				Phase:       "implement",
				AttemptID:   "att-1",
				Branch:      "detent/example",
				HeadSHA:     head,
				TreeSHA:     tree,
				PolicyID:    policyID,
				InputDigest: digest,
			}
			cont := &tracker.NativePhaseContinuation{
				NextPhase:  "project_gate",
				LastPushed: &receipt,
				Receipts:   []tracker.NativePhaseReceipt{receipt},
			}
			tc.mutate(&recovery, cont)

			cfg := config.Default()
			cfg.Policy.ID = policyID
			r, err := NewRunner(Dependencies{
				Workflow:     config.Workflow{Config: cfg, Prompt: "Complete the issue"},
				Workspace:    &fakeWorkspaceBackend{},
				AgentBackend: &releaseDeliveryAgent{},
				Logger:       slog.New(slog.DiscardHandler),
			})
			if err != nil {
				t.Fatal(err)
			}
			run := &runnerRun{
				r:        r,
				workflow: config.Workflow{Config: cfg, Prompt: "Complete the issue"},
				mode:     RunModeImplement,
				req: RunRequest{
					Mode:              RunModeImplement,
					Execution:         &testExecution{recovery: recovery},
					Issue:             connector.Issue{ID: "wi_1", Identifier: "prj_example#1", Description: recovery.Issue.Body},
					phaseReceipts:     true,
					phaseContinuation: cont,
				},
			}
			got, err := run.mustScheduleImplementationForContinuation(t.Context(), tracker.NativeChangeReference{
				ChangeID:  "chg-1",
				VersionID: "ver-1",
				HeadSHA:   head,
			})
			if err != nil {
				t.Fatalf("mustScheduleImplementationForContinuation() error = %v", err)
			}
			if got != tc.wantMustImpl {
				t.Fatalf("mustScheduleImplementationForContinuation() = %v, want %v", got, tc.wantMustImpl)
			}
		})
	}
}
