package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner/internal/gitfixture"
	"github.com/digitaldrywood/detent/internal/runner/workergithub"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type noopValidationProcess struct{}

func (noopValidationProcess) Started(context.Context, procgroup.Identity) error         { return nil }
func (noopValidationProcess) Finished(context.Context, gate.CommandResult, error) error { return nil }

type noChangeLandingExecution struct {
	testExecution
	landingStub
	eligible       bool
	base           string
	reviewCalls    int
	validatorCalls int
	change         *NativeChange
}

func (e *noChangeLandingExecution) PrepareNoChange(_ context.Context, base string) (string, bool, error) {
	e.base = base
	return "verified no-change evidence", e.eligible, nil
}

func (e *noChangeLandingExecution) NativeChange() *NativeChange { return e.change }

func (e *noChangeLandingExecution) ReviewVersion(context.Context) (NativeValidation, error) {
	e.reviewCalls++
	return NativeValidation{}, nil
}

func (e *noChangeLandingExecution) ValidatorVersion(context.Context) (NativeValidation, error) {
	e.validatorCalls++
	return NativeValidation{}, nil
}

func (*noChangeLandingExecution) RecordValidator(context.Context, gate.ValidatorResult) error {
	return nil
}

func TestPrepareNoChangeReviewWorkspaceChecksOutPinnedBase(t *testing.T) {
	t.Parallel()
	source := initRunnerSourceRepo(t)
	base := strings.TrimSpace(runRunnerGit(t, source, "rev-parse", "HEAD"))
	backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{
		ProcessSource: emptyProcessSource,
		Root:          t.TempDir(),
		SourceRoot:    source,
		AutoBranch:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	issue := workspace.Issue{
		ID:               "wi_nochange",
		Identifier:       "example-project#1",
		AttemptWorkspace: workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"},
	}
	info, err := backend.Create(t.Context(), issue)
	if err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, info.Path, "checkout", "-b", "other")
	runRunnerGit(t, info.Path, "commit", "--allow-empty", "-m", "prior phase")
	prior := strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD"))
	runRunnerGit(t, info.Path, "checkout", info.Branch)
	runRunnerGit(t, info.Path, "merge", "--no-ff", "-s", "ours", "-m", "retain phase history", prior)
	retained := strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD"))

	for _, tc := range []struct {
		name      string
		noChange  bool
		wantClone bool
	}{
		{name: "same tree retained history commit clones pinned base for LocalGit", noChange: true, wantClone: true},
		{name: "non-no-change never clones", noChange: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			input := NativeValidation{
				Version: &tracker.ChangeVersion{ChangeVersionInput: tracker.ChangeVersionInput{BaseSHA: base, HeadSHA: base}},
			}
			if tc.noChange {
				input.NoChange = &tracker.NativeNoChangeCompletion{VerifiedSHA: base}
			}
			original := &retainedReviewWorkspace{backend: backend, info: info, issue: issue}
			got, cleanup, err := prepareNoChangeReviewWorkspace(t.Context(), RunRequest{retainedReview: original}, input)
			if err != nil {
				t.Fatalf("prepareNoChangeReviewWorkspace() error = %v", err)
			}
			defer func() {
				if cleanupErr := cleanup(); cleanupErr != nil {
					t.Fatalf("cleanup() error = %v", cleanupErr)
				}
			}()
			if tc.wantClone {
				if got.info.Path == info.Path {
					t.Fatalf("expected detached base clone, got original path %q", got.info.Path)
				}
				gotHead, err := backend.Head(t.Context(), got.info, got.issue)
				if err != nil || strings.TrimSpace(gotHead) != base {
					t.Fatalf("LocalGit.Head() = %q, %v; want %q", gotHead, err, base)
				}
				if err := backend.VerifyReviewTree(t.Context(), got.info, got.issue); err != nil {
					t.Fatalf("LocalGit.VerifyReviewTree() error = %v", err)
				}
				cmdIssue := got.issue
				cmdIssue.PullRequestHeadSHA = base
				cmdCtx := workspace.WithValidationProcessOwner(t.Context(), func(context.Context, workspace.Info, workspace.Issue, string) (workspace.ValidationProcess, error) {
					return noopValidationProcess{}, nil
				})
				receipt, err := backend.RunReviewCommand(cmdCtx, got.info, cmdIssue, "git rev-parse HEAD")
				if err != nil || receipt.ExitCode != 0 || receipt.HeadSHA != base {
					t.Fatalf("LocalGit.RunReviewCommand() = %+v, %v; want exit 0 at %q", receipt, err, base)
				}
				if retainedHead := strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD")); retainedHead != retained {
					t.Fatalf("retained workspace HEAD mutated to %q, want %q", retainedHead, retained)
				}
			} else if got != original {
				t.Fatalf("expected original workspace, got clone %q", got.info.Path)
			}
		})
	}
}

