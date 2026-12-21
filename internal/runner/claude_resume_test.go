package runner_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/claudecode"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

const claudeRunnerResumeHelperEnv = "DETENT_CLAUDE_RUNNER_RESUME_HELPER"

func TestRunnerClaudeResumeAvailabilityAndRecovery(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git Claude resume integration test in -short mode")
	}
	t.Parallel()

	const (
		syntheticSessionID = "11111111-1111-4111-8111-111111111111"
		previousAttemptID  = "attempt_11111111111111111111111111111111"
	)

	finishWriteErr := errors.New("hub finish transport failed")

	tests := []struct {
		name            string
		hasTranscript   bool
		postInitReject  bool
		differentHost   bool
		alterCheckout   bool
		missingFence    bool
		reapFailure     bool
		finishErr       error
		wantErr         error
		wantErrContains string
		wantVerifyCalls int
		wantTurnCount   int
		wantResumedTurn bool
		wantAction      string
		wantReason      string
	}{
		{
			name:            "matching checkout with unavailable transcript falls back to fresh",
			hasTranscript:   false,
			wantVerifyCalls: 1,
			wantTurnCount:   1,
			wantResumedTurn: false,
			wantAction:      "fresh_checkout",
			wantReason:      "resume_unavailable: claude resume session unavailable: resume_target_not_found",
		},
		{
			name:            "matching checkout with post-handshake rejection falls back to fresh",
			hasTranscript:   false,
			postInitReject:  true,
			wantVerifyCalls: 1,
			wantTurnCount:   1,
			wantResumedTurn: false,
			wantAction:      "fresh_checkout",
			wantReason:      "resume_unavailable: claude resume session unavailable: resume_target_not_found",
		},
		{
			name:            "matching checkout with usable transcript resumes session",
			hasTranscript:   true,
			wantVerifyCalls: 1,
			wantTurnCount:   1,
			wantResumedTurn: true,
			wantAction:      "resume_session",
			wantReason:      "verified_local_session",
		},
		{
			name:            "different machine starts fresh without probing",
			hasTranscript:   true,
			differentHost:   true,
			reapFailure:     true,
			wantVerifyCalls: 0,
			wantTurnCount:   1,
			wantResumedTurn: false,
			wantAction:      "fresh_checkout",
			wantReason:      "session_restart_required",
		},
		{
			name:            "altered checkout stays intact without probing",
			hasTranscript:   true,
			alterCheckout:   true,
			reapFailure:     true,
			wantErr:         workspace.ErrWorkspacePreserved,
			wantErrContains: "retained checkout differs",
			wantVerifyCalls: 0,
			wantTurnCount:   0,
		},
		{
			name:            "missing attempt fencing owner fails closed",
			hasTranscript:   true,
			missingFence:    true,
			wantErr:         runner.ErrExecutionAuthorityUnavailable,
			wantVerifyCalls: 0,
			wantTurnCount:   0,
		},
		{
			name:            "probe reap failure aborts before recovery",
			hasTranscript:   false,
			reapFailure:     true,
			wantErr:         runner.ErrWorkerProcessReap,
			wantVerifyCalls: 1,
			wantTurnCount:   0,
		},
		{
			name:            "successful probe with failing hub finish write aborts before recovery",
			hasTranscript:   true,
			finishErr:       finishWriteErr,
			wantErr:         finishWriteErr,
			wantVerifyCalls: 1,
			wantTurnCount:   0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			root := t.TempDir()
			origin := filepath.Join(root, "origin.git")
			source := filepath.Join(root, "source")
			runClaudeResumeGit(t, root, "init", "--bare", origin)
			runClaudeResumeGit(t, root, "clone", origin, source)
			runClaudeResumeGit(t, source, "config", "user.email", "test@example.com")
			runClaudeResumeGit(t, source, "config", "user.name", "Detent Test")
			if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("initial\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runClaudeResumeGit(t, source, "add", "README.md")
			runClaudeResumeGit(t, source, "commit", "-m", "initial")
			runClaudeResumeGit(t, source, "branch", "-M", "main")
			runClaudeResumeGit(t, source, "push", "-u", "origin", "main")
			runClaudeResumeGit(t, origin, "symbolic-ref", "HEAD", "refs/heads/main")

			emptyProcesses := func(context.Context, string) ([]int, error) { return nil, nil }
			gitWorkspace, err := workspace.NewLocalGit(workspace.LocalGitOptions{
				ProcessSource: emptyProcesses,
				SourceRoot:    source,
				Root:          filepath.Join(root, "workspaces"),
				AutoBranch:    true,
			})
			if err != nil {
				t.Fatal(err)
			}
			issue := connector.Issue{
				ID:         "wi_claude_resume",
				Identifier: "example-org/example-project#2278",
				Title:      "Verify Claude resume availability",
				State:      "In Progress",
				BranchName: "example/wi-claude-resume",
			}
			workspaceIssue := workspace.Issue{ProjectID: "prj_example", ID: issue.ID, Identifier: issue.Identifier, BranchName: issue.BranchName}
			info, err := gitWorkspace.Create(ctx, workspaceIssue)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(info.Path, "feature.md"), []byte("retained feature\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runClaudeResumeGit(t, info.Path, "add", "feature.md")
			runClaudeResumeGit(t, info.Path, "commit", "-m", "retained feature")

			localState, err := gitWorkspace.RecoveryState(ctx, info, workspaceIssue)
			if err != nil {
				t.Fatal(err)
			}
			if test.alterCheckout {
				runClaudeResumeGit(t, info.Path, "commit", "--allow-empty", "-m", "altered local head")
			}

			transcriptsDir := t.TempDir()
			if test.hasTranscript {
				transcriptPath := filepath.Join(transcriptsDir, syntheticSessionID+".jsonl")
				if err := os.WriteFile(transcriptPath, []byte(`{"type":"user","sessionId":"`+syntheticSessionID+`"}`+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			coverDir := t.TempDir()
			var verifyCalls int
			var turnCalls [][]string
			backend, err := claudecode.NewAgentBackend(claudecode.Options{
				CommandFactoryWithArgs: func(cmdCtx context.Context, args []string) *exec.Cmd {
					if slices.Contains(args, "--input-format") {
						verifyCalls++
					} else if slices.Contains(args, "-p") {
						turnCalls = append(turnCalls, append([]string(nil), args...))
					}
					cmd := exec.CommandContext(cmdCtx, os.Args[0], "-test.run=^TestClaudeRunnerResumeHelper$", "--")
					cmd.Args = append(cmd.Args, args...)
					cmd.Env = append(os.Environ(),
						claudeRunnerResumeHelperEnv+"=1",
						"DETENT_CLAUDE_SYNTHETIC_TRANSCRIPTS="+transcriptsDir,
						"GOCOVERDIR="+coverDir,
					)
					if test.postInitReject {
						cmd.Env = append(cmd.Env, "DETENT_CLAUDE_POST_INIT_REJECT=1")
					}
					return cmd
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			cfg := config.Config{}
			cfg.Tracker.Kind = config.TrackerHubNative
			cfg.Agents.Backends = []config.AgentBackend{{ID: "claude", Kind: config.AgentBackendClaudeCode, Command: "claude"}}
			cfg.Agents.Routes = []config.AgentRoute{{Name: "default", Role: runner.RoleCode, Backend: "claude", Model: "fable", Default: true}}

			now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
			runtimeIdentity := agentidentity.Configured("claude", config.AgentBackendClaudeCode, "default", runner.RoleCode, "fable", "", "", "", now)
			runtimeIdentity.ResolvedModel = agentidentity.NewValue("fable", agentidentity.ProvenanceRuntime)
			resumeStore := &claudeResumeTestStore{
				state: store.AgentResumeState{
					DetentSessionID:   42,
					ProviderThreadID:  syntheticSessionID,
					ProviderSessionID: syntheticSessionID,
					RequestedModel:    "fable",
					Model:             "fable",
					AgentBackendID:    "claude",
					AgentBackendKind:  config.AgentBackendClaudeCode,
					AgentRole:         runner.RoleCode,
					RuntimeIdentity:   runtimeIdentity,
				},
			}

			var agentBackend runner.AgentBackend = backend
			if test.reapFailure {
				agentBackend = &reapFailingResumeBackend{backend: backend}
			}

			var probeFinished bool
			var probeReaped bool
			var sessionStore runner.SessionStore = resumeStore
			if test.finishErr != nil {
				sessionStore = &fencedClaudeResumeTestStore{
					claudeResumeTestStore: resumeStore,
					failFinish: func(finish store.SessionFinish) error {
						if verifyCalls == 0 {
							return nil
						}
						probeFinished = true
						probeReaped = finish.Reap != nil
						return test.finishErr
					},
				}
			}

			r, err := runner.NewRunner(runner.Dependencies{
				ProjectID:     "prj_example",
				Workflow:      config.Workflow{Config: cfg, Prompt: "Continue the issue"},
				Store:         sessionStore,
				Workspace:     gitWorkspace,
				AgentBackends: map[string]runner.AgentBackend{"claude": agentBackend},
				ProcessSource: emptyProcesses,
				Now:           func() time.Time { return now },
			})
			if err != nil {
				t.Fatal(err)
			}

			priorMachine := tracker.MachineID("machine-a")
			currentMachine := tracker.MachineID("machine-a")
			worktreeState := "unpushed"
			if test.differentHost {
				currentMachine = tracker.MachineID("machine-b")
				worktreeState = "clean"
			}
			checkpoint := tracker.NativeCheckpoint{
				Storage:         "local_only",
				Availability:    "available",
				WorktreeState:   worktreeState,
				HeadSHA:         localState.HeadSHA,
				WorkspaceDigest: localState.WorkspaceFingerprint,
				Resume:          "resume_session",
				ExternalEffect:  "none",
				EffectState:     "none",
			}
			priorStatus := "failed"
			if test.alterCheckout {
				priorStatus = "interrupted"
			}
			execution := &claudeResumeTestExecution{
				recovery: tracker.NativeRecovery{
					Lease: tracker.NativeLease{ID: "lease-2", MachineID: currentMachine, FencingToken: 2},
					Attempts: []tracker.NativeAttempt{{
						Status:     priorStatus,
						Checkpoint: &checkpoint,
						NativeRunData: tracker.NativeRunData{
							AttemptID:    previousAttemptID,
							MachineID:    priorMachine,
							LeaseID:      "lease-1",
							FencingToken: 1,
							Identity: &tracker.NativeExecutionIdentity{
								Role:    runner.RoleCode,
								Backend: "claude",
								Model:   "fable",
							},
							Runtime: &tracker.NativeRuntimeObservation{Identity: runtimeIdentity},
						},
					}},
				},
			}

			runCtx := ctx
			if test.missingFence || test.finishErr != nil {
				runCtx = workspace.WithAttemptWorkspace(runCtx, workspace.AttemptWorkspace{
					Organization: "org_example",
					Project:      "prj_example",
					Attempt:      "attempt_22222222222222222222222222222222",
				})
			}

			_, err = r.Run(runCtx, runner.RunRequest{
				ProjectID: "prj_example",
				Issue:     issue,
				Mode:      runner.RunModeImplement,
				Execution: execution,
			})

			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("Run() error = %v, want %v", err, test.wantErr)
				}
				if test.wantErrContains != "" && !strings.Contains(err.Error(), test.wantErrContains) {
					t.Fatalf("Run() error = %q, want substring %q", err.Error(), test.wantErrContains)
				}
				if verifyCalls != test.wantVerifyCalls {
					t.Fatalf("verifyCalls = %d, want %d", verifyCalls, test.wantVerifyCalls)
				}
				if len(turnCalls) != test.wantTurnCount {
					t.Fatalf("turnCalls = %d, want %d", len(turnCalls), test.wantTurnCount)
				}
				if execution.recoveryDecision != nil {
					t.Fatalf("recoveryDecision = %+v, want nil on error", execution.recoveryDecision)
				}
				if test.finishErr != nil {
					if verifyCalls != 1 || !probeFinished || !probeReaped {
						t.Fatalf("probe finish state verifyCalls=%d finished=%t reaped=%t, want 1/true/true", verifyCalls, probeFinished, probeReaped)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("Run() unexpected error = %v", err)
			}
			if verifyCalls != test.wantVerifyCalls {
				t.Fatalf("verifyCalls = %d, want %d", verifyCalls, test.wantVerifyCalls)
			}
			if len(turnCalls) != test.wantTurnCount {
				t.Fatalf("turnCalls = %d, want %d", len(turnCalls), test.wantTurnCount)
			}
			hasResumeArg := slices.Contains(turnCalls[0], "--resume")
			if hasResumeArg != test.wantResumedTurn {
				t.Fatalf("turn argv %v has --resume=%t, want %t", turnCalls[0], hasResumeArg, test.wantResumedTurn)
			}
			if test.wantResumedTurn && !slices.Contains(turnCalls[0], syntheticSessionID) {
				t.Fatalf("resumed turn argv %v missing session id %q", turnCalls[0], syntheticSessionID)
			}
			if execution.recoveryDecision == nil || execution.recoveryDecision.Action != test.wantAction || execution.recoveryDecision.Reason != test.wantReason {
				t.Fatalf("retained recovery decision = %+v, want action=%q reason=%q", execution.recoveryDecision, test.wantAction, test.wantReason)
			}
			if !strings.Contains(runClaudeResumeGit(t, info.Path, "show", "HEAD:feature.md"), "retained feature") {
				t.Fatal("retained checkout commit was lost during recovery")
			}
		})
	}
}

func TestRunnerClaudeClosedStdinIncompleteSourceRecovery(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git Claude recovery integration test in -short mode")
	}
	t.Parallel()

	ctx := t.Context()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	source := filepath.Join(root, "source")
	runClaudeResumeGit(t, root, "init", "--bare", origin)
	runClaudeResumeGit(t, root, "clone", origin, source)
	runClaudeResumeGit(t, source, "config", "user.email", "test@example.com")
	runClaudeResumeGit(t, source, "config", "user.name", "Detent Test")
	if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("initial\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runClaudeResumeGit(t, source, "add", "README.md")
	runClaudeResumeGit(t, source, "commit", "-m", "initial")
	runClaudeResumeGit(t, source, "branch", "-M", "main")
	runClaudeResumeGit(t, source, "push", "-u", "origin", "main")
	runClaudeResumeGit(t, origin, "symbolic-ref", "HEAD", "refs/heads/main")

	emptyProcesses := func(context.Context, string) ([]int, error) { return nil, nil }
	gitWorkspace, err := workspace.NewLocalGit(workspace.LocalGitOptions{
		ProcessSource: emptyProcesses,
		SourceRoot:    source,
		Root:          filepath.Join(root, "workspaces"),
		AutoBranch:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	issue := connector.Issue{
		ID:         "wi_claude_closed_stdin",
		Identifier: "example-org/example-project#2278",
		Title:      "Preserve closed stdin rejection on incomplete source",
		State:      "In Progress",
		BranchName: "example/wi-claude-closed-stdin",
	}
	workspaceIssue := workspace.Issue{ProjectID: "prj_example", ID: issue.ID, Identifier: issue.Identifier, BranchName: issue.BranchName}
	info, err := gitWorkspace.Create(ctx, workspaceIssue)
	if err != nil {
		t.Fatal(err)
	}

	transcriptsDir := t.TempDir()
	coverDir := t.TempDir()
	var verifyCalls int
	var turnCalls [][]string
	var observedBeforeFresh *tracker.NativeRecoveryDecision
	execution := &claudeResumeTestExecution{
		recovery: tracker.NativeRecovery{
			Lease: tracker.NativeLease{ID: "lease-1", MachineID: tracker.MachineID("machine-a"), FencingToken: 1},
		},
	}

	backend, err := claudecode.NewAgentBackend(claudecode.Options{
		CommandFactoryWithArgs: func(cmdCtx context.Context, args []string) *exec.Cmd {
			env := append(os.Environ(),
				claudeRunnerResumeHelperEnv+"=1",
				"DETENT_CLAUDE_SYNTHETIC_TRANSCRIPTS="+transcriptsDir,
				"DETENT_CLAUDE_DIRTY_FIRST_TURN=1",
				"GOCOVERDIR="+coverDir,
			)
			if slices.Contains(args, "--input-format") {
				verifyCalls++
			} else if slices.Contains(args, "-p") {
				if len(turnCalls) == 1 && execution.recoveryDecision != nil {
					copyDecision := *execution.recoveryDecision
					observedBeforeFresh = &copyDecision
				}
				turnCalls = append(turnCalls, append([]string(nil), args...))
			}
			cmd := exec.CommandContext(cmdCtx, os.Args[0], "-test.run=^TestClaudeRunnerResumeHelper$", "--")
			cmd.Args = append(cmd.Args, args...)
			cmd.Env = env
			return cmd
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{}
	cfg.Tracker.Kind = config.TrackerHubNative
	cfg.Agents.Backends = []config.AgentBackend{{ID: "claude", Kind: config.AgentBackendClaudeCode, Command: "claude"}}
	cfg.Agents.Routes = []config.AgentRoute{{Name: "default", Role: runner.RoleCode, Backend: "claude", Model: "fable", Default: true}}

	sessionStore := &fencedClaudeResumeTestStore{
		claudeResumeTestStore: &claudeResumeTestStore{},
	}

	r, err := runner.NewRunner(runner.Dependencies{
		ProjectID:     "prj_example",
		Workflow:      config.Workflow{Config: cfg, Prompt: "Complete the issue"},
		Store:         sessionStore,
		Workspace:     gitWorkspace,
		AgentBackends: map[string]runner.AgentBackend{"claude": backend},
		ProcessSource: emptyProcesses,
		Now:           func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}

	runCtx := workspace.WithAttemptWorkspace(ctx, workspace.AttemptWorkspace{
		Organization: "org_example",
		Project:      "prj_example",
		Attempt:      "attempt_33333333333333333333333333333333",
	})

	result, err := r.Run(runCtx, runner.RunRequest{
		ProjectID: "prj_example",
		Issue:     issue,
		Mode:      runner.RunModeImplement,
		Execution: execution,
	})
	if err != nil {
		t.Fatalf("Run() unexpected error = %v", err)
	}
	if result.FinalState != runner.FinalStateCompleted {
		t.Fatalf("FinalState = %q, want %q", result.FinalState, runner.FinalStateCompleted)
	}
	if verifyCalls != 1 {
		t.Fatalf("verifyCalls = %d, want 1", verifyCalls)
	}
	if len(turnCalls) != 2 {
		t.Fatalf("turnCalls = %d, want 2", len(turnCalls))
	}
	if slices.Contains(turnCalls[1], "--resume") {
		t.Fatalf("fresh correction turn argv %v unexpectedly included --resume", turnCalls[1])
	}
	if observedBeforeFresh == nil || observedBeforeFresh.Action != "fresh_checkout" || !strings.Contains(observedBeforeFresh.Reason, "resume_target_not_found") {
		t.Fatalf("recovery decision before fresh correction = %+v, want fresh_checkout containing resume_target_not_found", observedBeforeFresh)
	}
	if !strings.Contains(runClaudeResumeGit(t, info.Path, "show", "HEAD:dirty.md"), "uncommitted change") {
		t.Fatal("fresh correction turn did not commit dirty.md")
	}
}

func runClaudeResumeGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(output))
	}
	return string(output)
}

type fencedClaudeResumeTestStore struct {
	*claudeResumeTestStore
	failFinish func(store.SessionFinish) error
}

func (s *fencedClaudeResumeTestStore) FinishSession(_ context.Context, _ int64, finish store.SessionFinish) error {
	if s.failFinish != nil {
		return s.failFinish(finish)
	}
	return nil
}

func (*fencedClaudeResumeTestStore) UpdateSessionWorkerProcess(context.Context, int64, store.WorkerProcessRegistration) error {
	return nil
}

func (*fencedClaudeResumeTestStore) MarkSessionWorkerProcessReaped(context.Context, int64, store.WorkerProcessReap) error {
	return nil
}

type reapFailingResumeBackend struct {
	backend *claudecode.AgentBackend
}

func (b *reapFailingResumeBackend) RunTurn(ctx context.Context, req runner.AgentTurnRequest, onUpdate runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return b.backend.RunTurn(ctx, req, onUpdate)
}

func (b *reapFailingResumeBackend) VerifyResume(ctx context.Context, process runner.AgentProcessRequest, resume runner.AgentResume) error {
	return errors.Join(b.backend.VerifyResume(ctx, process, resume), runner.ErrWorkerProcessReap)
}

type claudeResumeTestStore struct {
	state store.AgentResumeState
}

func (*claudeResumeTestStore) StartSession(context.Context, store.SessionStart) (int64, error) {
	return 43, nil
}

func (*claudeResumeTestStore) FinishSession(context.Context, int64, store.SessionFinish) error {
	return nil
}

func (*claudeResumeTestStore) RecordUsageEvent(context.Context, store.UsageEvent) (int64, error) {
	return 1, nil
}

func (s *claudeResumeTestStore) LatestAgentResumeState(context.Context, store.AgentResumeLookup) (store.AgentResumeState, error) {
	return s.state, nil
}

func (s *claudeResumeTestStore) LatestIssueAgentResumeState(context.Context, store.IssueIdentity) (store.AgentResumeState, error) {
	return s.state, nil
}

type claudeResumeTestExecution struct {
	recovery         tracker.NativeRecovery
	recoveryDecision *tracker.NativeRecoveryDecision
}

func (*claudeResumeTestExecution) Guard(ctx context.Context) (context.Context, func(), error) {
	return ctx, func() {}, nil
}

func (*claudeResumeTestExecution) Validate(context.Context) error { return nil }

func (*claudeResumeTestExecution) Start(context.Context, tracker.NativeExecutionIdentity) error {
	return nil
}

func (*claudeResumeTestExecution) Checkpoint(context.Context, tracker.NativeCheckpoint) error {
	return nil
}

func (*claudeResumeTestExecution) Finish(context.Context, string) error { return nil }

func (e *claudeResumeTestExecution) Recovery() tracker.NativeRecovery { return e.recovery }

func (e *claudeResumeTestExecution) ObserveRuntime(_ context.Context, obs tracker.NativeRuntimeObservation) error {
	if obs.Recovery != nil {
		copyDecision := *obs.Recovery
		e.recoveryDecision = &copyDecision
	}
	return nil
}

func TestClaudeRunnerResumeHelper(t *testing.T) {
	if os.Getenv(claudeRunnerResumeHelperEnv) == "" {
		return
	}
	var args []string
	for i, arg := range os.Args {
		if arg == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	resumeID := ""
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--resume" {
			resumeID = args[i+1]
		}
	}
	transcriptsDir := os.Getenv("DETENT_CLAUDE_SYNTHETIC_TRANSCRIPTS")
	if slices.Contains(args, "--input-format") {
		if resumeID == "" {
			os.Exit(1)
		}
		postInitReject := os.Getenv("DETENT_CLAUDE_POST_INIT_REJECT") == "1"
		_, statErr := os.Stat(filepath.Join(transcriptsDir, resumeID+".jsonl"))
		if statErr != nil && !postInitReject {
			fmt.Fprintf(os.Stdout, `{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["No conversation found with session ID: %s"],"startup_failure_reason":"resume_target_not_found"}`+"\n", resumeID)
			fmt.Fprintf(os.Stderr, "No conversation found with session ID: %s\n", resumeID)
			_ = os.Stdin.Close()
			os.Exit(1)
		}
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			var msg struct {
				Type      string `json:"type"`
				RequestID string `json:"request_id"`
			}
			if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
				continue
			}
			if msg.Type == "control_request" {
				initResp := fmt.Sprintf(`{"type":"control_response","response":{"subtype":"success","request_id":%q,"response":{}}}`+"\n", msg.RequestID)
				if statErr != nil && postInitReject {
					rejection := fmt.Sprintf(`{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["No conversation found with session ID: %s"],"startup_failure_reason":"resume_target_not_found"}`+"\n", resumeID)
					_, _ = os.Stdout.Write([]byte(initResp + rejection))
					os.Exit(0)
				}
				fmt.Fprint(os.Stdout, initResp)
			}
		}
		os.Exit(0)
	}

	if os.Getenv("DETENT_CLAUDE_DIRTY_FIRST_TURN") == "1" {
		if _, err := os.Stat("dirty.md"); os.IsNotExist(err) {
			if err := os.WriteFile("dirty.md", []byte("uncommitted change\n"), 0o600); err != nil {
				os.Exit(2)
			}
		} else {
			for _, gitArgs := range [][]string{
				{"add", "dirty.md"},
				{"commit", "-m", "commit dirty change"},
			} {
				cmd := exec.Command("git", gitArgs...)
				if out, err := cmd.CombinedOutput(); err != nil {
					fmt.Fprintln(os.Stderr, string(out))
					os.Exit(2)
				}
			}
		}
	}

	sessionID := resumeID
	if sessionID == "" {
		sessionID = "99999999-9999-4999-8999-999999999999"
	}
	fmt.Fprintf(os.Stdout, `{"type":"system","subtype":"init","session_id":%q,"model":"fable"}`+"\n", sessionID)
	fmt.Fprintf(os.Stdout, `{"type":"assistant","session_id":%q,"message":{"id":"msg_1","type":"message","role":"assistant","model":"fable","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":1,"output_tokens":1}}}`+"\n", sessionID)
	fmt.Fprintf(os.Stdout, `{"type":"result","subtype":"success","session_id":%q,"result":"done","usage":{"input_tokens":1,"output_tokens":1}}`+"\n", sessionID)
	os.Exit(0)
}
