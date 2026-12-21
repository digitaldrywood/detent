package runner

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

type descendantPhaseExecution struct {
	phaseCompletionExecution
	mu                   sync.Mutex
	verifyAuthorityCalls int
	recordedReceipts     []tracker.NativePhaseReceipt
	prepareFinishCalls   int
	succeededFinishCalls int
	publishedVersion     tracker.ChangeVersion
	reviewedVersions     []tracker.ChangeVersion
	recordedReviews      []gate.ValidatorResult
	diffSource           func(context.Context) (tracker.AttemptDiffRequest, bool)
	baseSHA              string
}

func (e *descendantPhaseExecution) SetDiffSource(source func(context.Context) (tracker.AttemptDiffRequest, bool)) {
	e.mu.Lock()
	e.diffSource = source
	e.mu.Unlock()
}

func (e *descendantPhaseExecution) VerifyPhaseAuthority(ctx context.Context) error {
	e.mu.Lock()
	e.verifyAuthorityCalls++
	e.mu.Unlock()
	return e.Validate(ctx)
}

func (e *descendantPhaseExecution) RecordPhaseReceipt(_ context.Context, phase, branch, head, tree, _ string) error {
	receipt := tracker.NativePhaseReceipt{Phase: phase, Branch: branch, HeadSHA: head, TreeSHA: tree}
	e.mu.Lock()
	e.publication = receipt
	e.recordedReceipts = append(e.recordedReceipts, receipt)
	e.mu.Unlock()
	return nil
}

func (e *descendantPhaseExecution) PrepareFinish(ctx context.Context, outcome, _ string, _ *tracker.NativeTerminalFailure) error {
	e.mu.Lock()
	e.prepareFinishCalls++
	head := e.publication.HeadSHA
	base := e.baseSHA
	diffSource := e.diffSource
	e.mu.Unlock()
	if diffSource != nil {
		if diff, ok := diffSource(ctx); ok && diff.HeadSHA != "" {
			head = diff.HeadSHA
			if diff.BaseSHA != "" {
				base = diff.BaseSHA
			}
		}
	}
	if outcome == "succeeded" && head != "" {
		e.mu.Lock()
		e.succeededFinishCalls++
		e.publishedVersion = tracker.ChangeVersion{
			ID:       "ver_2",
			ChangeID: "chg_1",
			Policy:   policy.Descriptor{Gates: policy.Gates{AutomatedReview: gate.AutomatedReviewRequired}},
			ChangeVersionInput: tracker.ChangeVersionInput{
				Repository: e.continuation.RepositoryURL,
				BaseSHA:    base,
				HeadSHA:    head,
			},
		}
		e.mu.Unlock()
	}
	return nil
}

func (e *descendantPhaseExecution) ReviewVersion(context.Context) (NativeValidation, error) {
	e.mu.Lock()
	version := e.publishedVersion
	e.reviewedVersions = append(e.reviewedVersions, version)
	e.mu.Unlock()
	if version.ID == "" {
		return NativeValidation{}, errors.New("published version unavailable for review")
	}
	return NativeValidation{
		Version: &version,
		Diff: &connector.ValidationDiff{
			Repository: version.Repository,
			BaseSHA:    version.BaseSHA,
			HeadSHA:    version.HeadSHA,
			Digest:     "descendant-diff-" + version.HeadSHA,
		},
	}, nil
}

func (e *descendantPhaseExecution) RecordReview(_ context.Context, result gate.ValidatorResult) error {
	e.mu.Lock()
	e.recordedReviews = append(e.recordedReviews, result)
	e.mu.Unlock()
	return nil
}

func (e *descendantPhaseExecution) SourceReview(context.Context) (NativeChange, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return NativeChange{
		ChangeID:  e.publishedVersion.ChangeID,
		VersionID: e.publishedVersion.ID,
		HeadSHA:   e.publishedVersion.HeadSHA,
		Reviewed:  len(e.recordedReviews) > 0,
	}, nil
}

type descendantRecoveryAgent struct {
	fakeCodexClient
	mu             sync.Mutex
	implementCalls int
	reviewCalls    int
	startHead      string
	onImplement    func(workspacePath string)
}

