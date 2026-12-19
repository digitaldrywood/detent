package runner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/runner/runworkspace"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/failureattribution"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/runner/internal/gitfixture"
	"github.com/digitaldrywood/detent/internal/runner/runnertest"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestReworkPreparationOutcome(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		status workspace.MergePrepareStatus
		err    error
		want   string
		reason string
	}{
		{name: "clean", status: workspace.MergePrepareStatusClean, want: "clean"},
		{name: "conflict", status: workspace.MergePrepareStatusConflict, want: "conflict"},
		{name: "dirty", status: workspace.MergePrepareStatusDirty, want: "dirty", reason: "dirty_worktree"},
		{name: "signing failure", err: &workspace.ReworkPreparationError{Reason: workspace.ReworkPreparationSigningFailed, Err: errors.New("private detail")}, want: "rework", reason: "signing_failed"},
		{name: "paused rebase", err: fmt.Errorf("prepare: %w", &workspace.ReworkPreparationError{Reason: workspace.ReworkPreparationRebaseInProgress, Err: errors.New("private detail")}), want: "rework", reason: "rebase_in_progress"},
		{name: "missing result", want: "rework"},
		{name: "failed clean result", status: workspace.MergePrepareStatusClean, err: errors.New("fetch failed"), want: "rework"},
		{name: "failed dirty result", status: workspace.MergePrepareStatusDirty, err: errors.New("lease expired"), want: "rework"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := reworkPreparationOutcome(test.status, test.err)
			if got != test.want {
				t.Fatalf("pipeline outcome = %q, want %q", got, test.want)
			}
			wantReason := test.reason
			if wantReason == "" {
				wantReason = test.want
				if test.err != nil {
					wantReason = "preparation_failed"
				}
			}
			if got := reworkPreparationReason(test.status, test.err); got != wantReason {
				t.Fatalf("preparation diagnostic = %q, want %q", got, wantReason)
			}
			execution := &readToolTestExecution{}
			r := Runner{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			at := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC)
			r.recordPipeline(RunRequest{Execution: execution}, gate.Interval("rebase", at, at, got))
			if len(execution.pipeline) != 1 || execution.pipeline[0].Outcome != test.want {
				t.Fatalf("recorded pipeline lost preparation outcome: %+v", execution.pipeline)
			}
		})
	}
}

type resolvingReworkAgent struct {
	fakeCodexClient
	mu            sync.Mutex
	preserved     bool
	unresolved    bool
	staged        bool
	signer        string
	beforeHead    string
	reviewCalls   int
	reviewVerdict string
	beforeStage   func()
	afterStage    func()
	correctSource func(context.Context, AgentTurnRequest, int) error
	t             *testing.T
}

func (a *resolvingReworkAgent) RunTurn(ctx context.Context, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	a.mu.Lock()
	a.request = req
	if req.ReadOnly {
		a.reviewCalls++
		verdict := a.reviewVerdict
		a.mu.Unlock()
		evidence := `[]`
		if verdict == "pass" || verdict == "wait" {
			evidence = `[{"criterion":"Preserve current source","kind":"test","reference":"TestPreserveCurrentSource","behavior":"Preserves current source"}]`
		}
		return AgentTurnResult{}, update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: fmt.Sprintf(`{"verdict":%q,"score":1,"summary":"Current source reviewed","criteria_evidence":%s}`, verdict, evidence)})
	}
	a.calls++
	calls := a.calls
	a.mu.Unlock()
	if calls > 1 && a.correctSource != nil {
		if err := a.correctSource(ctx, req, calls-2); err != nil {
			return AgentTurnResult{}, err
		}
		return AgentTurnResult{ThreadID: "native-rework", TurnID: fmt.Sprint(calls)}, nil
	}
	if a.beforeStage != nil {
		a.beforeStage()
	}
	if a.preserved {
		conflicts, err := exec.CommandContext(ctx, "git", "-C", req.Workspace, "diff", "--name-only", "--diff-filter=U").Output()
		if err != nil {
			return AgentTurnResult{}, err
		}
		_, targetErr := os.Stat(filepath.Join(req.Workspace, "target-fix.md"))
		if len(conflicts) != 0 || targetErr != nil {
			return AgentTurnResult{}, update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: "\n```detent-status\nschema: 1\nstatus: blocked\nreason_code: stale_base\nblockers: []\nhuman_action: null\n```"})
		}
		return AgentTurnResult{ThreadID: "native-rework", TurnID: "1"}, nil
	}
	if !a.unresolved {
		if strings.Contains(req.Prompt, "Target base SHA:") {
			if err := runAgentGit(ctx, req.Workspace, "merge-base", "--is-ancestor", "origin/main", "HEAD"); err != nil {
				if rebaseErr := runAgentGit(ctx, req.Workspace, "-c", "commit.gpgsign=false", "rebase", "origin/main"); rebaseErr != nil {
					if err := os.WriteFile(filepath.Join(req.Workspace, "README.md"), []byte("resolved\n"), 0o600); err != nil {
						return AgentTurnResult{}, err
					}
					if err := runAgentGit(ctx, req.Workspace, "add", "README.md"); err != nil {
						return AgentTurnResult{}, err
					}
					if err := runAgentGit(ctx, req.Workspace, "-c", "commit.gpgsign=false", "-c", "core.editor=true", "rebase", "--continue"); err != nil {
						return AgentTurnResult{}, err
					}
				}
			}
		}
	}
	head, err := exec.CommandContext(ctx, "git", "-C", req.Workspace, "rev-parse", "HEAD").Output()
	if err != nil {
		return AgentTurnResult{}, err
	}
	a.beforeHead = strings.TrimSpace(string(head))
	if !a.unresolved {
		path := "README.md"
		if a.staged {
			path = "repair.md"
		}
		if err := os.WriteFile(filepath.Join(req.Workspace, path), []byte("resolved\n"), 0o600); err != nil {
			return AgentTurnResult{}, err
		}
		if runtime.GOOS == "linux" && os.Getenv("DETENT_TEST_CODEX_SANDBOX") == "1" {
			roots := append([]string{req.Workspace, req.TempDir}, req.ExtraWritableRoots...)
			entries := make([]string, 0, len(roots))
			seen := map[string]bool{}
			for _, root := range roots {
				if !seen[root] {
					entries = append(entries, fmt.Sprintf("%q=true", root))
					seen[root] = true
				}
			}
			profile := `permissions.native-stage-probe={filesystem={"/"="read",":workspace_roots"="write"},workspace_roots={` + strings.Join(entries, ",") + `},network={enabled=false}}`
			probeCtx := isolation.WithPolicy(ctx, isolation.Policy{Tier: isolation.Sandbox, WritableRoots: roots})
			cmd := exec.CommandContext(probeCtx, "codex", "-c", profile, "sandbox", "-P", "native-stage-probe", "-C", req.Workspace, "/bin/sh", "-c", `
target=$(git -C "$1" rev-parse --verify 'HEAD^{commit}^') || exit 4
git -C "$1" diff --cached --quiet -- "$2" || exit 5
git -C "$1" add "$2" || exit 1
[ "$(git -C "$1" diff --cached --name-only -- "$2")" = "$2" ] || exit 6
if git -C "$1" update-ref refs/heads/unrelated "$target" 2>/dev/null; then exit 2; fi
if git -C "$1" update-ref "$(git -C "$1" symbolic-ref HEAD)" "$target" 2>/dev/null; then exit 3; fi
`, "worker", req.Workspace, path)
			procgroup.Configure(probeCtx, cmd)
			procgroup.SetTempDir(cmd, req.TempDir)
			if output, err := cmd.CombinedOutput(); err != nil {
				return AgentTurnResult{}, fmt.Errorf("native Codex staging sandbox: %w: %s", err, output)
			}
		} else if err := runAgentGit(ctx, req.Workspace, "add", path); err != nil {
			return AgentTurnResult{}, err
		}
		if a.signer != "" && runtime.GOOS == "darwin" {
			roots, err := workspace.GitMetadataWritableRoots(ctx, req.Workspace)
			if err != nil {
				return AgentTurnResult{}, err
			}
			// Seatbelt matches resolved paths; macOS temporary directories can use
			// aliases such as /var for /private/var. Deny the actual key target.
			signerPath, err := filepath.EvalSymlinks(a.signer)
			if err != nil {
				return AgentTurnResult{}, err
			}
			profile := fmt.Sprintf("(version 1)(allow default)(deny file-write*)(deny file-read* (literal %q))(allow file-write* (literal %q) (subpath %q) (subpath %q)", signerPath, os.DevNull, req.Workspace, req.TempDir)
			var allowedRoots strings.Builder
			for _, root := range roots {
				fmt.Fprintf(&allowedRoots, " (subpath %q)", root)
			}
			profile += allowedRoots.String()
			profile += ")"
			cmd := exec.CommandContext(ctx, "sandbox-exec", "-p", profile, "/bin/sh", "-c", `
git -C "$1" add repair.md || exit 1
if cat "$2" >/dev/null 2>&1; then exit 2; fi
if git -C "$1" update-ref refs/heads/unrelated HEAD 2>/dev/null; then exit 3; fi
if git -C "$1" commit -m worker-signing-attempt; then exit 4; fi
`, "worker", req.Workspace, a.signer)
			output, err := cmd.CombinedOutput()
			if err != nil && strings.Contains(string(output), "sandbox_apply: Operation not permitted") {
				a.t.Log("nested sandbox denied; source/index and host signing still exercised, OS denial acceptance pending")
			} else if err != nil {
				return AgentTurnResult{}, fmt.Errorf("sandbox worker: %w: %s", err, output)
			}
		}
	}
	if a.afterStage != nil {
		a.afterStage()
	}
	return AgentTurnResult{ThreadID: "native-rework", TurnID: "1"}, nil
}

type reworkArtifactsExecution struct {
	testExecution
	validation      *gate.CommandResult
	base            string
	head            string
	diffHead        string
	files           []tracker.AttemptDiffFile
	diffSource      AttemptDiffSource
	denyAuthority   bool
	authorityChecks int
}

type reworkValidationExecution struct {
	*reworkArtifactsExecution
}

func (e *reworkValidationExecution) RecordSourceValidation(ctx context.Context, receipt gate.CommandResult) error {
	if err := e.Validate(ctx); err != nil {
		return err
	}
	e.validation = &receipt
	return nil
}

func (e *reworkArtifactsExecution) Validate(ctx context.Context) error {
	if e.denyAuthority {
		e.authorityChecks++
		if e.authorityChecks > 1 {
			return ErrExecutionAuthorityUnavailable
		}
	}
	return e.testExecution.Validate(ctx)
}

func (e *reworkArtifactsExecution) SetDiffSource(source AttemptDiffSource)       { e.diffSource = source }
func (*reworkArtifactsExecution) PrepareArtifacts(context.Context, string) error { return nil }
func (*reworkArtifactsExecution) ArtifactLog(context.Context, string) error      { return nil }
func (e *reworkArtifactsExecution) FinalizeArtifacts(ctx context.Context, path string) error {
	diff, err := workspace.GitFileDiffs(ctx, path, e.base, tracker.MaxDiffBytes)
	if err != nil {
		return err
	}
	e.head = diff.HeadSHA
	if source, ok := e.diffSource(ctx); ok {
		e.diffHead, e.files = source.HeadSHA, source.Files
	}
	return nil
}

type reworkReviewExecution struct {
	reworkArtifactsExecution
	runnertest.RecoveredSource
	mu              sync.Mutex
	body            string
	reviews         []gate.ValidatorResult
	acceptance      []gate.ValidatorResult
	recordError     error
	failure         *tracker.NativeTerminalFailure
	activitySession int64
	repairTree      string
	latestVerdict   *progresscheck.RoundVerdict
}

func (e *reworkReviewExecution) LatestRoundVerdict(context.Context) (*progresscheck.RoundVerdict, error) {
	return e.latestVerdict, nil
}

func (e *reworkReviewExecution) RecordRoundVerdict(context.Context, progresscheck.RoundInput) error {
	return nil
}

func (e *reworkReviewExecution) NativeChange() *NativeChange {
	change := &NativeChange{Changed: true, ChangeID: e.Source.Version.ChangeID, VersionID: e.Source.Version.ID, HeadSHA: e.Source.Version.HeadSHA}
	if len(e.reviews) > 0 {
		result := e.reviews[len(e.reviews)-1]
		change.ImplementationReview = &result
	}
	return change
}
func (e *reworkReviewExecution) FinalizeArtifacts(ctx context.Context, path string) error {
	if err := e.reworkArtifactsExecution.FinalizeArtifacts(ctx, path); err != nil {
		return err
	}
	if e.repairTree != "" {
		diff, ok := e.diffSource(ctx)
		if !ok {
			return errors.New("repair diff unavailable")
		}
		capture, err := workspace.CaptureChangeSource(ctx, path, diff.BaseSHA, diff.HeadSHA)
		if err != nil {
			return err
		}
		e.Source.Version.ID = "version_repaired"
		e.Source.Version.HeadSHA, e.Source.Version.BaseSHA = diff.HeadSHA, diff.BaseSHA
		e.Source.Version.Validation = e.validation
		e.Source.Version.Source, e.Source.Bundle = &capture.Source, capture.Bundle
	}
	return nil
}
func (e *reworkReviewExecution) ObserveRuntime(ctx context.Context, observation tracker.NativeRuntimeObservation) error {
	if observation.Activity != nil {
		raw, err := json.Marshal(observation)
		if err != nil {
			return err
		}
		var submitted tracker.NativeRuntimeObservation
		if err := json.Unmarshal(raw, &submitted); err != nil {
			return err
		}
		if submitted.Activity.AttemptID != submitted.LocalAttemptID || submitted.Activity.Generation != submitted.Generation {
			return fmt.Errorf("serialized activity rejected: attempt=%d/%d generation=%d/%d", submitted.Activity.AttemptID, submitted.LocalAttemptID, submitted.Activity.Generation, submitted.Generation)
		}
		e.mu.Lock()
		e.activitySession = submitted.Activity.SessionID
		e.mu.Unlock()
	}
	return e.testExecution.ObserveRuntime(ctx, observation)
}
func (e *reworkReviewExecution) RecordSourceValidation(_ context.Context, receipt gate.CommandResult) error {
	if e.repairTree != "" {
		if receipt.HeadSHA == "" || receipt.HeadSHA != e.Source.Version.HeadSHA || receipt.TreeSHA != e.repairTree {
			return errors.New("source validation lost the staged repair")
		}
	} else if receipt.HeadSHA != e.Source.Version.HeadSHA || receipt.TreeSHA != e.Source.Version.Validation.TreeSHA {
		return errors.New("review source validation changed immutable source")
	}
	e.validation = &receipt
	return nil
}
func (e *reworkReviewExecution) PrepareFinish(_ context.Context, _ string, body string, failure *tracker.NativeTerminalFailure) error {
	e.body = body
	e.failure = failure
	return nil
}
func (e *reworkReviewExecution) ReviewVersion(ctx context.Context) (NativeValidation, error) {
	diff, ok := e.diffSource(ctx)
	if !ok {
		return NativeValidation{}, errors.New("source diff unavailable")
	}
	version := e.Source.Version
	if diff.HeadSHA != "" && diff.HeadSHA != version.HeadSHA {
		version.ID = "version_amended"
		version.HeadSHA = diff.HeadSHA
		version.BaseSHA = diff.BaseSHA
	}
	return NativeValidation{Version: &version, Diff: &connector.ValidationDiff{Repository: version.Repository, BaseSHA: diff.BaseSHA, HeadSHA: diff.HeadSHA, Digest: "fixture-diff"}}, nil
}
func (e *reworkReviewExecution) RecordReview(_ context.Context, result gate.ValidatorResult) error {
	if e.recordError != nil {
		return e.recordError
	}
	e.mu.Lock()
	e.reviews = append(e.reviews, result)
	e.mu.Unlock()
	return nil
}
func (e *reworkReviewExecution) ValidatorVersion(ctx context.Context) (NativeValidation, error) {
	return e.ReviewVersion(ctx)
}
func (e *reworkReviewExecution) RecordValidator(_ context.Context, result gate.ValidatorResult) error {
	e.mu.Lock()
	e.acceptance = append(e.acceptance, result)
	e.mu.Unlock()
	return nil
}

func newReworkWorkspace(t *testing.T, source, root string) *workspace.LocalGit {
	t.Helper()
	backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{ProcessSource: emptyProcessSource, Root: root, SourceRoot: source, AutoBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func publishReworkCheckpoint(t *testing.T, backend *workspace.LocalGit, info workspace.Info, issue workspace.Issue) tracker.NativeCheckpoint {
	t.Helper()
	ctx := t.Context()
	state, err := backend.RecoveryState(ctx, info, issue)
	if err != nil {
		t.Fatal(err)
	}
	ref := workspace.CheckpointRefName(issue)
	head := strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD"))
	base := strings.TrimSpace(runRunnerGit(t, info.Path, "merge-base", "HEAD", "origin/main"))
	runRunnerGit(t, info.Path, "add", "-A")
	tree := strings.TrimSpace(runRunnerGit(t, info.Path, "write-tree"))
	runRunnerGit(t, info.Path, "reset", "-q", "HEAD")
	commit := strings.TrimSpace(runRunnerGit(t, info.Path, "commit-tree", tree, "-p", head, "-m", "legacy checkpoint"))
	runRunnerGit(t, info.Path, "push", "origin", commit+":"+ref)
	recorded := executionCheckpoint(&state)
	recorded.Storage, recorded.Ref, recorded.CommitSHA, recorded.BaseSHA, recorded.TreeSHA = "git_ref", ref, commit, base, tree
	return recorded
}

func TestDirtyCheckpointReworkMakesProgress(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name           string
		staged         bool
		missing        bool
		legacy         bool
		prepareFailure bool
	}{
		{name: "retained dirty checkpoint"},
		{name: "retained partially staged checkpoint", staged: true},
		{name: "unavailable checkpoint restarts on the repository base", missing: true},
		{name: "legacy dirty source stays intact on independent retry", legacy: true},
		{name: "rework preparation outage belongs to instance", prepareFailure: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			source := initRunnerSourceRepo(t)
			gitfixture.AddOrigin(t, source, runRunnerGit)
			backend := newReworkWorkspace(t, source, filepath.Join(t.TempDir(), "workspaces"))
			issue := connector.Issue{ID: "work", Identifier: "example#1", State: "Rework"}
			ownedIssue := runworkspace.Issue("default", issue)
			info, err := backend.Create(t.Context(), ownedIssue)
			if err != nil {
				t.Fatal(err)
			}
			base := strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD"))
			writeLocalProgressFile(t, info.Path, "checkpoint.md", "recorded work\n")
			if test.staged {
				runRunnerGit(t, info.Path, "add", "checkpoint.md")
			}
			writeLocalProgressFile(t, info.Path, "unstaged.md", "retained work\n")
			checkpoint := publishReworkCheckpoint(t, backend, info, ownedIssue)
			if checkpoint.WorktreeState != "dirty" {
				t.Fatalf("fixture is not dirty: %+v", checkpoint)
			}
			if test.legacy {
				checkpoint.Storage, checkpoint.Ref, checkpoint.CommitSHA, checkpoint.BaseSHA, checkpoint.TreeSHA = "local_only", "", "", "", ""
			}
			if test.missing {
				checkpoint.CommitSHA = strings.Repeat("f", 40)
			}
			execution := &reworkArtifactsExecution{base: base, testExecution: testExecution{recovery: tracker.NativeRecovery{
				Lease:    tracker.NativeLease{MachineID: "machine"},
				Attempts: []tracker.NativeAttempt{{Status: "succeeded", NativeRunData: tracker.NativeRunData{AttemptID: "source", MachineID: "machine", Identity: &tracker.NativeExecutionIdentity{Role: RoleRework}}, Checkpoint: &checkpoint}},
			}}}
			agent := &resolvingReworkAgent{staged: true, t: t}
			agent.beforeStage = func() {
				if test.prepareFailure {
					t.Fatal("provider started during a preparation outage")
				}
				path := agent.request.Workspace
				if test.missing || test.legacy {
					if path == info.Path || strings.TrimSpace(runRunnerGit(t, path, "rev-parse", "HEAD")) != base {
						t.Fatal("retry did not start in an independent checkout at the repository base")
					}
					if got := strings.TrimSpace(runRunnerGit(t, path, "status", "--porcelain")); got != "" {
						t.Fatalf("replacement checkout inherited old work: %s", got)
					}
					return
				}
				if got, err := os.ReadFile(filepath.Join(path, "checkpoint.md")); err != nil || string(got) != "recorded work\n" {
					t.Fatalf("checkpoint source lost: %q (%v)", string(got), err)
				}
				if got, err := os.ReadFile(filepath.Join(path, "unstaged.md")); err != nil || string(got) != "retained work\n" {
					t.Fatalf("unstaged checkpoint source lost: %q (%v)", string(got), err)
				}
				runRunnerGit(t, path, "add", "checkpoint.md", "unstaged.md")
			}
			runWorkspace := &resumedExecutionWorkspace{LocalGit: backend}
			if test.prepareFailure {
				runWorkspace.beforePreparation = func() {
					runRunnerGit(t, info.Path, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
				}
			}
			request := RunRequest{Mode: RunModeImplement, Issue: issue, Execution: execution}
			deps := Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: config.Config{Tracker: config.Tracker{Kind: config.TrackerHubNative}}, Prompt: "Apply the requested rework"}, Workspace: runWorkspace, AgentBackend: agent}
			if test.legacy || test.missing {
				request.AttemptWorkspace = workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_22222222222222222222222222222222"}
				deps.Store = newNativeSessionOwner(deps.Workflow.Config.Policy).client(request.AttemptWorkspace.Attempt)
			}
			r, err := NewRunner(deps)
			if err != nil {
				t.Fatal(err)
			}
			result, err := r.Run(t.Context(), request)
			if test.legacy || test.missing {
				if got := gitfixture.ReadFile(t, filepath.Join(info.Path, "checkpoint.md")); got != "recorded work\n" {
					t.Fatalf("prior dirty checkout changed: %q", got)
				}
			}
			if test.prepareFailure {
				decision, ok := FailureDecision(err)
				if !errors.Is(err, ErrWorkspacePreparation) || !ok || decision.Outcome != "instance" || agent.calls != 0 || execution.finish == "succeeded" {
					t.Fatalf("refresh failure lost instance retry: err=%v decision=%+v calls=%d outcome=%s", err, decision, agent.calls, execution.finish)
				}
				return
			}
			if err != nil || result.FinalState != FinalStateCompleted || execution.finish != "succeeded" || agent.calls != 1 {
				t.Fatalf("rework did not progress: result=%+v err=%v outcome=%s calls=%d", result, err, execution.finish, agent.calls)
			}
			if execution.head == "" || execution.head == base {
				t.Fatal("rework produced no finalized source")
			}
			if got := runRunnerGit(t, agent.request.Workspace, "show", execution.head+":repair.md"); got != "resolved\n" {
				t.Fatalf("rework product missing: %q", got)
			}
		})
	}
}