func TestNoChangeEmptyLandingRunsRequiredGates(t *testing.T) {
	for _, eligible := range []bool{true, false} {
		t.Run(map[bool]string{true: "accepted base evidence enters required gates", false: "missing evidence retains nothing_to_land"}[eligible], func(t *testing.T) {
			base := strings.Repeat("b", 40)
			e := &noChangeLandingExecution{eligible: eligible, landingStub: landingStub{target: NativeLandingTarget{ChangeID: "change_example", VersionID: "version_example", BaseSHA: strings.Repeat("a", 40), HeadSHA: base}}, change: &NativeChange{NoChange: &tracker.NativeNoChangeCompletion{VerifiedSHA: base}}}
			backend := &landingBackend{err: &workspace.LandRefusal{Kind: workspace.LandRefusalNothing, BaseSHA: base, TargetBranch: "main", Reason: "the published source has no deliverable to verify"}}
			r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{Run: "true", AutomatedReview: gate.AutomatedReviewRequired, Validator: gate.ValidatorConfig{Enabled: true}}}}, Workspace: &fakeWorkspaceBackend{}, AgentBackend: &fakeCodexClient{}})
			if err != nil {
				t.Fatal(err)
			}
			result, err := r.landNativeChange(t.Context(), RunRequest{Execution: e}, e, backend, workspace.Info{Path: t.TempDir()}, workspace.Issue{}, workergithub.Policy{}, nil)
			if err != nil || e.base != base {
				t.Fatalf("landing did not transfer current base: %+v %v", result, err)
			}
			if eligible {
				if e.reviewCalls != 1 || e.validatorCalls != 1 || result.NativeChange != e.change || result.NativeLanding != nil || !result.sourceReviewed {
					t.Fatalf("empty Change bypassed evidence gates: %+v review=%d validator=%d", result, e.reviewCalls, e.validatorCalls)
				}
			} else if result.NativeLanding == nil || result.NativeLanding.RefusalKind != workspace.LandRefusalNothing || e.reviewCalls != 0 || e.validatorCalls != 0 {
				t.Fatalf("unaccepted empty Change lost its refusal: %+v", result)
			}
		})
	}
}

type noChangeRetainedReviewBackend struct {
	landingBackend
	head string
	tree string
}

func (b *noChangeRetainedReviewBackend) Head(context.Context, workspace.Info, workspace.Issue) (string, error) {
	return b.head, nil
}

func (*noChangeRetainedReviewBackend) VerifyReviewTree(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}

func (b *noChangeRetainedReviewBackend) RunReviewCommand(_ context.Context, _ workspace.Info, _ workspace.Issue, command string) (gate.CommandResult, error) {
	tree := b.tree
	if tree == "" {
		tree = b.head
	}
	return gate.CommandResult{Command: command, HeadSHA: b.head, TreeSHA: tree, ExitCode: 0}, nil
}

func (*noChangeRetainedReviewBackend) PreserveIssue(context.Context, workspace.Issue) (workspace.Preservation, error) {
	return workspace.Preservation{}, nil
}

func (*noChangeValidationLandingExecution) PrepareMergeResolution(context.Context) error { return nil }

type noChangeValidationLandingExecution struct {
	noChangeLandingExecution
	version       *tracker.ChangeVersion
	recorded      gate.ValidatorResult
	prepareFinish int
	finishOutcome string
}

