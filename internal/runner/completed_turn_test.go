package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/runner/phaserecovery"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/failureattribution"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type completedExecutionWorkspace struct {
	retainedExecutionWorkspace
	finalized         bool
	validationDelay   time.Duration
	validationExit    int
	validationOutput  string
	finalizationErr   error
	finalizationBase  string
	onFinalize        func()
	onValidation      func()
	validationCalls   int
	finalizationCalls int
}

func (*completedExecutionWorkspace) Use(ctx context.Context, _ workspace.Issue) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return func() {}, nil
}

func (w *completedExecutionWorkspace) Head(context.Context, workspace.Info, workspace.Issue) (string, error) {
	return w.recoveryStates[0].HeadSHA, nil
}

func (w *completedExecutionWorkspace) RunReviewCommand(ctx context.Context, _ workspace.Info, issue workspace.Issue, command string) (gate.CommandResult, error) {
	w.validationCalls++
	if w.onValidation != nil {
		w.onValidation()
	}
	time.Sleep(w.validationDelay)
	started := time.Now()
	return gate.CommandResult{Command: command, HeadSHA: issue.PullRequestHeadSHA, TreeSHA: strings.Repeat("a", 40), ExitCode: w.validationExit, DurationNS: int64(time.Second), Evidence: &gate.CommandEvidence{Checks: []gate.CheckObservation{{Scope: "internalexample", Command: "go test internalexample", HeadSHA: strings.Repeat("c", 40), TreeSHA: strings.Repeat("a", 40), ExitCode: w.validationExit, StartedAt: started, FinishedAt: started.Add(time.Second), DurationNS: int64(time.Second)}}}, Output: w.validationOutput}, ctx.Err()
}

func (w *completedExecutionWorkspace) FinalizeNativeWork(ctx context.Context, _ workspace.Info, _ workspace.Issue, validate func(context.Context) error) (string, error) {
	w.finalizationCalls++
	w.finalized = true
	if w.finalizationErr != nil {
		return "", w.finalizationErr
	}
	if w.onFinalize != nil {
		w.onFinalize()
	}
	return w.finalizationBase, validate(ctx)
}

func (w *completedExecutionWorkspace) DiffStat(ctx context.Context, info workspace.Info, issue workspace.Issue) (workspace.DiffStat, error) {
	if err := ctx.Err(); err != nil {
		return workspace.DiffStat{}, err
	}
	return w.fakeWorkspaceBackend.DiffStat(ctx, info, issue)
}

type finalizingDiffExecution struct {
	finalizingTestExecution
	diffSource AttemptDiffSource
}

func (e *finalizingDiffExecution) SetDiffSource(source AttemptDiffSource) {
	e.diffSource = source
}

func TestCompletedNativeFinalizationDiff(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		commit        bool
		newBase       bool
		implicitBase  bool
		missingIndex  bool
		mergeAdvanced bool
	}{
		{name: "host commit replaces the precommit diff", commit: true},
		{name: "implicit base survives the host commit", commit: true, implicitBase: true},
		{name: "no commit rework replaces an older diff"},
		{name: "finalized base survives workspace cleanup", commit: true, newBase: true},
		{name: "finalized diff does not need the worktree index", commit: true, missingIndex: true},
		{name: "merge advances the finalized phase head", mergeAdvanced: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			directory := initRunnerSourceRepo(t)
			base := strings.TrimSpace(runRunnerGit(t, directory, "rev-parse", "HEAD"))
			attemptDiffFile(t, directory, "implementation.go", "package example\n")
			runRunnerGit(t, directory, "add", "implementation.go")
			backend := &completedExecutionWorkspace{retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: directory}, recoveryStates: []workspace.RecoveryState{{HeadSHA: base}}}}}
			commit := func() {
				runRunnerGit(t, directory, "commit", "-m", "implement")
				backend.recoveryStates[0].HeadSHA = strings.TrimSpace(runRunnerGit(t, directory, "rev-parse", "HEAD"))
				if test.missingIndex {
					index := filepath.Join(directory, ".git", "index")
					if err := os.Rename(index, index+".saved"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(index, 0o700); err != nil {
						t.Fatal(err)
					}
				}
			}
			if test.commit {
				backend.onFinalize = commit
			} else {
				commit()
			}
			if test.newBase {
				backend.finalizationBase = base
			}
			execution := &finalizingDiffExecution{diffSource: func(context.Context) (tracker.AttemptDiffRequest, bool) {
				return tracker.AttemptDiffRequest{BaseSHA: base, HeadSHA: base}, true
			}}
			r := attemptDiffRunner()
			r.workspace, r.afterRunTimeout = backend, time.Minute
			r.now = time.Now
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			request := RunRequest{Execution: execution, finalizeNativeWork: true}
			issue := workspace.Issue{BaseRef: base}
			if test.mergeAdvanced {
				previous := tracker.NativeCheckpoint{HeadSHA: backend.recoveryStates[0].HeadSHA, WorktreeState: "unpushed"}
				remoteCheckpoint(&previous)
				execution.recovery.Attempts = []tracker.NativeAttempt{{Checkpoint: &previous}}
				runRunnerGit(t, directory, "commit", "--allow-empty", "-m", "retain phase history")
				backend.recoveryStates[0].HeadSHA = strings.TrimSpace(runRunnerGit(t, directory, "rev-parse", "HEAD"))
				backend.recoveryStates[0].UnpushedCommits = 1
				request.phaseReceipts = true
				request.publishedPhaseSource = &workspace.PhaseSource{HeadSHA: backend.recoveryStates[0].HeadSHA}

			}
			if test.implicitBase {
				issue.BaseRef = ""
				r.setAttemptDiffSource(ctx, &request, execution, backend.info, issue)
			}
			if err := r.afterExecution(ctx, request, backend, backend.info, issue, AgentResume{}, true); err != nil {
				t.Fatal(err)
			}
			if backend.afterRun == test.mergeAdvanced || execution.checkpoint == nil {
				t.Fatal("finalization did not checkpoint and clean up")
			}
			if test.mergeAdvanced {
				runRunnerGit(t, directory, "commit", "--allow-empty", "-m", "move after finalization")
				moved := strings.TrimSpace(runRunnerGit(t, directory, "rev-parse", "HEAD"))
				if diff, available := execution.diffSource(ctx); available || diff.HeadSHA != moved {
					t.Fatalf("a moved checkout must report the observed head without a diff: head=%s available=%t", diff.HeadSHA, available)
				}
			}
			if err := os.Rename(directory, filepath.Join(t.TempDir(), "cleaned")); err != nil {
				t.Fatal(err)
			}
			diff, ok := execution.diffSource(ctx)
			if test.mergeAdvanced {
				if ok {
					t.Fatal("cleanup restored the superseded diff")
				}
				return
			}
			if !ok || diff.HeadSHA != execution.checkpoint.HeadSHA || diff.HeadSHA == base || diff.BaseSHA != base || len(diff.Files) != 1 || diff.Files[0].Path != "implementation.go" {
				t.Fatalf("final diff did not survive cleanup at the verified checkpoint: diff=%+v available=%t checkpoint=%+v", diff, ok, execution.checkpoint)
			}
		})
	}
}

type finalizingTestExecution struct {
	audit                      *tracker.SecurityAuditReview
	providerCompletedAt        time.Time
	operation                  string
	operationPending           bool
	operationError             error
	operationProviderCompleted bool
	artifactExecutionProbe
	published        bool
	publicationDelay time.Duration
	validatorDelay   time.Duration
	observeLanding   bool
	landingObserved  bool
	onPublication    func()
	validation       *gate.CommandResult
	disposition      *tracker.NativeDisposition
	heartbeatMu      sync.Mutex
	heartbeats       []tracker.NativeRuntimeObservation
}

func (e *finalizingTestExecution) ObserveRuntime(ctx context.Context, observation tracker.NativeRuntimeObservation) error {
	if !observation.HeartbeatAt.IsZero() {
		e.heartbeatMu.Lock()
		if observation.Phase == "" && len(e.heartbeats) > 0 {
			observation.Phase = e.heartbeats[len(e.heartbeats)-1].Phase
		}
		e.heartbeats = append(e.heartbeats, observation)
		e.heartbeatMu.Unlock()
	}
	return e.testExecution.ObserveRuntime(ctx, observation)
}

func (e *finalizingTestExecution) ProviderCompleted(at time.Time) {
	if e.providerCompletedAt.IsZero() {
		e.providerCompletedAt = at
	}
}
func (e *finalizingTestExecution) HostOperation(operation string, _ time.Time, err error, pending bool) {
	e.operation = operation
	e.operationPending = pending
	e.operationError = err
	e.operationProviderCompleted = !e.providerCompletedAt.IsZero()
}

func (e *finalizingTestExecution) RecordSourceValidation(ctx context.Context, result gate.CommandResult) error {
	if err := e.Validate(ctx); err != nil {
		return err
	}
	e.validation = &result
	return nil
}

func (e *finalizingTestExecution) FinalizeArtifacts(ctx context.Context, path string) error {
	if err := e.Validate(ctx); err != nil {
		return err
	}
	return e.artifactExecutionProbe.FinalizeArtifacts(ctx, path)
}

func (e *finalizingTestExecution) Validate(ctx context.Context) error {
	return errors.Join(e.validateErr, ctx.Err())
}

func (e *finalizingTestExecution) Checkpoint(ctx context.Context, checkpoint tracker.NativeCheckpoint) error {
	if err := e.Validate(ctx); err != nil {
		return err
	}
	return e.testExecution.Checkpoint(ctx, checkpoint)
}

func (e *finalizingTestExecution) PrepareFinish(ctx context.Context, outcome, message string, _ *tracker.NativeTerminalFailure) error {
	time.Sleep(e.publicationDelay)
	if e.onPublication != nil {
		e.onPublication()
	}
	if err := e.Validate(ctx); err != nil {
		return err
	}
	e.disposition = NativeDispositionFromMessage(message)
	if outcome == "succeeded" && (e.disposition == nil || e.disposition.Status != "blocked") {
		if !e.finalized || e.checkpoint == nil {
			return errors.New("publication preceded artifact and checkpoint recording")
		}
		e.published = true
	}
	return nil
}