func TestNativeReworkFinalizesBeforeImmutableEvidence(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                     string
		reviewResume             string
		independentRepair        bool
		producerFailure          bool
		resumeTwice              bool
		writableResume           bool
		sourcePartial            bool
		laterPartial             bool
		sourceRework             bool
		sourceMismatch           bool
		reviewEvidence           string
		feedback                 string
		humanChanges             bool
		optionalAcceptance       bool
		summaryFailure           bool
		laterFinalizationSuccess bool
		landingRepair            *tracker.NativeLandingReceipt
		historyRefusal           bool
		unresolved               bool
		staged                   bool
		normal                   bool
		signed                   bool
		signingFail              bool
		authorityLost            bool
		resolvedPause            bool
		checkpointRetry          string
		sameMachine              bool
		missingBundleBackend     string
		unreachableRemote        bool
		pausedLaterConflict      bool
		failedFinalGate          bool
		lateConflict             bool
		followOnConflict         bool
		lateUnstagedEdit         bool
		refusal                  string
		baseRefresh              bool
		historical               bool
		laterRefusal             string
		resume                   bool
	}{
		{name: "resolved source"},
		{name: "same machine Todo retry keeps progress after plain checkpoint", staged: true, checkpointRetry: "Todo", sameMachine: true},
		{name: "complete evidence wait resumes review only", reviewResume: "wait", staged: true},
		{name: "complete operator resume in code lane only reviews", reviewResume: "pass", normal: true, staged: true},
		{name: "complete source review and acceptance resume without coding", reviewResume: "pass", staged: true},
		{name: "complete source producer failure preserves zero-turn version", reviewResume: "pass", staged: true, producerFailure: true},
		{name: "complete source repeated explicit evidence wait never codes", reviewResume: "wait", staged: true, resumeTwice: true},
		{name: "human requested current changes retain writable Rework", reviewResume: "pass", staged: true, reviewEvidence: "complete_pair", humanChanges: true, writableResume: true},
		{name: "human requested current changes retain writable code lane", reviewResume: "pass", staged: true, normal: true, reviewEvidence: "complete_pair", humanChanges: true, writableResume: true},
		{name: "completed current reviews retain comment driven Rework", reviewResume: "pass", staged: true, reviewEvidence: "complete_pair", writableResume: true},
		{name: "completed current reviews retain comment driven code lane", reviewResume: "pass", staged: true, normal: true, reviewEvidence: "complete_pair", writableResume: true},
		{name: "completed current reviews schedule implementation on newer technical change feedback", reviewResume: "pass", staged: true, reviewEvidence: "complete_pair", feedback: "change", writableResume: true},
		{name: "completed current reviews schedule implementation on newer issue feedback", reviewResume: "rework", staged: true, reviewEvidence: "complete_pair", feedback: "issue", writableResume: true},
		{name: "optional completed source schedules implementation on newer technical feedback", reviewResume: "pass", staged: true, reviewEvidence: "source_pass", optionalAcceptance: true, feedback: "change", writableResume: true},
		{name: "completed current review pair ignores older failed finalization", reviewResume: "pass", staged: true, reviewEvidence: "complete_pair", summaryFailure: true, laterFinalizationSuccess: true, writableResume: true},
		{name: "optional acceptance completed source review retains writable Rework", reviewResume: "pass", staged: true, reviewEvidence: "source_pass", optionalAcceptance: true, writableResume: true},
		{name: "optional acceptance summary refresh failure only resumes evidence", reviewResume: "pass", staged: true, reviewEvidence: "source_pass", optionalAcceptance: true, summaryFailure: true},
		{name: "optional acceptance latest success supersedes old summary failure", reviewResume: "pass", staged: true, reviewEvidence: "source_pass", optionalAcceptance: true, summaryFailure: true, laterFinalizationSuccess: true, writableResume: true},
		{name: "required acceptance missing after current source pass only resumes evidence", reviewResume: "pass", staged: true, reviewEvidence: "source_pass"},
		{name: "historical completed reviews cannot displace current evidence wait", reviewResume: "wait", staged: true, reviewEvidence: "older_pair"},
		{name: "acceptance before latest source review remains missing evidence", reviewResume: "pass", staged: true, reviewEvidence: "pre_source_pass"},
		{name: "latest source wait supersedes old passing review pair", reviewResume: "wait", staged: true, reviewEvidence: "source_wait_after_pair"},
		{name: "rewritten unsatisfiable acceptance resumes retained source without coding", reviewResume: "pass", staged: true, reviewEvidence: "unsatisfiable_acceptance"},
		{name: "latest acceptance wait supersedes old passing review pair", reviewResume: "pass", staged: true, reviewEvidence: "validator_wait_after_pair"},
		{name: "latest acceptance findings supersede old passing review pair", reviewResume: "pass", staged: true, reviewEvidence: "validator_rework_after_pair", writableResume: true},
		{name: "current acceptance findings before source pass still code", reviewResume: "pass", staged: true, reviewEvidence: "validator_rework_before_source", writableResume: true},
		{name: "partial preserved source still codes", reviewResume: "pass", staged: true, sourcePartial: true, writableResume: true},
		{name: "later partial attempt cannot inherit complete source review resume", reviewResume: "pass", staged: true, laterPartial: true, writableResume: true},
		{name: "genuine source review findings still code", reviewResume: "pass", staged: true, sourceRework: true, writableResume: true},
		{name: "failed landing CI after passing reviews still codes", reviewResume: "pass", staged: true, writableResume: true, landingRepair: &tracker.NativeLandingReceipt{CI: &tracker.NativeLandingCIReceipt{State: "failure"}}},
		{name: "failed landing gate after passing reviews still codes", reviewResume: "pass", staged: true, writableResume: true, landingRepair: &tracker.NativeLandingReceipt{GateFailed: true}},
		{name: "protected landing review conversations after passing reviews still code", reviewResume: "pass", staged: true, writableResume: true, landingRepair: &tracker.NativeLandingReceipt{RefusalKind: workspace.LandRefusalProtected, Refusal: workspace.ReviewConversationsRefusalText}},
		{name: "protected landing review conversations retained in history still code", reviewResume: "pass", staged: true, writableResume: true, historyRefusal: true, landingRepair: &tracker.NativeLandingReceipt{RefusalKind: workspace.LandRefusalProtected}},
		{name: "source version race refuses before coding", reviewResume: "pass", staged: true, sourceMismatch: true},
		{name: "non-conflict refusal preserves code session", normal: true, staged: true, refusal: workspace.LandRefusalHeadMoved, resume: true},
		{name: "historical conflict preserves code session", normal: true, staged: true, refusal: workspace.LandRefusalConflict, historical: true, resume: true},
		{name: "latest landing supersedes conflict", normal: true, staged: true, refusal: workspace.LandRefusalConflict, laterRefusal: workspace.LandRefusalBaseMoved, resume: true},
		{name: "unpaused staged repair", staged: true},
		{name: "late unstaged edit", staged: true, normal: true, lateUnstagedEdit: true},
		{name: "host signs staged native code", staged: true, normal: true, signed: true},
		{name: "host signs staged Rework", staged: true, signed: true},
		{name: "host signing unavailable", staged: true, signingFail: true},
		{name: "authority lost after staging", staged: true, authorityLost: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			source := initRunnerSourceRepo(t)
			remote := gitfixture.AddOrigin(t, source, runRunnerGit)
			backend := newReworkWorkspace(t, source, filepath.Join(t.TempDir(), "workspaces"))
			issue := connector.Issue{ID: "native", Identifier: "native#141", State: "Rework"}
			if test.normal {
				issue.State = "In Progress"
			}
			ownedIssue := runworkspace.Issue("default", issue)
			if test.sameMachine && !test.resolvedPause {
				ownedIssue.AttemptWorkspace = workspace.AttemptWorkspace{Organization: "org_example", Project: "default", Attempt: "attempt_11111111111111111111111111111111"}
			}
			info, err := backend.Create(t.Context(), ownedIssue)
			if err != nil {
				t.Fatal(err)
			}
			stageFile := func(dir, name, content string) {
				t.Helper()
				writeLocalProgressFile(t, dir, name, content)
				runRunnerGit(t, dir, "add", name)
			}
			base := strings.TrimSpace(runRunnerGit(t, source, "rev-parse", "HEAD"))
			stageFile(info.Path, "README.md", "feature\n")
			runRunnerGit(t, info.Path, "commit", "-m", "feature")
			if test.resolvedPause {
				for _, path := range []string{"later-one.md", "later-two.md"} {
					stageFile(info.Path, path, path+"\n")
					runRunnerGit(t, info.Path, "commit", "-m", path)
				}
			}
			original := strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD"))
			runRunnerGit(t, source, "branch", "unrelated", original)
			basePath := "README.md"
			if test.staged && !test.lateConflict {
				basePath = "base.md"
			}
			stageFile(source, basePath, "base\n")
			if test.pausedLaterConflict {
				stageFile(source, "later-one.md", "parallel later change\n")
			}
			if test.followOnConflict {
				stageFile(source, "repair.md", "parallel repair\n")
			}
			runRunnerGit(t, source, "commit", "-m", "base")
			runRunnerGit(t, source, "push", "origin", "main")
			ownedIssue.NativeRework = true
			if test.resolvedPause {
				prepared, err := backend.PrepareRework(t.Context(), info, ownedIssue, workspace.MergePrepareOptions{TargetBranch: "main"}, func(ctx context.Context) error { return ctx.Err() })
				if err != nil || prepared.Status != workspace.MergePrepareStatusConflict {
					t.Fatalf("pause original replay: %+v, %v", prepared, err)
				}
				stageFile(info.Path, "README.md", "resolved\n")
				stageFile(source, "target-fix.md", "required target fix\n")
				runRunnerGit(t, source, "commit", "-m", "target validation fix")
				runRunnerGit(t, source, "push", "origin", "main")
				oldGate := exec.CommandContext(t.Context(), "sh", "-c", "test -f target-fix.md && test -f later-one.md && test -f later-two.md")
				oldGate.Dir = info.Path
				if err := oldGate.Run(); err == nil {
					t.Fatal("obsolete paused source unexpectedly passes the final gate")
				}
			}
			target := strings.TrimSpace(runRunnerGit(t, source, "rev-parse", "HEAD"))
			if !test.staged {
				runRunnerGit(t, source, "config", "commit.gpgsign", "true")
				runRunnerGit(t, source, "config", "gpg.program", filepath.Join(t.TempDir(), "unavailable-personal-signer"))
			}
			var signer, signingUnavailable, signerBefore string
			if test.signed || test.signingFail {
				signer = filepath.Join(t.TempDir(), "signing-key")
				if output, err := exec.CommandContext(t.Context(), "ssh-keygen", "-t", "ed25519", "-N", "", "-f", signer).CombinedOutput(); err != nil {
					t.Fatalf("create signing fixture: %v: %s", err, output)
				}
				signerBefore = gitfixture.ReadFile(t, signer)
				allowed := filepath.Join(t.TempDir(), "allowed-signers")
				writeLocalProgressFile(t, filepath.Dir(allowed), filepath.Base(allowed), "test@example.com "+gitfixture.ReadFile(t, signer+".pub"))
				runRunnerGit(t, source, "config", "commit.gpgsign", "true")
				runRunnerGit(t, source, "config", "gpg.format", "ssh")
				runRunnerGit(t, source, "config", "user.signingkey", signer)
				runRunnerGit(t, source, "config", "gpg.ssh.allowedSignersFile", allowed)
				if test.signingFail {
					signingUnavailable = filepath.Join(filepath.Dir(signer), "signing-unavailable")
					program := filepath.Join(filepath.Dir(signer), "signer")
					script := fmt.Sprintf("#!/bin/sh\nif [ -f %q ]; then\n  rm -- %q || exit 2\n  exit 1\nfi\nexec ssh-keygen \"$@\"\n", signingUnavailable, signingUnavailable)
					if err := os.WriteFile(program, []byte(script), 0o700); err != nil {
						t.Fatal(err)
					}
					runRunnerGit(t, source, "config", "gpg.ssh.program", program)
				}
				backend = newReworkWorkspace(t, source, filepath.Dir(info.Path))
				if report := backend.CommitReport(); report.Signing != "ssh" {
					t.Fatalf("signing fixture was not captured at startup: %+v", report)
				}
			}
			configPath := filepath.Join(source, ".git", "config")
			configBefore := gitfixture.ReadFile(t, configPath)
			if test.lateConflict {
				stageFile(info.Path, "repair.md", "preserved staged progress\n")
			}
			agent := &resolvingReworkAgent{preserved: test.resolvedPause, unresolved: test.unresolved, staged: test.staged, signer: signer, t: t}
			if test.signingFail {
				agent.signer = ""
				agent.afterStage = func() {
					writeLocalProgressFile(t, filepath.Dir(signingUnavailable), filepath.Base(signingUnavailable), "")
				}
			}
			execution := &reworkArtifactsExecution{base: base, testExecution: testExecution{recovery: tracker.NativeRecovery{Lease: tracker.NativeLease{PolicyID: "unchanged-policy"}}}}
			var corrections []string
			switch {
			case test.followOnConflict:
				corrections = []string{"README.md", "repair.md"}
			case test.lateConflict:
				corrections = []string{"README.md"}
			case test.lateUnstagedEdit:
				corrections = []string{"repair.md"}
				agent.afterStage = func() {
					writeLocalProgressFile(t, info.Path, "repair.md", "resolved with late edit\n")
				}
			}
			if len(corrections) != 0 {
				agent.correctSource = func(ctx context.Context, req AgentTurnRequest, index int) error {
					if index >= len(corrections) || req.Resume.ThreadID != "native-rework" || req.ReadOnly || req.Workspace != info.Path || execution.finish != "" || execution.head != "" {
						t.Fatalf("source correction lost the held session or published unfinished work: call=%d resume=%+v finish=%s head=%s", index, req.Resume, execution.finish, execution.head)
					}
					path := corrections[index]
					if test.lateConflict {
						if got := strings.TrimSpace(runRunnerGit(t, req.Workspace, "diff", "--name-only", "--diff-filter=U")); got != path {
							t.Fatalf("unfinished replay paths = %q, want %q", got, path)
						}
						writeLocalProgressFile(t, req.Workspace, path, "resolved\n")
					}
					return runAgentGit(ctx, req.Workspace, "add", path)
				}
			}

			var retryBackend workspace.Backend = backend
			var saved tracker.NativeCheckpoint
			if test.checkpointRetry != "" {
				saved = publishReworkCheckpoint(t, backend, info, ownedIssue)
				execution.recovery.Attempts = []tracker.NativeAttempt{
					{Status: "interrupted", NativeRunData: tracker.NativeRunData{AttemptID: "source", Identity: &tracker.NativeExecutionIdentity{Role: RoleRework}}, Checkpoint: &saved},
					{Status: "failed", NativeRunData: tracker.NativeRunData{AttemptID: "workspace_failure"}},
				}
				if test.sameMachine {
					execution.recovery.Lease.MachineID = "host"
					execution.recovery.Attempts[0].MachineID = "host"
					if !test.resolvedPause {
						execution.recovery.Attempts[0].AttemptID = ownedIssue.AttemptWorkspace.Attempt
						stageFile(info.Path, "target-fix.md", "retained work after checkpoint\n")
						runRunnerGit(t, info.Path, "commit", "-m", "retained progress")
						target = strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD"))
					}
				} else {
					clone := filepath.Join(t.TempDir(), "retry-source")
					runRunnerGit(t, source, "clone", "--no-local", remote, clone)
					if test.unreachableRemote {
						runRunnerGit(t, clone, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "unavailable.git"))
					}
					runRunnerGit(t, clone, "config", "user.name", "Test")
					runRunnerGit(t, clone, "config", "user.email", "test@example.com")
					retryBackend, err = workspace.NewBackend(cmp.Or(test.missingBundleBackend, workspace.KindLocalGit), workspace.LocalGitOptions{ProcessSource: emptyProcessSource, Root: t.TempDir(), SourceRoot: clone, AutoBranch: true})
					if err != nil {
						t.Fatal(err)
					}
				}
				issue.State = test.checkpointRetry
			}
			request := RunRequest{Mode: RunModeImplement, Issue: issue, Execution: execution, AttemptWorkspace: ownedIssue.AttemptWorkspace}
			bundleErr := fmt.Errorf("%w: Change bundle unavailable", ErrNativeRecoveryRequired)
			if test.missingBundleBackend != "" {
				execution.recovery.Change = &tracker.NativeChangeReference{ChangeID: "change_current", VersionID: "version_current", HeadSHA: original}
				request.Execution = &reworkReviewExecution{reworkArtifactsExecution: *execution, RecoveredSource: runnertest.RecoveredSource{Err: bundleErr}}
			} else if test.resolvedPause {
				request.Execution = &reworkValidationExecution{execution}
			}
			if test.reviewResume != "" {
				request.WorkAttemptID, request.Generation = 41, 7
				runRunnerGit(t, source, "remote", "set-url", "origin", "https://github.com/example-org/example-project")
				runRunnerGit(t, source, "config", "url."+remote+".insteadOf", "https://github.com/example-org/example-project")
				capture, err := workspace.CaptureChangeSource(t.Context(), info.Path, base, original)
				if err != nil {
					t.Fatal(err)
				}
				descriptor := policy.Descriptor{Gates: policy.Gates{AutomatedReview: gate.AutomatedReviewRequired, Validator: !test.optionalAcceptance}}.WithID()
				version := tracker.ChangeVersion{ID: "version_current", ChangeID: "change_current", Policy: descriptor, ChangeVersionInput: tracker.ChangeVersionInput{BaseSHA: base, HeadSHA: original, Repository: workspace.RepositoryURL(t.Context(), source), PolicyID: descriptor.ID, RunID: "run_source", AttemptID: "attempt_source", Source: &capture.Source, Validation: &gate.CommandResult{Command: "true", HeadSHA: original, TreeSHA: strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD^{tree}"))}}}
				checkpoint := tracker.NativeCheckpoint{Resume: "fresh_checkout", Availability: "available", Storage: "local_only", HeadSHA: original, WorktreeState: "clean", ExternalEffect: "none", EffectState: "none"}
				disposition := &tracker.NativeDisposition{Status: "complete", FinalSummary: "Source complete.\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"}
				execution.recovery = tracker.NativeRecovery{Lease: tracker.NativeLease{PolicyID: descriptor.ID}, Change: &tracker.NativeChangeReference{ChangeID: version.ChangeID, VersionID: version.ID, HeadSHA: version.HeadSHA}, ChangeDetail: &tracker.ChangeDetail{Change: tracker.ChangeRequest{ID: version.ChangeID, CurrentVersion: version.ID}, Versions: []tracker.ChangeVersion{version}, Reviews: []tracker.ChangeReview{{VersionID: version.ID, ImplementationReview: &gate.ValidatorResult{Verdict: gate.ValidatorVerdictWait}}}}, Attempts: []tracker.NativeAttempt{{Status: "succeeded", NativeRunData: tracker.NativeRunData{PolicyID: descriptor.ID, RunID: version.RunID, AttemptID: version.AttemptID, Disposition: disposition, CompletionBody: disposition.FinalSummary}, Checkpoint: &checkpoint}}}
				owner := &reworkReviewExecution{reworkArtifactsExecution: *execution, RecoveredSource: runnertest.RecoveredSource{Source: workspace.ChangeSource{Version: version, Bundle: capture.Bundle}}}
				review := func(source bool, verdict string, versionID string) tracker.ChangeReview {
					result := &gate.ValidatorResult{VersionID: versionID, HeadSHA: original, Verdict: verdict}
					record := tracker.ChangeReview{VersionID: versionID, CreatedAt: time.Unix(200, 0)}
					if source {
						record.ImplementationReview = result
					} else {
						record.Validator = result
					}
					return record
				}
				sourcePass := review(true, gate.ValidatorVerdictPass, version.ID)
				acceptancePass := review(false, gate.ValidatorVerdictPass, version.ID)
				switch test.reviewEvidence {
				case "source_pass":
					owner.recovery.ChangeDetail.Reviews = []tracker.ChangeReview{sourcePass}
				case "complete_pair":
					owner.recovery.ChangeDetail.Reviews = []tracker.ChangeReview{sourcePass, acceptancePass}
				case "older_pair":
					owner.recovery.ChangeDetail.Reviews = []tracker.ChangeReview{review(true, gate.ValidatorVerdictPass, "version_old"), review(false, gate.ValidatorVerdictPass, "version_old"), review(true, gate.ValidatorVerdictWait, version.ID)}
				case "pre_source_pass":
					owner.recovery.ChangeDetail.Reviews = []tracker.ChangeReview{acceptancePass, sourcePass}
				case "source_wait_after_pair":
					owner.recovery.ChangeDetail.Reviews = []tracker.ChangeReview{sourcePass, acceptancePass, review(true, gate.ValidatorVerdictWait, version.ID)}
				case "unsatisfiable_acceptance":
					acceptance := review(false, gate.ValidatorVerdictWait, version.ID)
					acceptance.Validator.NotVerified = []string{"A real third-party client signs in against production"}
					acceptance.Validator.CriteriaEvidence = []gate.CriterionEvidence{{Criterion: acceptance.Validator.NotVerified[0], Kind: gate.EvidenceNotVerified, UnverifiedClass: gate.CriterionUnsatisfiable}}
					owner.recovery.ChangeDetail.Reviews = []tracker.ChangeReview{sourcePass, acceptance}
				case "validator_wait_after_pair":
					owner.recovery.ChangeDetail.Reviews = []tracker.ChangeReview{sourcePass, acceptancePass, review(false, gate.ValidatorVerdictWait, version.ID)}
				case "validator_rework_after_pair":
					owner.recovery.ChangeDetail.Reviews = []tracker.ChangeReview{sourcePass, acceptancePass, review(false, gate.ValidatorVerdictRework, version.ID)}
				case "validator_rework_before_source":
					owner.recovery.ChangeDetail.Reviews = []tracker.ChangeReview{review(false, gate.ValidatorVerdictRework, version.ID), sourcePass}
				}
				if test.independentRepair {
					diagnostic := "source.go:4:2: independent failure"
					command := gate.CommandResult{Command: "check-source", HeadSHA: original, ExitCode: 1, Output: diagnostic, FinishedAt: time.Unix(200, 0), BaseReproduction: &failureattribution.Observation{Command: "check-source", HeadSHA: base, ExitCode: 1, Output: diagnostic, Complete: true}}
					failed := &gate.ValidatorResult{Verdict: "rework", BaseSHA: base, HeadSHA: original, Findings: []gate.Finding{{Severity: "p1", Body: diagnostic, CheckCommand: command.Command, CheckDiagnostic: diagnostic}}, Commands: []gate.CommandResult{command}}
					gate.NormalizeAttribution(failed)
					owner.recovery.ChangeDetail.Reviews = append(owner.recovery.ChangeDetail.Reviews, tracker.ChangeReview{VersionID: version.ID, Decision: "changes_requested", Validator: failed, RepairDependencies: []tracker.NativeWorkItemID{"wi_repair"}})
					owner.recovery.Issue.DependencyReady = true
					owner.recovery.Issue.Blockers = []tracker.NativeDependency{{ID: "wi_repair", State: "Done", Terminal: true}}
					owner.repairTree = strings.TrimSpace(runRunnerGit(t, info.Path, "merge-tree", "--write-tree", original, target))
				}
				if test.humanChanges {
					owner.recovery.ChangeDetail.Summary.NativeReview = "changes_requested"
					owner.recovery.ChangeDetail.Reviews = append(owner.recovery.ChangeDetail.Reviews, tracker.ChangeReview{VersionID: version.ID, Decision: "changes_requested", Body: "Revise the current source to address the requested behavior.", Actor: tracker.Actor{Kind: "human", PrincipalID: "person_example"}})
				}
				if test.writableResume && !test.humanChanges && (test.reviewEvidence == "complete_pair" || test.optionalAcceptance) {
					owner.recovery.Discussion = []tracker.NativeComment{{WorkItemID: tracker.NativeWorkItemID(issue.ID), Body: "The current source has completed its reviews; implement the requested follow-up change.", Actor: tracker.Actor{Kind: "human", PrincipalID: "person_example"}, CreatedAt: time.Unix(100, 0)}}
				}
				if test.summaryFailure {
					attempt := owner.recovery.Attempts[0]
					attempt.AttemptID, attempt.RunID, attempt.Status = "attempt_review", "run_review", "interrupted"
					attempt.Finalization = &tracker.NativeFinalization{Changed: true, ChangeID: version.ChangeID, VersionID: version.ID, HeadSHA: original}
					owner.recovery.Attempts = append(owner.recovery.Attempts, attempt)
					if test.laterFinalizationSuccess {
						attempt.AttemptID, attempt.RunID, attempt.Status = "attempt_success", "run_success", "succeeded"
						finalization := *attempt.Finalization
						finalization.Reviewed = true
						attempt.Finalization = &finalization
						owner.recovery.Attempts = append(owner.recovery.Attempts, attempt)
					}
				}
				if test.producerFailure {
					owner.recordError = errors.New("required review recording unavailable")
				}
				if test.sourcePartial {
					owner.recovery.Attempts[0].Disposition.Status = "in_progress"
					owner.recovery.Attempts[0].CompletionBody = strings.ReplaceAll(disposition.FinalSummary, "status: complete", "status: in_progress")
				}
				if test.sourceRework {
					owner.recovery.ChangeDetail.Reviews[0].ImplementationReview.Verdict = gate.ValidatorVerdictRework
				}
				if test.landingRepair != nil {
					owner.recovery.ChangeDetail.Reviews = []tracker.ChangeReview{{VersionID: version.ID, ImplementationReview: &gate.ValidatorResult{VersionID: version.ID, HeadSHA: original, Verdict: gate.ValidatorVerdictPass}}, {VersionID: version.ID, Validator: &gate.ValidatorResult{VersionID: version.ID, HeadSHA: original, Verdict: gate.ValidatorVerdictPass}}}
					owner.recovery.ChangeDetail.Summary.Status = "reviewed"
					landing := *test.landingRepair
					landing.ChangeID, landing.VersionID, landing.HeadSHA = version.ChangeID, version.ID, original
					if landing.CI != nil {
						ci := *landing.CI
						ci.HeadSHA = original
						landing.CI = &ci
					}
					owner.recovery.Attempts = append(owner.recovery.Attempts, tracker.NativeAttempt{Status: "succeeded", NativeRunData: tracker.NativeRunData{AttemptID: "attempt_landing", RunID: "run_landing", PolicyID: descriptor.ID, Runtime: &tracker.NativeRuntimeObservation{Landing: &landing}}, Checkpoint: &checkpoint})
					if test.historyRefusal {
						owner.recovery.Discussion = []tracker.NativeComment{{Body: "Fix the unresolved review finding before landing again.", Actor: tracker.Actor{Kind: "human", PrincipalID: "operator"}, CreatedAt: time.Unix(300, 0)}}
						owner.recovery.History = []tracker.CollaborationEvent{{Type: "workflow.transitioned", Data: tracker.CollaborationData{FromState: "Merging", ToState: "Rework", ReasonDetail: workspace.ReviewConversationsRefusalText}}}
					}
				}
				if test.laterPartial {
					later := owner.recovery.Attempts[0]
					later.AttemptID = "attempt_partial"
					later.RunID = "run_partial"
					later.Disposition = &tracker.NativeDisposition{Status: "in_progress"}
					later.CompletionBody = "```detent-status\nschema: 1\nstatus: in_progress\nblockers: []\nhuman_action: null\n```"
					owner.recovery.Attempts = append(owner.recovery.Attempts, later)
				}
				if test.sourceMismatch {
					owner.Source.Version.ID = "version_newer"
				}

				freshSource := filepath.Join(t.TempDir(), "source")
				runRunnerGit(t, source, "clone", remote, freshSource)
				runRunnerGit(t, freshSource, "remote", "set-url", "origin", "https://github.com/example-org/example-project")
				runRunnerGit(t, freshSource, "config", "url."+remote+".insteadOf", "https://github.com/example-org/example-project")
				runRunnerGit(t, freshSource, "config", "user.name", "Test User")
				runRunnerGit(t, freshSource, "config", "user.email", "test@example.com")
				runRunnerGit(t, freshSource, "config", "commit.gpgsign", "false")
				backend = newReworkWorkspace(t, freshSource, filepath.Join(t.TempDir(), "fresh-workspaces"))
				switch test.feedback {
				case "change":
					owner.recovery.ChangeDetail.Discussion = []tracker.ChangeDiscussion{{ID: "feedback_current", VersionID: version.ID, Body: "The host evidence is available; independently review it without changing source.", Actor: tracker.Actor{Kind: "human", PrincipalID: "operator"}, CreatedAt: time.Unix(300, 0)}}
				case "issue":
					owner.recovery.Discussion = []tracker.NativeComment{{ID: "feedback_issue", Body: "The source has an actual defect; inspect it before acceptance.", Actor: tracker.Actor{Kind: "human", PrincipalID: "operator"}, CreatedAt: time.Unix(300, 0)}}
				}
				agent.reviewVerdict = test.reviewResume
				sessions := newNativeSessionOwner(runnerTestPolicy()).client("attempt_current")
				cfg := config.Config{Tracker: config.Tracker{Kind: config.TrackerHubNative}, Gate: gate.Config{Run: "true", AutomatedReview: gate.AutomatedReviewRequired, Validator: gate.ValidatorConfig{Enabled: true}}, Agents: config.Agents{Backends: []config.AgentBackend{{ID: "codex", Kind: "codex", Protocol: "app-server", Command: "codex app-server"}}, Routes: []config.AgentRoute{{Name: "implementation", Role: RoleCode, Backend: "codex", Model: "review-model"}, {Name: "rework", Role: RoleRework, Backend: "codex", Model: "review-model"}, {Name: "acceptance", Role: RoleValidator, Backend: "codex", Model: "validator-model"}}}}
				cfg.Gate.Validator.Enabled = !test.optionalAcceptance
				r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: cfg, Prompt: "Complete the source"}, Workspace: backend, AgentBackend: agent, Store: sessions})
				if err != nil {
					t.Fatal(err)
				}
				request.Execution = owner
				request.Issue.Description = "## Acceptance criteria\n- Preserve current source"
				contract, contractErr := cfg.PolicyIssueContract()
				if contractErr != nil {
					t.Fatal(contractErr)
				}
				criteriaRev, revErr := progresscheck.CriteriaRevision(contract.AcceptanceCriteria(request.Issue.Description))
				if revErr != nil {
					t.Fatal(revErr)
				}
				owner.latestVerdict = &progresscheck.RoundVerdict{
					RoundInput: progresscheck.RoundInput{CriteriaRevision: criteriaRev, HeadSHA: original},
					AttemptID:  "attempt_source",
				}
				if test.landingRepair != nil || test.feedback != "" {
					agent.afterStage = func() {
						owner.repairTree = strings.TrimSpace(runRunnerGit(t, agent.request.Workspace, "write-tree"))
					}
				}
				result, err := r.Run(t.Context(), request)
				if test.writableResume {
					if agent.calls == 0 {
						t.Fatalf("partial or genuine rework skipped coding: %v", err)
					}
					if test.landingRepair != nil || test.feedback != "" {
						gateExpected := test.reviewResume == "pass"
						if err != nil || result.NativeChange == nil || result.NativeChange.ReusedDispositionAttemptID != "" || owner.head == "" || owner.head == original || owner.diffHead != owner.head ||
							gateExpected && (owner.validation == nil || owner.validation.HeadSHA != owner.head) ||
							!gateExpected && owner.validation != nil {
							t.Fatalf("amended work lost finalized source: head=%s original=%s validation=%+v result=%+v error=%v", owner.head, original, owner.validation, result, err)
						}
						if test.feedback != "" {
							if test.reviewResume == "pass" {
								if len(owner.reviews) == 0 || owner.reviews[0].HeadSHA != owner.head {
									t.Fatalf("amended feedback work did not record immutable review on new head %s: reviews=%+v", owner.head, owner.reviews)
								}
							} else {
								recorded := append(append([]gate.ValidatorResult(nil), owner.reviews...), owner.acceptance...)
								if len(recorded) == 0 || recorded[0].HeadSHA != owner.head || recorded[0].Verdict != test.reviewResume {
									t.Fatalf("amended feedback work did not record immutable %q review on new head %s: reviews=%+v acceptance=%+v", test.reviewResume, owner.head, owner.reviews, owner.acceptance)
								}
							}
						}
						if test.landingRepair != nil {
							repaired := false
							for _, file := range owner.files {
								repaired = repaired || file.Path == "repair.md"
							}
							if !repaired {
								t.Fatalf("finalized diff omitted repair: %+v", owner.files)
							}
						}
					}
					return
				}
				if test.sourceMismatch {
					if agent.calls != 0 || !errors.Is(err, ErrNativeRecoveryRequired) || len(owner.reviews) != 0 {
						t.Fatalf("version race did not refuse without coding: writable=%d error=%v", agent.calls, err)
					}
					return
				}
				if test.producerFailure {
					if agent.calls != 0 || err == nil || result.NativeChange == nil || result.NativeChange.VersionID != version.ID || result.NativeChange.ImplementationReviewError == "" || owner.finish != "interrupted" || len(owner.reviews) != 0 {
						t.Fatalf("review producer failure lost source or started coding: writable=%d error=%v change=%+v finish=%s", agent.calls, err, result.NativeChange, owner.finish)
					}
					return
				}
				if agent.calls != 0 || result.TurnStarted {
					t.Fatalf("complete retained source invoked coding: writable=%d review=%d error=%v", agent.calls, agent.reviewCalls, err)
				}
				if err != nil {
					t.Fatal(err)
				}
				if agent.reviewCalls == 0 {
					t.Fatal("source review never ran")
				}
				if test.independentRepair {
					if owner.head == original || owner.head == "" || owner.validation == nil || owner.validation.HeadSHA != owner.head || owner.validation.ExitCode != 0 || owner.diffHead != owner.head || result.NativeChange == nil || result.NativeChange.VersionID == version.ID || len(owner.reviews) != 1 || owner.reviews[0].HeadSHA != owner.head || owner.reviews[0].Verdict != "pass" {
						t.Fatalf("repair resume lost rebased gate or review: head=%s validation=%+v reviews=%+v result=%+v", owner.head, owner.validation, owner.reviews, result)
					}
					runRunnerGit(t, agent.request.Workspace, "merge-base", "--is-ancestor", target, owner.head)
					if owner.recovery.ChangeDetail.Reviews[0].ImplementationReview.HeadSHA != original {
						t.Fatal("new base rewrote historical review receipt")
					}
					return
				}
				if owner.head != original || owner.body != disposition.FinalSummary || result.NativeChange == nil || result.NativeChange.ReusedDispositionAttemptID != "attempt_source" {
					t.Fatalf("review recovery altered immutable source or provenance: head=%s body=%q reviews=%+v acceptance=%+v", owner.head, owner.body, owner.reviews, owner.acceptance)
				}
				if test.reviewResume == "pass" {
					if len(owner.reviews) != 1 || owner.reviews[0].Verdict != test.reviewResume {
						t.Fatalf("passing review recovery missing review: reviews=%+v", owner.reviews)
					}
					if owner.activitySession <= 0 || owner.reviews[0].SessionID == owner.activitySession {
						t.Fatalf("execution and source review did not use distinct recorded sessions: activity=%d review=%d", owner.activitySession, owner.reviews[0].SessionID)
					}
				} else {
					recorded := append(append([]gate.ValidatorResult(nil), owner.reviews...), owner.acceptance...)
					if len(recorded) == 0 || recorded[0].Verdict != test.reviewResume {
						t.Fatalf("nonpassing review recovery did not record %q verdict: reviews=%+v acceptance=%+v", test.reviewResume, owner.reviews, owner.acceptance)
					}
					if owner.activitySession <= 0 || recorded[0].SessionID == owner.activitySession {
						t.Fatalf("execution and review did not use distinct recorded sessions: activity=%d review=%d", owner.activitySession, recorded[0].SessionID)
					}
				}
				if test.resumeTwice {
					firstSession := owner.activitySession
					prevTotal := len(owner.reviews) + len(owner.acceptance)
					result, err := r.Run(t.Context(), request)
					if err != nil || agent.calls != 0 || result.TurnStarted || owner.activitySession == firstSession || owner.head != original || len(owner.reviews)+len(owner.acceptance) <= prevTotal {
						t.Fatalf("second explicit wait invoked coding or reused session: %+v, %v", result, err)
					}
				}
				if test.optionalAcceptance && len(owner.acceptance) != 0 {
					t.Fatal("optional acceptance unexpectedly ran a validator")
				}
				if test.reviewResume == "pass" && !test.optionalAcceptance && (len(owner.acceptance) != 1 || owner.reviews[0].SessionID == owner.acceptance[0].SessionID || owner.acceptance[0].SessionID == owner.activitySession) {
					t.Fatal("source and acceptance did not use separate sessions")
				}
				return
			}

			prepareConflict := (test.refusal == workspace.LandRefusalConflict || test.baseRefresh) && !test.historical && test.laterRefusal == ""
			if test.refusal != "" {
				local, err := backend.RecoveryState(t.Context(), info, runworkspace.Issue("default", issue))
				if err != nil {
					t.Fatal(err)
				}
				checkpoint := executionCheckpoint(&local)
				change := &tracker.NativeChangeReference{ChangeID: "change_1", VersionID: "version_1", HeadSHA: original}
				execution.recovery.Change = change
				execution.recovery.Lease.MachineID = "host"
				landing := &tracker.NativeLandingReceipt{ChangeID: change.ChangeID, VersionID: change.VersionID, HeadSHA: original, RefusalKind: test.refusal}
				if test.baseRefresh {
					landing.BaseSHA = target
				}
				if test.historical {
					landing.VersionID = "previous_version"
				}
				execution.recovery.Attempts = []tracker.NativeAttempt{{Status: "succeeded", NativeRunData: tracker.NativeRunData{MachineID: "host", PolicyID: "unchanged-policy", Runtime: &tracker.NativeRuntimeObservation{Landing: landing}}, Checkpoint: &checkpoint}}
				if test.laterRefusal != "" {
					later := *landing
					later.RefusalKind = test.laterRefusal
					execution.recovery.Attempts = append(execution.recovery.Attempts, tracker.NativeAttempt{Status: "succeeded", NativeRunData: tracker.NativeRunData{MachineID: "host", PolicyID: "unchanged-policy", Runtime: &tracker.NativeRuntimeObservation{Landing: &later}}, Checkpoint: &checkpoint})
				}
				if test.resume {
					checkpoint.Resume = "resume_session"
					execution.recovery.Attempts = append(execution.recovery.Attempts, tracker.NativeAttempt{Status: "succeeded", NativeRunData: tracker.NativeRunData{MachineID: "host", PolicyID: "unchanged-policy", Identity: &tracker.NativeExecutionIdentity{Role: RoleCode, Backend: "codex", Model: "provider_default"}, Runtime: &tracker.NativeRuntimeObservation{LocalAttemptID: 1}}, Checkpoint: &checkpoint})
					request.RetryMode = RetryModeResume
					request.ResumeState = store.AgentResumeState{ProviderThreadID: "source-thread", ProviderSessionID: "source-session"}
				}
				agent.beforeStage = func() {
					wantBase := base
					if prepareConflict {
						wantBase = target
					}
					if got := strings.TrimSpace(runRunnerGit(t, info.Path, "merge-base", "HEAD", target)); got != wantBase {
						t.Fatalf("agent starts on wrong base: merge-base=%s want=%s", got, wantBase)
					}
					wantResume := test.resume && !prepareConflict
					if resumed := !agentResumeEmpty(agent.request.Resume); resumed != wantResume {
						t.Fatalf("provider resumed=%v, want %v", resumed, wantResume)
					}
					wantCheckpoint := "fresh_checkout"
					if wantResume {
						wantCheckpoint = "resume_session"
					}
					if execution.checkpoint == nil || execution.checkpoint.Resume != wantCheckpoint {
						t.Fatalf("prepared checkpoint=%+v, want %s", execution.checkpoint, wantCheckpoint)
					}
				}
			}
			var priorCheckpoint *tracker.NativeCheckpoint
			if test.authorityLost {
				agent.afterStage = func() {
					priorCheckpoint = execution.checkpoint
					execution.denyAuthority = true
				}
			}
			cfg := config.Config{Tracker: config.Tracker{Kind: config.TrackerHubNative}}
			if test.unresolved || test.pausedLaterConflict {
				cfg.Agent.MaxTurns = 1
			}
			freshRetry := test.checkpointRetry != "" && test.checkpointRetry != "Rework"
			if freshRetry && test.missingBundleBackend == "" {
				cfg.Gate.Run = "test -f target-fix.md"
				agent.beforeStage = func() {
					if got := strings.TrimSpace(runRunnerGit(t, remote, "rev-parse", saved.Ref)); got != saved.CommitSHA {
						t.Errorf("published checkpoint at provider entry = %s, want %s", got, saved.CommitSHA)
					}
					dir := strings.TrimSpace(runRunnerGit(t, agent.request.Workspace, "rev-parse", "--absolute-git-dir"))
					for _, marker := range []string{"rebase-merge", "rebase-apply", "MERGE_HEAD"} {
						if _, err := os.Stat(filepath.Join(dir, marker)); !errors.Is(err, os.ErrNotExist) {
							t.Errorf("provider started with %s: stat error %v", marker, err)
						}
					}
				}
			} else if test.resolvedPause {
				cfg.Gate.Run = "test -f target-fix.md && test -f later-one.md && test -f later-two.md"
				if test.failedFinalGate {
					cfg.Gate.Run += " && echo actual-final-gate-failure && exit 1"
				}
			}
			r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: cfg, Prompt: "Resolve the source"}, Workspace: retryBackend, AgentBackend: agent})
			if err != nil {
				t.Fatal(err)
			}
			if ownedIssue.AttemptWorkspace.Key() != "" {
				r.store = newNativeSessionOwner(request.Policy).client(ownedIssue.AttemptWorkspace.Attempt)
			}
			if test.resume {
				r.store = &fakeSessionStore{sessionID: 2, resumeState: store.AgentResumeState{DetentSessionID: 1, ProviderThreadID: "source-thread", ProviderSessionID: "source-session", RequestedModel: "provider_default", AgentBackendID: "codex", AgentBackendKind: "codex", AgentRole: RoleCode}}
			}
			_, err = r.Run(t.Context(), request)
			if test.missingBundleBackend != "" {
				var gitErr *workspace.CommandError
				if test.unreachableRemote && !errors.As(err, &gitErr) {
					t.Errorf("lost checkpoint fetch error: %v", err)
				}
				if !errors.Is(err, bundleErr) || !errors.Is(err, ErrNativeRecoveryRequired) || agent.calls != 0 {
					t.Fatalf("unavailable Change at %s: err=%v, provider calls=%d at %q (repository HEAD %s)", original, err, agent.calls, agent.beforeHead, target)
				}
				return
			}
			if freshRetry {
				if err != nil || agent.beforeHead != target {
					t.Fatalf("provider started at %q, want current source %s: %v", agent.beforeHead, target, err)
				}
				if execution.checkpoint == nil || execution.checkpoint.HeadSHA == "" || execution.checkpoint.HeadSHA == saved.CommitSHA {
					t.Fatalf("retry did not record a new checkpoint: %+v", execution.checkpoint)
				}
				if got := strings.TrimSpace(runRunnerGit(t, remote, "rev-parse", saved.Ref)); got != saved.CommitSHA {
					t.Fatalf("retired checkpoint ref changed: got %s, want %s", got, saved.CommitSHA)
				}
				runRunnerGit(t, agent.request.Workspace, "merge-base", "--is-ancestor", target, execution.checkpoint.HeadSHA)
				return
			}
			if test.checkpointRetry != "" {
				info.Path = agent.request.Workspace
			}
			if test.resolvedPause {
				if test.pausedLaterConflict {
					if err != nil || execution.finish != "succeeded" || execution.head != "" || execution.validation != nil || execution.checkpoint == nil || execution.checkpoint.WorktreeState != "dirty" {
						t.Fatalf("later conflict lost recoverable source or published it: %v, %+v", err, execution)
					}
					if got := strings.TrimSpace(runRunnerGit(t, info.Path, "diff", "--name-only", "--diff-filter=U")); got != "later-one.md" {
						t.Fatalf("replay did not advance to the later conflict: %q", got)
					}
					todo := strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "--git-path", "rebase-merge/git-rebase-todo"))
					remaining, readErr := os.ReadFile(todo)
					if readErr != nil || !strings.Contains(string(remaining), "later-two.md") {
						t.Fatalf("last replay pick lost: %q, %v", remaining, readErr)
					}
					if got := runRunnerGit(t, info.Path, "show", "HEAD:README.md"); got != "resolved\n" {
						t.Fatalf("earlier resolution lost: %q", got)
					}
					return
				}
				if execution.validation == nil {
					t.Fatalf("resolved paused replay never reached the final gate: %v, checkpoint=%+v", err, execution.checkpoint)
				}
				head := strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD"))
				tree := strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD^{tree}"))
				if execution.validation.HeadSHA != head || execution.validation.TreeSHA != tree {
					t.Fatalf("gate did not validate final source: %+v", execution.validation)
				}
				runRunnerGit(t, info.Path, "merge-base", "--is-ancestor", target, head)
				for _, path := range []string{"later-one.md", "later-two.md"} {
					if got := runRunnerGit(t, info.Path, "show", "HEAD:"+path); got != path+"\n" {
						t.Fatalf("remaining pick lost: %s = %q", path, got)
					}
				}
				if test.failedFinalGate {
					var failure *workspace.ValidationError
					if !errors.As(err, &failure) || failure.Stage != workspace.ValidationStageSourceFinalization || !strings.Contains(failure.Output, "actual-final-gate-failure") || execution.head != "" || execution.finish != "failed" || execution.validation.ExitCode != 1 {
						t.Fatalf("genuine gate failure was suppressed: %v, %+v", err, execution)
					}
					return
				}
				if err != nil || execution.validation.ExitCode != 0 || execution.head != head || execution.diffHead != head || execution.finish != "succeeded" {
					t.Fatalf("finalized source publication failed: %v, %+v", err, execution)
				}
				return
			}
			if test.signingFail || test.authorityLost {
				want := ErrWorkspacePreparation
				if test.authorityLost {
					want = ErrExecutionAuthorityUnavailable
				}
				if !errors.Is(err, want) || errors.Is(err, workspace.ErrMergeResolutionInvalid) || execution.finish != "failed" || execution.head != "" {
					t.Fatalf("failed finalization lost identity or captured work: %v, %#v", err, execution)
				}
				if head := strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD")); head != agent.beforeHead {
					t.Fatal("failed finalization advanced HEAD")
				}
				if staged := strings.TrimSpace(runRunnerGit(t, info.Path, "diff", "--cached", "--name-only")); staged != "repair.md" {
					t.Fatalf("failed finalization lost staged repair: %s", staged)
				}
				if test.signingFail && (execution.checkpoint == nil || execution.checkpoint.WorktreeState != "dirty") {
					t.Fatalf("signing failure omitted dirty checkpoint: %+v", execution.checkpoint)
				}
				if test.authorityLost && (execution.checkpoint != priorCheckpoint || execution.authorityChecks < 2) {
					t.Fatal("lost authority wrote checkpoint")
				}
				return
			}
			if test.unresolved {
				if !errors.Is(err, workspace.ErrMergeResolutionInvalid) || !errors.Is(err, ErrNativeRecoveryRequired) || errors.Is(err, ErrWorkspacePreparation) || execution.finish != "interrupted" || execution.head != "" {
					t.Fatalf("source conflict published evidence or became infrastructure: %v, %#v", err, execution)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(corrections) != 0 {
				if want := 1 + len(corrections); agent.calls != want {
					t.Fatalf("implementation used %d turns, want %d in the same run", agent.calls, want)
				}
				if status := runRunnerGit(t, info.Path, "status", "--porcelain"); status != "" {
					t.Fatalf("finalized source is dirty: %s", status)
				}
			}
			if test.lateUnstagedEdit && runRunnerGit(t, info.Path, "show", "HEAD:repair.md") != "resolved with late edit\n" {
				t.Fatal("finalized source lost the late edit")
			}
			head := strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD"))
			if prepareConflict {
				if got := strings.TrimSpace(runRunnerGit(t, info.Path, "merge-base", info.Branch, target)); got != target {
					t.Fatalf("finalized branch retains stale ancestry: merge-base=%s target=%s", got, target)
				}
			}
			if head == original || execution.head != head || execution.diffHead != head || execution.checkpoint == nil || execution.checkpoint.HeadSHA != head || execution.finish != "succeeded" {
				t.Fatalf("immutable evidence missed final head %s: %#v", head, execution)
			}
			path := "README.md"
			count := 1
			if test.staged {
				path, count = "repair.md", 2
			}
			found := false
			for _, file := range execution.files {
				found = found || file.Path == path && strings.Contains(file.Patch, "+resolved")
			}
			if len(execution.files) != count || !found {
				t.Fatalf("final diff authority = %#v", execution.files)
			}
			if execution.recovery.Lease.PolicyID != "unchanged-policy" {
				t.Fatal("rework changed policy identity")
			}
			if test.signed {
				runRunnerGit(t, info.Path, "verify-commit", head)
				if gitfixture.ReadFile(t, signer) != signerBefore {
					t.Fatal("host finalization changed signer material")
				}
			}
			if got := strings.TrimSpace(runRunnerGit(t, source, "rev-parse", "unrelated")); got != original {
				t.Fatal("finalization moved unrelated ref")
			}
			if gitfixture.ReadFile(t, configPath) != configBefore {
				t.Fatal("finalization changed host signing configuration")
			}
			if !test.normal && !strings.Contains(agent.request.Prompt, "The target base has been fetched into this worktree") {
				t.Fatal("worker did not receive rework preparation prompt")
			}
		})
	}
}

