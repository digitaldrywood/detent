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
	publication tracker.NativePhaseReceipt
}

func (e *phaseCompletionExecution) VerifyPhaseAuthority(ctx context.Context) error {
	return e.Validate(ctx)
}

func (e *phaseCompletionExecution) RecordPhaseReceipt(_ context.Context, phase, branch, head, tree, _ string) error {
	e.publication = tracker.NativePhaseReceipt{Phase: phase, Branch: branch, HeadSHA: head, TreeSHA: tree}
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