func (e *finalizingTestExecution) NativeChange() *NativeChange {
	if e.audit != nil && e.published {
		return &NativeChange{SecurityAudit: e.audit}
	}
	if !e.observeLanding || !e.published {
		return nil
	}
	return &NativeChange{Landing: &NativeLanding{Landed: true, HeadSHA: "completed-head"}}
}

func (e *finalizingTestExecution) StartLanding(ctx context.Context, _ int64, _ uint64) error {
	return e.Validate(ctx)
}

func (e *finalizingTestExecution) ObserveLanding(ctx context.Context, _ NativeLanding) error {
	if err := e.Validate(ctx); err != nil {
		return err
	}
	e.landingObserved = true
	return nil
}

func (e *finalizingTestExecution) ValidatorVersion(ctx context.Context) (NativeValidation, error) {
	time.Sleep(e.validatorDelay)
	return NativeValidation{}, e.Validate(ctx)
}

func (*finalizingTestExecution) RecordValidator(context.Context, gate.ValidatorResult) error {
	return nil
}

func (e *finalizingTestExecution) Finish(ctx context.Context, outcome string) error {
	if err := e.Validate(ctx); err != nil {
		return err
	}
	return e.testExecution.Finish(ctx, outcome)
}

type completedTurnBackend struct {
	fakeCodexClient
	beforeTurn func(AgentTurnRequest)
	afterTurn  func()
	verifyErr  error
}

type retryStepExecution struct {
	*finalizingTestExecution
	steps           []tracker.NativeStepReceipt
	failPublication bool
	failCheckpoint  bool
	failValidation  bool
}

func (e *retryStepExecution) PrepareFinish(ctx context.Context, outcome, message string, failure *tracker.NativeTerminalFailure) error {
	if outcome == "succeeded" && e.failPublication {
		return errors.New("publication unavailable")
	}
	return e.finalizingTestExecution.PrepareFinish(ctx, outcome, message, failure)
}

func (e *retryStepExecution) Checkpoint(ctx context.Context, checkpoint tracker.NativeCheckpoint) error {
	if e.failCheckpoint && len(e.steps) > 0 {
		return errors.New("checkpoint unavailable")
	}
	return e.finalizingTestExecution.Checkpoint(ctx, checkpoint)
}

func (e *retryStepExecution) RecordSourceValidation(ctx context.Context, result gate.CommandResult) error {
	if e.failValidation {
		return errors.New("validation publication unavailable")
	}
	return e.finalizingTestExecution.RecordSourceValidation(ctx, result)
}

func (e *retryStepExecution) RecordStep(_ context.Context, receipt tracker.NativeStepReceipt) error {
	for i := range e.steps {
		if e.steps[i].Step == receipt.Step {
			e.steps[i] = receipt
			return nil
		}
	}
	e.steps = append(e.steps, receipt)
	return nil
}

func (e *retryStepExecution) Step(ctx context.Context, binding tracker.NativeStepReceipt) (tracker.NativeStepReceipt, error) {
	for _, receipt := range e.steps {
		if receipt.Matches(binding) {
			return receipt, nil
		}
	}
	for _, attempt := range e.recovery.Attempts {
		for _, receipt := range attempt.Steps {
			if receipt.Matches(binding) {
				return receipt, e.RecordStep(ctx, receipt)
			}
		}
	}
	return tracker.NativeStepReceipt{}, nil
}

func TestNativeCompletedTurnRetry(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, stage                                 string
		changedSource, changedPolicy, changedReview bool
		rejectedGate, rejectedReview                bool
		independentGate                             bool
		repeatedRefusal                             bool
		turns, commits, validations                 int
	}{
		{name: "commit", stage: "commit", turns: 1, commits: 2},
		{name: "publication", stage: "publication", turns: 1, commits: 1},
		{name: "repeated publication refusal on unchanged source", stage: "publication", repeatedRefusal: true, turns: 1, commits: 1},
		{name: "checkpoint recovery", stage: "checkpoint_recovery", turns: 1, commits: 1},
		{name: "validation publication", stage: "validation", turns: 1, commits: 1, validations: 1},
		{name: "changed source", stage: "publication", changedSource: true, turns: 2, commits: 2},
		{name: "changed policy", stage: "publication", changedPolicy: true, turns: 2, commits: 2},
		{name: "changed review state", stage: "publication", changedReview: true, turns: 2, commits: 2},
		{name: "rejected gate", stage: "publication", rejectedGate: true, turns: 2, commits: 2},
		{name: "independent gate resumes finalization", stage: "publication", independentGate: true, turns: 1, commits: 2, validations: 1},
		{name: "rejected review", stage: "publication", rejectedReview: true, turns: 2, commits: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			message := "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
			backend := &completedExecutionWorkspace{retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Branch: "native"}, recoveryStates: []workspace.RecoveryState{{HeadSHA: "completed-head", WorkspaceFingerprint: "completed-digest", DiffStat: workspace.DiffStat{TreeSHA: strings.Repeat("a", 40)}}}}}}
			var independentBase string
			if test.independentGate {
				source := initRunnerSourceRepo(t)
				independentBase = strings.TrimSpace(runRunnerGit(t, source, "rev-parse", "HEAD"))
				attemptDiffFile(t, source, "example.txt", "changed source")
				runRunnerGit(t, source, "add", "example.txt")
				runRunnerGit(t, source, "commit", "-m", "Change source")
				backend.recoveryStates[0].HeadSHA = strings.TrimSpace(runRunnerGit(t, source, "rev-parse", "HEAD"))
			}
			backend.finalizationBase = "finalized-base"
			if test.stage == "commit" {
				backend.finalizationErr = errors.New("finalization unavailable")
			}
			agent := &fakeCodexClient{updates: []AgentUpdate{{Type: AgentUpdateMessageDelta, Delta: message}, {Type: AgentUpdateTurnCompleted, Status: "completed"}}}
			cfg := config.Config{}
			if test.validations > 0 {
				cfg.Gate.Run = "make check"
			}
			r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: cfg, Prompt: "Complete the native issue"}, Workspace: backend, AgentBackend: agent})
			if err != nil {
				t.Fatal(err)
			}
			first := &retryStepExecution{finalizingTestExecution: &finalizingTestExecution{}}
			first.failPublication = test.stage == "publication"
			first.failCheckpoint = test.stage == "checkpoint_recovery"
			first.failValidation = test.stage == "validation"
			request := RunRequest{Execution: first, Issue: connector.Issue{ID: "native", Identifier: "native#1"}, Mode: RunModeImplement}
			if _, err := r.Run(t.Context(), request); err == nil {
				t.Fatal("post-agent failure succeeded")
			} else if failure := nativeTerminalFailure(err, time.Now(), false); failure.Stage != test.stage {
				t.Fatalf("terminal failure = %+v, want stage %s", failure, test.stage)
			}
			backend.finalizationErr = nil
			second := &retryStepExecution{finalizingTestExecution: &finalizingTestExecution{}}
			second.recovery.Attempts = []tracker.NativeAttempt{{NativeRunData: tracker.NativeRunData{AttemptID: "first", CompletionBody: message, Steps: first.steps}, Status: "failed", Checkpoint: first.checkpoint}}
			if test.changedSource {
				backend.recoveryStates[0].WorkspaceFingerprint = "changed-digest"
			}
			if test.changedPolicy {
				second.recovery.Lease.PolicyID = "changed-policy"
			}
			if test.changedReview {
				second.recovery.Discussion = []tracker.NativeComment{{ID: "human-feedback", Actor: tracker.Actor{Kind: "human"}, Body: "Revise the implementation"}}
			}
			if test.rejectedGate {
				second.recovery.Attempts[0].FencingToken = 1
				second.recovery.Attempts[0].Runtime = &tracker.NativeRuntimeObservation{Validation: &gate.CommandResult{ExitCode: 1}}
			}
			if test.independentGate {
				diagnostic := "source.go:4:2: independent failure"
				base := &failureattribution.Observation{Command: "make check", HeadSHA: independentBase, ExitCode: 1, Output: diagnostic, Complete: true}
				command := &gate.CommandResult{Command: base.Command, HeadSHA: backend.recoveryStates[0].HeadSHA, ExitCode: 1, Output: diagnostic, FinishedAt: time.Now(), BaseReproduction: base}
				gate.NormalizeCommandAttribution(independentBase, command.HeadSHA, command)
				second.recovery.Attempts[0].FencingToken = 1
				second.recovery.Attempts[0].Runtime = &tracker.NativeRuntimeObservation{Validation: command, RepairDependencies: []tracker.NativeWorkItemID{"wi_repair"}}
				second.recovery.Issue.DependencyReady = true
				second.recovery.Issue.Blockers = []tracker.NativeDependency{{ID: "wi_repair", State: "Done", Terminal: true}}
			}
			if test.rejectedReview {
				second.recovery.ChangeDetail = &tracker.ChangeDetail{Reviews: []tracker.ChangeReview{{ID: "review-rejected", Decision: "changes_requested"}}}
			}
			if test.repeatedRefusal {
				second.failPublication = true
				request.Execution = second
				if _, err := r.Run(t.Context(), request); err == nil || agent.calls != 1 || backend.finalizationCalls != 1 {
					t.Fatalf("repeated refusal reran completed work: error=%v provider turns=%d commits=%d", err, agent.calls, backend.finalizationCalls)
				}
				third := &retryStepExecution{finalizingTestExecution: &finalizingTestExecution{}}
				third.recovery.Attempts = []tracker.NativeAttempt{{NativeRunData: tracker.NativeRunData{AttemptID: "second", CompletionBody: message, Steps: second.steps}, Status: "failed", Checkpoint: second.checkpoint}}
				second = third
			}
			request.Execution = second
			result, err := r.Run(t.Context(), request)
			if err != nil || result.FinalState != FinalStateCompleted || !second.published || agent.calls != test.turns || backend.finalizationCalls != test.commits || test.validations > 0 && backend.validationCalls != test.validations {
				t.Fatalf("retry error=%v state=%s published=%t provider turns=%d commits=%d validations=%d", err, result.FinalState, second.published, agent.calls, backend.finalizationCalls, backend.validationCalls)
			}
			for _, receipt := range second.steps {
				if receipt.Source.Storage == "local_only" && receipt.Source.BaseSHA != "" {
					t.Fatal("a finalized base changed checkpoint storage identity")
				}
				if receipt.Step == "commit" && receipt.FinalizedBaseSHA != "finalized-base" {
					t.Fatal("commit receipt lost the finalization result")
				}
			}
			if test.rejectedGate {
				recovery := second.recovery
				recovery.Attempts = []tracker.NativeAttempt{{NativeRunData: tracker.NativeRunData{Steps: second.steps}}}
				if tracker.NativeStepReviewEpoch(recovery) != 1 || nativeTurnResumeAttempt(recovery) == nil {
					t.Fatal("a completed retry lost the gate rejection revision when older history disappeared")
				}
			}
		})
	}
}