type phaseReworkExecution struct {
	phaseCompletionExecution
	recordedReceipts []tracker.NativePhaseReceipt
	validations      []gate.CommandResult
}

func (e *phaseReworkExecution) RecordPhaseReceipt(ctx context.Context, phase, branch, head, tree, input string) error {
	e.recordedReceipts = append(e.recordedReceipts, tracker.NativePhaseReceipt{
		Phase:   phase,
		Branch:  branch,
		HeadSHA: head,
		TreeSHA: tree,
	})
	return e.phaseCompletionExecution.RecordPhaseReceipt(ctx, phase, branch, head, tree, input)
}

func (e *phaseReworkExecution) RecordSourceValidation(_ context.Context, result gate.CommandResult) error {
	e.validations = append(e.validations, result)
	return nil
}

func (e *phaseReworkExecution) PrepareFinish(context.Context, string, string, *tracker.NativeTerminalFailure) error {
	return nil
}

func (e *phaseReworkExecution) LatestRoundVerdict(context.Context) (*progresscheck.RoundVerdict, error) {
	return nil, nil
}

func (e *phaseReworkExecution) RecordRoundVerdict(context.Context, progresscheck.RoundInput) error {
	return nil
}

type completingReworkAgent struct {
	*resolvingReworkAgent
	complete string
	failErr  error
	onFail   func(AgentTurnRequest)
}

