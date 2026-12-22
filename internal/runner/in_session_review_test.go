package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner/remotecheck"
	"github.com/digitaldrywood/detent/internal/runtimeoutput"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
)

type captureReviewBackend struct {
	req               AgentTurnRequest
	seenModifiedFile  string
	seenUntrackedFile string
	hasGitDir         bool
	response          string
}

func (b *captureReviewBackend) RunTurn(_ context.Context, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	b.req = req
	if data, err := os.ReadFile(filepath.Join(req.Workspace, "hello.txt")); err == nil {
		b.seenModifiedFile = string(data)
	}
	if data, err := os.ReadFile(filepath.Join(req.Workspace, "new_file.txt")); err == nil {
		b.seenUntrackedFile = string(data)
	}
	if _, err := os.Stat(filepath.Join(req.Workspace, ".git")); err == nil {
		b.hasGitDir = true
	}
	if update != nil {
		_ = update(AgentUpdate{Type: AgentUpdateMessageDelta, ItemID: "msg-1", Delta: b.response})
	}
	return AgentTurnResult{}, nil
}

func TestInSessionRequestReviewSnapshotsWorkingTreeWithoutGitDir(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "hello.txt")
	runGit("commit", "-m", "init")
	// Uncommitted edit, brand-new untracked file, and a symlink that must NOT be copied.
	if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "new_file.txt"), []byte("brand new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/hosts", filepath.Join(repo, "escape_link")); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Agents.Backends = []config.AgentBackend{
		{ID: "codex-main", Kind: config.AgentBackendCodex},
		{ID: "agy-review", Kind: config.AgentBackendAntigravity},
	}
	cfg.Agents.Routes = []config.AgentRoute{
		{Name: "default", Role: RoleCode, Backend: "codex-main", Default: true},
	}
	cfg.Agents.ModelSelection = config.ResolveModelSelection(config.ModelSelection{
		Enabled: new(true),
		Stages: map[string]config.ModelSelectionStage{
			RoleReview: {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon")},
		},
	}, config.ModelSelection{})

	agy := &captureReviewBackend{response: "Approved: clean change."}
	r, err := NewRunner(Dependencies{
		Workflow:  config.Workflow{Config: cfg, Prompt: "Complete the issue"},
		Workspace: &fakeWorkspaceBackend{},
		AgentBackends: map[string]AgentBackend{
			"codex-main": &nonCatalogTestBackend{},
			"agy-review": agy,
		},
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	activePath := &atomic.Pointer[string]{}
	activePath.Store(&repo)
	req := RunRequest{
		Mode:                RunModeImplement,
		Issue:               connector.Issue{Identifier: "example#1", Title: "Update greeting", Description: "Change hello.txt to v2"},
		activeWorkspacePath: activePath,
	}
	tools, handler := r.inSessionReviewTools(&req)
	if len(tools) != 1 || tools[0].Name != requestReviewToolName {
		t.Fatalf("unexpected tools: %+v", tools)
	}

	res, err := handler(t.Context(), AgentToolCall{
		Name:      requestReviewToolName,
		Arguments: json.RawMessage(`{"summary":"Updated hello.txt to v2","focus":"Check content"}`),
	})
	if err != nil {
		t.Fatalf("handler() error = %v", err)
	}
	if !res.Success {
		t.Fatalf("handler() failed: %s", res.Content)
	}
	if agy.req.ReadOnly {
		t.Fatalf("expected antigravity review to run with ReadOnly=false in standalone snapshot")
	}
	if agy.req.MaxTurns != cfg.Agent.MaxTurns {
		t.Fatalf("review turn MaxTurns = %d, want %d", agy.req.MaxTurns, cfg.Agent.MaxTurns)
	}
	if agy.hasGitDir {
		t.Fatalf("expected standalone snapshot to have no .git directory")
	}
	if agy.seenModifiedFile != "v2\n" {
		t.Fatalf("reviewer saw modified file %q, want %q", agy.seenModifiedFile, "v2\n")
	}
	if agy.seenUntrackedFile != "brand new\n" {
		t.Fatalf("reviewer saw untracked file %q, want %q", agy.seenUntrackedFile, "brand new\n")
	}
	if agy.req.Workspace == "" || agy.req.Workspace == repo {
		t.Fatalf("expected distinct snapshot dir, got %q (repo=%q)", agy.req.Workspace, repo)
	}
	if _, statErr := os.Stat(agy.req.Workspace); !os.IsNotExist(statErr) {
		t.Fatalf("expected snapshot dir %q to be cleaned up", agy.req.Workspace)
	}
	if !strings.Contains(agy.req.Prompt, "+v2") || !strings.Contains(agy.req.Prompt, "new_file.txt") {
		t.Fatalf("review prompt missing diff or untracked file:\n%s", agy.req.Prompt)
	}
	var decoded requestReviewResponse
	if err := json.Unmarshal([]byte(res.Content), &decoded); err != nil {
		t.Fatalf("decode response: %v (%s)", err, res.Content)
	}
	if decoded.BackendID != "agy-review" || decoded.BackendKind != config.AgentBackendAntigravity || decoded.Model != "gemini-4-neon" || decoded.Review != "Approved: clean change." {
		t.Fatalf("unexpected decoded response: %+v", decoded)
	}
}

func TestInSessionRequestReviewNotOfferedWithoutReviewStage(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.Agents.Backends = []config.AgentBackend{{ID: "codex-main", Kind: config.AgentBackendCodex}}
	cfg.Agents.Routes = []config.AgentRoute{{Name: "default", Role: RoleCode, Backend: "codex-main", Default: true}}

	r, err := NewRunner(Dependencies{
		Workflow:      config.Workflow{Config: cfg, Prompt: "Complete the issue"},
		Workspace:     &fakeWorkspaceBackend{},
		AgentBackends: map[string]AgentBackend{"codex-main": &nonCatalogTestBackend{}},
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}
	tools, handler := r.inSessionReviewTools(&RunRequest{Mode: RunModeImplement})
	if len(tools) != 0 || handler != nil {
		t.Fatalf("expected no request_review tool when no review stage/route is configured, got %+v", tools)
	}
}

type stubRemoteCheckClient struct {
	lastSubmit tracker.RemoteCheckJobSubmitRequest
	result     tracker.RemoteCheckJob
}

func (s *stubRemoteCheckClient) SubmitRemoteCheckJob(_ context.Context, req tracker.RemoteCheckJobSubmitRequest) (tracker.RemoteCheckJob, error) {
	s.lastSubmit = req
	out := s.result
	out.HeadSHA = req.HeadSHA
	out.Command = req.Command
	return out, nil
}

func (s *stubRemoteCheckClient) GetRemoteCheckJob(_ context.Context, _ string) (tracker.RemoteCheckJob, error) {
	return s.result, nil
}

func (s *stubRemoteCheckClient) ClaimNextRemoteCheckJob(_ context.Context, _ tracker.RemoteCheckJobClaimRequest) (tracker.RemoteCheckJob, bool, error) {
	return tracker.RemoteCheckJob{}, false, nil
}

func (s *stubRemoteCheckClient) RenewRemoteCheckJobLease(_ context.Context, _ string, _ tracker.RemoteCheckJobRenewRequest) (tracker.RemoteCheckJobRenewResponse, error) {
	return tracker.RemoteCheckJobRenewResponse{}, nil
}

func (s *stubRemoteCheckClient) CompleteRemoteCheckJob(_ context.Context, _ string, _ tracker.RemoteCheckJobCompleteRequest) (tracker.RemoteCheckJob, error) {
	return s.result, nil
}

func (s *stubRemoteCheckClient) CancelRemoteCheckJob(_ context.Context, _ string) (tracker.RemoteCheckJob, error) {
	return s.result, nil
}

func TestInSessionRemoteCheckToolSubmitsCleanAndDirtySnapshots(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	bare := filepath.Join(root, "remote.git")
	work := filepath.Join(root, "work")
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	run(root, "init", "--bare", bare)
	run(root, "clone", bare, work)
	run(work, "config", "user.name", "Test")
	run(work, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(work, "a.go"), []byte("package a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(work, "add", ".")
	run(work, "commit", "-m", "init")
	run(work, "push", "origin", "HEAD:refs/heads/main")

	exitZero := 0
	client := &stubRemoteCheckClient{
		result: tracker.RemoteCheckJob{
			JobID:         "chk_ok",
			Status:        tracker.RemoteCheckJobStatusCompleted,
			ExitCode:      &exitZero,
			RunnerOS:      "linux",
			RunnerArch:    "amd64",
			GoVersion:     "go1.27.0",
			OutputSummary: "ok",
		},
	}
	r := &Runner{remoteCheckClient: client}
	activePath := &atomic.Pointer[string]{}
	activePath.Store(&work)
	req := &RunRequest{
		Mode:                RunModeImplement,
		Issue:               connector.Issue{ID: "item_1", Identifier: "example#42"},
		activeWorkspacePath: activePath,
	}

	tools, handler := r.inSessionRemoteCheckTools(req)
	if len(tools) != 1 || tools[0].Name != runRemoteCheckToolName {
		t.Fatalf("unexpected tools: %+v", tools)
	}

	// Clean tree with explicit OS + arch allows receipt reuse and keys ref by SHA.
	res, err := handler(t.Context(), AgentToolCall{
		Name:      runRemoteCheckToolName,
		Arguments: json.RawMessage(`{"command":"go test ./...","required_os":"linux","required_arch":"amd64","required_capability":"gate"}`),
	})
	if err != nil || !res.Success {
		t.Fatalf("clean run_remote_check = (%+v, %v)", res, err)
	}
	wantRef := "refs/detent/checks/example-42-" + client.lastSubmit.HeadSHA[:12]
	if !client.lastSubmit.AllowReceiptReuse || client.lastSubmit.GitRef != wantRef {
		t.Fatalf("unexpected clean submit: %+v (want ref %q)", client.lastSubmit, wantRef)
	}

	// Clean tree without explicit OS + arch disables receipt reuse (INV-5).
	resNoPlatform, err := handler(t.Context(), AgentToolCall{
		Name:      runRemoteCheckToolName,
		Arguments: json.RawMessage(`{"command":"go test ./..."}`),
	})
	if err != nil || !resNoPlatform.Success {
		t.Fatalf("no-platform run_remote_check = (%+v, %v)", resNoPlatform, err)
	}
	if client.lastSubmit.AllowReceiptReuse {
		t.Fatalf("clean submit without OS+arch must not allow receipt reuse: %+v", client.lastSubmit)
	}

	// Dirty tree disables receipt reuse (INV-5).
	if err := os.WriteFile(filepath.Join(work, "a.go"), []byte("package a\n// dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resDirty, err := handler(t.Context(), AgentToolCall{
		Name:      runRemoteCheckToolName,
		Arguments: json.RawMessage(`{"command":"go test ./...","required_os":"linux","required_arch":"amd64"}`),
	})
	if err != nil || !resDirty.Success {
		t.Fatalf("dirty run_remote_check = (%+v, %v)", resDirty, err)
	}
	if client.lastSubmit.AllowReceiptReuse {
		t.Fatalf("dirty snapshot must not allow receipt reuse: %+v", client.lastSubmit)
	}

	headSHA := client.lastSubmit.HeadSHA
	for _, tc := range []struct {
		name      string
		job       tracker.RemoteCheckJob
		wantCode  int
		wantError bool
	}{
		{
			name: "passing gate",
			job: tracker.RemoteCheckJob{
				JobID:             "chk_gate_ok",
				Status:            tracker.RemoteCheckJobStatusCompleted,
				ClaimedByRunnerID: "runner_sprite_1",
				ExitCode:          &exitZero,
				OutputSummary:     "PASS",
			},
			wantCode: 0,
		},
		{
			name: "source failure returns nonzero receipt without instance error",
			job: tracker.RemoteCheckJob{
				JobID:              "chk_gate_src",
				Status:             tracker.RemoteCheckJobStatusFailed,
				ClaimedByRunnerID:  "runner_sprite_1",
				ExitCode:           new(1),
				FailureAttribution: tracker.RemoteCheckFailureSource,
				OutputSummary:      "FAIL TestFoo",
			},
			wantCode: 1,
		},
		{
			name: "non-enrolled runner verdict is rejected",
			job: tracker.RemoteCheckJob{
				JobID:             "chk_gate_forged",
				Status:            tracker.RemoteCheckJobStatusCompleted,
				ClaimedByRunnerID: "key_standalone",
				ExitCode:          &exitZero,
				OutputSummary:     "PASS",
			},
			wantError: true,
		},
		{
			name: "instance failure returns error",
			job: tracker.RemoteCheckJob{
				JobID:              "chk_gate_inst",
				Status:             tracker.RemoteCheckJobStatusFailed,
				ClaimedByRunnerID:  "runner_sprite_1",
				ExitCode:           new(1),
				FailureAttribution: tracker.RemoteCheckFailureInstance,
				OutputSummary:      "read-only file system",
			},
			wantError: true,
		},
		{
			name: "inverted and zero timestamps plus out-of-range exit code stay valid for Hub evidence",
			job: tracker.RemoteCheckJob{
				JobID:              "chk_gate_bounds",
				Status:             tracker.RemoteCheckJobStatusFailed,
				ClaimedByRunnerID:  "runner_sprite_1",
				ExitCode:           new(-1),
				FailureAttribution: tracker.RemoteCheckFailureSource,
				OutputSummary:      "signal killed",
				StartedAt:          new(time.Date(2026, 12, 6, 18, 5, 0, 0, time.UTC)),
				FinishedAt:         new(time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)),
			},
			wantCode: 1,
		},
		{
			name: "multi-byte UTF-8 output exceeding 64KiB truncates cleanly on pass",
			job: tracker.RemoteCheckJob{
				JobID:             "chk_gate_utf8",
				Status:            tracker.RemoteCheckJobStatusCompleted,
				ClaimedByRunnerID: "runner_sprite_1",
				ExitCode:          &exitZero,
				OutputSummary:     strings.Repeat("é", 40000),
				StartedAt:         new(time.Time{}),
			},
			wantCode: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client.result = tc.job
			receipt, runErr := r.runRemoteValidationCommand(t.Context(), req, workspace.Info{Path: work}, workspace.Issue{
				ID:                 "item_1",
				Identifier:         "example#42",
				PullRequestHeadSHA: headSHA,
			}, "make pr-gate")
			if tc.wantError {
				if runErr == nil {
					t.Fatalf("expected error, got receipt %+v", receipt)
				}
				if !errors.Is(runErr, ErrRemoteValidationInfrastructure) {
					t.Fatalf("error = %v, want ErrRemoteValidationInfrastructure", runErr)
				}
				decision, ok := FailureDecision(runErr)
				if !ok || decision.Outcome != "instance" {
					t.Fatalf("FailureDecision(%v) = (%+v, %t), want instance", runErr, decision, ok)
				}
				return
			}
			if runErr != nil {
				t.Fatalf("unexpected error: %v", runErr)
			}
			wantTree, treeErr := remotecheck.ResolveTreeSHA(t.Context(), work, " "+headSHA+" ")
			if treeErr != nil {
				t.Fatalf("ResolveTreeSHA: %v", treeErr)
			}
			if !utf8.ValidString(receipt.Output) {
				t.Fatalf("receipt output is not valid UTF-8")
			}
			if receipt.ExitCode == 0 && len(receipt.Output) > 64*1024 {
				t.Fatalf("passing receipt output len=%d exceeds 64KiB", len(receipt.Output))
			}
			if !receipt.ValidPipeline("finalization") || !receipt.Evidence.Valid() {
				t.Fatalf("receipt failed Hub pipeline/evidence validation: %+v", receipt)
			}
			if receipt.ExitCode != tc.wantCode || receipt.HeadSHA != headSHA || receipt.TreeSHA != wantTree || receipt.DurationNS <= 0 || receipt.Stage != gate.StageSourceFinalization || !client.lastSubmit.AllowReceiptReuse || client.lastSubmit.RequiredCapability != "gate" {
				t.Fatalf("unexpected receipt=%+v wantTree=%s submit=%+v", receipt, wantTree, client.lastSubmit)
			}
		})
	}
	for _, bad := range []string{"", "   ", "--flag", "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"} {
		if _, err := remotecheck.ResolveTreeSHA(t.Context(), work, bad); err == nil {
			t.Fatalf("ResolveTreeSHA(%q) succeeded, want error", bad)
		}
	}
}

type recordingHeartbeatExecution struct {
	testExecution
	observed []tracker.NativeRuntimeObservation
	err      error
}

func (e *recordingHeartbeatExecution) ObserveRuntime(_ context.Context, obs tracker.NativeRuntimeObservation) error {
	e.observed = append(e.observed, obs)
	return e.err
}

func TestRemoteCheckPollHeartbeat(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC)
	now := base
	r := &Runner{now: func() time.Time { return now }}

	exec := &recordingHeartbeatExecution{}
	req := &RunRequest{WorkAttemptID: 42, Generation: 3, Execution: exec}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	onPoll := r.remoteCheckPollHeartbeat(ctx, cancel, req, "validation")
	if onPoll == nil {
		t.Fatal("expected non-nil OnPoll callback")
	}
	if len(exec.observed) != 1 || exec.observed[0].Phase != "validation" || !exec.observed[0].HeartbeatAt.Equal(base) || exec.observed[0].LocalAttemptID != 42 || exec.observed[0].Generation != 3 {
		t.Fatalf("unexpected initial observation: %+v", exec.observed)
	}

	now = base.Add(remoteCheckHeartbeatInterval - time.Second)
	onPoll(ctx, tracker.RemoteCheckJob{Status: tracker.RemoteCheckJobStatusQueued})
	if len(exec.observed) != 1 {
		t.Fatalf("heartbeat emitted before interval elapsed for unchanged queued job: %+v", exec.observed)
	}

	now = base.Add(remoteCheckHeartbeatInterval)
	onPoll(ctx, tracker.RemoteCheckJob{Status: tracker.RemoteCheckJobStatusQueued})
	if len(exec.observed) != 2 || !exec.observed[1].HeartbeatAt.Equal(base) {
		t.Fatalf("unchanged queued job must preserve HeartbeatAt=%v, got %+v", base, exec.observed)
	}

	startedAt := base.Add(2 * time.Minute)
	now = startedAt
	runningJob := tracker.RemoteCheckJob{
		Status:            tracker.RemoteCheckJobStatusRunning,
		Attempt:           1,
		ClaimedByRunnerID: "runner_sprite_1",
		StartedAt:         &startedAt,
		UpdatedAt:         startedAt,
	}
	onPoll(ctx, runningJob)
	if len(exec.observed) != 3 || !exec.observed[2].HeartbeatAt.Equal(startedAt) {
		t.Fatalf("transition to running must advance HeartbeatAt to %v, got %+v", startedAt, exec.observed)
	}

	for step := 1; step <= 12; step++ {
		now = startedAt.Add(time.Duration(step) * time.Minute)
		leaseExpires := now.Add(5 * time.Minute)
		renewedOnly := runningJob
		renewedOnly.LeaseExpiresAt = &leaseExpires
		renewedOnly.UpdatedAt = now
		onPoll(ctx, renewedOnly)
		last := exec.observed[len(exec.observed)-1]
		if !last.HeartbeatAt.Equal(startedAt) {
			t.Fatalf("step %d: identical running job with lease renewal only moved HeartbeatAt to %v, want preserved %v", step, last.HeartbeatAt, startedAt)
		}
	}

	now = startedAt.Add(13 * time.Minute)
	retriedJob := runningJob
	retriedJob.Attempt = 2
	retriedJob.ClaimedByRunnerID = "runner_sprite_2"
	onPoll(ctx, retriedJob)
	last := exec.observed[len(exec.observed)-1]
	if !last.HeartbeatAt.Equal(now) {
		t.Fatalf("observed retry progress must advance HeartbeatAt to %v, got %+v", now, last)
	}

	now = startedAt.Add(14 * time.Minute)
	outputJob := retriedJob
	outputJob.OutputSummary = "repeated-tail\n"
	outputJob.OutputTruncated = true
	outputJob.OutputBytes = 8192
	onPoll(ctx, outputJob)
	last = exec.observed[len(exec.observed)-1]
	if !last.HeartbeatAt.Equal(now) {
		t.Fatalf("first truncated output observation must advance HeartbeatAt to %v, got %+v", now, last)
	}

	now = startedAt.Add(18 * time.Minute)
	repeatedOutputJob := outputJob
	repeatedOutputJob.OutputBytes = 16384
	onPoll(ctx, repeatedOutputJob)
	last = exec.observed[len(exec.observed)-1]
	if !last.HeartbeatAt.Equal(now) {
		t.Fatalf("repeated identical tail with increased OutputBytes must advance HeartbeatAt to %v, got %+v", now, last)
	}
	activityAt := now

	now = startedAt.Add(19 * time.Minute)
	silentAfterRepeat := repeatedOutputJob
	silentAfterRepeat.UpdatedAt = now
	onPoll(ctx, silentAfterRepeat)
	last = exec.observed[len(exec.observed)-1]
	if !last.HeartbeatAt.Equal(activityAt) {
		t.Fatalf("unchanged OutputBytes renewal must preserve HeartbeatAt=%v, got %+v", activityAt, last)
	}
	if ctx.Err() != nil {
		t.Fatalf("context cancelled unexpectedly: %v", ctx.Err())
	}

	exec.err = ErrExecutionAuthorityUnavailable
	now = now.Add(remoteCheckHeartbeatInterval)
	onPoll(ctx, silentAfterRepeat)
	if !errors.Is(context.Cause(ctx), ErrExecutionAuthorityUnavailable) {
		t.Fatalf("context.Cause(ctx) = %v, want ErrExecutionAuthorityUnavailable", context.Cause(ctx))
	}
}

func TestSourceFinalizationTimeoutCoversRemoteChecks(t *testing.T) {
	t.Parallel()
	cfgWithGate := config.Config{
		Agent: config.Agent{MaxTurnDurationMS: int((15 * time.Minute) / time.Millisecond)},
	}
	cfgWithGate.Gate.Run = "make check-landing"
	cfgWithoutGate := config.Config{
		Agent: config.Agent{MaxTurnDurationMS: int((15 * time.Minute) / time.Millisecond)},
	}
	cfgWithoutGate.Gate.Kind = "artifact"
	backend := config.AgentBackend{Kind: config.AgentBackendCodex}

	localRunner := &Runner{afterRunTimeout: time.Minute}
	if got := localRunner.sourceFinalizationTimeout(cfgWithGate, backend); got != 15*time.Minute {
		t.Fatalf("local sourceFinalizationTimeout() = %s, want 15m", got)
	}

	remoteRunner := &Runner{afterRunTimeout: time.Minute, remoteCheckClient: &stubRemoteCheckClient{}}
	if got := remoteRunner.sourceFinalizationTimeout(cfgWithoutGate, backend); got != 15*time.Minute {
		t.Fatalf("remote without gate sourceFinalizationTimeout() = %s, want 15m", got)
	}
	wantRemote := durationFromMillis(config.DefaultMaxSessionDurationMS)
	if got := remoteRunner.sourceFinalizationTimeout(cfgWithGate, backend); got != wantRemote {
		t.Fatalf("remote turn-only sourceFinalizationTimeout() = %s, want %s (default session floor)", got, wantRemote)
	}
}

func TestSourceFinalizationContextBounds(t *testing.T) {
	t.Parallel()
	r := &Runner{finalizationContext: context.WithTimeoutCause}

	t.Run("bounded parent with execution inherits parent deadline without shortening", func(t *testing.T) {
		t.Parallel()
		parentDeadline := time.Now().Add(2 * time.Hour)
		parent, cancel := context.WithDeadline(t.Context(), parentDeadline)
		defer cancel()

		gotCtx, stop := r.sourceFinalizationContext(parent, RunRequest{Execution: &testExecution{}}, 15*time.Minute)
		defer stop()
		gotDeadline, ok := gotCtx.Deadline()
		if !ok || !gotDeadline.Equal(parentDeadline) {
			t.Fatalf("deadline = (%v, %v), want exact parent deadline %v", gotDeadline, ok, parentDeadline)
		}
	})

	t.Run("cancelable parent without deadline still gets fallback bound", func(t *testing.T) {
		t.Parallel()
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()

		gotCtx, stop := r.sourceFinalizationContext(parent, RunRequest{Execution: &testExecution{}}, 15*time.Minute)
		defer stop()
		gotDeadline, ok := gotCtx.Deadline()
		if !ok || time.Until(gotDeadline) <= 10*time.Minute || time.Until(gotDeadline) > 16*time.Minute {
			t.Fatalf("deadline = (%v, %v), want ~15m bound on cancelable-only parent", gotDeadline, ok)
		}
		cancel()
		if !errors.Is(gotCtx.Err(), context.Canceled) {
			t.Fatalf("gotCtx.Err() = %v, want context.Canceled after parent cancel", gotCtx.Err())
		}
	})

	t.Run("nil execution detaches and keeps sole deadline", func(t *testing.T) {
		t.Parallel()
		parent, cancel := context.WithCancel(t.Context())
		cancel()

		gotCtx, stop := r.sourceFinalizationContext(parent, RunRequest{Execution: nil}, 15*time.Minute)
		defer stop()
		if gotCtx.Err() != nil {
			t.Fatalf("detached nil-Execution context should ignore parent cancel, got %v", gotCtx.Err())
		}
		if _, ok := gotCtx.Deadline(); !ok {
			t.Fatal("detached nil-Execution context missing sole deadline")
		}
	})
}

func TestSourceFinalizationGatePhaseMatchesLocalAndRemote(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	bare := filepath.Join(root, "remote.git")
	work := filepath.Join(root, "work")
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit(root, "init", "--bare", bare)
	runGit(root, "clone", bare, work)
	runGit(work, "config", "user.name", "Test")
	runGit(work, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(work, "a.go"), []byte("package a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(work, "add", ".")
	runGit(work, "commit", "-m", "init")
	runGit(work, "push", "origin", "HEAD:refs/heads/main")
	headSHA := runGit(work, "rev-parse", "HEAD")

	runCase := func(t *testing.T, remote bool) []string {
		t.Helper()
		t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		now := t0
		execution := &postImplActivityExecution{headSHA: headSHA}
		var gatePhases []string
		ws := &postImplActivityWorkspace{
			completedExecutionWorkspace: completedExecutionWorkspace{
				retainedExecutionWorkspace: retainedExecutionWorkspace{
					fakeWorkspaceBackend: &fakeWorkspaceBackend{
						info: workspace.Info{Path: work, Key: "native", Branch: "native"},
						recoveryStates: []workspace.RecoveryState{
							{HeadSHA: headSHA, WorkspaceFingerprint: "finalized-digest"},
						},
					},
				},
				onFinalize: func() {
					execution.waitForObservation(t, func(obs tracker.NativeRuntimeObservation) bool {
						return obs.Phase != ""
					})
				},
				onValidation: func() {
					gatePhases = append(gatePhases, execution.waitForObservation(t, func(obs tracker.NativeRuntimeObservation) bool {
						return obs.Phase != ""
					}).Phase)
				},
			},
		}
		var client *stubRemoteCheckClient
		if remote {
			exitZero := 0
			client = &stubRemoteCheckClient{
				result: tracker.RemoteCheckJob{
					JobID:             "chk_finalization_gate",
					Status:            tracker.RemoteCheckJobStatusCompleted,
					ClaimedByRunnerID: "runner_sprite_1",
					ExitCode:          &exitZero,
					OutputSummary:     "PASS",
				},
			}
		}
		r, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			Now:           func() time.Time { return now },
			Store:         &fakeSessionStore{sessionID: 1},
			Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{
				Run: "true",
			}}},
			Workspace:    ws,
			AgentBackend: &postImplActivityBackend{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if client != nil {
			r.remoteCheckClient = client
		}
		issue := workspace.Issue{
			ID:                 "native",
			Identifier:         "native#1",
			PullRequestHeadSHA: headSHA,
		}
		req := RunRequest{
			Execution:          execution,
			Issue:              connector.Issue{ID: "native", Identifier: "native#1"},
			Mode:               RunModeImplement,
			WorkAttemptID:      42,
			Generation:         3,
			finalizeNativeWork: true,
			retainedReview:     &retainedReviewWorkspace{backend: ws, info: ws.info, issue: issue},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		if err := r.runNativeProjectGate(ctx, req); err != nil {
			t.Fatalf("runNativeProjectGate(remote=%v) error = %v", remote, err)
		}
		if remote {
			for _, obs := range execution.snapshotObservations() {
				gatePhases = append(gatePhases, obs.Phase)
			}
		}
		return gatePhases
	}

	localPhases := runCase(t, false)
	remotePhases := runCase(t, true)
	if len(localPhases) == 0 {
		t.Fatal("local source gate recorded no phase observations")
	}
	if len(remotePhases) < 2 {
		t.Fatalf("remote source gate recorded %v, want finalizing observations including poll heartbeat", remotePhases)
	}
	for _, phase := range localPhases {
		if phase != "finalizing" {
			t.Fatalf("local source gate phases = %v, want only finalizing", localPhases)
		}
	}
	for _, phase := range remotePhases {
		if phase != "finalizing" {
			t.Fatalf("remote source gate phases = %v, want only finalizing (matching local %v)", remotePhases, localPhases)
		}
	}
}

type requestReviewCallerBackend struct {
	toolErr         error
	toolResult      AgentToolResult
	followUpResult  AgentToolResult
	followUpErr     error
	swallowError    bool
	followUpRan     bool
	toolCtxCanceled bool
	runFollowUp     bool
	spilledContent  string
	spilledReadErr  error
}

func (b *requestReviewCallerBackend) RunTurn(_ context.Context, _ AgentTurnRequest, _ AgentUpdateHandler) (AgentTurnResult, error) {
	return AgentTurnResult{}, nil
}

func (b *requestReviewCallerBackend) RunTurnWithTools(ctx context.Context, _ AgentTurnRequest, _ []AgentTool, handle AgentToolHandler, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	b.toolResult, b.toolErr = handle(ctx, AgentToolCall{
		Name:      requestReviewToolName,
		Arguments: json.RawMessage(`{"summary":"check changes"}`),
	})
	b.toolCtxCanceled = ctx.Err() != nil
	if b.toolErr == nil && b.toolResult.Success {
		var resp requestReviewResponse
		if json.Unmarshal([]byte(b.toolResult.Content), &resp) == nil && resp.FullReviewPath != "" {
			data, err := os.ReadFile(resp.FullReviewPath)
			b.spilledContent = string(data)
			b.spilledReadErr = err
		}
	}
	if !b.toolCtxCanceled && b.runFollowUp {
		if onUpdate != nil {
			if err := onUpdate(AgentUpdate{Type: AgentUpdateMessageDelta, ItemID: "follow_up", Delta: "continuing after failed review"}); err != nil {
				return AgentTurnResult{}, err
			}
		}
		b.followUpResult, b.followUpErr = handle(ctx, AgentToolCall{
			Name:      requestReviewToolName,
			Arguments: json.RawMessage(`{"summary":"follow-up review"}`),
		})
		b.followUpRan = true
	}
	if b.swallowError {
		if ctx.Err() != nil {
			return AgentTurnResult{}, ctx.Err()
		}
		return AgentTurnResult{}, nil
	}
	return AgentTurnResult{}, b.toolErr
}

type stalledReviewBackend struct {
	listModelsErr error
	runTurnErr    error
	runTurnCalls  int
	gotReq        AgentTurnRequest
	gotDeadline   time.Time
	hasDeadline   bool
	deltas        []string
	failOnce      bool
	started       chan struct{}
	waitForCancel bool
}

func (b *stalledReviewBackend) ListModels(_ context.Context, _ AgentProcessRequest) ([]AgentModel, error) {
	if b.listModelsErr != nil {
		err := b.listModelsErr
		if b.failOnce {
			b.listModelsErr = nil
		}
		return nil, err
	}
	return []AgentModel{{ID: "gpt-6-astra", Model: "gpt-6-astra", Default: true, SupportedReasoningEfforts: []string{"low", "medium", "high"}}}, nil
}

func (b *stalledReviewBackend) RunTurn(ctx context.Context, req AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	b.runTurnCalls++
	b.gotReq = req
	b.gotDeadline, b.hasDeadline = ctx.Deadline()
	if b.started != nil {
		close(b.started)
	}
	if b.waitForCancel {
		<-ctx.Done()
		return AgentTurnResult{}, ctx.Err()
	}
	if b.runTurnErr != nil {
		err := b.runTurnErr
		if b.failOnce {
			b.runTurnErr = nil
		}
		return AgentTurnResult{}, err
	}
	for _, delta := range b.deltas {
		if onUpdate != nil {
			if err := onUpdate(AgentUpdate{Type: AgentUpdateMessageDelta, ItemID: "msg_1", Delta: delta}); err != nil {
				return AgentTurnResult{}, err
			}
		}
	}
	return AgentTurnResult{}, nil
}

func TestInSessionRequestReviewReturnsUnsuccessfulToolResultOnStartupFailure(t *testing.T) {
	t.Parallel()
	startupErr := backendcapacity.NewError(
		backendcapacity.Scope{},
		backendcapacity.Details{Type: backendcapacity.ErrorTypeTransientOverload, Kind: backendcapacity.StartupTimeoutKind},
		errors.Join(errors.New("codex initialize"), context.DeadlineExceeded),
	)
	for _, tc := range []struct {
		name          string
		listModelsErr error
		runTurnErr    error
		wantRunTurns  int
		wantSubstr    string
	}{
		{
			name:         "review turn initialize stall returns unsuccessful tool result",
			runTurnErr:   startupErr,
			wantRunTurns: 1,
			wantSubstr:   "review turn failed",
		},
		{
			name:          "review model resolution initialize stall returns unsuccessful tool result",
			listModelsErr: startupErr,
			wantRunTurns:  0,
			wantSubstr:    "resolve review model",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := t.TempDir()
			for _, args := range [][]string{
				{"init"},
				{"config", "user.name", "Test"},
				{"config", "user.email", "test@example.com"},
			} {
				cmd := exec.CommandContext(t.Context(), "git", args...)
				cmd.Dir = repo
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
				}
			}
			if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("v1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"add", "hello.txt"}, {"commit", "-m", "init"}} {
				cmd := exec.CommandContext(t.Context(), "git", args...)
				cmd.Dir = repo
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
				}
			}

			cfg := config.Default()
			cfg.Gate.SecurityAudit.Enabled = false
			cfg.Gate.Validator.Enabled = false
			cfg.Agents.Backends = []config.AgentBackend{
				{ID: "primary", Kind: config.AgentBackendAntigravity},
				{ID: "review-codex", Kind: config.AgentBackendCodex},
			}
			cfg.Agents.Routes = []config.AgentRoute{
				{Name: "default", Role: RoleCode, Backend: "primary", Default: true},
				{Name: "review", Role: RoleReview, Backend: "review-codex"},
			}
			cfg.Agents.ModelSelection = config.ResolveModelSelection(config.ModelSelection{
				Enabled: new(true),
				Stages: map[string]config.ModelSelectionStage{
					RoleReview: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6-astra"), Effort: new("medium")},
				},
			}, config.ModelSelection{})

			primary := &requestReviewCallerBackend{swallowError: true, runFollowUp: true}
			reviewer := &stalledReviewBackend{listModelsErr: tc.listModelsErr, runTurnErr: tc.runTurnErr, failOnce: true, deltas: []string{"Approved after retry"}}
			ws := &fakeWorkspaceBackend{info: workspace.Info{Path: repo}}
			r, err := NewRunner(Dependencies{
				Workflow:  config.Workflow{Config: cfg, Prompt: "Complete the issue"},
				Workspace: ws,
				AgentBackends: map[string]AgentBackend{
					"primary":      primary,
					"review-codex": reviewer,
				},
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			execution := &deadlineRoundExecution{}
			_, runErr := r.Run(t.Context(), RunRequest{
				Execution: execution,
				Mode:      RunModeImplement,
				Issue:     connector.Issue{ID: "wi_review_stall", Identifier: "example#1", Title: "Review stall", State: "Rework"},
			})
			if isClassifiedStartupFailure(runErr) {
				t.Fatalf("Run() error = %v, must not propagate nested reviewer startup failure", runErr)
			}
			if primary.toolErr != nil {
				t.Fatalf("request_review toolErr = %v, want nil", primary.toolErr)
			}
			if primary.toolResult.Success {
				t.Fatalf("request_review toolResult.Success = true, want false (cannot count as approval)")
			}
			if !strings.Contains(primary.toolResult.Content, tc.wantSubstr) || !strings.Contains(primary.toolResult.Content, "codex initialize") {
				t.Fatalf("request_review toolResult.Content = %q, want %q and startup failure cause", primary.toolResult.Content, tc.wantSubstr)
			}
			if primary.toolCtxCanceled || !primary.followUpRan || primary.followUpErr != nil || !primary.followUpResult.Success {
				t.Fatalf("toolCtxCanceled=%v followUpRan=%v followUpErr=%v followUpResult=%+v, want caller context live and follow-up action succeeded",
					primary.toolCtxCanceled, primary.followUpRan, primary.followUpErr, primary.followUpResult)
			}
			if reviewer.runTurnCalls != tc.wantRunTurns+1 {
				t.Fatalf("reviewer.runTurnCalls = %d, want %d (initial + follow-up)", reviewer.runTurnCalls, tc.wantRunTurns+1)
			}
		})
	}
	t.Run("true caller cancellation still stops the turn", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		for _, args := range [][]string{
			{"init"},
			{"config", "user.name", "Test"},
			{"config", "user.email", "test@example.com"},
		} {
			cmd := exec.CommandContext(t.Context(), "git", args...)
			cmd.Dir = repo
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
			}
		}
		if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", "hello.txt"}, {"commit", "-m", "init"}} {
			cmd := exec.CommandContext(t.Context(), "git", args...)
			cmd.Dir = repo
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
			}
		}
		cfg := config.Default()
		cfg.Gate.SecurityAudit.Enabled = false
		cfg.Gate.Validator.Enabled = false
		cfg.Agents.Backends = []config.AgentBackend{
			{ID: "primary", Kind: config.AgentBackendAntigravity},
			{ID: "review-codex", Kind: config.AgentBackendCodex},
		}
		cfg.Agents.Routes = []config.AgentRoute{
			{Name: "default", Role: RoleCode, Backend: "primary", Default: true},
			{Name: "review", Role: RoleReview, Backend: "review-codex"},
		}
		cfg.Agents.ModelSelection = config.ResolveModelSelection(config.ModelSelection{
			Enabled: new(true),
			Stages: map[string]config.ModelSelectionStage{
				RoleReview: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6-astra"), Effort: new("medium")},
			},
		}, config.ModelSelection{})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan struct{})
		primary := &requestReviewCallerBackend{swallowError: true}
		reviewer := &stalledReviewBackend{started: started, waitForCancel: true}
		ws := &fakeWorkspaceBackend{info: workspace.Info{Path: repo}}
		r, err := NewRunner(Dependencies{
			Workflow:  config.Workflow{Config: cfg, Prompt: "Complete the issue"},
			Workspace: ws,
			AgentBackends: map[string]AgentBackend{
				"primary":      primary,
				"review-codex": reviewer,
			},
		})
		if err != nil {
			t.Fatalf("NewRunner() error = %v", err)
		}
		go func() {
			<-started
			cancel()
		}()
		_, runErr := r.Run(ctx, RunRequest{
			Execution: &deadlineRoundExecution{},
			Mode:      RunModeImplement,
			Issue:     connector.Issue{ID: "wi_review_cancel", Identifier: "example#3", Title: "Review cancel", State: "Rework"},
		})
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("Run() error = %v, want context.Canceled", runErr)
		}
		if reviewer.runTurnCalls != 1 {
			t.Fatalf("reviewer.runTurnCalls = %d, want 1 (canceled during active review)", reviewer.runTurnCalls)
		}
	})
}