type restoredRebaseWorkspace struct {
	*completedExecutionWorkspace
	lostInspection       bool
	retainedAfterTimeout bool
}

func (w *restoredRebaseWorkspace) FinalizeNativeWork(ctx context.Context, info workspace.Info, issue workspace.Issue, validate func(context.Context) error) (string, error) {
	if w.finalizationCalls == 1 {
		w.recoveryStates[0].HeadSHA = "rebase-base"
		w.recoveryStates[0].WorkspaceFingerprint = "conflict-digest"
		w.finalizationErr = &workspace.SourceFinalizationIncomplete{Status: workspace.MergePrepareStatusConflict}
	}
	return w.completedExecutionWorkspace.FinalizeNativeWork(ctx, info, issue, validate)
}

func (w *restoredRebaseWorkspace) PrepareRework(context.Context, workspace.Info, workspace.Issue, workspace.MergePrepareOptions, func(context.Context) error) (workspace.MergePrepareResult, error) {
	if w.finalizationCalls == 2 {
		return workspace.MergePrepareResult{}, errors.New("rework preparation ran again over the restored conflict")
	}
	return workspace.MergePrepareResult{Status: workspace.MergePrepareStatusClean}, nil
}

func (*restoredRebaseWorkspace) VerifyReworkRecovery(context.Context, workspace.Info, workspace.Issue, string, string, workspace.RecoveryState) (bool, error) {
	return false, nil
}

type restoredRebaseExecution struct {
	*retryStepExecution
	source workspace.ChangeSource
}

func (*restoredRebaseExecution) SetChangeSource(func(context.Context, string, string) (tracker.ChangeSourceCapture, error)) {
}

func (e *restoredRebaseExecution) RecoverChangeSource(context.Context) (workspace.ChangeSource, error) {
	return e.source, nil
}

func (w *restoredRebaseWorkspace) PreserveIssue(ctx context.Context, issue workspace.Issue) (workspace.Preservation, error) {
	if w.finalizationCalls == 2 && w.lostInspection {
		return workspace.Preservation{Preserved: w.retainedAfterTimeout}, context.DeadlineExceeded
	}
	return w.completedExecutionWorkspace.PreserveIssue(ctx, issue)
}

func TestRecoveredIncompleteSourceReturnsToImplementation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		rebase     bool
		inspection bool
		retained   bool
	}{
		{name: "dirty source"},
		{name: "paused rebase", rebase: true},
		{name: "paused rebase with retention inspection timeout", rebase: true, inspection: true, retained: true},
		{name: "paused rebase without confirmed retention", rebase: true, inspection: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			testRecoveredIncompleteSource(t, test.rebase, test.inspection, test.retained)
		})
	}
}

func testRecoveredIncompleteSource(t *testing.T, rebase, lostInspection, retained bool) {
	t.Helper()
	info := workspace.Info{Path: t.TempDir(), Branch: "native"}
	dirty := workspace.RecoveryState{HeadSHA: "completed-head", WorkspaceFingerprint: "dirty-digest", TrackedPaths: []string{"example.go"}}
	backend := &completedExecutionWorkspace{
		retainedExecutionWorkspace: retainedExecutionWorkspace{
			fakeWorkspaceBackend: &fakeWorkspaceBackend{info: info, recoveryStates: []workspace.RecoveryState{dirty}},
		},
		finalizationErr: &workspace.SourceFinalizationIncomplete{Status: workspace.MergePrepareStatusDirty},
	}
	var runnerWorkspace workspace.Backend = backend
	correction := "stage any remaining issue changes"
	if rebase {
		runnerWorkspace = &restoredRebaseWorkspace{completedExecutionWorkspace: backend, lostInspection: lostInspection, retainedAfterTimeout: retained}
		correction = "A rebase is in progress or your branch does not yet include the fetched target base"
	}
	message := "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
	first := &retryStepExecution{finalizingTestExecution: &finalizingTestExecution{}}
	second := &retryStepExecution{finalizingTestExecution: &finalizingTestExecution{}}
	recordedResume := AgentResume{ThreadID: "implementation-thread", SessionID: "implementation-session"}
	agent := &completedTurnBackend{fakeCodexClient: fakeCodexClient{
		updates: []AgentUpdate{{Type: AgentUpdateMessageDelta, Delta: message}, {Type: AgentUpdateTurnCompleted, Status: "completed"}},
		result:  AgentTurnResult{ThreadID: recordedResume.ThreadID, SessionID: recordedResume.SessionID, TurnID: "completed-turn"},
	}}
	agent.afterTurn = func() {
		if agent.calls == 1 {
			return
		}
		if agent.request.Resume != recordedResume || agent.verifiedResume != recordedResume {
			t.Fatalf("correction resume = %+v, verified = %+v, want recorded session %+v", agent.request.Resume, agent.verifiedResume, recordedResume)
		}
		if agent.request.Workspace != info.Path || agent.request.ReadOnly || second.published ||
			!strings.Contains(agent.request.Prompt, correction) {
			t.Fatalf("correction did not reach the writable implementation workspace before publication: workspace=%q read-only=%t published=%t prompt=%q", agent.request.Workspace, agent.request.ReadOnly, second.published, agent.request.Prompt)
		}
		backend.finalizationErr = nil
		backend.onFinalize = func() {
			backend.recoveryStates[0] = workspace.RecoveryState{HeadSHA: "finalized-head", WorkspaceFingerprint: "clean-digest"}
		}
	}
	agent.verifyErr = ErrNativeRecoveryRequired
	cfg := config.Config{}
	r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: cfg, Prompt: "Complete the native issue"}, Workspace: runnerWorkspace, AgentBackend: agent})
	if err != nil {
		t.Fatal(err)
	}
	request := RunRequest{Execution: first, Issue: connector.Issue{ID: "native", Identifier: "native#1"}, Mode: RunModeImplement}
	if rebase {
		request.Issue.State = "Rework"
	}
	if _, err := r.Run(t.Context(), request); !errors.Is(err, ErrNativeRecoveryRequired) || first.finish != "interrupted" || first.published || agent.calls != 1 {
		t.Fatalf("first run lost unfinished source: error=%v outcome=%q published=%t turns=%d", err, first.finish, first.published, agent.calls)
	}
	if first.checkpoint == nil || first.checkpoint.Resume != "resume_session" {
		t.Fatalf("interrupted attempt did not retain the provider session: %+v", first.checkpoint)
	}
	sessions := &fakeSessionStore{sessionID: 18, resumeState: store.AgentResumeState{
		DetentSessionID: 17, ProviderThreadID: recordedResume.ThreadID, ProviderSessionID: recordedResume.SessionID,
		RequestedModel: first.identity.Model, AgentBackendID: first.identity.Backend, AgentBackendKind: "codex", AgentRole: first.identity.Role,
	}}
	r.store = sessions
	second.recovery.Lease = tracker.NativeLease{ID: "current-lease", MachineID: "machine", FencingToken: 2}
	second.recovery.Attempts = []tracker.NativeAttempt{{
		NativeRunData: tracker.NativeRunData{AttemptID: "first", CompletionBody: message, Steps: first.steps, Identity: &first.identity, MachineID: "machine", LeaseID: "prior-lease", FencingToken: 1},
		Status:        first.finish, Checkpoint: first.checkpoint,
	}}
	recovered := nativeTurnResumeAttempt(second.recovery)
	if !phaserecovery.TurnMatches(recovered, &dirty) || recovered.Checkpoint.WorktreeState != "dirty" {
		t.Fatalf("first run did not produce a reusable dirty turn receipt: %+v", recovered)
	}
	agent.verifyErr = nil
	request.Execution = second
	if rebase {
		base, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
		bundle := []byte("# v2 git bundle\n-" + base + " base\n" + head + " HEAD\n\nPACK")
		source := &tracker.ChangeSource{Format: "git-bundle", BaseSHA: base, HeadSHA: head, Bytes: int64(len(bundle)),
			BundleSHA256: tracker.ChangeSourceDigest(bundle), DiffSHA256: tracker.ChangeSourceDigest(nil)}
		request.Execution = &restoredRebaseExecution{retryStepExecution: second, source: workspace.ChangeSource{
			Version: tracker.ChangeVersion{ID: "published-change", ChangeVersionInput: tracker.ChangeVersionInput{BaseSHA: base, HeadSHA: head, Source: source}},
			Bundle:  bundle,
		}}
	}
	result, err := r.Run(t.Context(), request)
	if lostInspection && !retained {
		if !errors.Is(err, ErrWorkspacePreparation) || !errors.Is(err, context.DeadlineExceeded) || second.published || agent.calls != 1 {
			t.Fatalf("correction started without confirmed retention: error=%v published=%t turns=%d", err, second.published, agent.calls)
		}
		return
	}
	if err != nil || result.FinalState != FinalStateCompleted || !second.published || agent.calls != 2 || backend.finalizationCalls != 3 ||
		second.checkpoint == nil || second.checkpoint.HeadSHA != "finalized-head" || second.checkpoint.WorktreeState != "clean" {
		t.Fatalf("retry did not correct the restored source: error=%v state=%s published=%t turns=%d finalizations=%d checkpoint=%+v",
			err, result.FinalState, second.published, agent.calls, backend.finalizationCalls, second.checkpoint)
	}
	if sessions.resumeLookup.NativeAttemptID != "first" || sessions.started.ResumedFromSessionID != 17 {
		t.Fatalf("correction did not use the recorded Detent session: lookup=%+v session start=%+v", sessions.resumeLookup, sessions.started)
	}
}