func (a *descendantRecoveryAgent) RunTurn(_ context.Context, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	a.mu.Lock()
	a.request = req
	if req.ReadOnly {
		a.reviewCalls++
		a.mu.Unlock()
		return AgentTurnResult{}, update(AgentUpdate{
			Type:  AgentUpdateMessageDelta,
			Delta: `{"verdict":"pass","score":1,"summary":"Reviewed recovered descendant head","criteria_evidence":[{"criterion":"Preserve cold recovery","kind":"test","reference":"TestColdRetryDescendantPublishedChange","behavior":"Verified recovered descendant head"}]}`,
		})
	}
	a.implementCalls++
	hook := a.onImplement
	a.mu.Unlock()
	if hook != nil {
		hook(req.Workspace)
	}
	return AgentTurnResult{ThreadID: "descendant-thread", TurnID: "1"}, update(AgentUpdate{
		Type:  AgentUpdateMessageDelta,
		Delta: "done\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```",
	})
}

func TestColdRetryDescendantPublishedChange(t *testing.T) {
	t.Parallel()
	const policyID = "pol-descendant-recovery"

	for _, tc := range []struct {
		name          string
		emptyCommit   bool
		stageNewWork  bool
		moveBeforeCAS bool
		wantHeadMoved bool
	}{
		{
			name:         "descendant commit recovers, re-implements, records fresh fenced receipt and version, and reviews exact head",
			stageNewWork: true,
		},
		{
			name:        "empty descendant commit (same tree, new SHA) inherits zero stale turn evidence or approval",
			emptyCommit: true,
		},
		{
			name:          "descendant commit moved again before push refuses with LandRefusalHeadMoved",
			stageNewWork:  true,
			moveBeforeCAS: true,
			wantHeadMoved: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := initRunnerSourceRepo(t)
			remote := gitfixture.AddOrigin(t, source, runRunnerGit)
			baseHead := strings.TrimSpace(runRunnerGit(t, remote, "rev-parse", "refs/heads/main"))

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
			issue := connector.Issue{ID: "wi_desc", Identifier: "prj_example#43", State: "In Progress", Description: "## Acceptance Criteria\n- Preserve cold recovery\n"}
			seedIssue := runworkspace.Issue(prior.Project, issue)
			seedIssue.AttemptWorkspace = prior
			seed, err := originBackend.Create(t.Context(), seedIssue)
			if err != nil {
				t.Fatal(err)
			}
			writeLocalProgressFile(t, seed.Path, "published.txt", "published change v1\n")
			runRunnerGit(t, seed.Path, "add", "published.txt")
			runRunnerGit(t, seed.Path, "commit", "-m", "publish change v1")
			publishedHead := strings.TrimSpace(runRunnerGit(t, seed.Path, "rev-parse", "HEAD"))
			publishedTree := strings.TrimSpace(runRunnerGit(t, seed.Path, "rev-parse", "HEAD^{tree}"))
			branch := seed.PublishBranch()
			ref := "refs/heads/" + branch
			runRunnerGit(t, seed.Path, "push", "origin", "HEAD:"+ref)

			if tc.emptyCommit {
				runRunnerGit(t, seed.Path, "commit", "--allow-empty", "-m", "unreceipted empty descendant")
			} else {
				writeLocalProgressFile(t, seed.Path, "descendant.txt", "unreceipted descendant work\n")
				runRunnerGit(t, seed.Path, "add", "descendant.txt")
				runRunnerGit(t, seed.Path, "commit", "-m", "unreceipted descendant commit")
			}
			descendantHead := strings.TrimSpace(runRunnerGit(t, seed.Path, "rev-parse", "HEAD"))
			descendantTree := strings.TrimSpace(runRunnerGit(t, seed.Path, "rev-parse", "HEAD^{tree}"))
			if tc.emptyCommit && descendantTree != publishedTree {
				t.Fatalf("empty descendant tree = %s, want %s", descendantTree, publishedTree)
			}
			runRunnerGit(t, seed.Path, "push", "origin", "HEAD:"+ref)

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
				Lease:  tracker.NativeLease{ID: "lease_runner_b", MachineID: "runner-b", FencingToken: 2, PolicyID: policyID},
				Issue:  tracker.NativeIssue{Title: issue.Title, Body: issue.Description},
				Change: &tracker.NativeChangeReference{ChangeID: "chg_1", VersionID: "ver_1", HeadSHA: publishedHead},
				ChangeDetail: &tracker.ChangeDetail{
					Change: tracker.ChangeRequest{ID: "chg_1", CurrentVersion: "ver_1"},
					Summary: tracker.ChangeSummary{
						NativeReview: "approved",
					},
					Versions: []tracker.ChangeVersion{
						{
							ID:       "ver_1",
							ChangeID: "chg_1",
							ChangeVersionInput: tracker.ChangeVersionInput{
								Repository: remote,
								BaseSHA:    baseHead,
								HeadSHA:    publishedHead,
							},
						},
					},
				},
			}
			digest := tracker.PhaseInputDigest("implement", publishedHead, publishedTree, policyID, tracker.NativeStepReviewState(recovery), "")
			receipt := tracker.NativePhaseReceipt{
				Mutation:    tracker.Mutation{LeaseID: "lease_runner_a", FencingToken: 1},
				Phase:       "implement",
				AttemptID:   prior.Attempt,
				Branch:      branch,
				HeadSHA:     publishedHead,
				TreeSHA:     publishedTree,
				PolicyID:    policyID,
				InputDigest: digest,
			}
			continuation := tracker.NativePhaseContinuation{
				RepositoryURL:          remote,
				NextPhase:              "project_gate",
				LastPushed:             &receipt,
				PublishedChangeReceipt: &receipt,
				Receipts:               []tracker.NativePhaseReceipt{receipt},
			}
			execution := &descendantPhaseExecution{
				phaseCompletionExecution: phaseCompletionExecution{
					phaseCheckoutExecution: phaseCheckoutExecution{
						testExecution: &testExecution{recovery: recovery},
						continuation:  continuation,
					},
				},
				baseSHA: baseHead,
			}

			var concurrentHead string
			agent := &descendantRecoveryAgent{}
			agent.onImplement = func(workspacePath string) {
				agent.mu.Lock()
				agent.startHead = strings.TrimSpace(runRunnerGit(t, workspacePath, "rev-parse", "HEAD"))
				agent.mu.Unlock()
				if tc.stageNewWork {
					writeLocalProgressFile(t, workspacePath, "rework.txt", "fresh rework on descendant\n")
					runRunnerGit(t, workspacePath, "add", "rework.txt")
				}
				if tc.moveBeforeCAS {
					remoteTree := strings.TrimSpace(runRunnerGit(t, remote, "rev-parse", descendantHead+"^{tree}"))
					concurrentHead = strings.TrimSpace(runRunnerGit(t, remote, "commit-tree", remoteTree, "-p", descendantHead, "-m", "concurrent push before CAS"))
					runRunnerGit(t, remote, "update-ref", ref, concurrentHead, descendantHead)
				}
			}

			cfg := config.Default()
			cfg.Tracker.Kind = config.TrackerHubNative
			cfg.Policy.ID = policyID
			cfg.Gate.AutomatedReview = gate.AutomatedReviewRequired
			cfg.Gate.SecurityAudit.Enabled = false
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
			if agent.implementCalls != 1 {
				t.Fatalf("implement calls = %d, want 1 (stale turn evidence or approval must not be inherited)", agent.implementCalls)
			}
			if agent.startHead != descendantHead {
				t.Fatalf("agent start head = %s, want recovered descendant %s", agent.startHead, descendantHead)
			}
			if tc.wantHeadMoved {
				var refusal *workspace.LandRefusal
				if !errors.As(err, &refusal) || refusal.Kind != workspace.LandRefusalHeadMoved {
					t.Fatalf("Run() error = %v, want %s", err, workspace.LandRefusalHeadMoved)
				}
				if len(execution.recordedReceipts) != 0 {
					t.Fatalf("recorded receipts after head_moved = %+v, want none", execution.recordedReceipts)
				}
				if execution.succeededFinishCalls != 0 || execution.publishedVersion.ID != "" {
					t.Fatalf("succeeded PrepareFinish calls = %d, publishedVersion = %+v after head_moved, want none", execution.succeededFinishCalls, execution.publishedVersion)
				}
				if gotRemote := strings.TrimSpace(runRunnerGit(t, remote, "rev-parse", ref)); gotRemote != concurrentHead {
					t.Fatalf("remote head = %s, want untouched concurrent head %s", gotRemote, concurrentHead)
				}
				return
			}
			if err != nil || result.FinalState != FinalStateCompleted {
				t.Fatalf("Run() result=%+v err=%v", result, err)
			}
			finalHead := strings.TrimSpace(runRunnerGit(t, remote, "rev-parse", ref))
			if finalHead == publishedHead {
				t.Fatalf("final remote head = %s, want head newer than published Change %s", finalHead, publishedHead)
			}
			runRunnerGit(t, remote, "merge-base", "--is-ancestor", descendantHead, finalHead)
			if execution.verifyAuthorityCalls == 0 {
				t.Fatal("VerifyPhaseAuthority was not called during phase publication")
			}
			var hasImplementReceipt bool
			for _, rec := range execution.recordedReceipts {
				if rec.Phase == "implement" && rec.HeadSHA == finalHead {
					hasImplementReceipt = true
				}
			}
			if !hasImplementReceipt {
				t.Fatalf("recorded receipts = %+v, want fresh implement receipt for %s", execution.recordedReceipts, finalHead)
			}
			if execution.succeededFinishCalls == 0 {
				t.Fatalf("succeeded PrepareFinish calls = %d, want >= 1", execution.succeededFinishCalls)
			}
			if execution.publishedVersion.ID != "ver_2" || execution.publishedVersion.HeadSHA != finalHead {
				t.Fatalf("published version = %+v, want ver_2 at %s", execution.publishedVersion, finalHead)
			}
			if agent.reviewCalls != 1 || len(execution.reviewedVersions) != 1 || execution.reviewedVersions[0].HeadSHA != finalHead || len(execution.recordedReviews) != 1 {
				t.Fatalf("review calls=%d reviewedVersions=%+v recordedReviews=%d, want exact-head review of %s", agent.reviewCalls, execution.reviewedVersions, len(execution.recordedReviews), finalHead)
			}
		})
	}
}