func (e *noChangeValidationLandingExecution) PrepareFinish(context.Context, string, string, *tracker.NativeTerminalFailure) error {
	e.prepareFinish++
	return nil
}

func (e *noChangeValidationLandingExecution) Finish(_ context.Context, outcome string) error {
	e.finishOutcome = outcome
	return nil
}

func (e *noChangeValidationLandingExecution) ValidatorVersion(context.Context) (NativeValidation, error) {
	e.validatorCalls++
	return NativeValidation{
		NoChange: e.change.NoChange,
		Version:  e.version,
		Diff:     &connector.ValidationDiff{Repository: e.version.Repository, BaseSHA: e.version.BaseSHA, HeadSHA: e.version.HeadSHA, Digest: "empty-diff"},
	}, nil
}

func (e *noChangeValidationLandingExecution) RecordValidator(_ context.Context, result gate.ValidatorResult) error {
	e.recorded = result
	return nil
}

func TestLandingDoesNotFailValidatorWithMissingRetainedReview(t *testing.T) {
	t.Parallel()
	base := strings.Repeat("b", 40)
	version := &tracker.ChangeVersion{
		ID: "version_nochange",
		ChangeVersionInput: tracker.ChangeVersionInput{
			Repository: "example-org/example-project",
			BaseSHA:    base,
			HeadSHA:    base,
		},
	}
	version.Policy.Gates.Validator = true

	t.Run("no-change empty landing passes held workspace to validator and runs once", func(t *testing.T) {
		t.Parallel()
		e := &noChangeValidationLandingExecution{
			noChangeLandingExecution: noChangeLandingExecution{
				eligible: true,
				landingStub: landingStub{target: NativeLandingTarget{
					ChangeID: "change_example", VersionID: "version_example", BaseSHA: strings.Repeat("a", 40), HeadSHA: base,
				}},
				change: &NativeChange{NoChange: &tracker.NativeNoChangeCompletion{VerifiedSHA: base}},
			},
			version: version,
		}
		backend := &noChangeRetainedReviewBackend{
			landingBackend: landingBackend{
				Backend: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
				err:     &workspace.LandRefusal{Kind: workspace.LandRefusalNothing, BaseSHA: base, TargetBranch: "main", Reason: "nothing left to land"},
			},
			head: base,
		}
		agent := &fakeCodexClient{
			updates: []AgentUpdate{{Type: AgentUpdateMessageDelta, Delta: `{"verdict":"pass","score":1,"summary":"Verified against base"}`}},
		}
		r, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			Workflow: config.Workflow{Config: config.Config{
				Gate: gate.Config{Run: "true", AutomatedReview: gate.AutomatedReviewOff, Validator: gate.ValidatorConfig{Enabled: true}},
			}},
			Workspace:    backend,
			AgentBackend: agent,
			Store:        &fakeSessionStore{sessionID: 42},
		})
		if err != nil {
			t.Fatal(err)
		}
		result, err := r.Run(t.Context(), RunRequest{
			Issue:     connector.Issue{ID: "wi_example", Identifier: "example-org/example-project#1"},
			Mode:      RunModeMerge,
			Execution: e,
		})
		if err != nil {
			t.Fatalf("Run() error = %v, want nil", err)
		}
		if e.validatorCalls != 1 {
			t.Fatalf("validatorCalls = %d, want 1", e.validatorCalls)
		}
		if e.recorded.Verdict != gate.ValidatorVerdictPass || e.finishOutcome != "succeeded" || !result.sourceReviewed {
			t.Fatalf("unexpected result: verdict=%q finish=%q sourceReviewed=%t", e.recorded.Verdict, e.finishOutcome, result.sourceReviewed)
		}
	})

	t.Run("refused landing skips post-run validateNativeChange", func(t *testing.T) {
		t.Parallel()
		e := &noChangeValidationLandingExecution{
			noChangeLandingExecution: noChangeLandingExecution{
				eligible: false,
				landingStub: landingStub{target: NativeLandingTarget{
					ChangeID: "change_example", VersionID: "version_example", BaseSHA: strings.Repeat("a", 40), HeadSHA: base,
				}},
				change: &NativeChange{NoChange: &tracker.NativeNoChangeCompletion{VerifiedSHA: base}},
			},
			version: version,
		}
		backend := &noChangeRetainedReviewBackend{
			landingBackend: landingBackend{
				Backend: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
				err:     &workspace.LandRefusal{Kind: workspace.LandRefusalConflict, BaseSHA: base, TargetBranch: "main", Reason: "merge conflict"},
			},
			head: base,
		}
		r, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			Workflow: config.Workflow{Config: config.Config{
				Gate: gate.Config{Run: "true", AutomatedReview: gate.AutomatedReviewOff, Validator: gate.ValidatorConfig{Enabled: true}},
			}},
			Workspace:    backend,
			AgentBackend: &fakeCodexClient{},
		})
		if err != nil {
			t.Fatal(err)
		}
		result, err := r.Run(t.Context(), RunRequest{
			Issue:     connector.Issue{ID: "wi_example", Identifier: "example-org/example-project#2"},
			Mode:      RunModeMerge,
			Execution: e,
		})
		if err != nil {
			t.Fatalf("Run() error = %v, want nil", err)
		}
		if e.validatorCalls != 0 {
			t.Fatalf("refused landing called validator %d times, want 0", e.validatorCalls)
		}
		if result.Output != RunOutputNativeLandingRefused || result.NativeLanding == nil || result.NativeLanding.RefusalKind != workspace.LandRefusalConflict {
			t.Fatalf("refused landing result = %+v", result)
		}
	})

	t.Run("landing wait with empty refusal kind skips post-run validateNativeChange", func(t *testing.T) {
		t.Parallel()
		e := &noChangeValidationLandingExecution{
			noChangeLandingExecution: noChangeLandingExecution{
				landingStub: landingStub{target: NativeLandingTarget{
					ChangeID: "change_example", VersionID: "version_example", BaseSHA: strings.Repeat("a", 40), HeadSHA: base,
				}},
				change: &NativeChange{NoChange: &tracker.NativeNoChangeCompletion{VerifiedSHA: base}},
			},
			version: version,
		}
		backend := &noChangeRetainedReviewBackend{
			landingBackend: landingBackend{
				Backend: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
				result:  workspace.LandResult{CI: &tracker.NativeLandingCIReceipt{State: "pending", HeadSHA: base}},
			},
			head: base,
		}
		r, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			Workflow: config.Workflow{Config: config.Config{
				Gate: gate.Config{Run: "true", AutomatedReview: gate.AutomatedReviewOff, Validator: gate.ValidatorConfig{Enabled: true}},
			}},
			Workspace:    backend,
			AgentBackend: &fakeCodexClient{},
		})
		if err != nil {
			t.Fatal(err)
		}
		result, err := r.Run(t.Context(), RunRequest{
			Issue:     connector.Issue{ID: "wi_example", Identifier: "example-org/example-project#4"},
			Mode:      RunModeMerge,
			Execution: e,
		})
		if err != nil {
			t.Fatalf("Run() error = %v, want nil", err)
		}
		if e.validatorCalls != 0 {
			t.Fatalf("landing wait called validator %d times, want 0", e.validatorCalls)
		}
		if result.NativeLanding == nil || result.NativeLanding.RefusalKind != "" || result.NativeLanding.Landed {
			t.Fatalf("landing wait result = %+v", result)
		}
	})
}