func TestIncompleteSourceFallsBackToFreshTurnWhenResumeUnsupported(t *testing.T) {
	t.Parallel()
	ownershipErr := wrapProviderLaunchOwnershipError(errors.New("hub worker finish failed"))
	for _, test := range []struct {
		name               string
		status             workspace.MergePrepareStatus
		verifyErr          error
		cancelCtx          bool
		wantPrompt         string
		wantReasonContains string
		wantTruncated      bool
		keepStuck          bool
		wantRecovery       bool
		wantErr            error
	}{
		{name: "unresolved rebase conflict", status: workspace.MergePrepareStatusConflict, verifyErr: ErrAgentResumeUnsupported, wantPrompt: "A rebase is in progress or your branch does not yet include the fetched target base", wantReasonContains: "agent backend does not support resume verification"},
		{name: "uncommitted changes", status: workspace.MergePrepareStatusDirty, verifyErr: ErrAgentResumeUnsupported, wantPrompt: "commit or stage any remaining issue changes", wantReasonContains: "agent backend does not support resume verification"},
		{name: "missing history on dirty workspace starts fresh correction", status: workspace.MergePrepareStatusDirty, verifyErr: fmt.Errorf("%w: resume_target_not_found: %s", ErrAgentResumeUnavailable, strings.Repeat("x", maxResumeUnavailableReasonBytes)), wantPrompt: "commit or stage any remaining issue changes", wantReasonContains: "resume_target_not_found", wantTruncated: true},
		{name: "missing history on unresolved rebase starts fresh correction", status: workspace.MergePrepareStatusConflict, verifyErr: fmt.Errorf("%w: resume_target_not_found", ErrAgentResumeUnavailable), wantPrompt: "A rebase is in progress or your branch does not yet include the fetched target base", wantReasonContains: "resume_target_not_found"},
		{name: "no progress on second turn returns recovery required", status: workspace.MergePrepareStatusConflict, verifyErr: ErrAgentResumeUnsupported, wantPrompt: "A rebase is in progress or your branch does not yet include the fetched target base", wantReasonContains: "agent backend does not support resume verification", keepStuck: true, wantRecovery: true},
		{name: "fatal reap error aborts even when joined with unavailable history", status: workspace.MergePrepareStatusDirty, verifyErr: errors.Join(ErrAgentResumeUnavailable, ErrWorkerProcessReap), wantErr: ErrWorkerProcessReap},
		{name: "fatal ownership error aborts even when joined with unavailable history", status: workspace.MergePrepareStatusDirty, verifyErr: errors.Join(ErrAgentResumeUnavailable, ownershipErr), wantErr: ownershipErr},
		{name: "cancelled context aborts instead of fresh fallback", status: workspace.MergePrepareStatusDirty, verifyErr: ErrAgentResumeUnavailable, cancelCtx: true, wantErr: context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			info := workspace.Info{Path: t.TempDir(), Branch: "native"}
			dirty := workspace.RecoveryState{HeadSHA: "completed-head", WorkspaceFingerprint: "dirty-digest", TrackedPaths: []string{"example.go"}}
			backend := &completedExecutionWorkspace{
				retainedExecutionWorkspace: retainedExecutionWorkspace{
					fakeWorkspaceBackend: &fakeWorkspaceBackend{info: info, recoveryStates: []workspace.RecoveryState{dirty}},
				},
				finalizationErr: &workspace.SourceFinalizationIncomplete{Status: test.status},
			}
			message := "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
			execution := &retryStepExecution{finalizingTestExecution: &finalizingTestExecution{}}
			runCtx, cancelRun := context.WithCancel(t.Context())
			defer cancelRun()
			agent := &completedTurnBackend{
				fakeCodexClient: fakeCodexClient{
					updates: []AgentUpdate{{Type: AgentUpdateMessageDelta, Delta: message}, {Type: AgentUpdateTurnCompleted, Status: "completed"}},
					result:  AgentTurnResult{ThreadID: "impl-thread", SessionID: "impl-session", TurnID: "turn-1"},
				},
				verifyErr: test.verifyErr,
			}
			var observedBeforeFresh *tracker.NativeRecoveryDecision
			agent.beforeTurn = func(request AgentTurnRequest) {
				if agent.calls == 0 {
					return
				}
				if execution.runtime.Recovery != nil {
					copyDecision := *execution.runtime.Recovery
					observedBeforeFresh = &copyDecision
				}
				if !agentResumeEmpty(request.Resume) {
					t.Fatalf("fresh correction turn kept unsupported resume = %+v", request.Resume)
				}
			}
			agent.afterTurn = func() {
				if agent.calls == 1 {
					if test.cancelCtx {
						cancelRun()
					}
					return
				}
				if agent.request.Workspace != info.Path || agent.request.ReadOnly || !strings.Contains(agent.request.Prompt, test.wantPrompt) {
					t.Fatalf("correction turn did not target workspace with finalization prompt: workspace=%q read-only=%t prompt=%q", agent.request.Workspace, agent.request.ReadOnly, agent.request.Prompt)
				}
				if test.keepStuck {
					return
				}
				backend.finalizationErr = nil
				backend.onFinalize = func() {
					backend.recoveryStates[0] = workspace.RecoveryState{HeadSHA: "finalized-head", WorkspaceFingerprint: "clean-digest"}
				}
			}
			r, err := NewRunner(Dependencies{
				ProcessSource: emptyProcessSource,
				Workflow:      config.Workflow{Config: config.Config{}, Prompt: "Complete the native issue"},
				Workspace:     backend,
				AgentBackend:  agent,
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := r.Run(runCtx, RunRequest{Execution: execution, Issue: connector.Issue{ID: "native", Identifier: "native#1", State: "Rework"}, Mode: RunModeImplement})
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) || execution.published || agent.calls != 1 {
					t.Fatalf("fatal or cancelled verify error did not abort before correction turn: error=%v want=%v published=%t turns=%d", err, test.wantErr, execution.published, agent.calls)
				}
				if execution.runtime.Recovery != nil && strings.HasPrefix(execution.runtime.Recovery.Reason, "resume_unavailable") {
					t.Fatalf("aborted verify error recorded unexpected resume fallback recovery decision = %+v", execution.runtime.Recovery)
				}
				return
			}
			if observedBeforeFresh == nil || observedBeforeFresh.Action != "fresh_checkout" {
				t.Fatalf("recovery decision observed before fresh turn = %+v, want action=%q", observedBeforeFresh, "fresh_checkout")
			}
			if !strings.HasPrefix(observedBeforeFresh.Reason, "resume_unavailable: ") || !strings.Contains(observedBeforeFresh.Reason, test.wantReasonContains) {
				t.Fatalf("recovery reason observed before fresh turn = %q, want prefix %q containing %q", observedBeforeFresh.Reason, "resume_unavailable: ", test.wantReasonContains)
			}
			if len(observedBeforeFresh.Reason) > maxResumeUnavailableReasonBytes || strings.HasSuffix(observedBeforeFresh.Reason, "...") != test.wantTruncated {
				t.Fatalf("recovery reason observed before fresh turn = %q (len=%d), want len <= %d and truncated=%t", observedBeforeFresh.Reason, len(observedBeforeFresh.Reason), maxResumeUnavailableReasonBytes, test.wantTruncated)
			}
			if test.wantRecovery {
				if !errors.Is(err, ErrNativeRecoveryRequired) || execution.published || agent.calls != 2 || backend.finalizationCalls != 2 {
					t.Fatalf("stuck incomplete source did not stop after unchanged correction turn: error=%v published=%t turns=%d finalizations=%d", err, execution.published, agent.calls, backend.finalizationCalls)
				}
				return
			}
			if err != nil || result.FinalState != FinalStateCompleted || !execution.published || agent.calls != 2 || backend.finalizationCalls != 2 {
				t.Fatalf("run did not recover incomplete source with fresh turn: error=%v state=%s published=%t turns=%d finalizations=%d", err, result.FinalState, execution.published, agent.calls, backend.finalizationCalls)
			}
		})
	}
}

func (b *completedTurnBackend) VerifyResume(ctx context.Context, req AgentProcessRequest, resume AgentResume) error {
	if b.verifyErr != nil {
		return b.verifyErr
	}
	return b.fakeCodexClient.VerifyResume(ctx, req, resume)
}

func (b *completedTurnBackend) RunTurn(ctx context.Context, request AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	if b.beforeTurn != nil && !strings.HasPrefix(request.Prompt, progresscheck.FailureInstructions) {
		b.beforeTurn(request)
	}
	result, err := b.fakeCodexClient.RunTurn(ctx, request, update)
	if !strings.HasPrefix(request.Prompt, progresscheck.FailureInstructions) {
		b.afterTurn()
	}
	return result, err
}