func (a *completingReworkAgent) RunTurn(ctx context.Context, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	if a.failErr != nil {
		err := a.failErr
		a.failErr = nil
		a.calls++
		a.request = req
		if a.onFail != nil {
			a.onFail(req)
		}
		return AgentTurnResult{}, err
	}
	res, err := a.resolvingReworkAgent.RunTurn(ctx, req, update)
	if err != nil {
		return res, err
	}
	if err := update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: a.complete}); err != nil {
		return res, err
	}
	return res, nil
}

func TestCurrentBaseReworkCheckpointAndPhaseRecovery(t *testing.T) {
	t.Parallel()
	t.Run("checkpoint_resume_selection", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			advanceBase bool
			intent      string
			wantRebased bool
		}{
			{
				name:   "checkpoint on current base is restored unchanged",
				intent: "landing_gate_base",
			},
			{
				name:        "recorded loop: base-attributed landing gate refusal rebases checkpoint onto current base",
				advanceBase: true,
				intent:      "landing_gate_base",
				wantRebased: true,
			},
			{
				name:        "typed base_moved outcome rebases checkpoint onto current base",
				advanceBase: true,
				intent:      "base_moved",
				wantRebased: true,
			},
			{
				name:        "stale base without current-base intent preserves existing checkpoint head",
				advanceBase: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				source := initRunnerSourceRepo(t)
				remote := gitfixture.AddOrigin(t, source, runRunnerGit)
				backend := newReworkWorkspace(t, source, filepath.Join(t.TempDir(), "workspaces"))
				issue := connector.Issue{ID: "wi_loop", Identifier: "example#2217", State: "Rework"}
				ownedIssue := runworkspace.Issue("default", issue)
				info, err := backend.Create(t.Context(), ownedIssue)
				if err != nil {
					t.Fatal(err)
				}
				oldBase := strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD"))
				writeLocalProgressFile(t, info.Path, "checkpoint-work.txt", "preserved work\n")
				runRunnerGit(t, info.Path, "add", "checkpoint-work.txt")
				runRunnerGit(t, info.Path, "commit", "-m", "checkpoint work")
				checkpointHead := strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD"))
				checkpoint := publishReworkCheckpoint(t, backend, info, ownedIssue)

				currentBase := oldBase
				if tc.advanceBase {
					writeLocalProgressFile(t, source, "gate-script.sh", "echo updated-gate\n")
					runRunnerGit(t, source, "add", "gate-script.sh")
					runRunnerGit(t, source, "commit", "-m", "update gate script on target branch")
					runRunnerGit(t, source, "push", "origin", "main")
					currentBase = strings.TrimSpace(runRunnerGit(t, remote, "rev-parse", "refs/heads/main"))
				}

				priorAttempt := tracker.NativeAttempt{
					Status: "succeeded",
					NativeRunData: tracker.NativeRunData{
						AttemptID: "attempt_prior",
						MachineID: "machine",
						Identity:  &tracker.NativeExecutionIdentity{Role: RoleRework},
					},
					Checkpoint: &checkpoint,
				}
				switch tc.intent {
				case "landing_gate_base":
					priorAttempt.Runtime = &tracker.NativeRuntimeObservation{
						Landing: &tracker.NativeLandingReceipt{
							GateFailed: true,
							Gate: &gate.CommandResult{
								Command:     "make check-landing",
								HeadSHA:     checkpointHead,
								ExitCode:    1,
								Attribution: failureattribution.Independent,
							},
						},
					}
				case "base_moved":
					priorAttempt.Runtime = &tracker.NativeRuntimeObservation{
						Landing: &tracker.NativeLandingReceipt{
							RefusalKind: workspace.LandRefusalBaseMoved,
							BaseSHA:     currentBase,
						},
					}
				}

				execution := &reworkArtifactsExecution{
					base: oldBase,
					testExecution: testExecution{
						recovery: tracker.NativeRecovery{
							Lease:    tracker.NativeLease{ID: "lease_rework", MachineID: "machine", FencingToken: 2},
							Attempts: []tracker.NativeAttempt{priorAttempt},
						},
					},
				}

				var observedHead, observedBase string
				agent := &resolvingReworkAgent{staged: true, t: t}
				agent.beforeStage = func() {
					observedHead = strings.TrimSpace(runRunnerGit(t, agent.request.Workspace, "rev-parse", "HEAD"))
					observedBase = strings.TrimSpace(runRunnerGit(t, agent.request.Workspace, "merge-base", "HEAD", currentBase))
					if got := gitfixture.ReadFile(t, filepath.Join(agent.request.Workspace, "checkpoint-work.txt")); got != "preserved work\n" {
						t.Fatalf("checkpoint work lost: %q", got)
					}
					if tc.wantRebased {
						if got := gitfixture.ReadFile(t, filepath.Join(agent.request.Workspace, "gate-script.sh")); got != "echo updated-gate\n" {
							t.Fatalf("current base update missing: %q", got)
						}
					}
				}

				r, err := NewRunner(Dependencies{
					ProcessSource: emptyProcessSource,
					Workflow:      config.Workflow{Config: config.Config{Tracker: config.Tracker{Kind: config.TrackerHubNative}}, Prompt: "Apply rework"},
					Workspace:     backend,
					AgentBackend:  agent,
				})
				if err != nil {
					t.Fatal(err)
				}
				result, err := r.Run(t.Context(), RunRequest{Mode: RunModeImplement, Issue: issue, Execution: execution})
				if err != nil || result.FinalState != FinalStateCompleted || agent.calls != 1 {
					t.Fatalf("Run() result=%+v err=%v calls=%d", result, err, agent.calls)
				}
				if tc.wantRebased {
					if observedHead == checkpointHead {
						t.Fatalf("attempt stayed on stale checkpoint head %s instead of rebasing onto %s", checkpointHead, currentBase)
					}
					if observedBase != currentBase {
						t.Fatalf("selected base = %s, want current base %s", observedBase, currentBase)
					}
				} else {
					if observedHead != checkpointHead {
						t.Fatalf("observed head = %s, want preserved checkpoint head %s", observedHead, checkpointHead)
					}
					if observedBase != oldBase {
						t.Fatalf("selected base = %s, want %s", observedBase, oldBase)
					}
				}
			})
		}
	})

	t.Run("phase_receipt_retained_lease_and_replacement_runner", func(t *testing.T) {
		t.Parallel()
		complete := "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
		for _, tc := range []struct {
			name                                     string
			retainedLease                            bool
			currentBaseWork                          bool
			interruptAfterRebase                     bool
			retainedLostLocal                        bool
			retainedMismatchedRefs                   bool
			retainedPatchIDMismatch                  bool
			divergentPublishedChange                 bool
			targetPatchIDMismatch                    bool
			mergeOnlyFile                            bool
			dirtyPendingEdit                         bool
			dirtyConflict                            bool
			dirtyFileReplacedByDir                   bool
			dirtyConflictedSymlink                   bool
			dirtyTrackedDirReplacedBySymlink         bool
			untrackedTargetCollision                 bool
			untrackedTargetSymlink                   bool
			untrackedTargetPathspec                  bool
			untrackedTargetEmbeddedRepo              bool
			untrackedTargetEncoded                   bool
			dirtyBinaryConflict                      bool
			advanceAfterPausedRebase                 bool
			advanceAfterPausedUnstaged               bool
			advanceAfterPausedUnstagedMatchHead      bool
			advanceAfterPausedDeleted                bool
			advanceAfterPausedCleanRebase            bool
			advanceAfterPausedUntrackedAtDeletedPath bool
			advanceAfterUnmergedStagedAdd            bool
			interruptAfterResolvedRebase             bool
			resolveKeepingTargetWithCleanEdit        bool
			skipConflictingRebase                    bool
			interveningFailedBaseMoved               bool
			interveningOldBaseCommit                 bool
			supersededLandingRefusal                 bool
			staleFence                               bool
			wantAgentCalls                           int
			wantNextPhase                            string
			wantOnNewBase                            bool
		}{
			{
				name:           "ordinary resume with retained lease preserves phase commit and next phase",
				retainedLease:  true,
				wantAgentCalls: 0,
				wantNextPhase:  "project_gate",
			},
			{
				name:           "ordinary resume with replacement runner restores last pushed phase commit and next phase",
				retainedLease:  false,
				wantAgentCalls: 0,
				wantNextPhase:  "project_gate",
			},
			{
				name:            "current-base rework with retained lease rebases onto current base and enters implement",
				retainedLease:   true,
				currentBaseWork: true,
				wantAgentCalls:  1,
				wantNextPhase:   "implement",
				wantOnNewBase:   true,
			},
			{
				name:                 "current-base rework with retained lease interrupted after rebase resumes against original receipt",
				retainedLease:        true,
				currentBaseWork:      true,
				interruptAfterRebase: true,
				wantAgentCalls:       2,
				wantNextPhase:        "implement",
				wantOnNewBase:        true,
			},
			{
				name:                 "current-base rework with retained merge checkpoint interrupted after rebase preserves merge-only file",
				retainedLease:        true,
				currentBaseWork:      true,
				mergeOnlyFile:        true,
				interruptAfterRebase: true,
				wantAgentCalls:       2,
				wantNextPhase:        "implement",
				wantOnNewBase:        true,
			},
			{
				name:             "current-base rework with retained dirty edit preserves pending edit on current base",
				retainedLease:    true,
				currentBaseWork:  true,
				dirtyPendingEdit: true,
				wantAgentCalls:   1,
				wantNextPhase:    "implement",
				wantOnNewBase:    true,
			},
			{
				name:             "current-base rework with retained conflicting dirty edit prepares conflict on current base",
				retainedLease:    true,
				currentBaseWork:  true,
				dirtyPendingEdit: true,
				dirtyConflict:    true,
				wantAgentCalls:   1,
				wantNextPhase:    "implement",
				wantOnNewBase:    true,
			},
			{
				name:                   "current-base rework with retained tracked file replaced by directory prepares conflict on current base and preserves bytes",
				retainedLease:          true,
				currentBaseWork:        true,
				dirtyFileReplacedByDir: true,
				wantAgentCalls:         1,
				wantNextPhase:          "implement",
				wantOnNewBase:          true,
			},
			{
				name:                     "current-base rework with retained merge checkpoint and untracked path newly tracked by target prepares conflict on current base and preserves bytes",
				retainedLease:            true,
				currentBaseWork:          true,
				mergeOnlyFile:            true,
				untrackedTargetCollision: true,
				wantAgentCalls:           1,
				wantNextPhase:            "implement",
				wantOnNewBase:            true,
			},
			{
				name:                     "current-base rework with retained untracked file colliding with target symlink preserves regular file and symlink destination",
				retainedLease:            true,
				currentBaseWork:          true,
				untrackedTargetCollision: true,
				untrackedTargetSymlink:   true,
				wantAgentCalls:           1,
				wantNextPhase:            "implement",
				wantOnNewBase:            true,
			},
			{
				name:                     "current-base rework with retained untracked pathspec-like filename colliding with target preserves both files",
				retainedLease:            true,
				currentBaseWork:          true,
				untrackedTargetCollision: true,
				untrackedTargetPathspec:  true,
				wantAgentCalls:           1,
				wantNextPhase:            "implement",
				wantOnNewBase:            true,
			},
			{
				name:                        "current-base rework with retained untracked embedded git repo colliding with target refuses before deletion and preserves nested commit and dirty file",
				retainedLease:               true,
				currentBaseWork:             true,
				untrackedTargetCollision:    true,
				untrackedTargetEmbeddedRepo: true,
			},
			{
				name:                     "current-base rework with retained untracked UTF-16LE encoded file colliding with target preserves raw worktree bytes at agent entry",
				retainedLease:            true,
				currentBaseWork:          true,
				untrackedTargetCollision: true,
				untrackedTargetEncoded:   true,
				wantAgentCalls:           1,
				wantNextPhase:            "implement",
				wantOnNewBase:            true,
			},
			{
				name:                "current-base rework with retained unrelated staged edit and conflicting unstaged binary edit preserves both blobs on current base",
				retainedLease:       true,
				currentBaseWork:     true,
				dirtyBinaryConflict: true,
				wantAgentCalls:      1,
				wantNextPhase:       "implement",
				wantOnNewBase:       true,
			},
			{
				name:                  "current-base rework with retained conflicting checkpoint and pending edit starts paused rebase on current base and preserves edit",
				retainedLease:         true,
				currentBaseWork:       true,
				targetPatchIDMismatch: true,
				dirtyPendingEdit:      true,
				wantAgentCalls:        1,
				wantNextPhase:         "implement",
				wantOnNewBase:         true,
			},
			{
				name:                     "current-base rework with retained paused rebase resumes conflict against advanced target",
				retainedLease:            true,
				currentBaseWork:          true,
				targetPatchIDMismatch:    true,
				interruptAfterRebase:     true,
				advanceAfterPausedRebase: true,
				wantAgentCalls:           2,
				wantNextPhase:            "implement",
				wantOnNewBase:            true,
			},
			{
				name:                       "current-base rework with retained paused rebase and unstaged partial resolution resumes conflict against advanced target",
				retainedLease:              true,
				currentBaseWork:            true,
				targetPatchIDMismatch:      true,
				interruptAfterRebase:       true,
				advanceAfterPausedRebase:   true,
				advanceAfterPausedUnstaged: true,
				wantAgentCalls:             2,
				wantNextPhase:              "implement",
				wantOnNewBase:              true,
			},
			{
				name:                                "current-base rework with retained paused rebase and unstaged resolution matching paused HEAD preserves exact bytes and unresolved stages against advanced target",
				retainedLease:                       true,
				currentBaseWork:                     true,
				targetPatchIDMismatch:               true,
				interruptAfterRebase:                true,
				advanceAfterPausedRebase:            true,
				advanceAfterPausedUnstagedMatchHead: true,
				wantAgentCalls:                      2,
				wantNextPhase:                       "implement",
				wantOnNewBase:                       true,
			},
			{
				name:                                "current-base rework with retained paused rebase and unstaged resolution matching paused HEAD preserves exact bytes when advanced target rebases cleanly",
				retainedLease:                       true,
				currentBaseWork:                     true,
				targetPatchIDMismatch:               true,
				interruptAfterRebase:                true,
				advanceAfterPausedRebase:            true,
				advanceAfterPausedUnstagedMatchHead: true,
				advanceAfterPausedCleanRebase:       true,
				wantAgentCalls:                      2,
				wantNextPhase:                       "implement",
				wantOnNewBase:                       true,
			},
			{
				name:                      "current-base rework with retained paused rebase and deleted conflicted file preserves deletion and unresolved stages against advanced target",
				retainedLease:             true,
				currentBaseWork:           true,
				targetPatchIDMismatch:     true,
				interruptAfterRebase:      true,
				advanceAfterPausedRebase:  true,
				advanceAfterPausedDeleted: true,
				wantAgentCalls:            2,
				wantNextPhase:             "implement",
				wantOnNewBase:             true,
			},
			{
				name:                         "current-base rework with retained lease interrupted after resolving conflicting rebase resumes resolved work on current base",
				retainedLease:                true,
				currentBaseWork:              true,
				targetPatchIDMismatch:        true,
				interruptAfterRebase:         true,
				interruptAfterResolvedRebase: true,
				wantAgentCalls:               2,
				wantNextPhase:                "implement",
				wantOnNewBase:                true,
			},
			{
				name:                              "current-base rework with retained lease interrupted after resolving conflict keeping target version with clean edit resumes on current base",
				retainedLease:                     true,
				currentBaseWork:                   true,
				targetPatchIDMismatch:             true,
				interruptAfterRebase:              true,
				interruptAfterResolvedRebase:      true,
				resolveKeepingTargetWithCleanEdit: true,
				wantAgentCalls:                    2,
				wantNextPhase:                     "implement",
				wantOnNewBase:                     true,
			},
			{
				name:                   "current-base rework with retained lease preserves dirty symlink edit on conflicted file",
				retainedLease:          true,
				currentBaseWork:        true,
				targetPatchIDMismatch:  true,
				dirtyConflictedSymlink: true,
				wantAgentCalls:         1,
				wantNextPhase:          "implement",
				wantOnNewBase:          true,
			},
			{
				name:                             "current-base rework with retained lease preserves tracked child edit and symlink destination when target replaces parent directory with symlink",
				retainedLease:                    true,
				currentBaseWork:                  true,
				targetPatchIDMismatch:            true,
				dirtyTrackedDirReplacedBySymlink: true,
				wantAgentCalls:                   1,
				wantNextPhase:                    "implement",
				wantOnNewBase:                    true,
			},
			{
				name:                                     "current-base rework with retained lease preserves untracked file at target-deleted path across target advance",
				retainedLease:                            true,
				currentBaseWork:                          true,
				targetPatchIDMismatch:                    true,
				interruptAfterRebase:                     true,
				advanceAfterPausedRebase:                 true,
				advanceAfterPausedUntrackedAtDeletedPath: true,
				wantAgentCalls:                           2,
				wantNextPhase:                            "implement",
				wantOnNewBase:                            true,
			},
			{
				name:                     "superseded landing refusal with later pushed rebased implementation receipt resumes at project_gate",
				retainedLease:            false,
				supersededLandingRefusal: true,
				wantAgentCalls:           0,
				wantNextPhase:            "project_gate",
			},
			{
				name:                  "current-base rework with retained lease interrupted after skipping conflicting rebase refuses incomplete checkout before agent",
				retainedLease:         true,
				currentBaseWork:       true,
				targetPatchIDMismatch: true,
				interruptAfterRebase:  true,
				skipConflictingRebase: true,
			},
			{
				name:                          "current-base rework with retained unmerged index and staged addition and rename preserves both across target advance",
				retainedLease:                 true,
				currentBaseWork:               true,
				dirtyPendingEdit:              true,
				dirtyConflict:                 true,
				interruptAfterRebase:          true,
				advanceAfterUnmergedStagedAdd: true,
				wantAgentCalls:                2,
				wantNextPhase:                 "implement",
				wantOnNewBase:                 true,
			},
			{
				name:                     "current-base rework with retained lease preserves intervening old-base commit onto current base before gate",
				retainedLease:            true,
				currentBaseWork:          true,
				interveningOldBaseCommit: true,
				wantAgentCalls:           1,
				wantNextPhase:            "implement",
				wantOnNewBase:            true,
			},
			{
				name:                     "current-base rework with replacement runner preserves intervening old-base commit onto current base before gate",
				retainedLease:            false,
				currentBaseWork:          true,
				interveningOldBaseCommit: true,
				wantAgentCalls:           1,
				wantNextPhase:            "implement",
				wantOnNewBase:            true,
			},
			{
				name:                       "current-base rework with replacement runner preserves finalization base_moved across intervening failed attempt",
				retainedLease:              false,
				currentBaseWork:            true,
				interveningFailedBaseMoved: true,
				wantAgentCalls:             1,
				wantNextPhase:              "implement",
				wantOnNewBase:              true,
			},
			{
				name:              "current-base rework with retained checkout missing receipted commit refuses before agent",
				retainedLease:     true,
				currentBaseWork:   true,
				retainedLostLocal: true,
			},
			{
				name:                   "current-base rework with retained checkout and mismatched phase-rebase refs refuses before agent",
				retainedLease:          true,
				currentBaseWork:        true,
				retainedLostLocal:      true,
				retainedMismatchedRefs: true,
			},
			{
				name:                    "current-base rework with retained checkout matching patch ID but different content refuses before agent",
				retainedLease:           true,
				currentBaseWork:         true,
				retainedPatchIDMismatch: true,
			},
			{
				name:                     "current-base rework with retained checkout and divergent published Change refuses before agent",
				retainedLease:            true,
				currentBaseWork:          true,
				divergentPublishedChange: true,
			},
			{
				name:                  "current-base rework with retained lease and patch-ID equivalent target commit reports conflict and preserves checkpoint",
				retainedLease:         true,
				currentBaseWork:       true,
				targetPatchIDMismatch: true,
				wantAgentCalls:        1,
				wantNextPhase:         "implement",
				wantOnNewBase:         true,
			},
			{
				name:                  "current-base rework with replacement runner and patch-ID equivalent target commit reports conflict and preserves checkpoint",
				retainedLease:         false,
				currentBaseWork:       true,
				targetPatchIDMismatch: true,
				wantAgentCalls:        1,
				wantNextPhase:         "implement",
				wantOnNewBase:         true,
			},
			{
				name:                  "current-base rework with retained lease and conflicting merge checkpoint starts paused rebase on current base",
				retainedLease:         true,
				currentBaseWork:       true,
				mergeOnlyFile:         true,
				targetPatchIDMismatch: true,
				wantAgentCalls:        1,
				wantNextPhase:         "implement",
				wantOnNewBase:         true,
			},
			{
				name:                  "current-base rework with replacement runner and conflicting merge checkpoint starts paused rebase on current base",
				retainedLease:         false,
				currentBaseWork:       true,
				mergeOnlyFile:         true,
				targetPatchIDMismatch: true,
				wantAgentCalls:        1,
				wantNextPhase:         "implement",
				wantOnNewBase:         true,
			},
			{
				name:            "current-base rework with replacement runner restores phase commit, rebases onto current base, and enters implement",
				retainedLease:   false,
				currentBaseWork: true,
				wantAgentCalls:  1,
				wantNextPhase:   "implement",
				wantOnNewBase:   true,
			},
			{
				name:            "current-base rework with replacement runner and pushed merge checkpoint preserves merge-only file at agent entry",
				retainedLease:   false,
				currentBaseWork: true,
				mergeOnlyFile:   true,
				wantAgentCalls:  1,
				wantNextPhase:   "implement",
				wantOnNewBase:   true,
			},
			{
				name:            "current-base rework with stale fence refuses before modifying checkout",
				retainedLease:   true,
				currentBaseWork: true,
				staleFence:      true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				source := initRunnerSourceRepo(t)
				remote := gitfixture.AddOrigin(t, source, runRunnerGit)
				if tc.dirtyTrackedDirReplacedBySymlink {
					if err := os.MkdirAll(filepath.Join(source, "outer"), 0o700); err != nil {
						t.Fatal(err)
					}
					writeLocalProgressFile(t, source, filepath.Join("outer", "child.txt"), "base child content\n")
					runRunnerGit(t, source, "add", filepath.Join("outer", "child.txt"))
					runRunnerGit(t, source, "commit", "-m", "track outer directory on old base")
					runRunnerGit(t, source, "push", "origin", "main")
				}
				if tc.advanceAfterPausedUntrackedAtDeletedPath {
					writeLocalProgressFile(t, source, "deleted-on-target.txt", "original tracked bytes\n")
					runRunnerGit(t, source, "add", "deleted-on-target.txt")
					runRunnerGit(t, source, "commit", "-m", "track deleted-on-target.txt on old base")
					runRunnerGit(t, source, "push", "origin", "main")
				}
				if tc.untrackedTargetEncoded {
					writeLocalProgressFile(t, source, ".gitattributes", "*.u16 working-tree-encoding=UTF-16LE\n")
					runRunnerGit(t, source, "add", ".gitattributes")
					runRunnerGit(t, source, "commit", "-m", "configure UTF-16LE working-tree-encoding on old base")
					runRunnerGit(t, source, "push", "origin", "main")
				}
				baseBinary := []byte{0x00, 0x01, 'b', 'a', 's', 'e', 0x00, 0xff}
				localBinary := []byte{0x00, 0x02, 'l', 'o', 'c', 'a', 'l', 0x00, 0xfe}
				targetBinary := []byte{0x00, 0x03, 't', 'a', 'r', 'g', 'e', 't', 0x00, 0xfd}
				var baseBinaryOID, localBinaryOID, targetBinaryOID string
				if tc.dirtyBinaryConflict {
					if err := os.WriteFile(filepath.Join(source, "asset.bin"), baseBinary, 0o644); err != nil {
						t.Fatal(err)
					}
					runRunnerGit(t, source, "add", "asset.bin")
					runRunnerGit(t, source, "commit", "-m", "track asset.bin on old base")
					runRunnerGit(t, source, "push", "origin", "main")
					baseBinaryOID = strings.TrimSpace(runRunnerGit(t, source, "rev-parse", "HEAD:asset.bin"))
				}
				backend := newReworkWorkspace(t, source, filepath.Join(t.TempDir(), "workspaces"))

				priorScope := workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"}
				runScope := priorScope
				if !tc.retainedLease {
					runScope.Attempt = "attempt_22222222222222222222222222222222"
				}
				issue := connector.Issue{ID: "wi_phase", Identifier: "prj_example#2217", State: "In Progress"}
				if tc.currentBaseWork {
					issue.State = "Rework"
				}
				seedIssue := runworkspace.Issue(priorScope.Project, issue)
				seedIssue.AttemptWorkspace = priorScope
				seedInfo, err := backend.Create(t.Context(), seedIssue)
				if err != nil {
					t.Fatal(err)
				}
				oldBase := strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "HEAD"))
				phaseContent := "pushed phase commit\n"
				if tc.retainedPatchIDMismatch || tc.targetPatchIDMismatch {
					phaseContent = "return \"two words\"\n"
				}
				writeLocalProgressFile(t, seedInfo.Path, "phase-work.txt", phaseContent)
				runRunnerGit(t, seedInfo.Path, "add", "phase-work.txt")
				if tc.skipConflictingRebase || tc.resolveKeepingTargetWithCleanEdit {
					writeLocalProgressFile(t, seedInfo.Path, "extra-work.txt", "separate checkpoint file\n")
					runRunnerGit(t, seedInfo.Path, "add", "extra-work.txt")
				}
				runRunnerGit(t, seedInfo.Path, "commit", "-m", "pushed phase work")
				if tc.mergeOnlyFile {
					itemBranch := strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "--abbrev-ref", "HEAD"))
					runRunnerGit(t, seedInfo.Path, "checkout", "-b", "merge-side", oldBase)
					writeLocalProgressFile(t, seedInfo.Path, "side-work.txt", "side branch commit\n")
					runRunnerGit(t, seedInfo.Path, "add", "side-work.txt")
					runRunnerGit(t, seedInfo.Path, "commit", "-m", "side branch work")
					runRunnerGit(t, seedInfo.Path, "checkout", itemBranch)
					runRunnerGit(t, seedInfo.Path, "merge", "--no-commit", "--no-ff", "merge-side")
					writeLocalProgressFile(t, seedInfo.Path, "merge-only.txt", "merge-only content\n")
					runRunnerGit(t, seedInfo.Path, "add", "merge-only.txt")
					runRunnerGit(t, seedInfo.Path, "commit", "-m", "merge side with merge-only content")
					runRunnerGit(t, seedInfo.Path, "branch", "-D", "merge-side")
				}
				phaseHead := strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "HEAD"))
				phaseTree := strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "HEAD^{tree}"))
				publishBranch := seedInfo.PublishBranch()
				runRunnerGit(t, seedInfo.Path, "push", "origin", "HEAD:refs/heads/"+publishBranch)
				recoveryState, err := backend.RecoveryState(t.Context(), seedInfo, seedIssue)
				if err != nil {
					t.Fatal(err)
				}

				if tc.retainedLostLocal {
					runRunnerGit(t, seedInfo.Path, "reset", "--hard", oldBase)
					if tc.retainedMismatchedRefs {
						runRunnerGit(t, seedInfo.Path, "update-ref", "--no-deref", "refs/worktree/detent-phase-rebase/from", phaseHead)
						runRunnerGit(t, seedInfo.Path, "update-ref", "--no-deref", "refs/worktree/detent-phase-rebase/to", oldBase)
					}
				}
				if tc.dirtyPendingEdit {
					writeLocalProgressFile(t, seedInfo.Path, "README.md", "pending local edit\n")
				}
				if tc.dirtyBinaryConflict {
					writeLocalProgressFile(t, seedInfo.Path, "staged-pending.txt", "pending staged edit\n")
					runRunnerGit(t, seedInfo.Path, "add", "staged-pending.txt")
					if err := os.WriteFile(filepath.Join(seedInfo.Path, "asset.bin"), localBinary, 0o644); err != nil {
						t.Fatal(err)
					}
					localBinaryOID = strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "hash-object", "asset.bin"))
				}
				if tc.dirtyFileReplacedByDir {
					if err := os.Remove(filepath.Join(seedInfo.Path, "README.md")); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(filepath.Join(seedInfo.Path, "README.md"), 0o700); err != nil {
						t.Fatal(err)
					}
					writeLocalProgressFile(t, seedInfo.Path, filepath.Join("README.md", "new-work.txt"), "uncommitted directory file bytes\n")
				}
				pathspecCollisionName := ":(literal)draft"
				if runtime.GOOS == "windows" {
					pathspecCollisionName = "[d]raft"
				}
				var nestedRepoHead string
				localUTF16LE := encodeRunnerUTF16LE("local encoded\n")
				upstreamUTF16LE := encodeRunnerUTF16LE("upstream encoded\n")
				if tc.untrackedTargetCollision {
					if tc.untrackedTargetPathspec {
						writeLocalProgressFile(t, seedInfo.Path, pathspecCollisionName, "local pathspec untracked bytes\n")
						writeLocalProgressFile(t, seedInfo.Path, "draft", "local draft untracked bytes\n")
					} else if tc.untrackedTargetEmbeddedRepo {
						nestedDir := filepath.Join(seedInfo.Path, "nested")
						if err := os.MkdirAll(nestedDir, 0o700); err != nil {
							t.Fatal(err)
						}
						runRunnerGit(t, nestedDir, "init")
						runRunnerGit(t, nestedDir, "config", "user.name", "Detent Test")
						runRunnerGit(t, nestedDir, "config", "user.email", "detent@example.com")
						runRunnerGit(t, nestedDir, "config", "commit.gpgsign", "false")
						writeLocalProgressFile(t, nestedDir, "committed.txt", "nested committed bytes\n")
						runRunnerGit(t, nestedDir, "add", "committed.txt")
						runRunnerGit(t, nestedDir, "commit", "-m", "nested commit")
						nestedRepoHead = strings.TrimSpace(runRunnerGit(t, nestedDir, "rev-parse", "HEAD"))
						writeLocalProgressFile(t, nestedDir, "dirty.txt", "nested dirty bytes\n")
					} else if tc.untrackedTargetEncoded {
						if err := os.WriteFile(filepath.Join(seedInfo.Path, "encoded.u16"), localUTF16LE, 0o644); err != nil {
							t.Fatal(err)
						}
					} else {
						writeLocalProgressFile(t, seedInfo.Path, "target-tracked.txt", "local untracked bytes\n")
					}
				}
				if tc.dirtyConflictedSymlink {
					if err := os.Remove(filepath.Join(seedInfo.Path, "phase-work.txt")); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink("saved-symlink-target.txt", filepath.Join(seedInfo.Path, "phase-work.txt")); err != nil {
						t.Fatal(err)
					}
				}
				if tc.dirtyTrackedDirReplacedBySymlink {
					writeLocalProgressFile(t, seedInfo.Path, filepath.Join("outer", "child.txt"), "saved child pending edit\n")
				}

				writeLocalProgressFile(t, source, "develop-gate.sh", "echo current-base\n")
				runRunnerGit(t, source, "add", "develop-gate.sh")
				runRunnerGit(t, source, "commit", "-m", "advance develop")
				if tc.dirtyConflict {
					writeLocalProgressFile(t, source, "README.md", "upstream conflicting readme\n")
					runRunnerGit(t, source, "add", "README.md")
					runRunnerGit(t, source, "commit", "-m", "upstream conflicting readme")
				}
				if tc.dirtyBinaryConflict {
					if err := os.WriteFile(filepath.Join(source, "asset.bin"), targetBinary, 0o644); err != nil {
						t.Fatal(err)
					}
					runRunnerGit(t, source, "add", "asset.bin")
					runRunnerGit(t, source, "commit", "-m", "upstream conflicting binary asset")
					targetBinaryOID = strings.TrimSpace(runRunnerGit(t, source, "rev-parse", "HEAD:asset.bin"))
				}
				if tc.untrackedTargetCollision {
					if tc.untrackedTargetSymlink {
						writeLocalProgressFile(t, source, "symlink-dest.txt", "symlink target original\n")
						if err := os.Symlink("symlink-dest.txt", filepath.Join(source, "target-tracked.txt")); err != nil {
							t.Fatal(err)
						}
						runRunnerGit(t, source, "add", "symlink-dest.txt", "target-tracked.txt")
						runRunnerGit(t, source, "commit", "-m", "upstream tracks symlink at local untracked path")
					} else if tc.untrackedTargetPathspec {
						writeLocalProgressFile(t, source, pathspecCollisionName, "upstream pathspec tracked bytes\n")
						runRunnerGit(t, source, "--literal-pathspecs", "add", "--", pathspecCollisionName)
						runRunnerGit(t, source, "commit", "-m", "upstream tracks pathspec-like filename")
					} else if tc.untrackedTargetEmbeddedRepo {
						writeLocalProgressFile(t, source, "nested", "upstream nested file\n")
						runRunnerGit(t, source, "add", "nested")
						runRunnerGit(t, source, "commit", "-m", "upstream tracks file at embedded git repo path")
					} else if tc.untrackedTargetEncoded {
						if err := os.WriteFile(filepath.Join(source, "encoded.u16"), upstreamUTF16LE, 0o644); err != nil {
							t.Fatal(err)
						}
						runRunnerGit(t, source, "add", "encoded.u16")
						runRunnerGit(t, source, "commit", "-m", "upstream tracks UTF-16LE encoded file")
					} else {
						writeLocalProgressFile(t, source, "target-tracked.txt", "upstream tracked bytes\n")
						runRunnerGit(t, source, "add", "target-tracked.txt")
						runRunnerGit(t, source, "commit", "-m", "upstream tracks local untracked path")
					}
				}
				if tc.dirtyTrackedDirReplacedBySymlink {
					runRunnerGit(t, source, "rm", "-r", "outer")
					if err := os.MkdirAll(filepath.Join(source, "dest"), 0o700); err != nil {
						t.Fatal(err)
					}
					writeLocalProgressFile(t, source, filepath.Join("dest", "child.txt"), "symlink destination original\n")
					if err := os.Symlink("dest", filepath.Join(source, "outer")); err != nil {
						t.Fatal(err)
					}
					runRunnerGit(t, source, "add", filepath.Join("dest", "child.txt"), "outer")
					runRunnerGit(t, source, "commit", "-m", "upstream replaces outer directory with symlink")
				}
				if tc.advanceAfterPausedUntrackedAtDeletedPath {
					runRunnerGit(t, source, "rm", "deleted-on-target.txt")
					runRunnerGit(t, source, "commit", "-m", "upstream deletes deleted-on-target.txt")
				}
				if tc.targetPatchIDMismatch {
					writeLocalProgressFile(t, source, "phase-work.txt", "return \"twowords\"\n")
					runRunnerGit(t, source, "add", "phase-work.txt")
					runRunnerGit(t, source, "commit", "-m", "upstream patch-id equivalent literal")
				}
				runRunnerGit(t, source, "push", "origin", "main")
				newBase := strings.TrimSpace(runRunnerGit(t, remote, "rev-parse", "refs/heads/main"))
				if tc.targetPatchIDMismatch && !tc.skipConflictingRebase && !tc.resolveKeepingTargetWithCleanEdit {
					runRunnerGit(t, seedInfo.Path, "fetch", "origin", "main")
					if cherry := strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "cherry", newBase, phaseHead)); !strings.HasPrefix(cherry, "- ") && !strings.Contains(cherry, "\n- ") {
						t.Fatalf("expected matching patch ID in fixture, got git cherry = %q", cherry)
					}
				}

				var divergentHead string
				if tc.retainedPatchIDMismatch {
					runRunnerGit(t, seedInfo.Path, "fetch", "origin", "main")
					runRunnerGit(t, seedInfo.Path, "reset", "--hard", newBase)
					writeLocalProgressFile(t, seedInfo.Path, "phase-work.txt", "return \"twowords\"\n")
					runRunnerGit(t, seedInfo.Path, "add", "phase-work.txt")
					runRunnerGit(t, seedInfo.Path, "commit", "-m", "divergent whitespace-only string literal")
					divergentHead = strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "HEAD"))
					if cherry := strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "cherry", divergentHead, phaseHead)); !strings.HasPrefix(cherry, "- ") {
						t.Fatalf("expected matching patch ID in fixture, got git cherry = %q", cherry)
					}
				}
				publishedChangeHead, publishedChangeTree := phaseHead, phaseTree
				if tc.interveningOldBaseCommit {
					writeLocalProgressFile(t, seedInfo.Path, "intervening-work.txt", "intervening commit on old base\n")
					runRunnerGit(t, seedInfo.Path, "add", "intervening-work.txt")
					runRunnerGit(t, seedInfo.Path, "commit", "-m", "intervening commit on old base")
					phaseHead = strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "HEAD"))
					phaseTree = strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "HEAD^{tree}"))
					runRunnerGit(t, seedInfo.Path, "push", "origin", "HEAD:refs/heads/"+publishBranch)
					recoveryState, err = backend.RecoveryState(t.Context(), seedInfo, seedIssue)
					if err != nil {
						t.Fatal(err)
					}
				}
				if tc.supersededLandingRefusal {
					runRunnerGit(t, seedInfo.Path, "fetch", "origin", "main")
					runRunnerGit(t, seedInfo.Path, "-c", "commit.gpgsign=false", "rebase", newBase)
					phaseHead = strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "HEAD"))
					phaseTree = strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "HEAD^{tree}"))
					runRunnerGit(t, seedInfo.Path, "push", "--force", "origin", "HEAD:refs/heads/"+publishBranch)
					recoveryState, err = backend.RecoveryState(t.Context(), seedInfo, seedIssue)
					if err != nil {
						t.Fatal(err)
					}
				}
				if tc.divergentPublishedChange {
					itemBranch := strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "--abbrev-ref", "HEAD"))
					runRunnerGit(t, seedInfo.Path, "checkout", "-b", "published-divergent", oldBase)
					writeLocalProgressFile(t, seedInfo.Path, "published-only.txt", "published change unique file\n")
					runRunnerGit(t, seedInfo.Path, "add", "published-only.txt")
					runRunnerGit(t, seedInfo.Path, "commit", "-m", "divergent published change work")
					publishedChangeHead = strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "HEAD"))
					publishedChangeTree = strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "HEAD^{tree}"))
					runRunnerGit(t, seedInfo.Path, "checkout", itemBranch)
					runRunnerGit(t, seedInfo.Path, "branch", "-D", "published-divergent")
				}

				lease := tracker.NativeLease{ID: "lease_phase", MachineID: "runner_a", FencingToken: 10, PolicyID: "policy_phase"}
				priorAttempt := tracker.NativeAttempt{
					Status: "interrupted",
					NativeRunData: tracker.NativeRunData{
						AttemptID:    priorScope.Attempt,
						LeaseID:      lease.ID,
						MachineID:    lease.MachineID,
						FencingToken: lease.FencingToken,
						PolicyID:     lease.PolicyID,
						Steps: []tracker.NativeStepReceipt{{
							Step:           "agent_turn",
							PolicyID:       lease.PolicyID,
							ReviewState:    tracker.NativeStepReviewState(tracker.NativeRecovery{}),
							CompletionBody: complete,
							Source: tracker.NativeCheckpoint{
								HeadSHA:         phaseHead,
								WorkspaceDigest: recoveryState.WorkspaceFingerprint,
							},
						}},
					},
				}
				if !tc.retainedLease {
					lease.ID = "lease_replacement"
					lease.MachineID = "runner_b"
					lease.FencingToken = 11
				}
				if tc.currentBaseWork {
					priorAttempt.Status = "succeeded"
					if tc.interveningFailedBaseMoved {
						priorAttempt.Finalization = &tracker.NativeFinalization{
							HeadSHA:     publishedChangeHead,
							VersionCode: workspace.LandRefusalBaseMoved,
						}
					} else {
						priorAttempt.Runtime = &tracker.NativeRuntimeObservation{
							Landing: &tracker.NativeLandingReceipt{
								ChangeID:   "change_1",
								VersionID:  "version_1",
								HeadSHA:    publishedChangeHead,
								GateFailed: true,
								Gate: &gate.CommandResult{
									Command:     "make check-landing",
									HeadSHA:     publishedChangeHead,
									ExitCode:    1,
									Attribution: failureattribution.Independent,
								},
							},
						}
					}
				}

				attempts := []tracker.NativeAttempt{priorAttempt}
				if tc.interveningOldBaseCommit {
					refusalAttempt := tracker.NativeAttempt{
						Status: "succeeded",
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_base_moved_refusal",
							Finalization: &tracker.NativeFinalization{
								HeadSHA:     publishedChangeHead,
								VersionCode: workspace.LandRefusalBaseMoved,
							},
						},
					}
					interveningAttempt := priorAttempt
					interveningAttempt.Status = "failed"
					interveningAttempt.Finalization = nil
					interveningAttempt.Runtime = nil
					interveningAttempt.Checkpoint = &tracker.NativeCheckpoint{HeadSHA: phaseHead}
					attempts = []tracker.NativeAttempt{refusalAttempt, interveningAttempt}
				}
				if tc.supersededLandingRefusal {
					landingRefusalAttempt := tracker.NativeAttempt{
						Status: "succeeded",
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_landing_refusal",
							Runtime: &tracker.NativeRuntimeObservation{
								Landing: &tracker.NativeLandingReceipt{
									ChangeID:   "change_1",
									VersionID:  "version_1",
									HeadSHA:    publishedChangeHead,
									GateFailed: true,
									Gate: &gate.CommandResult{
										Command:     "make check-landing",
										HeadSHA:     publishedChangeHead,
										ExitCode:    1,
										Attribution: failureattribution.Independent,
									},
								},
							},
						},
					}
					attempts = []tracker.NativeAttempt{landingRefusalAttempt, priorAttempt}
				}
				if tc.interveningFailedBaseMoved {
					checkpoint := publishReworkCheckpoint(t, backend, seedInfo, seedIssue)
					if checkpoint.HeadSHA != publishedChangeHead || checkpoint.CommitSHA == "" || checkpoint.CommitSHA == publishedChangeHead || checkpoint.TreeSHA != phaseTree {
						t.Fatalf("unexpected distinct checkpoint shape: head=%s commit=%s tree=%s (want head=%s commit!=head tree=%s)", checkpoint.HeadSHA, checkpoint.CommitSHA, checkpoint.TreeSHA, publishedChangeHead, phaseTree)
					}
					attempts = append(attempts, tracker.NativeAttempt{
						Status:     "failed",
						Checkpoint: &checkpoint,
						NativeRunData: tracker.NativeRunData{
							AttemptID: "attempt_intervening_failed",
							Steps: []tracker.NativeStepReceipt{{
								Step:   "agent_turn",
								Source: checkpoint,
							}},
							Finalization: &tracker.NativeFinalization{
								Settled:      true,
								VersionError: "the run's final attempt diff is unavailable",
							},
						},
					})
				}
				recovery := tracker.NativeRecovery{
					Lease:    lease,
					Attempts: attempts,
				}
				if tc.currentBaseWork || tc.supersededLandingRefusal {
					recovery.Change = &tracker.NativeChangeReference{ChangeID: "change_1", VersionID: "version_1", HeadSHA: publishedChangeHead}
				}
				receipt := tracker.NativePhaseReceipt{
					Phase:     "implement",
					AttemptID: priorScope.Attempt,
					PolicyID:  lease.PolicyID,
					Mutation:  tracker.Mutation{LeaseID: priorAttempt.LeaseID, FencingToken: priorAttempt.FencingToken},
					Branch:    publishBranch,
					HeadSHA:   phaseHead,
					TreeSHA:   phaseTree,
				}
				publishedReceipt := receipt
				publishedReceipt.HeadSHA = publishedChangeHead
				publishedReceipt.TreeSHA = publishedChangeTree
				exec := &phaseReworkExecution{
					phaseCompletionExecution: phaseCompletionExecution{
						phaseCheckoutExecution: phaseCheckoutExecution{
							testExecution: &testExecution{recovery: recovery},
							continuation: tracker.NativePhaseContinuation{
								RepositoryURL:          remote,
								NextPhase:              "project_gate",
								LastPushed:             &receipt,
								PublishedChangeReceipt: &publishedReceipt,
							},
						},
					},
				}
				if tc.retainedLease {
					exec.continuation.ActiveAttemptID = priorScope.Attempt
				}
				if tc.staleFence {
					exec.validateErr = ErrExecutionAuthorityUnavailable
				}

				var agentObservedHead, agentObservedBase string
				baseAgent := &resolvingReworkAgent{staged: true, t: t}
				baseAgent.beforeStage = func() {
					agentObservedHead = strings.TrimSpace(runRunnerGit(t, baseAgent.request.Workspace, "rev-parse", "HEAD"))
					agentObservedBase = strings.TrimSpace(runRunnerGit(t, baseAgent.request.Workspace, "merge-base", "HEAD", newBase))
					if tc.targetPatchIDMismatch {
						if agentObservedBase != newBase {
							t.Fatalf("conflicting rework started off current base: merge-base=%s want %s (HEAD=%s)", agentObservedBase, newBase, agentObservedHead)
						}
						if agentObservedHead == phaseHead {
							t.Fatalf("conflicting rework started on stale phase head %s instead of current base %s", phaseHead, newBase)
						}
						if tc.interruptAfterResolvedRebase {
							wantResolved := "return \"two words\" // resolved conflict\n"
							if tc.resolveKeepingTargetWithCleanEdit {
								wantResolved = "return \"twowords\"\n"
								if got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "extra-work.txt")); got != "separate checkpoint file\n" {
									t.Fatalf("resumed target-kept rebase lost clean checkpoint edit: got %q", got)
								}
							}
							if got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "phase-work.txt")); got != wantResolved {
								t.Fatalf("resumed resolved rebase lost conflict resolution bytes: got %q, want %q", got, wantResolved)
							}
							return
						}
						if tc.dirtyConflictedSymlink {
							gotTarget, linkErr := os.Readlink(filepath.Join(baseAgent.request.Workspace, "phase-work.txt"))
							if linkErr != nil {
								t.Fatalf("readlink conflicted symlink edit at agent entry: %v", linkErr)
							}
							if gotTarget != "saved-symlink-target.txt" {
								t.Fatalf("conflicted symlink target at agent entry = %q, want %q", gotTarget, "saved-symlink-target.txt")
							}
							if stages := strings.TrimSpace(runRunnerGit(t, baseAgent.request.Workspace, "ls-files", "--unmerged", "--", "phase-work.txt")); stages == "" {
								t.Fatalf("expected phase-work.txt to remain unmerged in index at agent entry")
							}
							if !strings.Contains(baseAgent.request.Prompt, "phase-work.txt") || !strings.Contains(baseAgent.request.Prompt, "Target base SHA: "+newBase) {
								t.Fatalf("conflicted symlink prompt missing conflict details: %q", baseAgent.request.Prompt)
							}
							runRunnerGit(t, baseAgent.request.Workspace, "add", "phase-work.txt")
							runRunnerGit(t, baseAgent.request.Workspace, "-c", "commit.gpgsign=false", "-c", "core.editor=true", "rebase", "--continue")
							return
						}
						if tc.advanceAfterPausedCleanRebase {
							rebaseMergeDir := strings.TrimSpace(runRunnerGit(t, baseAgent.request.Workspace, "rev-parse", "--git-path", "rebase-merge"))
							if !filepath.IsAbs(rebaseMergeDir) {
								rebaseMergeDir = filepath.Join(baseAgent.request.Workspace, rebaseMergeDir)
							}
							if _, statErr := os.Stat(rebaseMergeDir); !os.IsNotExist(statErr) {
								t.Fatalf("clean rebase after paused rebase still has rebase-merge dir at agent entry, stat err = %v", statErr)
							}
							if targetB := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "target-b.txt")); targetB != "target b content\n" {
								t.Fatalf("clean rebase after paused rebase missing advanced target B file: %q", targetB)
							}
							if headContent := runRunnerGit(t, baseAgent.request.Workspace, "show", "HEAD:phase-work.txt"); headContent != phaseContent {
								t.Fatalf("clean rebase after paused rebase HEAD:phase-work.txt = %q, want %q", headContent, phaseContent)
							}
							if got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "phase-work.txt")); got != "return \"twowords\"\n" {
								t.Fatalf("clean rebase after paused rebase lost unstaged resolution matching paused HEAD at agent entry: got %q, want %q", got, "return \"twowords\"\n")
							}
							if stages := strings.TrimSpace(runRunnerGit(t, baseAgent.request.Workspace, "ls-files", "--unmerged", "--", "phase-work.txt")); stages != "" {
								t.Fatalf("clean rebase after paused rebase left unexpected unmerged stages for phase-work.txt: %q", stages)
							}
							runRunnerGit(t, baseAgent.request.Workspace, "add", "phase-work.txt")
							return
						}
						var got string
						if tc.advanceAfterPausedDeleted {
							if _, statErr := os.Stat(filepath.Join(baseAgent.request.Workspace, "phase-work.txt")); !os.IsNotExist(statErr) {
								t.Fatalf("retried paused rebase restored deleted conflicted file phase-work.txt at agent entry, stat err = %v", statErr)
							}
							stages := strings.Split(strings.TrimSpace(runRunnerGit(t, baseAgent.request.Workspace, "ls-files", "--unmerged", "--", "phase-work.txt")), "\n")
							if len(stages) < 2 || stages[0] == "" {
								t.Fatalf("retried paused rebase lost unresolved index stages for deleted phase-work.txt at agent entry: %v", stages)
							}
						} else if tc.advanceAfterPausedUnstagedMatchHead {
							got = gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "phase-work.txt"))
							if got != "return \"twowords\"\n" {
								t.Fatalf("retried paused rebase lost unstaged resolution matching paused HEAD at agent entry: got %q, want %q", got, "return \"twowords\"\n")
							}
							stages := strings.Split(strings.TrimSpace(runRunnerGit(t, baseAgent.request.Workspace, "ls-files", "--unmerged", "--", "phase-work.txt")), "\n")
							if len(stages) < 2 || stages[0] == "" {
								t.Fatalf("retried paused rebase lost unresolved index stages for phase-work.txt at agent entry: %v", stages)
							}
						} else {
							got = gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "phase-work.txt"))
							if !strings.Contains(got, strings.TrimSpace(phaseContent)) || !strings.Contains(got, "<<<<<<<") {
								t.Fatalf("patch-ID equivalent conflict lost checkpoint literal or conflict markers: got %q, want %q", got, phaseContent)
							}
						}
						if rebaseHeadContent := runRunnerGit(t, baseAgent.request.Workspace, "show", "REBASE_HEAD:phase-work.txt"); rebaseHeadContent != phaseContent {
							t.Fatalf("REBASE_HEAD:phase-work.txt = %q, want %q", rebaseHeadContent, phaseContent)
						}
						if tc.mergeOnlyFile {
							if got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "merge-only.txt")); got != "merge-only content\n" {
								t.Fatalf("conflicting merge checkpoint lost merge-only file: %q", got)
							}
							if got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "side-work.txt")); got != "side branch commit\n" {
								t.Fatalf("conflicting merge checkpoint lost side-work file: %q", got)
							}
						}
						if tc.advanceAfterPausedRebase {
							if targetB := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "target-b.txt")); targetB != "target b content\n" {
								t.Fatalf("retried paused rebase missing advanced target B file: %q", targetB)
							}
							if !tc.advanceAfterPausedDeleted && !tc.advanceAfterPausedUnstagedMatchHead {
								if !strings.Contains(got, "return \"twowordsv2\"") {
									t.Fatalf("retried paused rebase conflict missing target B content: %q", got)
								}
								if tc.advanceAfterPausedUntrackedAtDeletedPath {
									if saved := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "deleted-on-target.txt")); saved != "worker pending bytes at deleted path\n" {
										t.Fatalf("retried paused rebase lost untracked pending bytes at target-deleted path: got %q, want %q", saved, "worker pending bytes at deleted path\n")
									}
								} else {
									wantPartial := "// staged partial resolution"
									if tc.advanceAfterPausedUnstaged {
										wantPartial = "// unstaged partial resolution"
									}
									if !strings.Contains(got, wantPartial) {
										t.Fatalf("retried paused rebase conflict lost partial resolution %q: %q", wantPartial, got)
									}
								}
							}
						}
						if tc.dirtyPendingEdit {
							if pending := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "README.md")); pending != "pending local edit\n" {
								t.Fatalf("conflicting checkpoint rework lost unrelated pending edit: %q", pending)
							}
						}
						if tc.dirtyTrackedDirReplacedBySymlink {
							if dest := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "dest", "child.txt")); dest != "symlink destination original\n" {
								t.Fatalf("parent symlink collision modified link destination dest/child.txt: %q", dest)
							}
							if saved := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "outer", "child.txt")); saved != "saved child pending edit\n" {
								t.Fatalf("parent symlink collision lost saved child edit: %q", saved)
							}
							if got := runRunnerGit(t, baseAgent.request.Workspace, "show", "HEAD:outer"); got != "dest" {
								t.Fatalf("parent symlink collision HEAD:outer = %q, want dest", got)
							}
							for _, p := range []string{"outer", "outer/child.txt"} {
								if stages := strings.TrimSpace(runRunnerGit(t, baseAgent.request.Workspace, "ls-files", "--unmerged", "--", p)); stages == "" {
									t.Fatalf("expected %s to remain unmerged in index at agent entry", p)
								}
							}
							if !strings.Contains(baseAgent.request.Prompt, "outer") {
								t.Fatalf("parent symlink collision prompt missing outer conflict details: %q", baseAgent.request.Prompt)
							}
						}
						if !strings.Contains(baseAgent.request.Prompt, "phase-work.txt") || !strings.Contains(baseAgent.request.Prompt, "Target base SHA: "+newBase) {
							t.Fatalf("conflict prompt missing patch-ID conflict details: %q", baseAgent.request.Prompt)
						}
						writeLocalProgressFile(t, baseAgent.request.Workspace, "phase-work.txt", phaseContent)
						runRunnerGit(t, baseAgent.request.Workspace, "add", "phase-work.txt")
						if tc.dirtyPendingEdit {
							runRunnerGit(t, baseAgent.request.Workspace, "add", "README.md")
						}
						if tc.dirtyTrackedDirReplacedBySymlink {
							runRunnerGit(t, baseAgent.request.Workspace, "rm", "--cached", "outer")
							runRunnerGit(t, baseAgent.request.Workspace, "add", filepath.Join("outer", "child.txt"))
						}
						if tc.advanceAfterPausedUntrackedAtDeletedPath {
							runRunnerGit(t, baseAgent.request.Workspace, "add", "deleted-on-target.txt")
						}
						runRunnerGit(t, baseAgent.request.Workspace, "-c", "commit.gpgsign=false", "-c", "core.editor=true", "rebase", "--continue")
						return
					}
					if !tc.advanceAfterUnmergedStagedAdd {
						if got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "phase-work.txt")); got != "pushed phase commit\n" {
							t.Fatalf("phase commit work lost after rebase: %q", got)
						}
					}
					if tc.interveningOldBaseCommit {
						if got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "intervening-work.txt")); got != "intervening commit on old base\n" {
							t.Fatalf("intervening old-base commit work lost after rebase: %q", got)
						}
					}
					if tc.mergeOnlyFile {
						if got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "merge-only.txt")); got != "merge-only content\n" {
							t.Fatalf("merge-only file lost after rebase: %q", got)
						}
					}
					if got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "develop-gate.sh")); got != "echo current-base\n" {
						t.Fatalf("current base update missing after rebase: %q", got)
					}
					if tc.dirtyPendingEdit {
						got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "README.md"))
						if tc.dirtyConflict {
							wantUpstream := "upstream conflicting readme"
							if tc.advanceAfterUnmergedStagedAdd {
								wantUpstream = "upstream conflicting readme v2"
								if targetB := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "target-b.txt")); targetB != "target b content\n" {
									t.Fatalf("retried unmerged checkout missing target B file: %q", targetB)
								}
								if added := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "staged-addition.txt")); added != "newly staged addition\n" {
									t.Fatalf("retried unmerged checkout lost staged addition worktree bytes: %q", added)
								}
								if indexed := runRunnerGit(t, baseAgent.request.Workspace, "show", ":staged-addition.txt"); indexed != "newly staged addition\n" {
									t.Fatalf("retried unmerged checkout lost staged addition index bytes: %q", indexed)
								}
								if staged := strings.TrimSpace(runRunnerGit(t, baseAgent.request.Workspace, "diff", "--cached", "--name-only", "--", "staged-addition.txt")); staged != "staged-addition.txt" {
									t.Fatalf("retried unmerged checkout did not preserve staged state for staged-addition.txt: %q", staged)
								}
								if renamed := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "renamed-phase-work.txt")); renamed != phaseContent {
									t.Fatalf("retried unmerged checkout lost staged rename destination worktree bytes: %q", renamed)
								}
								if indexed := runRunnerGit(t, baseAgent.request.Workspace, "show", ":renamed-phase-work.txt"); indexed != phaseContent {
									t.Fatalf("retried unmerged checkout lost staged rename destination index bytes: %q", indexed)
								}
								if _, statErr := os.Stat(filepath.Join(baseAgent.request.Workspace, "phase-work.txt")); !errors.Is(statErr, os.ErrNotExist) {
									t.Fatalf("retried unmerged checkout kept staged rename source in worktree: stat err = %v", statErr)
								}
								if indexed := strings.TrimSpace(runRunnerGit(t, baseAgent.request.Workspace, "ls-files", "--", "phase-work.txt")); indexed != "" {
									t.Fatalf("retried unmerged checkout kept staged rename source in index: %q", indexed)
								}
								if stagedDel := strings.TrimSpace(runRunnerGit(t, baseAgent.request.Workspace, "diff", "--cached", "--no-renames", "--name-status", "--", "phase-work.txt")); stagedDel != "D\tphase-work.txt" {
									t.Fatalf("retried unmerged checkout lost staged deletion half of rename: %q", stagedDel)
								}
							}
							if !strings.Contains(got, "<<<<<<<") || !strings.Contains(got, wantUpstream) || !strings.Contains(got, "pending local edit") {
								t.Fatalf("conflicting dirty edit missing both versions or conflict markers: %q", got)
							}
							writeLocalProgressFile(t, baseAgent.request.Workspace, "README.md", "pending local edit\n")
						} else if got != "pending local edit\n" {
							t.Fatalf("pending uncommitted edit lost during current-base preparation: %q", got)
						}
						runRunnerGit(t, baseAgent.request.Workspace, "add", "README.md")
					}
					if tc.dirtyBinaryConflict {
						if agentObservedBase != newBase {
							t.Fatalf("binary conflict rework started off current base: merge-base=%s want %s (HEAD=%s)", agentObservedBase, newBase, agentObservedHead)
						}
						if got := runRunnerGit(t, baseAgent.request.Workspace, "show", ":staged-pending.txt"); got != "pending staged edit\n" {
							t.Fatalf("binary conflict rework lost unrelated staged edit: %q", got)
						}
						stages := runRunnerGit(t, baseAgent.request.Workspace, "ls-files", "--stage", "--", "asset.bin")
						if !strings.Contains(stages, "100644 "+baseBinaryOID+" 1\tasset.bin") ||
							!strings.Contains(stages, "100644 "+targetBinaryOID+" 2\tasset.bin") ||
							!strings.Contains(stages, "100644 "+localBinaryOID+" 3\tasset.bin") {
							t.Fatalf("binary conflict rework stages = %q, want base=%s target=%s local=%s", stages, baseBinaryOID, targetBinaryOID, localBinaryOID)
						}
						wtBytes, readErr := os.ReadFile(filepath.Join(baseAgent.request.Workspace, "asset.bin"))
						if readErr != nil {
							t.Fatalf("read conflicted binary worktree file: %v", readErr)
						}
						if !bytes.Equal(wtBytes, targetBinary) {
							t.Fatalf("binary conflict rework worktree bytes = %x, want target %x", wtBytes, targetBinary)
						}
						if !strings.Contains(baseAgent.request.Prompt, "asset.bin") || !strings.Contains(baseAgent.request.Prompt, "Target base SHA: "+newBase) {
							t.Fatalf("binary conflict rework prompt missing conflict details: %q", baseAgent.request.Prompt)
						}
						runRunnerGit(t, baseAgent.request.Workspace, "add", "asset.bin")
					}
					if tc.dirtyFileReplacedByDir {
						if agentObservedBase != newBase {
							t.Fatalf("file-replaced-by-dir rework started off current base: merge-base=%s want %s (HEAD=%s)", agentObservedBase, newBase, agentObservedHead)
						}
						if got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "README.md", "new-work.txt")); got != "uncommitted directory file bytes\n" {
							t.Fatalf("file-replaced-by-dir rework lost local directory file bytes: %q", got)
						}
						if !strings.Contains(baseAgent.request.Prompt, "README.md") || !strings.Contains(baseAgent.request.Prompt, "Target base SHA: "+newBase) {
							t.Fatalf("file-replaced-by-dir prompt missing conflict details: %q", baseAgent.request.Prompt)
						}
						runRunnerGit(t, baseAgent.request.Workspace, "rm", "--cached", "README.md")
						runRunnerGit(t, baseAgent.request.Workspace, "add", filepath.Join("README.md", "new-work.txt"))
					}
					if tc.untrackedTargetCollision {
						if agentObservedBase != newBase {
							t.Fatalf("untracked target collision rework started off current base: merge-base=%s want %s (HEAD=%s)", agentObservedBase, newBase, agentObservedHead)
						}
						if tc.untrackedTargetSymlink {
							if got := runRunnerGit(t, baseAgent.request.Workspace, "show", "HEAD:target-tracked.txt"); got != "symlink-dest.txt" {
								t.Fatalf("untracked target symlink collision HEAD:target-tracked.txt = %q, want symlink-dest.txt", got)
							}
							info, statErr := os.Lstat(filepath.Join(baseAgent.request.Workspace, "target-tracked.txt"))
							if statErr != nil {
								t.Fatalf("lstat target-tracked.txt: %v", statErr)
							}
							if !info.Mode().IsRegular() {
								t.Fatalf("untracked target symlink collision mode = %v, want regular file", info.Mode())
							}
							if got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "symlink-dest.txt")); got != "symlink target original\n" {
								t.Fatalf("untracked target symlink collision overwrote symlink destination: %q", got)
							}
							if got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "target-tracked.txt")); got != "local untracked bytes\n" {
								t.Fatalf("untracked target collision lost local untracked bytes: %q", got)
							}
							if !strings.Contains(baseAgent.request.Prompt, "target-tracked.txt") || !strings.Contains(baseAgent.request.Prompt, "Target base SHA: "+newBase) {
								t.Fatalf("untracked target collision prompt missing conflict details: %q", baseAgent.request.Prompt)
							}
							runRunnerGit(t, baseAgent.request.Workspace, "add", "target-tracked.txt")
						} else if tc.untrackedTargetPathspec {
							if got := runRunnerGit(t, baseAgent.request.Workspace, "show", "HEAD:"+pathspecCollisionName); got != "upstream pathspec tracked bytes\n" {
								t.Fatalf("untracked target pathspec collision HEAD:%s = %q, want upstream pathspec tracked bytes", pathspecCollisionName, got)
							}
							if got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, pathspecCollisionName)); got != "local pathspec untracked bytes\n" {
								t.Fatalf("untracked target pathspec collision lost %s bytes: %q", pathspecCollisionName, got)
							}
							if got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "draft")); got != "local draft untracked bytes\n" {
								t.Fatalf("untracked target pathspec collision lost draft bytes: %q", got)
							}
							if !strings.Contains(baseAgent.request.Prompt, pathspecCollisionName) || !strings.Contains(baseAgent.request.Prompt, "Target base SHA: "+newBase) {
								t.Fatalf("untracked target pathspec collision prompt missing conflict details: %q", baseAgent.request.Prompt)
							}
							runRunnerGit(t, baseAgent.request.Workspace, "--literal-pathspecs", "add", "--", pathspecCollisionName, "draft")
						} else if tc.untrackedTargetEncoded {
							if got := runRunnerGit(t, baseAgent.request.Workspace, "show", "HEAD:encoded.u16"); got != "upstream encoded\n" {
								t.Fatalf("untracked target encoded collision HEAD:encoded.u16 = %q, want upstream encoded", got)
							}
							gotBytes, readErr := os.ReadFile(filepath.Join(baseAgent.request.Workspace, "encoded.u16"))
							if readErr != nil {
								t.Fatalf("read encoded.u16: %v", readErr)
							}
							if !bytes.Equal(gotBytes, localUTF16LE) {
								t.Fatalf("untracked target encoded collision encoded.u16 = %x, want raw UTF-16LE %x", gotBytes, localUTF16LE)
							}
							if !strings.Contains(baseAgent.request.Prompt, "encoded.u16") || !strings.Contains(baseAgent.request.Prompt, "Target base SHA: "+newBase) {
								t.Fatalf("untracked target encoded collision prompt missing conflict details: %q", baseAgent.request.Prompt)
							}
							runRunnerGit(t, baseAgent.request.Workspace, "add", "encoded.u16")
						} else {
							if got := runRunnerGit(t, baseAgent.request.Workspace, "show", "HEAD:target-tracked.txt"); got != "upstream tracked bytes\n" {
								t.Fatalf("untracked target collision HEAD:target-tracked.txt = %q, want upstream tracked bytes", got)
							}
							if got := gitfixture.ReadFile(t, filepath.Join(baseAgent.request.Workspace, "target-tracked.txt")); got != "local untracked bytes\n" {
								t.Fatalf("untracked target collision lost local untracked bytes: %q", got)
							}
							if !strings.Contains(baseAgent.request.Prompt, "target-tracked.txt") || !strings.Contains(baseAgent.request.Prompt, "Target base SHA: "+newBase) {
								t.Fatalf("untracked target collision prompt missing conflict details: %q", baseAgent.request.Prompt)
							}
							runRunnerGit(t, baseAgent.request.Workspace, "add", "target-tracked.txt")
						}
					}
				}
				agent := &completingReworkAgent{resolvingReworkAgent: baseAgent, complete: complete}
				if tc.interruptAfterRebase {
					agent.failErr = errors.New("interrupted after rebase before phase publication")
					if tc.interruptAfterResolvedRebase {
						agent.onFail = func(req AgentTurnRequest) {
							if tc.resolveKeepingTargetWithCleanEdit {
								runRunnerGit(t, req.Workspace, "checkout", "--ours", "--", "phase-work.txt")
							} else {
								writeLocalProgressFile(t, req.Workspace, "phase-work.txt", "return \"two words\" // resolved conflict\n")
							}
							runRunnerGit(t, req.Workspace, "add", "phase-work.txt")
							runRunnerGit(t, req.Workspace, "-c", "commit.gpgsign=false", "-c", "core.editor=true", "rebase", "--continue")
						}
					} else if tc.skipConflictingRebase {
						agent.onFail = func(req AgentTurnRequest) {
							runRunnerGit(t, req.Workspace, "-c", "commit.gpgsign=false", "rebase", "--skip")
						}
					} else if tc.advanceAfterUnmergedStagedAdd {
						agent.onFail = func(req AgentTurnRequest) {
							if stages := strings.TrimSpace(runRunnerGit(t, req.Workspace, "ls-files", "--unmerged", "--", "README.md")); stages == "" {
								t.Fatalf("expected README.md to be unmerged in index before staging addition")
							}
							writeLocalProgressFile(t, req.Workspace, "staged-addition.txt", "newly staged addition\n")
							runRunnerGit(t, req.Workspace, "add", "staged-addition.txt")
							runRunnerGit(t, req.Workspace, "mv", "phase-work.txt", "renamed-phase-work.txt")
						}
					} else if tc.advanceAfterPausedRebase {
						agent.onFail = func(req AgentTurnRequest) {
							if tc.advanceAfterPausedUntrackedAtDeletedPath {
								if _, statErr := os.Stat(filepath.Join(req.Workspace, "deleted-on-target.txt")); !os.IsNotExist(statErr) {
									t.Fatalf("expected deleted-on-target.txt to be absent during paused rebase, stat err = %v", statErr)
								}
								writeLocalProgressFile(t, req.Workspace, "deleted-on-target.txt", "worker pending bytes at deleted path\n")
								if untracked := strings.TrimSpace(runRunnerGit(t, req.Workspace, "ls-files", "--others", "--exclude-standard", "--", "deleted-on-target.txt")); untracked != "deleted-on-target.txt" {
									t.Fatalf("expected deleted-on-target.txt to be untracked during paused rebase, got %q", untracked)
								}
								return
							}
							if tc.advanceAfterPausedDeleted {
								if rmErr := os.Remove(filepath.Join(req.Workspace, "phase-work.txt")); rmErr != nil {
									t.Fatalf("remove conflicted phase-work.txt during paused rebase: %v", rmErr)
								}
								return
							}
							if tc.advanceAfterPausedUnstagedMatchHead {
								writeLocalProgressFile(t, req.Workspace, "phase-work.txt", "return \"twowords\"\n")
								return
							}
							if tc.advanceAfterPausedUnstaged {
								writeLocalProgressFile(t, req.Workspace, "phase-work.txt", "return \"two words\" // unstaged partial resolution\n")
								return
							}
							writeLocalProgressFile(t, req.Workspace, "phase-work.txt", "return \"two words\" // staged partial resolution\n")
							runRunnerGit(t, req.Workspace, "add", "phase-work.txt")
						}
					}
				}

				cfg := config.Default()
				cfg.Tracker.Kind = config.TrackerHubNative
				cfg.Gate.Run = "test -f phase-work.txt"
				if tc.dirtyConflictedSymlink {
					cfg.Gate.Run = "test -L phase-work.txt"
				} else if tc.advanceAfterUnmergedStagedAdd {
					cfg.Gate.Run = "test ! -e phase-work.txt && test -f renamed-phase-work.txt"
				}
				cfg.Gate.SecurityAudit.Enabled = false
				r, err := NewRunner(Dependencies{
					ProcessSource: emptyProcessSource,
					ProjectID:     priorScope.Project,
					Workflow:      config.Workflow{Config: cfg, Prompt: "Complete the issue"},
					Workspace:     backend,
					AgentBackend:  agent,
					Store:         newNativeSessionOwner(policy.Descriptor{}).client(runScope.Attempt),
					Logger:        slog.New(slog.DiscardHandler),
				})
				if err != nil {
					t.Fatal(err)
				}
				runReq := RunRequest{
					ProjectID:        priorScope.Project,
					Mode:             RunModeImplement,
					Issue:            issue,
					Execution:        exec,
					AttemptWorkspace: runScope,
				}
				if tc.interruptAfterRebase {
					firstRes, firstErr := r.Run(t.Context(), runReq)
					if firstErr == nil && firstRes.FinalState == FinalStateCompleted {
						t.Fatalf("expected first interrupted run to fail before publishing phase receipt, got %+v", firstRes)
					}
					if len(exec.recordedReceipts) != 0 {
						t.Fatalf("interrupted run unexpectedly recorded phase receipts: %+v", exec.recordedReceipts)
					}
					rebasedHead := strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "HEAD"))
					if rebasedHead == phaseHead {
						t.Fatalf("interrupted run did not rebase checkout beyond %s", phaseHead)
					}
					if got := strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "merge-base", "HEAD", newBase)); got != newBase {
						t.Fatalf("interrupted checkout %s does not descend from %s", rebasedHead, newBase)
					}
					if exec.continuation.LastPushed == nil || exec.continuation.LastPushed.HeadSHA != phaseHead {
						t.Fatalf("expected original receipt %s to remain authoritative, got %+v", phaseHead, exec.continuation.LastPushed)
					}
					if tc.interruptAfterResolvedRebase {
						if sym := strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "symbolic-ref", "--quiet", "HEAD")); sym != "refs/heads/"+seedInfo.Branch {
							t.Fatalf("expected completed conflicting rebase on branch %s, got %q", seedInfo.Branch, sym)
						}
						wantBeforeRetry := "return \"two words\" // resolved conflict\n"
						if tc.resolveKeepingTargetWithCleanEdit {
							wantBeforeRetry = "return \"twowords\"\n"
						}
						if got := gitfixture.ReadFile(t, filepath.Join(seedInfo.Path, "phase-work.txt")); got != wantBeforeRetry {
							t.Fatalf("completed conflicting rebase missing resolved content before retry: got %q, want %q", got, wantBeforeRetry)
						}
					}
					if tc.skipConflictingRebase {
						if sym := strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "symbolic-ref", "--quiet", "HEAD")); sym != "refs/heads/"+seedInfo.Branch {
							t.Fatalf("expected skipped conflicting rebase on branch %s, got %q", seedInfo.Branch, sym)
						}
						if rebasedHead != newBase {
							t.Fatalf("expected skipped conflicting rebase HEAD %s to equal target %s", rebasedHead, newBase)
						}
						if _, statErr := os.Stat(filepath.Join(seedInfo.Path, "extra-work.txt")); !os.IsNotExist(statErr) {
							t.Fatalf("expected skipped conflicting rebase to drop extra-work.txt, stat err = %v", statErr)
						}
					}
					if tc.advanceAfterPausedRebase {
						writeLocalProgressFile(t, source, "target-b.txt", "target b content\n")
						if tc.advanceAfterPausedCleanRebase {
							runRunnerGit(t, source, "rm", "phase-work.txt")
							runRunnerGit(t, source, "add", "target-b.txt")
						} else if tc.advanceAfterPausedUnstagedMatchHead {
							runRunnerGit(t, source, "add", "target-b.txt")
						} else {
							writeLocalProgressFile(t, source, "phase-work.txt", "return \"twowordsv2\"\n")
							runRunnerGit(t, source, "add", "target-b.txt", "phase-work.txt")
						}
						runRunnerGit(t, source, "commit", "-m", "advance target branch to B")
						runRunnerGit(t, source, "push", "origin", "main")
						newBase = strings.TrimSpace(runRunnerGit(t, remote, "rev-parse", "refs/heads/main"))
					}
					if tc.advanceAfterUnmergedStagedAdd {
						writeLocalProgressFile(t, source, "target-b.txt", "target b content\n")
						writeLocalProgressFile(t, source, "README.md", "upstream conflicting readme v2\n")
						runRunnerGit(t, source, "add", "target-b.txt", "README.md")
						runRunnerGit(t, source, "commit", "-m", "advance target branch to B")
						runRunnerGit(t, source, "push", "origin", "main")
						newBase = strings.TrimSpace(runRunnerGit(t, remote, "rev-parse", "refs/heads/main"))
					}
				}
				result, err := r.Run(t.Context(), runReq)
				if tc.skipConflictingRebase {
					if !errors.Is(err, workspace.ErrItemPhaseSource) || agent.calls != 1 {
						t.Fatalf("skipped conflicting rebase err=%v calls=%d, want ErrItemPhaseSource and 1 call (never handed to agent on retry)", err, agent.calls)
					}
					if got := strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "HEAD")); got != newBase {
						t.Fatalf("skipped conflicting rebase mutated HEAD from %s to %s", newBase, got)
					}
					return
				}
				if tc.retainedLostLocal || tc.retainedPatchIDMismatch || tc.divergentPublishedChange {
					if !errors.Is(err, workspace.ErrItemPhaseSource) || agent.calls != 0 {
						t.Fatalf("retained divergent checkout err=%v calls=%d, want ErrItemPhaseSource and 0 calls", err, agent.calls)
					}
					wantHead := oldBase
					if tc.retainedPatchIDMismatch {
						wantHead = divergentHead
					} else if tc.divergentPublishedChange {
						wantHead = phaseHead
					}
					if got := strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "HEAD")); got != wantHead {
						t.Fatalf("retained divergent checkout mutated HEAD from %s to %s", wantHead, got)
					}
					return
				}
				if tc.staleFence {
					if !errors.Is(err, ErrExecutionAuthorityUnavailable) || agent.calls != 0 {
						t.Fatalf("stale fence err=%v calls=%d, want ErrExecutionAuthorityUnavailable and 0 calls", err, agent.calls)
					}
					if got := strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "HEAD")); got != phaseHead {
						t.Fatalf("stale fence mutated checkout HEAD from %s to %s", phaseHead, got)
					}
					return
				}
				if tc.untrackedTargetEmbeddedRepo {
					var prepErr *workspace.ReworkPreparationError
					if !errors.Is(err, ErrWorkspacePreparation) || !errors.As(err, &prepErr) || prepErr.Reason != workspace.ReworkPreparationDirtyWorktree || agent.calls != 0 {
						t.Fatalf("embedded repo collision err=%v calls=%d, want ErrWorkspacePreparation(dirty_worktree) and 0 calls", err, agent.calls)
					}
					if got := strings.TrimSpace(runRunnerGit(t, seedInfo.Path, "rev-parse", "HEAD")); got != phaseHead {
						t.Fatalf("embedded repo refusal mutated checkout HEAD from %s to %s", phaseHead, got)
					}
					nestedDir := filepath.Join(seedInfo.Path, "nested")
					if got := strings.TrimSpace(runRunnerGit(t, nestedDir, "rev-parse", "HEAD")); got != nestedRepoHead {
						t.Fatalf("embedded repo HEAD = %q, want %q", got, nestedRepoHead)
					}
					if got := runRunnerGit(t, nestedDir, "show", "HEAD:committed.txt"); got != "nested committed bytes\n" {
						t.Fatalf("embedded repo committed.txt = %q, want nested committed bytes", got)
					}
					if got := gitfixture.ReadFile(t, filepath.Join(nestedDir, "dirty.txt")); got != "nested dirty bytes\n" {
						t.Fatalf("embedded repo dirty.txt = %q, want nested dirty bytes", got)
					}
					return
				}
				if err != nil || result.FinalState != FinalStateCompleted {
					t.Fatalf("Run() result=%+v err=%v", result, err)
				}
				if agent.calls != tc.wantAgentCalls {
					t.Fatalf("agent calls = %d, want %d (next phase %s)", agent.calls, tc.wantAgentCalls, tc.wantNextPhase)
				}
				if len(exec.validations) != 1 || exec.validations[0].ExitCode != 0 || exec.validations[0].Command != cfg.Gate.Run {
					t.Fatalf("gate validations = %+v, want 1 passing %q receipt", exec.validations, cfg.Gate.Run)
				}
				checkIssue := runworkspace.Issue(priorScope.Project, issue)
				checkIssue.AttemptWorkspace = runScope
				finalInfo, err := backend.Existing(checkIssue)
				if err != nil {
					t.Fatal(err)
				}
				finalHead := strings.TrimSpace(runRunnerGit(t, finalInfo.Path, "rev-parse", "HEAD"))
				finalTree := strings.TrimSpace(runRunnerGit(t, finalInfo.Path, "rev-parse", "HEAD^{tree}"))
				if tc.wantOnNewBase {
					if agentObservedBase != newBase {
						t.Fatalf("selected base = %s, want current base %s", agentObservedBase, newBase)
					}
					if agentObservedHead == phaseHead {
						t.Fatalf("rework started on stale phase commit %s instead of rebasing onto %s", phaseHead, newBase)
					}
					if got := strings.TrimSpace(runRunnerGit(t, finalInfo.Path, "merge-base", "HEAD", newBase)); got != newBase {
						t.Fatalf("final head %s does not descend from current base %s (merge-base=%s)", finalHead, newBase, got)
					}
					if tc.targetPatchIDMismatch {
						wantPhaseContent := phaseContent
						if tc.interruptAfterResolvedRebase {
							wantPhaseContent = "return \"two words\" // resolved conflict\n"
							if tc.resolveKeepingTargetWithCleanEdit {
								wantPhaseContent = "return \"twowords\"\n"
							}
						} else if tc.dirtyConflictedSymlink {
							wantPhaseContent = "saved-symlink-target.txt"
						} else if tc.advanceAfterPausedCleanRebase {
							wantPhaseContent = "return \"twowords\"\n"
						}
						if got := runRunnerGit(t, finalInfo.Path, "show", finalHead+":phase-work.txt"); got != wantPhaseContent {
							t.Fatalf("final head %s lost checkpoint literal: got %q, want %q", finalHead, got, wantPhaseContent)
						}
					}
					if got := runRunnerGit(t, finalInfo.Path, "show", finalHead+":repair.md"); got != "resolved\n" {
						t.Fatalf("implement rework output missing from final head %s: %q", finalHead, got)
					}
					if tc.interveningOldBaseCommit {
						if got := runRunnerGit(t, finalInfo.Path, "show", finalHead+":intervening-work.txt"); got != "intervening commit on old base\n" {
							t.Fatalf("intervening old-base commit missing from final head %s: %q", finalHead, got)
						}
					}
					if tc.dirtyPendingEdit {
						if got := runRunnerGit(t, finalInfo.Path, "show", finalHead+":README.md"); got != "pending local edit\n" {
							t.Fatalf("pending edit missing from final head %s: %q", finalHead, got)
						}
					}
					if tc.dirtyTrackedDirReplacedBySymlink {
						if got := runRunnerGit(t, finalInfo.Path, "show", finalHead+":dest/child.txt"); got != "symlink destination original\n" {
							t.Fatalf("final head %s modified symlink destination dest/child.txt: %q", finalHead, got)
						}
						if got := runRunnerGit(t, finalInfo.Path, "show", finalHead+":outer/child.txt"); got != "saved child pending edit\n" {
							t.Fatalf("final head %s lost saved child edit: %q", finalHead, got)
						}
					}
					if tc.advanceAfterPausedUntrackedAtDeletedPath {
						if got := runRunnerGit(t, finalInfo.Path, "show", finalHead+":deleted-on-target.txt"); got != "worker pending bytes at deleted path\n" {
							t.Fatalf("final head %s lost untracked pending bytes at target-deleted path: got %q, want %q", finalHead, got, "worker pending bytes at deleted path\n")
						}
					}
					if tc.advanceAfterUnmergedStagedAdd {
						if got := runRunnerGit(t, finalInfo.Path, "show", finalHead+":renamed-phase-work.txt"); got != phaseContent {
							t.Fatalf("final head %s lost staged rename destination: got %q, want %q", finalHead, got, phaseContent)
						}
						if got := strings.TrimSpace(runRunnerGit(t, finalInfo.Path, "ls-tree", "--name-only", finalHead, "--", "phase-work.txt")); got != "" {
							t.Fatalf("final head %s retained staged rename source phase-work.txt: %q", finalHead, got)
						}
					}
					if len(exec.recordedReceipts) < 2 || exec.recordedReceipts[0].Phase != tc.wantNextPhase || exec.recordedReceipts[0].HeadSHA != finalHead || exec.recordedReceipts[0].TreeSHA != finalTree {
						t.Fatalf("recordedReceipts = %+v, want first phase %q on head=%s tree=%s", exec.recordedReceipts, tc.wantNextPhase, finalHead, finalTree)
					}
					if last := exec.recordedReceipts[len(exec.recordedReceipts)-1]; last.Phase != "project_gate" || last.HeadSHA != finalHead || last.TreeSHA != finalTree {
						t.Fatalf("last recorded receipt = %+v, want project_gate on head=%s tree=%s", last, finalHead, finalTree)
					}
					if exec.validations[0].HeadSHA != finalHead || exec.validations[0].TreeSHA != finalTree {
						t.Fatalf("gate validation source = (%s, %s), want (%s, %s)", exec.validations[0].HeadSHA, exec.validations[0].TreeSHA, finalHead, finalTree)
					}
				} else {
					if finalHead != phaseHead {
						t.Fatalf("ordinary resume changed restored phase head from %s to %s", phaseHead, finalHead)
					}
					if got := strings.TrimSpace(runRunnerGit(t, finalInfo.Path, "merge-base", "HEAD", oldBase)); got != oldBase {
						t.Fatalf("ordinary resume lost original base %s (got %s)", oldBase, got)
					}
					if tc.supersededLandingRefusal {
						if got := strings.TrimSpace(runRunnerGit(t, finalInfo.Path, "merge-base", "HEAD", newBase)); got != newBase {
							t.Fatalf("superseded landing refusal resume lost rebased base %s (got %s)", newBase, got)
						}
					}
					if exec.validations[0].HeadSHA != phaseHead || exec.validations[0].TreeSHA != phaseTree {
						t.Fatalf("ordinary resume gate validation source = (%s, %s), want (%s, %s)", exec.validations[0].HeadSHA, exec.validations[0].TreeSHA, phaseHead, phaseTree)
					}
					if len(exec.recordedReceipts) == 0 {
						t.Fatalf("ordinary resume recorded no phase receipts, want %q on %s", tc.wantNextPhase, phaseHead)
					}
					firstExecutedPhase := "project_gate"
					if agent.calls > 0 {
						firstExecutedPhase = "implement"
					}
					if firstExecutedPhase != tc.wantNextPhase {
						t.Fatalf("first executed phase = %q, want %q", firstExecutedPhase, tc.wantNextPhase)
					}
					gateReceipt := exec.recordedReceipts[len(exec.recordedReceipts)-1]
					if gateReceipt.Phase != tc.wantNextPhase || gateReceipt.HeadSHA != phaseHead || gateReceipt.TreeSHA != phaseTree {
						t.Fatalf("ordinary resume gate receipt = %+v (all=%+v), want phase %q on head=%s tree=%s", gateReceipt, exec.recordedReceipts, tc.wantNextPhase, phaseHead, phaseTree)
					}
				}
			})
		}
	})
}

func encodeRunnerUTF16LE(s string) []byte {
	out := make([]byte, len(s)*2)
	for i := range len(s) {
		out[i*2] = s[i]
		out[i*2+1] = 0
	}
	return out
}