func TestNoChangeAheadOfBaseTriggersInSessionRepair(t *testing.T) {
	t.Parallel()
	noChangeMsg := "```detent-status\nschema: 1\nstatus: no_change_needed\nfields:\n  completion_verified_sha: abc\n  completion_evidence: Already implemented\n```"
	completeMsg := "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"

	for _, tc := range []struct {
		name           string
		secondTurnMsg  string
		wantErr        bool
		wantFinalState string
	}{
		{
			name:           "repair turn completes normally and publishes unmerged commits",
			secondTurnMsg:  completeMsg,
			wantFinalState: FinalStateCompleted,
		},
		{
			name:          "repeated no_change_needed on repair turn fails cleanly",
			secondTurnMsg: noChangeMsg,
			wantErr:       true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := initRunnerSourceRepo(t)
			gitfixture.AddOrigin(t, source, runRunnerGit)
			backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{
				ProcessSource: emptyProcessSource,
				Root:          filepath.Join(t.TempDir(), "workspaces"),
				SourceRoot:    source,
				AutoBranch:    true,
			})
			if err != nil {
				t.Fatal(err)
			}

			execution := &retryStepExecution{finalizingTestExecution: &finalizingTestExecution{}}
			var repairPrompt string
			var repairResume AgentResume
			var committedSHA string
			agent := &completedTurnBackend{
				fakeCodexClient: fakeCodexClient{
					updates: []AgentUpdate{
						{Type: AgentUpdateMessageDelta, Delta: noChangeMsg},
						{Type: AgentUpdateTurnCompleted, Status: "completed"},
					},
					result: AgentTurnResult{ThreadID: "impl-thread", SessionID: "impl-session", TurnID: "turn-1"},
				},
			}
			agent.beforeTurn = func(request AgentTurnRequest) {
				if agent.calls == 0 {
					if writeErr := os.WriteFile(filepath.Join(request.Workspace, "feature.txt"), []byte("unmerged work\n"), 0o600); writeErr != nil {
						t.Fatal(writeErr)
					}
					runRunnerGit(t, request.Workspace, "add", "feature.txt")
					runRunnerGit(t, request.Workspace, "commit", "-m", "feat: unmerged change")
					committedSHA = strings.TrimSpace(runRunnerGit(t, request.Workspace, "rev-parse", "HEAD"))
					return
				}
				repairPrompt = request.Prompt
				repairResume = request.Resume
				agent.updates = []AgentUpdate{
					{Type: AgentUpdateMessageDelta, Delta: tc.secondTurnMsg},
					{Type: AgentUpdateTurnCompleted, Status: "completed"},
				}
				agent.result = AgentTurnResult{ThreadID: "impl-thread", SessionID: "impl-session", TurnID: "turn-2"}
			}
			agent.afterTurn = func() {}

			r, err := NewRunner(Dependencies{
				ProcessSource: emptyProcessSource,
				Workflow:      config.Workflow{Config: config.Config{Gate: gate.Config{Run: "true"}}, Prompt: "Complete the native issue"},
				Workspace:     backend,
				AgentBackend:  agent,
			})
			if err != nil {
				t.Fatal(err)
			}

			result, runErr := r.Run(t.Context(), RunRequest{
				Execution: execution,
				Issue:     connector.Issue{ID: "wi_nochange_ahead", Identifier: "example-project#9", State: "Rework"},
				Mode:      RunModeImplement,
			})
			if agent.calls != 2 {
				t.Fatalf("agent turns = %d, want 2 (runErr=%v)", agent.calls, runErr)
			}
			if repairResume.ThreadID != "impl-thread" || repairResume.SessionID != "impl-session" {
				t.Fatalf("repair turn did not resume active session: %+v", repairResume)
			}
			for _, want := range []string{
				"no_change_needed",
				"unmerged commits ahead of main",
			} {
				if !strings.Contains(repairPrompt, want) {
					t.Fatalf("repair prompt missing %q: %q", want, repairPrompt)
				}
			}
			if tc.wantErr {
				if !errors.Is(runErr, workspace.ErrMergeResolutionInvalid) || !errors.Is(runErr, ErrNativeRecoveryRequired) || execution.published {
					t.Fatalf("repeated no_change_needed err = %v, published = %t; want ErrMergeResolutionInvalid + ErrNativeRecoveryRequired and unpublished", runErr, execution.published)
				}
				return
			}
			if runErr != nil {
				t.Fatalf("Run() error = %v, want nil", runErr)
			}
			if result.FinalState != tc.wantFinalState || result.FinalMessage != completeMsg || !execution.published || execution.checkpoint.HeadSHA != committedSHA {
				t.Fatalf("Run() finalState=%q published=%t head=%q want state=%q published=true head=%q", result.FinalState, execution.published, execution.checkpoint.HeadSHA, tc.wantFinalState, committedSHA)
			}
		})
	}
}