type legacyChangeSourceExecution struct {
	*descendantPhaseExecution
	recovered      workspace.ChangeSource
	reworkOnce     bool
	reworkReturned bool
}

func (e *legacyChangeSourceExecution) SetChangeSource(func(context.Context, string, string) (tracker.ChangeSourceCapture, error)) {
}

func (e *legacyChangeSourceExecution) RecoverChangeSource(context.Context) (workspace.ChangeSource, error) {
	return e.recovered, nil
}

func (e *legacyChangeSourceExecution) PrepareSourceIteration(context.Context, tracker.NativeChangeReference) error {
	return nil
}

func (e *legacyChangeSourceExecution) SourceReview(ctx context.Context) (NativeChange, error) {
	change, err := e.descendantPhaseExecution.SourceReview(ctx)
	if err != nil {
		return change, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.reworkOnce && !e.reworkReturned {
		e.reworkReturned = true
		change.Changed = true
		change.Reviewed = false
		change.ImplementationReview = &gate.ValidatorResult{
			Submitted: true,
			VersionID: change.VersionID,
			HeadSHA:   change.HeadSHA,
			Verdict:   gate.ValidatorVerdictRework,
			Summary:   "address review finding on first push",
			Findings: []gate.Finding{{
				Severity: "high",
				Body:     "add rework-round-2.txt",
			}},
		}
	}
	return change, nil
}

func TestLegacyPublishedChangeUsesChangeHeadForPhaseCAS(t *testing.T) {
	t.Parallel()
	const policyID = "pol_legacy_cas"

	for _, tc := range []struct {
		name          string
		bundleOnly    bool
		reworkOnce    bool
		moveBeforeCAS bool
		wantHeadMoved bool
	}{
		{
			name: "pushes_new_work_against_published_change_head",
		},
		{
			name:       "in_session_rework_pushes_second_commit_against_first_pushed_head",
			reworkOnce: true,
		},
		{
			name:       "bundle_only_republish_falls_back_to_last_pushed_receipt_cas",
			bundleOnly: true,
		},
		{
			name:          "refuses_when_remote_moved_past_published_change_head",
			moveBeforeCAS: true,
			wantHeadMoved: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := initRunnerSourceRepo(t)
			remote := gitfixture.AddOrigin(t, source, runRunnerGit)
			runRunnerGit(t, source, "remote", "set-url", "origin", "https://github.com/example-org/example-project")
			runRunnerGit(t, source, "config", "url."+remote+".insteadOf", "https://github.com/example-org/example-project")
			baseHead := strings.TrimSpace(runRunnerGit(t, remote, "rev-parse", "refs/heads/main"))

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
			issue := connector.Issue{ID: "wi_legacy_cas", Identifier: "prj_example#110", State: "In Progress", Description: "## Acceptance Criteria\n- Preserve CAS against published Change head\n"}
			seedIssue := runworkspace.Issue(prior.Project, issue)
			seedIssue.AttemptWorkspace = prior
			seed, err := originBackend.Create(t.Context(), seedIssue)
			if err != nil {
				t.Fatal(err)
			}
			writeLocalProgressFile(t, seed.Path, "old.txt", "older receipt commit\n")
			runRunnerGit(t, seed.Path, "add", "old.txt")
			runRunnerGit(t, seed.Path, "commit", "-m", "older phase receipt")
			oldHead := strings.TrimSpace(runRunnerGit(t, seed.Path, "rev-parse", "HEAD"))
			oldTree := strings.TrimSpace(runRunnerGit(t, seed.Path, "rev-parse", "HEAD^{tree}"))

			writeLocalProgressFile(t, seed.Path, "change.txt", "published change after merge\n")
			runRunnerGit(t, seed.Path, "add", "change.txt")
			runRunnerGit(t, seed.Path, "commit", "-m", "published change head")
			changeHead := strings.TrimSpace(runRunnerGit(t, seed.Path, "rev-parse", "HEAD"))
			branch := seed.PublishBranch()
			ref := "refs/heads/" + branch
			if tc.bundleOnly {
				runRunnerGit(t, seed.Path, "push", "origin", oldHead+":"+ref)
			} else {
				runRunnerGit(t, seed.Path, "push", "origin", "HEAD:"+ref)
			}

			coldBackend, err := workspace.NewLocalGit(workspace.LocalGitOptions{
				ProcessSource: emptyProcessSource,
				Root:          filepath.Join(t.TempDir(), "runner-b"),
				SourceRoot:    source,
				AutoBranch:    true,
			})
			if err != nil {
				t.Fatal(err)
			}

			repoURL := workspace.RepositoryURL(t.Context(), source)
			recovery := tracker.NativeRecovery{
				Lease:  tracker.NativeLease{ID: "lease_runner_b", MachineID: "runner-b", FencingToken: 2, PolicyID: policyID},
				Issue:  tracker.NativeIssue{Title: issue.Title, Body: issue.Description},
				Change: &tracker.NativeChangeReference{ChangeID: "chg_110", VersionID: "ver_1", HeadSHA: changeHead},
				ChangeDetail: &tracker.ChangeDetail{
					Change: tracker.ChangeRequest{ID: "chg_110", CurrentVersion: "ver_1"},
					Versions: []tracker.ChangeVersion{
						{
							ID:       "ver_1",
							ChangeID: "chg_110",
							ChangeVersionInput: tracker.ChangeVersionInput{
								Repository: repoURL,
								BaseSHA:    baseHead,
								HeadSHA:    changeHead,
							},
						},
					},
				},
			}
			receipt := tracker.NativePhaseReceipt{
				Mutation:  tracker.Mutation{LeaseID: "lease_runner_a", FencingToken: 1},
				Phase:     "implement",
				AttemptID: prior.Attempt,
				Branch:    branch,
				HeadSHA:   oldHead,
				TreeSHA:   oldTree,
				PolicyID:  policyID,
			}
			continuation := tracker.NativePhaseContinuation{
				RepositoryURL: remote,
				NextPhase:     "implement",
				LastPushed:    &receipt,
				Receipts:      []tracker.NativePhaseReceipt{receipt},
			}
			capture, err := workspace.CaptureChangeSource(t.Context(), seed.Path, baseHead, changeHead)
			if err != nil {
				t.Fatal(err)
			}
			version := recovery.ChangeDetail.Versions[0]
			version.Source = &capture.Source
			recovery.ChangeDetail.Versions[0] = version
			execution := &legacyChangeSourceExecution{
				descendantPhaseExecution: &descendantPhaseExecution{
					phaseCompletionExecution: phaseCompletionExecution{
						phaseCheckoutExecution: phaseCheckoutExecution{
							testExecution: &testExecution{recovery: recovery},
							continuation:  continuation,
						},
					},
					baseSHA: baseHead,
				},
				recovered: workspace.ChangeSource{
					Version:     version,
					Bundle:      capture.Bundle,
					VerifiedGit: true,
				},
				reworkOnce: tc.reworkOnce,
			}

			var concurrentHead string
			agent := &descendantRecoveryAgent{}
			agent.onImplement = func(workspacePath string) {
				agent.mu.Lock()
				call := agent.implementCalls
				if call == 1 {
					agent.startHead = strings.TrimSpace(runRunnerGit(t, workspacePath, "rev-parse", "HEAD"))
				}
				agent.mu.Unlock()
				if call == 1 {
					writeLocalProgressFile(t, workspacePath, "rework.txt", "fresh implementation on published change\n")
					runRunnerGit(t, workspacePath, "add", "rework.txt")
				} else {
					writeLocalProgressFile(t, workspacePath, "rework-round-2.txt", "follow-up rework after review\n")
					runRunnerGit(t, workspacePath, "add", "rework-round-2.txt")
				}
				if tc.moveBeforeCAS {
					remoteTree := strings.TrimSpace(runRunnerGit(t, remote, "rev-parse", changeHead+"^{tree}"))
					concurrentHead = strings.TrimSpace(runRunnerGit(t, remote, "commit-tree", remoteTree, "-p", changeHead, "-m", "concurrent push"))
					runRunnerGit(t, remote, "update-ref", ref, concurrentHead, changeHead)
				}
			}

			cfg := config.Default()
			cfg.Tracker.Kind = config.TrackerHubNative
			cfg.Policy.ID = policyID
			cfg.Gate.AutomatedReview = gate.AutomatedReviewRequired
			cfg.Gate.SecurityAudit.Enabled = false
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
			if agent.startHead != changeHead {
				t.Fatalf("agent start head = %s (err=%v), want published change head %s", agent.startHead, err, changeHead)
			}
			if tc.wantHeadMoved {
				var refusal *workspace.LandRefusal
				if !errors.As(err, &refusal) || refusal.Kind != workspace.LandRefusalHeadMoved {
					t.Fatalf("Run() error = %v, want %s", err, workspace.LandRefusalHeadMoved)
				}
				if gotRemote := strings.TrimSpace(runRunnerGit(t, remote, "rev-parse", ref)); gotRemote != concurrentHead {
					t.Fatalf("remote head = %s, want untouched concurrent head %s", gotRemote, concurrentHead)
				}
				return
			}
			if err != nil || result.FinalState != FinalStateCompleted {
				t.Fatalf("Run() result=%+v err=%v", result, err)
			}
			finalHead := strings.TrimSpace(runRunnerGit(t, remote, "rev-parse", ref))
			if finalHead == changeHead {
				t.Fatalf("final remote head = %s, want head newer than published Change %s", finalHead, changeHead)
			}
			runRunnerGit(t, remote, "merge-base", "--is-ancestor", changeHead, finalHead)
			var implementHeads []string
			for _, rec := range execution.recordedReceipts {
				if rec.Phase == "implement" {
					implementHeads = append(implementHeads, rec.HeadSHA)
				}
			}
			wantReceipts := 1
			if tc.reworkOnce {
				wantReceipts = 2
			}
			if agent.implementCalls != wantReceipts {
				t.Fatalf("implement calls = %d, want %d", agent.implementCalls, wantReceipts)
			}
			if len(implementHeads) != wantReceipts || implementHeads[len(implementHeads)-1] != finalHead {
				t.Fatalf("implement receipt heads = %v, want %d ending with %s", implementHeads, wantReceipts, finalHead)
			}
			if tc.reworkOnce && implementHeads[0] == implementHeads[1] {
				t.Fatalf("in-session rework recorded duplicate implement heads %v, want two distinct commits", implementHeads)
			}
		})
	}
}