func TestCompletedNativeTurnFinalization(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name               string
		auditWait          bool
		expired            bool
		cancelled          bool
		revoked            bool
		validationDelay    time.Duration
		publicationDelay   time.Duration
		workBudget         time.Duration
		publicationTimeout bool
		validatorDelay     time.Duration
		publicationRevoked bool
		backendBudget      bool
		validationTimeout  bool
		sessionBudget      bool
		rollingBarrier     bool
		message            string
		blocked            bool
		gateFailure        bool
		operatorStop       bool
		wantReceipt        bool
		wantReceiptStage   string
		wantReceiptExit    int
		wantCheckScope     string
		wantCheckCommand   string
		wantOutputText     string
		wantOutputClean    string
		wantOutputCut      bool
		legacyReceiptJSON  bool
	}{
		{name: "undecidable audit retains the unresolved fact in the returned completion", auditWait: true},
		{name: "active parent", message: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"},
		{name: "blocked issue-state Rework avoids failing host gate", blocked: true, gateFailure: true, message: "```detent-status\nschema: 1\nstatus: blocked\nblockers:\n  - ref: prj_6d4919bebd73446798e6cd807feda10e#750\n    owner: orchestrator\n    reason: prerequisite remains Backlog\n    predicate:\n      type: issue_state\n      ref: prj_6d4919bebd73446798e6cd807feda10e#750\n      states: [Done]\nhuman_action: null\n```"},
		{name: "blocked instance Rework avoids failing host gate", blocked: true, gateFailure: true, message: "```detent-status\nschema: 1\nstatus: blocked\nblockers:\n  - ref: instance:tool\n    reason: effective host gate lacks a passing current-head receipt\nhuman_action: null\n```"},
		{name: "complete source still fails the host gate", gateFailure: true, wantReceipt: true, wantReceiptStage: gate.StageSourceFinalization, wantReceiptExit: 2, wantCheckScope: "internalexample", wantCheckCommand: "go test internalexample", wantOutputText: "TestFailure", wantOutputClean: "private-secret", wantOutputCut: true, message: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"},
		{name: "invalid blocked report still runs the host gate", gateFailure: true, wantReceipt: true, wantReceiptStage: gate.StageSourceFinalization, wantReceiptExit: 2, wantCheckScope: "internalexample", wantCheckCommand: "go test internalexample", wantOutputText: "TestFailure", wantOutputClean: "private-secret", wantOutputCut: true, message: "```detent-status\nschema: 99\nstatus: blocked\nblockers: []\nhuman_action: null\n```"},
		{name: "expired parent", expired: true},
		{name: "cancelled parent", cancelled: true},
		{name: "expired parent with revoked authority", expired: true, revoked: true},
		{name: "publication exceeds cleanup deadline", publicationDelay: 2 * time.Minute},
		{name: "publication inherits backend budget", publicationDelay: 2 * time.Minute, backendBudget: true},
		{name: "long validator preserves landing and finish receipts", validatorDelay: 2 * time.Minute},
		{name: "publication and review outlive the lease heartbeat", publicationDelay: 11 * time.Minute, validatorDelay: 11 * time.Minute, workBudget: 30 * time.Minute},
		{name: "long publication stops at its work budget", publicationDelay: 31 * time.Minute, workBudget: 30 * time.Minute, publicationTimeout: true},
		{name: "publication exceeds work budget", publicationDelay: 6 * time.Minute, publicationTimeout: true},
		{name: "publication respects revoked authority", publicationDelay: 2 * time.Minute, publicationRevoked: true},
		{name: "validation exceeds cleanup deadline", validationDelay: 2 * time.Minute, legacyReceiptJSON: true},
		{name: "validation and validator each keep full work budget", validationDelay: 4 * time.Minute, validatorDelay: 4 * time.Minute, workBudget: 5 * time.Minute},
		{name: "validation exceeds work budget", validationDelay: 6 * time.Minute, validationTimeout: true},
		{name: "validation uses session budget without a turn limit", validationDelay: 2 * time.Minute, sessionBudget: true},
		{name: "validation exceeds session budget without a turn limit", validationDelay: 6 * time.Minute, validationTimeout: true, sessionBudget: true},
		{name: "legacy rolling mode validates finalization", validationDelay: 2 * time.Minute, rollingBarrier: true},
		{name: "operator stop cancels long validation", operatorStop: true, validationDelay: 2 * time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				if test.expired {
					ctx, cancel = context.WithTimeout(t.Context(), time.Second)
				}
				defer cancel()
				ctx, stopOperator := context.WithCancelCause(ctx)
				defer stopOperator(context.Canceled)
				backend := &completedExecutionWorkspace{retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Branch: "native"}, recoveryStates: []workspace.RecoveryState{{HeadSHA: "completed-head", WorkspaceFingerprint: "completed-digest", DiffStat: workspace.DiffStat{TreeSHA: strings.Repeat("a", 40)}}}}}}
				execution := &finalizingTestExecution{publicationDelay: test.publicationDelay, validatorDelay: test.validatorDelay, observeLanding: test.publicationDelay > 0 || test.validatorDelay > 0}
				if test.publicationRevoked {
					execution.onPublication = func() { execution.validateErr = ErrExecutionAuthorityUnavailable }
				}
				backend.validationDelay = test.validationDelay
				if test.gateFailure {
					backend.validationExit = 2
					backend.validationOutput = strings.Repeat("earlier test output\n", 5000) + "TestFailure: failing test output with token=private-secret"
				}
				backend.onValidation = func() {
					if !execution.operationPending || execution.operation != "workspace.finalize_native_work" {
						t.Fatal("source validation lost active host finalization ownership")
					}
					if test.operatorStop {
						stopOperator(NewCancellationCause(ErrOperatorStopped, "operator.stop_run"))
					}
				}
				agent := &completedTurnBackend{fakeCodexClient: fakeCodexClient{updates: []AgentUpdate{{Type: AgentUpdateMessageDelta, Delta: test.message}, {Type: AgentUpdateTurnCompleted, Status: "completed"}}}, afterTurn: func() {
					if test.expired {
						time.Sleep(time.Second)
					}
					if test.cancelled {
						cancel()
					}
					if test.revoked {
						execution.validateErr = ErrExecutionAuthorityUnavailable
					}
				}}
				if test.auditWait {
					execution.audit = &tracker.SecurityAuditReview{Verdict: "wait", Run: securityaudit.Run{Findings: []securityaudit.Finding{{ID: "auth", Certainty: securityaudit.CertaintyUndetermined, Body: "Potential p2 access", UnresolvedFact: "Whether caller authenticates"}}}}
				}
				cfg := config.Config{}
				workBudget := test.workBudget
				if workBudget == 0 {
					workBudget = 5 * time.Minute
				}
				if test.validatorDelay > 0 {
					cfg.Gate.Validator.Enabled = true
					cfg.Codex.TurnTimeoutMS = int(workBudget / time.Millisecond)
				}
				if test.publicationDelay > 0 {
					if test.backendBudget {
						cfg.Codex.TurnTimeoutMS = int(workBudget / time.Millisecond)
					} else {
						cfg.Agent.MaxTurnDurationMS = int(workBudget / time.Millisecond)
					}
				}
				if test.validationDelay > 0 {
					cfg.Gate.Run = "make check-fast"
					cfg.Agent.MaxTurnDurationMS = int((5 * time.Minute) / time.Millisecond)
					if test.sessionBudget {
						cfg.Agent.MaxSessionDurationMS = cfg.Agent.MaxTurnDurationMS
						cfg.Agent.MaxTurnDurationMS = 0
					}
					if test.rollingBarrier {
						cfg.Gate.LandingMode = gate.LandingRollingBarrier
					}
				}
				r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: cfg, Prompt: "Complete the native issue"}, Workspace: backend, AgentBackend: agent})
				if err != nil {
					t.Fatal(err)
				}
				r.sleepInhibitor = func(context.Context, func()) (func(), error) { return func() {}, nil }
				supervisor, err := NewSupervisor(r, SupervisorConfig{})
				if err != nil {
					t.Fatal(err)
				}
				completion := supervisor.Run(ctx, RunRequest{Execution: execution, Issue: connector.Issue{ID: "native", Identifier: "native#1"}, Mode: RunModeImplement})
				if execution.operationPending {
					t.Fatal("finished host finalization still reports an active operation")
				}
				if execution.providerCompletedAt.IsZero() {
					t.Fatal("provider completion was not recorded before finalization")
				}
				if backend.finalized && (!execution.operationProviderCompleted || execution.operation != "workspace.finalize_native_work") {
					t.Fatal("host finalization preceded provider completion observation")
				}
				publicationFailed := test.publicationTimeout || test.publicationRevoked
				failed := test.expired || test.cancelled || test.revoked || test.validationTimeout || test.gateFailure && !test.blocked || test.operatorStop
				wantPublished := !test.expired && !test.cancelled && !test.revoked && !publicationFailed && !test.blocked
				if (completion.Err != nil) != (failed || publicationFailed) || execution.published != wantPublished || backend.retained != failed || agent.calls != 1 {
					t.Fatalf("error=%v published=%t retained=%t turns=%d", completion.Err, execution.published, backend.retained, agent.calls)
				}
				if test.auditWait {
					change := completion.Result.NativeChange
					signal, reported := phaserecovery.CompletionSignalFromMessage(completion.Result.FinalMessage)
					if change == nil || change.SecurityAudit == nil || !strings.Contains(change.SecurityAudit.Run.RepairEvidence(), "Whether caller authenticates") ||
						reported && signal != nil && signal.HumanAction != "" {
						t.Fatalf("returned completion lost audit evidence or asked a human to investigate: %+v", completion.Result)
					}
				}
				if test.gateFailure && !test.blocked && !strings.Contains(completion.Err.Error(), "source finalization gate failed") {
					t.Fatalf("gate failure lost its stage: %v", completion.Err)
				}
				if test.wantReceipt {
					receipt := execution.validation
					if receipt == nil {
						t.Fatal("source gate receipt is missing")
					}
					if receipt.Stage != test.wantReceiptStage || receipt.Command != "make check" || receipt.ExitCode != test.wantReceiptExit || receipt.DurationNS != int64(time.Second) {
						t.Fatalf("source gate receipt identity = %+v", receipt)
					}
					if receipt.Evidence == nil || len(receipt.Evidence.Checks) != 1 {
						t.Fatalf("source gate receipt checks = %+v", receipt.Evidence)
					}
					check := receipt.Evidence.Checks[0]
					if check.Scope != test.wantCheckScope || check.Command != test.wantCheckCommand || check.ExitCode != test.wantReceiptExit || check.DurationNS != int64(time.Second) {
						t.Fatalf("source gate receipt check = %+v", check)
					}
					if len(receipt.Output) > tracker.NativeFinalizationTextLimit || receipt.OutputTruncated != test.wantOutputCut || !strings.Contains(receipt.Output, test.wantOutputText) || strings.Contains(receipt.Output, test.wantOutputClean) {
						t.Fatalf("source gate receipt output = %q, truncated=%t", receipt.Output, receipt.OutputTruncated)
					}
				}
				if test.legacyReceiptJSON {
					encoded, err := json.Marshal(execution.validation)
					if err != nil {
						t.Fatal(err)
					}
					var receipt map[string]json.RawMessage
					if err := json.Unmarshal(encoded, &receipt); err != nil {
						t.Fatal(err)
					}
					for _, key := range []string{"stage", "output_truncated", "output_tail"} {
						if _, present := receipt[key]; present {
							t.Fatalf("successful source validation unexpectedly encoded %q: %s", key, encoded)
						}
					}
				}
				if !failed && !publicationFailed && (execution.finish != "succeeded" || execution.checkpoint == nil || execution.checkpoint.HeadSHA != "completed-head" || completion.Result.FinalState != FinalStateCompleted || backend.afterRunErr != nil) {
					t.Fatalf("completion=%+v checkpoint=%+v finish=%s cleanup=%v", completion, execution.checkpoint, execution.finish, backend.afterRunErr)
				}
				if failed && backend.afterRun {
					t.Fatal("failed finalization cleaned the completed workspace")
				}
				if test.blocked && (backend.finalized || backend.afterRun || execution.disposition == nil || execution.disposition.Status != "blocked" || !execution.disposition.Blockers || len(execution.disposition.BlockerEvidence) != 1) {
					t.Fatalf("blocked completion lost its handoff: finalized=%t cleanup=%t disposition=%+v", backend.finalized, backend.afterRun, execution.disposition)
				}
				if !failed && !publicationFailed && execution.observeLanding && (!execution.landingObserved || completion.Result.NativeLanding == nil || !completion.Result.NativeLanding.Landed) {
					t.Fatalf("landing receipt missing after publication: observed=%t result=%+v", execution.landingObserved, completion.Result.NativeLanding)
				}
				if test.publicationTimeout && (!errors.Is(completion.Err, context.DeadlineExceeded) || execution.finish == "succeeded") {
					t.Fatalf("timed-out publication was accepted: error=%v finish=%s", completion.Err, execution.finish)
				}
				if test.publicationRevoked && !errors.Is(completion.Err, ErrExecutionAuthorityUnavailable) {
					t.Fatalf("publication lost authority refusal: %v", completion.Err)
				}
				if test.validationTimeout && (!errors.Is(completion.Err, context.DeadlineExceeded) || execution.validation != nil || execution.finish == "succeeded") {
					t.Fatalf("timed-out validation was accepted: error=%v receipt=%+v finish=%s", completion.Err, execution.validation, execution.finish)
				}
				if test.operatorStop && (!errors.Is(completion.Err, ErrOperatorStopped) || execution.validation != nil || execution.finish != "interrupted" || execution.checkpoint == nil || execution.checkpoint.HeadSHA != "completed-head") {
					t.Fatalf("operator stop did not cancel long validation cleanly: error=%v validation=%+v finish=%s checkpoint=%+v", completion.Err, execution.validation, execution.finish, execution.checkpoint)
				}
				if test.validationDelay > 0 && !failed && (execution.validation == nil || execution.validation.HeadSHA != "completed-head" || execution.validation.ExitCode != 0) {
					t.Fatalf("successful finalized-head validation was not published: %+v", execution.validation)
				}
				if !failed && !publicationFailed && test.validatorDelay >= 2*finalizationHeartbeatInterval {
					execution.heartbeatMu.Lock()
					var validationBeats int
					for _, obs := range execution.heartbeats {
						if obs.Phase == "validation" {
							validationBeats++
						}
					}
					execution.heartbeatMu.Unlock()
					if validationBeats < int(test.validatorDelay/finalizationHeartbeatInterval) {
						t.Fatalf("long validator emitted %d validation heartbeats during %s, want at least %d", validationBeats, test.validatorDelay, int(test.validatorDelay/finalizationHeartbeatInterval))
					}
				}
				if !failed && !publicationFailed && test.validationDelay >= 2*finalizationHeartbeatInterval {
					execution.heartbeatMu.Lock()
					var finalizingBeats int
					for _, obs := range execution.heartbeats {
						if obs.Phase == "finalizing" {
							finalizingBeats++
						}
					}
					execution.heartbeatMu.Unlock()
					if finalizingBeats < int(test.validationDelay/finalizationHeartbeatInterval) {
						t.Fatalf("long source validation emitted %d finalizing heartbeats during %s, want at least %d", finalizingBeats, test.validationDelay, int(test.validationDelay/finalizationHeartbeatInterval))
					}
				}
				if test.validationTimeout {
					execution.heartbeatMu.Lock()
					beatsAfterCancel := len(execution.heartbeats)
					execution.heartbeatMu.Unlock()
					time.Sleep(2 * finalizationHeartbeatInterval)
					execution.heartbeatMu.Lock()
					laterBeats := len(execution.heartbeats)
					execution.heartbeatMu.Unlock()
					if laterBeats != beatsAfterCancel {
						t.Fatalf("cancelled validation kept emitting heartbeats: before=%d after=%d", beatsAfterCancel, laterBeats)
					}
				}

			})
		})
	}
}