func TestInSessionRequestReviewNoImplicitTenMinuteFallbackAndBoundsLargeOutput(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	for _, args := range [][]string{
		{"init"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "hello.txt"}, {"commit", "-m", "init"}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	parentDeadline := time.Now().Add(90 * time.Minute)
	for _, tc := range []struct {
		name               string
		validatorTimeoutMS int
		wantTurnTimeout    time.Duration
	}{
		{
			name:               "unconfigured validator timeout inherits parent deadline without 10m fallback",
			validatorTimeoutMS: 0,
			wantTurnTimeout:    0,
		},
		{
			name:               "explicit validator timeout passed once via TurnTimeout without duplicate MaxDuration",
			validatorTimeoutMS: int((25 * time.Minute) / time.Millisecond),
			wantTurnTimeout:    25 * time.Minute,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			cfg.Gate.SecurityAudit.Enabled = false
			cfg.Gate.Validator.Enabled = false
			cfg.Gate.Validator.TurnTimeoutMS = tc.validatorTimeoutMS
			cfg.Agents.Backends = []config.AgentBackend{
				{ID: "primary", Kind: config.AgentBackendAntigravity},
				{ID: "review-codex", Kind: config.AgentBackendCodex},
			}
			cfg.Agents.Routes = []config.AgentRoute{
				{Name: "default", Role: RoleCode, Backend: "primary", Default: true},
				{Name: "review", Role: RoleReview, Backend: "review-codex"},
			}
			cfg.Agents.ModelSelection = config.ResolveModelSelection(config.ModelSelection{
				Enabled: new(true),
				Stages: map[string]config.ModelSelectionStage{
					RoleReview: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6-astra"), Effort: new("medium")},
				},
			}, config.ModelSelection{})

			largeChunk := strings.Repeat("x", 600<<10)
			middleFinding := "\nMIDDLE_BLOCKING_P1: race condition in worker\n"
			primary := &requestReviewCallerBackend{swallowError: true}
			reviewer := &stalledReviewBackend{
				deltas: []string{"START_REVIEW_HEADER\n", largeChunk, middleFinding, largeChunk, "\nEND_VERDICT: P1 issue found"},
			}
			ws := &fakeWorkspaceBackend{info: workspace.Info{Path: repo}}
			r, err := NewRunner(Dependencies{
				Workflow:  config.Workflow{Config: cfg, Prompt: "Complete the issue"},
				Workspace: ws,
				AgentBackends: map[string]AgentBackend{
					"primary":      primary,
					"review-codex": reviewer,
				},
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			ctx, cancel := context.WithDeadline(t.Context(), parentDeadline)
			defer cancel()
			_, runErr := r.Run(ctx, RunRequest{
				Execution: &deadlineRoundExecution{},
				Mode:      RunModeImplement,
				Issue:     connector.Issue{ID: "wi_review_large", Identifier: "example#2", Title: "Large review", State: "Rework"},
			})
			if isClassifiedStartupFailure(runErr) {
				t.Fatalf("Run() error = %v, unexpected startup failure", runErr)
			}
			if primary.toolErr != nil || !primary.toolResult.Success {
				t.Fatalf("request_review toolErr=%v toolResult=%+v, want success", primary.toolErr, primary.toolResult)
			}
			if reviewer.gotReq.TurnTimeout != tc.wantTurnTimeout || reviewer.gotReq.MaxDuration != 0 {
				t.Fatalf("reviewer TurnTimeout=%v MaxDuration=%v, want TurnTimeout=%v MaxDuration=0",
					reviewer.gotReq.TurnTimeout, reviewer.gotReq.MaxDuration, tc.wantTurnTimeout)
			}
			if !reviewer.hasDeadline || time.Until(reviewer.gotDeadline) < 30*time.Minute {
				t.Fatalf("reviewer ctx deadline = %v (has=%v), want inherited parent deadline past 10m fallback", reviewer.gotDeadline, reviewer.hasDeadline)
			}
			var resp requestReviewResponse
			if err := json.Unmarshal([]byte(primary.toolResult.Content), &resp); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			if !resp.Truncated || resp.TotalBytes <= requestReviewMaxDiffBytes || resp.FullReviewPath == "" {
				t.Fatalf("resp.Truncated=%v TotalBytes=%d FullReviewPath=%q, want truncated with managed scratch spill path", resp.Truncated, resp.TotalBytes, resp.FullReviewPath)
			}
			if primary.spilledReadErr != nil {
				t.Fatalf("caller failed to read FullReviewPath %q during turn: %v", resp.FullReviewPath, primary.spilledReadErr)
			}
			if !strings.Contains(primary.spilledContent, "MIDDLE_BLOCKING_P1: race condition in worker") {
				t.Fatalf("FullReviewPath missing middle blocking finding")
			}
			if _, statErr := os.Stat(resp.FullReviewPath); !os.IsNotExist(statErr) {
				t.Fatalf("FullReviewPath %q still exists after turn exit (statErr=%v), want automatic scratch cleanup", resp.FullReviewPath, statErr)
			}
			if len(resp.Review) > requestReviewMaxDiffBytes {
				t.Fatalf("len(resp.Review) = %d, want <= %d", len(resp.Review), requestReviewMaxDiffBytes)
			}
			if !strings.Contains(resp.Review, "START_REVIEW_HEADER") || !strings.Contains(resp.Review, runtimeoutput.Marker) || !strings.Contains(resp.Review, "END_VERDICT: P1 issue found") {
				t.Fatalf("resp.Review missing preserved head/marker/tail")
			}
		})
	}
}

type launchOwningReviewBackend struct {
	req       AgentTurnRequest
	launchErr error
}

func (b *launchOwningReviewBackend) RunTurn(ctx context.Context, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	b.req = req
	cmd := exec.CommandContext(ctx, "true")
	if err := procgroup.StartAuthorized(ctx, cmd); err != nil {
		b.launchErr = err
		return AgentTurnResult{}, err
	}
	_ = cmd.Wait()
	if update != nil {
		_ = update(AgentUpdate{Type: AgentUpdateMessageDelta, ItemID: "msg-1", Delta: "Approved."})
	}
	return AgentTurnResult{}, nil
}

func TestInSessionRequestReviewOwnsProviderLaunchUnderActiveWorkspace(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "attempt-1")
	if err := os.MkdirAll(repo, 0o750); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "hello.txt")
	runGit("commit", "-m", "init")
	if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Agents.Backends = []config.AgentBackend{
		{ID: "codex-main", Kind: config.AgentBackendCodex},
		{ID: "agy-review", Kind: config.AgentBackendAntigravity},
	}
	cfg.Agents.Routes = []config.AgentRoute{
		{Name: "default", Role: RoleCode, Backend: "codex-main", Default: true},
	}
	cfg.Agents.ModelSelection = config.ResolveModelSelection(config.ModelSelection{
		Enabled: new(true),
		Stages: map[string]config.ModelSelectionStage{
			RoleReview: {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon")},
		},
	}, config.ModelSelection{})

	reviewer := &launchOwningReviewBackend{}
	r, err := NewRunner(Dependencies{
		Workflow:  config.Workflow{Config: cfg, Prompt: "Complete the issue"},
		Workspace: &fakeWorkspaceBackend{},
		AgentBackends: map[string]AgentBackend{
			"codex-main": &nonCatalogTestBackend{},
			"agy-review": reviewer,
		},
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	scratch := t.TempDir()
	activePath := &atomic.Pointer[string]{}
	activePath.Store(&repo)
	activeScratch := &atomic.Pointer[string]{}
	activeScratch.Store(&scratch)
	req := RunRequest{
		Mode:                RunModeImplement,
		Issue:               connector.Issue{Identifier: "example#1", Title: "Update greeting", Description: "Change hello.txt to v2"},
		activeWorkspacePath: activePath,
		activeScratchDir:    activeScratch,
	}

	var gotOwnerRoot, gotOwnerScratch string
	ctx := workspace.WithAttemptWorkspace(t.Context(), workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"})
	ctx = workspace.WithValidationProcessOwner(ctx, func(_ context.Context, info workspace.Info, _ workspace.Issue, tempDir string) (workspace.ValidationProcess, error) {
		gotOwnerRoot = info.Path
		gotOwnerScratch = tempDir
		if info.Path != repo {
			return nil, &workspace.PathError{Path: info.Path, Root: root, Reason: "workspace path escapes root"}
		}
		return noopValidationProcess{}, nil
	})

	_, handler := r.inSessionReviewTools(&req)
	res, err := handler(ctx, AgentToolCall{Name: requestReviewToolName, Arguments: json.RawMessage(`{"summary":"updated greeting"}`)})
	if err != nil {
		t.Fatalf("handler error = %v", err)
	}
	if !res.Success {
		t.Fatalf("handler Success=false content=%q launchErr=%v", res.Content, reviewer.launchErr)
	}
	if gotOwnerRoot != repo || gotOwnerScratch != scratch {
		t.Fatalf("owner received root=%q scratch=%q, want root=%q scratch=%q", gotOwnerRoot, gotOwnerScratch, repo, scratch)
	}
	if reviewer.req.Workspace == repo || reviewer.req.Workspace == "" {
		t.Fatalf("reviewer Workspace=%q, want isolated standalone snapshot distinct from active repo %q", reviewer.req.Workspace, repo)
	}
	if reviewer.req.TempDir == "" || reviewer.req.TempDir == os.TempDir() {
		t.Fatalf("reviewer TempDir=%q, want isolated per-turn scratch dir", reviewer.req.TempDir)
	}
}