type recordPhaseInputExecution struct {
	*postImplActivityExecution
	inputs map[string]string
}

func (e *recordPhaseInputExecution) PhaseReceipts(context.Context, string) (*tracker.NativePhaseContinuation, error) {
	return &tracker.NativePhaseContinuation{}, nil
}

func (e *recordPhaseInputExecution) VerifyPhaseAuthority(context.Context) error {
	return nil
}

func (e *recordPhaseInputExecution) RecordPhaseReceipt(_ context.Context, phase, _, _, _, input string) error {
	if e.inputs == nil {
		e.inputs = make(map[string]string)
	}
	e.inputs[phase] = input
	return nil
}

type recordPhaseWorkspace struct {
	*postImplActivityWorkspace
	head string
}

func (w *recordPhaseWorkspace) PushItemPhase(_ context.Context, _ workspace.Info, _ workspace.Issue, _ func(context.Context) error) (string, string, string, error) {
	return "native", w.head, "tree-digest", nil
}

func (w *recordPhaseWorkspace) ItemPhaseHead(_ context.Context, _ workspace.Info, _ workspace.Issue) (string, string, error) {
	return w.head, "tree-digest", nil
}

func TestPublishReviewedPhaseUsesPhaseSpecificInput(t *testing.T) {
	t.Parallel()
	const headSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	ws := &recordPhaseWorkspace{
		postImplActivityWorkspace: &postImplActivityWorkspace{
			completedExecutionWorkspace: completedExecutionWorkspace{
				retainedExecutionWorkspace: retainedExecutionWorkspace{
					fakeWorkspaceBackend: &fakeWorkspaceBackend{
						info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
						recoveryStates: []workspace.RecoveryState{
							{HeadSHA: headSHA, WorkspaceFingerprint: "tree-digest"},
						},
					},
				},
			},
		},
		head: headSHA,
	}
	r, err := NewRunner(Dependencies{
		ProcessSource: emptyProcessSource,
		Now:           func() time.Time { return time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC) },
		Store:         &fakeSessionStore{sessionID: 1},
		Workspace:     ws,
		AgentBackend:  &postImplActivityBackend{},
	})
	if err != nil {
		t.Fatal(err)
	}
	exec := &recordPhaseInputExecution{postImplActivityExecution: &postImplActivityExecution{headSHA: headSHA}}
	req := RunRequest{
		Execution:     exec,
		Issue:         connector.Issue{ID: "native", Identifier: "native#1"},
		phaseReceipts: true,
		retainedReview: &retainedReviewWorkspace{
			backend: ws,
			info:    ws.info,
			issue:   workspace.Issue{ID: "native", Identifier: "native#1"},
			message: "Done.\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```",
		},
	}
	version := &tracker.ChangeVersion{ID: "version_1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: headSHA}}
	for _, tc := range []struct {
		phase     string
		wantInput string
	}{
		{phase: "security_audit", wantInput: ""},
		{phase: "implementation_review", wantInput: "version_1"},
		{phase: "acceptance", wantInput: "version_1"},
	} {
		if err := r.publishReviewedPhase(t.Context(), req, tc.phase, version); err != nil {
			t.Fatalf("publishReviewedPhase(%s) error = %v", tc.phase, err)
		}
		if got := exec.inputs[tc.phase]; got != tc.wantInput {
			t.Fatalf("publishReviewedPhase(%s) input = %q, want %q", tc.phase, got, tc.wantInput)
		}
	}
}