func TestCompletedNativeTurnReapFailure(t *testing.T) {
	t.Parallel()
	turnFailure := errors.New("implementation failed")
	for _, test := range []struct {
		name    string
		turnErr error
	}{
		{name: "completed turn remains interrupted"},
		{name: "failed turn keeps its failure", turnErr: turnFailure},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := &completedExecutionWorkspace{retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Branch: "native"}, recoveryStates: []workspace.RecoveryState{{HeadSHA: "completed-head", WorkspaceFingerprint: "completed-digest", DiffStat: workspace.DiffStat{TreeSHA: strings.Repeat("a", 40)}}}}}}
			execution := &finalizingTestExecution{}
			agent := &completedTurnBackend{fakeCodexClient: fakeCodexClient{err: test.turnErr, result: AgentTurnResult{ThreadID: "finished-thread", SessionID: "finished-session"}, updates: []AgentUpdate{{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 1234}}, {Type: AgentUpdateTurnCompleted, Status: "completed"}}}, afterTurn: func() {}}
			var logs bytes.Buffer
			r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: config.Config{}, Prompt: "Complete the native issue"}, Workspace: backend, AgentBackend: agent, Logger: slog.New(slog.NewJSONHandler(&logs, nil))})
			if err != nil {
				t.Fatal(err)
			}
			r.sleepInhibitor = func(context.Context, func()) (func(), error) { return func() {}, nil }
			r.reapWorkspaceProcesses = func(context.Context, string, time.Duration) (int, error) {
				return 1, errors.New("workspace processes remained after SIGKILL")
			}
			supervisor, err := NewSupervisor(r, SupervisorConfig{})
			if err != nil {
				t.Fatal(err)
			}
			completion := supervisor.Run(t.Context(), RunRequest{Execution: execution, Issue: connector.Issue{ID: "work", Identifier: "example-org/example-project#1"}, Mode: RunModeImplement})
			if !errors.Is(completion.Err, ErrWorkerProcessReap) || execution.published || backend.finalized || !backend.retained || agent.calls != 1 {
				t.Fatalf("error=%v published=%t finalized=%t retained=%t calls=%d", completion.Err, execution.published, backend.finalized, backend.retained, agent.calls)
			}
			if test.turnErr != nil && !errors.Is(completion.Err, test.turnErr) {
				t.Fatalf("lost turn failure: %v", completion.Err)
			}
			if !strings.Contains(logs.String(), `"attribution":"instance"`) || !strings.Contains(logs.String(), "workspace processes remained after SIGKILL") {
				t.Fatalf("missing instance cleanup evidence: %s", logs.String())
			}
		})
	}
}

func TestNativeImplementTurnDeadlineContinuesUnderSameLease(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		runNativeDeadlineRounds(t, deadlineRoundScenario{})
	})
}

type spooledRoundExecution struct {
	finalizingTestExecution
	segments         []string
	finalizations    int
	availability     time.Time
	artifactDeadline time.Time
}

func (e *spooledRoundExecution) AvailabilityDeadline() time.Time {
	return e.availability
}

func (e *spooledRoundExecution) SpoolArtifactLog(_ context.Context, text string) error {
	e.segments = append(e.segments, text)
	return nil
}

func (e *spooledRoundExecution) FinalizeArtifactsWithSpoolCount(ctx context.Context, directory string, expected int) error {
	if expected != len(e.segments) {
		return errors.New("artifact finalization lost a round")
	}
	e.finalizations++
	e.artifactDeadline, _ = ctx.Deadline()
	return e.FinalizeArtifacts(ctx, directory)
}

func TestRestoredSourceGateRepairSurvivesCompletion(t *testing.T) {
	t.Parallel()
	info := workspace.Info{Path: t.TempDir()}
	source := &completedExecutionWorkspace{
		retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{info: info, recoveryStates: []workspace.RecoveryState{{HeadSHA: "head"}}}},
		validationExit:             1,
		validationOutput:           "source.go:4:2: project gate failure",
	}
	execution := &spooledRoundExecution{}
	cfg := config.Config{}
	cfg.Gate.Run = "make check"
	r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: cfg}, Workspace: source, AgentBackend: &fakeCodexClient{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	request := RunRequest{
		Execution: execution, artifactSpool: &sourceArtifactSpool{}, finalizeNativeWork: true,
		retainedReview: &retainedReviewWorkspace{backend: source, info: info, issue: workspace.Issue{PhaseSource: &tracker.NativePhaseReceipt{}}},
	}
	err = r.runNativeProjectGate(ctx, request)
	var validationErr *workspace.ValidationError
	if !errors.As(err, &validationErr) || validationErr.Output != source.validationOutput || execution.finalizations != 0 {
		t.Fatalf("restored gate result=%T %v, artifact finalizations=%d", err, err, execution.finalizations)
	}
}

func TestArtifactsSealAfterCorrectiveRound(t *testing.T) {
	t.Parallel()
	info := workspace.Info{Path: t.TempDir()}
	source := &completedExecutionWorkspace{retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{info: info, recoveryStates: []workspace.RecoveryState{{HeadSHA: "head"}}}}}
	execution := &spooledRoundExecution{}
	r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workspace: source, AgentBackend: &fakeCodexClient{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	request := RunRequest{Execution: execution, artifactSpool: &sourceArtifactSpool{}, finalizeNativeWork: true}
	var cleanup bool
	for _, segment := range []string{"initial work", "corrective work"} {
		request.artifactSpool.chunks++
		if err := execution.SpoolArtifactLog(ctx, segment); err != nil {
			t.Fatal(err)
		}
		cleanup, err = r.prepareExecutionCompletion(ctx, request, source, info, workspace.Issue{}, AgentResume{}, true)
		if err != nil {
			t.Fatal(err)
		}
		if execution.finalizations != 0 {
			t.Fatal("preparing a round sealed the attempt log")
		}
	}
	if err := r.finishExecution(ctx, request, source, info, workspace.Issue{}, cleanup); err != nil {
		t.Fatal(err)
	}
	if execution.finalizations != 1 || strings.Join(execution.segments, ",") != "initial work,corrective work" {
		t.Fatalf("artifact finalizations=%d segments=%v", execution.finalizations, execution.segments)
	}
}

func TestArtifactsSealAfterAvailabilityCancellation(t *testing.T) {
	t.Parallel()
	info := workspace.Info{Path: t.TempDir()}
	source := &completedExecutionWorkspace{retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{info: info, recoveryStates: []workspace.RecoveryState{{HeadSHA: "head"}}}}}
	execution := &spooledRoundExecution{availability: time.Now()}
	r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workspace: source, AgentBackend: &fakeCodexClient{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	request := RunRequest{Execution: execution, artifactSpool: &sourceArtifactSpool{chunks: 1}}
	execution.segments = []string{"work before availability deadline"}
	err = r.afterExecution(ctx, request, source, info, workspace.Issue{}, AgentResume{}, true)
	var artifactsErr interface{ Unwrap() []error }
	if err != context.Canceled && (!errors.As(err, &artifactsErr) || len(artifactsErr.Unwrap()) != 1 || !errors.Is(err, context.Canceled)) {
		t.Fatalf("availability completion error = %v", err)
	}
	if execution.finalizations != 1 || request.artifactSpool.directory != "" || !execution.artifactDeadline.After(execution.availability) {
		t.Fatalf("artifact finalizations=%d pending=%q deadline=%v", execution.finalizations, request.artifactSpool.directory, execution.artifactDeadline)
	}
}

type deadlineRoundExecution struct {
	finalizingTestExecution
	validations int
	timeouts    []*sessiontimeout.Error
	verdicts    []progresscheck.RoundInput
}

func (e *deadlineRoundExecution) Validate(ctx context.Context) error {
	e.validations++
	return e.finalizingTestExecution.Validate(ctx)
}

func (e *deadlineRoundExecution) HostOperation(operation string, at time.Time, err error, pending bool) {
	var timeout *sessiontimeout.Error
	if operation == "provider.session" && errors.As(err, &timeout) {
		e.timeouts = append(e.timeouts, timeout)
	}
	e.finalizingTestExecution.HostOperation(operation, at, err, pending)
}

func (*deadlineRoundExecution) PhaseReceipts(context.Context, string) (*tracker.NativePhaseContinuation, error) {
	return &tracker.NativePhaseContinuation{}, nil
}

func (e *deadlineRoundExecution) VerifyPhaseAuthority(ctx context.Context) error {
	return e.Validate(ctx)
}

func (*deadlineRoundExecution) RecordPhaseReceipt(context.Context, string, string, string, string, string) error {
	return nil
}

func (*deadlineRoundExecution) LatestRoundVerdict(context.Context) (*progresscheck.RoundVerdict, error) {
	return nil, nil
}

func (e *deadlineRoundExecution) RecordRoundVerdict(_ context.Context, verdict progresscheck.RoundInput) error {
	for _, recorded := range e.verdicts {
		if recorded.RoundID == verdict.RoundID {
			return nil
		}
	}
	e.verdicts = append(e.verdicts, verdict)
	return nil
}

type deadlineRoundWorkspace struct {
	completedExecutionWorkspace
	checkouts int
}

func (w *deadlineRoundWorkspace) Create(ctx context.Context, issue workspace.Issue) (workspace.Info, error) {
	w.checkouts++
	return w.completedExecutionWorkspace.Create(ctx, issue)
}

func (w *deadlineRoundWorkspace) ItemPhaseHead(context.Context, workspace.Info, workspace.Issue) (string, string, error) {
	return w.recoveryStates[0].HeadSHA, strings.Repeat("a", 40), nil
}

func (w *deadlineRoundWorkspace) PushItemPhase(ctx context.Context, info workspace.Info, issue workspace.Issue, validate func(context.Context) error) (string, string, string, error) {
	head, tree, _ := w.ItemPhaseHead(ctx, info, issue)
	return "example-phase", head, tree, validate(ctx)
}

func (*deadlineRoundWorkspace) PreserveItemPhaseHistory(context.Context, workspace.Info, workspace.Issue, workspace.PhaseSource, func(context.Context) error) (string, error) {
	return "", nil
}

type deadlineRoundBackend struct {
	fakeCodexClient
	run      func(context.Context, AgentTurnRequest, AgentUpdateHandler) (AgentTurnResult, error)
	classify func(error, *telemetry.RateLimits, time.Time) (backendcapacity.Details, bool)
}

func (b *deadlineRoundBackend) RunTurn(ctx context.Context, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	return b.run(ctx, req, update)
}

func (b *deadlineRoundBackend) ClassifyCapacityError(err error, limits *telemetry.RateLimits, now time.Time) (backendcapacity.Details, bool) {
	if b.classify == nil {
		return backendcapacity.Details{}, false
	}
	return b.classify(err, limits, now)
}

type deadlineRoundScenario struct {
	expireSession      bool
	memoryCeiling      bool
	startupIdleTimeout bool
	humanAction        string
	judgeBlocked       bool
	answer             string
}

func runNativeDeadlineRounds(t *testing.T, scenario deadlineRoundScenario) {
	t.Helper()
	const deadline = time.Minute
	info := workspace.Info{Path: t.TempDir(), Branch: "example-phase"}
	source := &deadlineRoundWorkspace{completedExecutionWorkspace: completedExecutionWorkspace{retainedExecutionWorkspace: retainedExecutionWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{info: info, recoveryStates: []workspace.RecoveryState{{HeadSHA: strings.Repeat("c", 40), WorkspaceFingerprint: "completed-digest"}}}}}}
	sessions := &fakeSessionStore{sessionID: 42}
	execution := &deadlineRoundExecution{}
	if scenario.answer != "" {
		execution.recovery.Discussion = []tracker.NativeComment{
			{Actor: tracker.Actor{Kind: "human", PrincipalID: "operator"}, Body: scenario.answer},
			{Actor: tracker.Actor{Kind: "human", PrincipalID: "operator"}, Body: "Deleted wording", Deleted: true},
			{Actor: tracker.Actor{Kind: "runner", PrincipalID: "runner"}, Body: "Superseded worker question"},
		}
	}
	var logs bytes.Buffer
	sessionLimit := &controlledDurationLimit{}
	impl, lastValidation := 0, 0
	resume := AgentResume{ThreadID: "thread-impl", SessionID: "session-impl"}
	agent := &deadlineRoundBackend{run: func(ctx context.Context, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
		if req.TextOnly {
			t.Fatal("a separate model was asked to route the implementation deadline")
		}
		if scenario.answer != "" {
			direction, _, _ := strings.Cut(req.Prompt, "Native Hub recovery context")
			if !strings.Contains(direction, scenario.answer) || strings.Contains(direction, "Deleted wording") || strings.Contains(direction, "Superseded worker question") {
				t.Fatalf("implementation did not receive the current human discussion: %q", direction)
			}
		}
		impl++
		if req.Workspace != info.Path {
			t.Fatalf("implementation %d used a different worktree %s", impl, req.Workspace)
		}
		if impl == 1 {
			if scenario.startupIdleTimeout {
				return AgentTurnResult{}, &sessiontimeout.Error{Kind: sessiontimeout.Idle, Limit: deadline}
			}
			if err := update(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: resume.ThreadID, TurnID: "round-1"}); err != nil {
				return AgentTurnResult{}, err
			}
			if req.TurnTimeout != deadline || req.MaxDuration != 0 || req.MaxTurns != 0 {
				t.Fatalf("provider timeout=%v runner timeout=%v max_turns=%d", req.TurnTimeout, req.MaxDuration, req.MaxTurns)
			}
			if err := update(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: resume.ThreadID, TurnID: "round-1b"}); err != nil {
				return AgentTurnResult{}, err
			}
			if scenario.memoryCeiling {
				return AgentTurnResult{}, &SessionMemoryCeilingError{RSSBytes: 200, CeilingBytes: 100}
			}
			if scenario.expireSession {
				if sessionLimit.duration != 2*time.Hour {
					t.Fatalf("outer session duration = %v, want 2h", sessionLimit.duration)
				}
				sessionLimit.Expire()
				return AgentTurnResult{}, context.Cause(ctx)
			}
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("provider lost the outer session deadline")
			}
			lastValidation = execution.validations
			return AgentTurnResult{ThreadID: resume.ThreadID, SessionID: resume.SessionID}, &sessiontimeout.Error{Kind: sessiontimeout.TurnDeadline, Limit: deadline}
		}
		if req.Resume != resume || execution.validations <= lastValidation || execution.finish != "" || source.checkouts != 1 || sessions.finishCalls != 0 {
			t.Fatalf("round continuation lost lease or session: resume=%+v validations=%d/%d outcome=%q checkouts=%d finished sessions=%d", req.Resume, execution.validations, lastValidation, execution.finish, source.checkouts, sessions.finishCalls)
		}
		return AgentTurnResult{ThreadID: resume.ThreadID, SessionID: resume.SessionID}, update(AgentUpdate{Type: AgentUpdateTurnCompleted, ThreadID: resume.ThreadID, TurnID: "round-2", Status: "completed"})
	}}
	if scenario.startupIdleTimeout {
		agent.classify = func(err error, _ *telemetry.RateLimits, _ time.Time) (backendcapacity.Details, bool) {
			if errors.Is(err, sessiontimeout.ErrIdle) {
				return backendcapacity.Details{
					Type:   backendcapacity.ErrorTypeTransientOverload,
					Kind:   backendcapacity.StartupTimeoutKind,
					Reason: "codex initialize timed out",
				}, true
			}
			return backendcapacity.Details{}, false
		}
	}
	agentConfig := config.Agent{MaxTurns: 1, MaxTurnDurationMS: int(deadline / time.Millisecond), MaxSessionDurationMS: int((2 * time.Hour) / time.Millisecond)}
	r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Store: sessions, Workspace: source, AgentBackend: agent, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
		Workflow: config.Workflow{Config: config.Config{Agent: agentConfig}, Prompt: "Complete the native issue"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.sleepInhibitor = nil
	if scenario.expireSession {
		r.sessionLimit = sessionLimit.Context
	}
	result, err := r.Run(t.Context(), RunRequest{Execution: execution, Mode: RunModeImplement, Issue: connector.Issue{ID: "native", Identifier: "native#1", State: "Rework"}})
	if scenario.startupIdleTimeout {
		capacityErr, classified := backendcapacity.As(err)
		decision, ok := FailureDecision(err)
		terminal := nativeTerminalFailure(err, time.Now(), false)
		if !classified || capacityErr.Details.Type != backendcapacity.ErrorTypeTransientOverload || capacityErr.Details.Kind != backendcapacity.StartupTimeoutKind ||
			!ok || decision.Outcome != "instance" || terminal == nil || terminal.ErrorClass != "backend_startup" ||
			impl != 1 || len(execution.verdicts) != 0 {
			t.Fatalf("startup idle timeout: classified=%v capacity=%+v decision=%+v terminal=%+v impl=%d verdicts=%+v error=%v", classified, capacityErr, decision, terminal, impl, execution.verdicts, err)
		}
		return
	}
	if scenario.memoryCeiling {
		decision, ok := FailureDecision(err)
		if !errors.Is(err, ErrSessionMemoryCeilingExceeded) || !ok || decision.Outcome != "instance" || len(execution.verdicts) != 0 {
			t.Fatalf("memory ceiling: instance attribution=%+v verdicts=%+v error=%v", decision, execution.verdicts, err)
		}
		return
	}
	if scenario.expireSession {
		if !errors.Is(err, ErrSessionDurationExceeded) || impl != 1 || len(execution.verdicts) != 1 || execution.verdicts[0].Action != progresscheck.RoundContinue || NativeDispositionFromMessage(result.FinalMessage) != nil || source.finalizationCalls != 0 {
			t.Fatalf("expired implementation: provider calls=%d verdicts=%+v message=%q finalizations=%d error=%v", impl, execution.verdicts, result.FinalMessage, source.finalizationCalls, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("implement round returned a terminal completion: %v", err)
	}
	if impl != 2 || source.checkouts != 1 || sessions.finishCalls != 1 || source.finalizationCalls != 1 || execution.finish != "succeeded" {
		t.Fatalf("implementation turns=%d checkouts=%d finished sessions=%d finalizations=%d outcome=%q", impl, source.checkouts, sessions.finishCalls, source.finalizationCalls, execution.finish)
	}
	if len(execution.timeouts) != 1 || execution.timeouts[0].Kind != sessiontimeout.TurnDeadline || execution.timeouts[0].Limit != deadline {
		t.Fatalf("typed deadline evidence = %+v", execution.timeouts)
	}
	if len(execution.verdicts) != 1 || execution.verdicts[0].Phase != "implement" || execution.verdicts[0].Action != progresscheck.RoundContinue {
		t.Fatalf("terminal evidence = %+v", execution.verdicts)
	}
}

func TestResultAwareReworkUsesProviderDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runNativeDeadlineRounds(t, deadlineRoundScenario{})
	})
}

func TestResultAwareReworkRejectsBlockedVerdict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runNativeDeadlineRounds(t, deadlineRoundScenario{judgeBlocked: true})
	})
}

func TestImplementationDeadlineKeepsOperatorAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runNativeDeadlineRounds(t, deadlineRoundScenario{answer: "Use the approved completed-row wording: complete."})
	})
}

type nonResumableDiffAgent struct{}

func (nonResumableDiffAgent) RunTurn(_ context.Context, _ AgentTurnRequest, _ AgentUpdateHandler) (AgentTurnResult, error) {
	return AgentTurnResult{ThreadID: "thread-1", TurnID: "turn-1", SessionID: "session-1"}, nil
}

func TestRunRefreshesDiffStatsOnNativeRecoveryRequired(t *testing.T) {
	info := workspace.Info{Path: t.TempDir()}
	backend := &completedExecutionWorkspace{
		retainedExecutionWorkspace: retainedExecutionWorkspace{
			fakeWorkspaceBackend: &fakeWorkspaceBackend{
				info:           info,
				diffStat:       workspace.DiffStat{Files: 1, Added: 3, HeadSHA: "head-sha"},
				recoveryStates: []workspace.RecoveryState{{HeadSHA: "head-sha", UntrackedPaths: []string{"agent-output.txt"}}},
			},
		},
		finalizationErr: &workspace.SourceFinalizationIncomplete{Status: workspace.MergePrepareStatusDirty},
	}
	cfg := config.Config{Tracker: config.Tracker{Kind: config.TrackerHubNative}}
	r, err := NewRunner(Dependencies{
		ProcessSource: emptyProcessSource,
		Workflow:      config.Workflow{Config: cfg, Prompt: "Complete the work"},
		Workspace:     backend,
		AgentBackend:  nonResumableDiffAgent{},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := r.Run(t.Context(), RunRequest{
		ProjectID: "local",
		Issue:     connector.Issue{ID: "wi_1", Identifier: "PRJ#1", State: "In Progress"},
		Mode:      RunModeImplement,
		Execution: &finalizingTestExecution{},
	})
	if !errors.Is(err, ErrNativeRecoveryRequired) {
		t.Fatalf("Run() error = %v, want %v", err, ErrNativeRecoveryRequired)
	}
	if failure := nativeTerminalFailure(err, time.Now().UTC(), false); failure == nil || !strings.Contains(failure.Error, "source finalization has uncommitted changes") {
		t.Fatalf("nativeTerminalFailure() = %+v, want source finalization cause preserved on line 1", failure)
	}
	if result.DiffStats.FilesChanged != 1 || result.DiffStats.AddedLines != 3 || result.DiffStats.Status != "changed" {
		t.Fatalf("DiffStats = %+v, want 1 file / 3 added / changed", result.DiffStats)
	}
	if !result.DiffStats.RecoveryStateExpected || !result.DiffStats.RecoveryStateAvailable || len(result.DiffStats.UntrackedPaths) != 1 || result.DiffStats.UntrackedPaths[0] != "agent-output.txt" {
		t.Fatalf("DiffStats recovery = %+v, want expected+available with agent-output.txt", result.DiffStats)
	}
}

type stubAdvanceDiffBackend struct {
	workspace.Backend
	advanced string
	calls    int
}

func (b *stubAdvanceDiffBackend) AdvanceDiffBase(context.Context, workspace.Info, workspace.Issue, string, string) string {
	b.calls++
	return b.advanced
}

func TestAdvanceFinalizedDiffBasePreservesUnchangedPublishedSource(t *testing.T) {
	versionBase := strings.Repeat("a", 40)
	publishedHead := strings.Repeat("b", 40)
	newHead := strings.Repeat("c", 40)
	movedPRBase := strings.Repeat("d", 40)
	upstream := strings.Repeat("e", 40)
	info := workspace.Info{Path: t.TempDir()}

	sourceIssue := workspace.Issue{Source: &workspace.ChangeSource{Version: tracker.ChangeVersion{ChangeVersionInput: tracker.ChangeVersionInput{BaseSHA: versionBase, HeadSHA: publishedHead}}}}
	phaseRecovery := tracker.NativeRecovery{
		ChangeDetail: &tracker.ChangeDetail{
			Change: tracker.ChangeRequest{ID: "change_1", CurrentVersion: "version_1"},
			Versions: []tracker.ChangeVersion{
				{ID: "version_1", ChangeVersionInput: tracker.ChangeVersionInput{BaseSHA: versionBase, HeadSHA: publishedHead}},
			},
		},
	}

	for _, test := range []struct {
		name      string
		issue     workspace.Issue
		recovery  tracker.NativeRecovery
		base      string
		head      string
		wantBase  string
		wantCalls int
	}{
		{
			name:      "unchanged published head with matching base",
			issue:     sourceIssue,
			base:      versionBase,
			head:      publishedHead,
			wantBase:  versionBase,
			wantCalls: 0,
		},
		{
			name:      "unchanged published head with moved PR base",
			issue:     sourceIssue,
			base:      movedPRBase,
			head:      publishedHead,
			wantBase:  versionBase,
			wantCalls: 0,
		},
		{
			name:      "unchanged published head via recovery change detail with moved PR base",
			issue:     workspace.Issue{},
			recovery:  phaseRecovery,
			base:      movedPRBase,
			head:      publishedHead,
			wantBase:  versionBase,
			wantCalls: 0,
		},
		{
			name:      "moved rework head advances base",
			issue:     sourceIssue,
			base:      versionBase,
			head:      newHead,
			wantBase:  upstream,
			wantCalls: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := &stubAdvanceDiffBackend{advanced: upstream}
			got := advanceFinalizedDiffBase(t.Context(), backend, info, test.issue, test.recovery, test.base, test.head)
			if got != test.wantBase || backend.calls != test.wantCalls {
				t.Fatalf("got=%q calls=%d, want base=%q calls=%d", got, backend.calls, test.wantBase, test.wantCalls)
			}
		})
	}
}

func TestNativeImplementationSessionCeilingOutcomes(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		scenario deadlineRoundScenario
	}{
		{"blocked verdict normalizes to continue and retires expired session", deadlineRoundScenario{expireSession: true, judgeBlocked: true}},
		{"continue retires the expired session", deadlineRoundScenario{expireSession: true}},
		{"memory ceiling stays instance owned", deadlineRoundScenario{memoryCeiling: true}},
		{"startup idle expiry routes to instance owner without round verdict", deadlineRoundScenario{startupIdleTimeout: true}},
		{"human action", deadlineRoundScenario{expireSession: true, humanAction: "Which requirement should take precedence?"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runNativeDeadlineRounds(t, test.scenario)
		})
	}
}
