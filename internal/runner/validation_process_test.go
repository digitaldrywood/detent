package runner

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type countHostSessionStore struct {
	*fakeSessionStore
	reaps int
}

func (s *countHostSessionStore) MarkSessionWorkerProcessReaped(context.Context, int64, store.WorkerProcessReap) error {
	s.reaps++
	return nil
}

func TestNativeHostCommandWritesOnlySessionBoundaries(t *testing.T) {
	sessions := &countHostSessionStore{fakeSessionStore: &fakeSessionStore{sessionID: 1}}
	root := t.TempDir()
	issue := connector.Issue{ID: "wi_example", Identifier: "EXAMPLE-1"}
	ctx := workspace.WithAttemptWorkspace(t.Context(), workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_example"})
	ctx = withValidationProcessOwner(ctx, sessions, "prj_example", issue, 1)
	owner := workspace.ValidationProcessOwnerFromContext(ctx)
	const commands = 3
	for i := range commands {
		var scratch string
		if i != 0 {
			scratch = filepath.Join(root, "worker-scratch")
		}
		process, err := owner(ctx, workspace.Info{Path: root}, workspace.Issue{}, scratch)
		if err != nil {
			t.Fatal(err)
		}
		if err := process.Started(ctx, procgroup.Identity{PID: os.Getpid(), GroupID: os.Getpid(), StartedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := process.Finished(ctx, gate.CommandResult{ExitCode: 0}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if writes := sessions.startCalls + sessions.finishCalls + len(sessions.workerProcesses) + sessions.reaps; writes != 2*commands {
		t.Fatalf("%d host commands wrote %d session mutations, want %d", commands, writes, 2*commands)
	}
}

type safePathSessionStore struct {
	*fakeSessionStore
	registrations []store.WorkerProcessRegistration
}

func (s *safePathSessionStore) UpdateSessionWorkerProcess(ctx context.Context, sessionID int64, reg store.WorkerProcessRegistration) error {
	if _, err := localWorkerCleanupRegistration(reg); err != nil {
		return err
	}
	s.registrations = append(s.registrations, reg)
	return s.fakeSessionStore.UpdateSessionWorkerProcess(ctx, sessionID, reg)
}

type snapshotValidatorBackend struct {
	onTurn func(context.Context, AgentTurnRequest) error
}

func (b *snapshotValidatorBackend) RunTurn(ctx context.Context, req AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	if b.onTurn != nil {
		if err := b.onTurn(ctx, req); err != nil {
			return AgentTurnResult{}, err
		}
	}
	verdict, err := json.Marshal(gate.ValidatorResult{Verdict: "pass", Summary: "ok"})
	if err != nil {
		return AgentTurnResult{}, err
	}
	if onUpdate != nil {
		if err := onUpdate(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: string(verdict)}); err != nil {
			return AgentTurnResult{}, err
		}
	}
	return AgentTurnResult{}, nil
}

type snapshotValidatorWorkspace struct {
	path string
	head string
	tree string
}

func (w *snapshotValidatorWorkspace) Create(context.Context, workspace.Issue) (workspace.Info, error) {
	return workspace.Info{Path: w.path}, nil
}

func (w *snapshotValidatorWorkspace) BeforeRun(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}

func (w *snapshotValidatorWorkspace) AfterRun(context.Context, workspace.Info, workspace.Issue) {}

func (w *snapshotValidatorWorkspace) Cleanup(context.Context, string) error {
	return nil
}

func (w *snapshotValidatorWorkspace) Head(context.Context, workspace.Info, workspace.Issue) (string, error) {
	return w.head, nil
}

func (w *snapshotValidatorWorkspace) DiffStat(context.Context, workspace.Info, workspace.Issue) (workspace.DiffStat, error) {
	return workspace.DiffStat{}, nil
}

func (w *snapshotValidatorWorkspace) VerifyReviewTree(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}

func (w *snapshotValidatorWorkspace) RunReviewCommand(_ context.Context, _ workspace.Info, _ workspace.Issue, command string) (gate.CommandResult, error) {
	return gate.CommandResult{Command: command, HeadSHA: w.head, TreeSHA: w.tree}, nil
}

func TestValidatorSnapshotScratchUsesSnapshotCleanupRoot(t *testing.T) {
	repoDir := t.TempDir()
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.invalid"},
		{"config", "user.name", "Test User"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "README.md"},
		{"commit", "-m", "init"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	headOut, err := exec.CommandContext(t.Context(), "git", "-C", repoDir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	headSHA := string(headOut[:len(headOut)-1])
	treeOut, err := exec.CommandContext(t.Context(), "git", "-C", repoDir, "rev-parse", "HEAD^{tree}").Output()
	if err != nil {
		t.Fatal(err)
	}
	treeSHA := string(treeOut[:len(treeOut)-1])

	sessions := &safePathSessionStore{fakeSessionStore: &fakeSessionStore{sessionID: 7}}
	cfg := config.Default()
	cfg.Gate.Validator.Enabled = true
	cfg.Agents.Backends = []config.AgentBackend{
		{ID: "antigravity", Kind: config.AgentBackendAntigravity, Command: "agy"},
	}
	cfg.Agents.Routes = []config.AgentRoute{
		{Name: "validator", Role: RoleValidator, Backend: "antigravity", Model: "gemini-test", Default: true},
	}
	var observedWorkspace string
	backend := &snapshotValidatorBackend{
		onTurn: func(ctx context.Context, req AgentTurnRequest) error {
			observedWorkspace = req.Workspace
			scratch := filepath.Join(req.Workspace, "scratch-test")
			if req.reserveScratch != nil {
				if err := req.reserveScratch(ctx, scratch); err != nil {
					return err
				}
			}
			if req.acknowledgeProcess != nil {
				return req.acknowledgeProcess(ctx, procgroup.Identity{PID: os.Getpid(), GroupID: os.Getpid(), StartedAt: time.Now()}, scratch)
			}
			return nil
		},
	}
	ws := &snapshotValidatorWorkspace{path: repoDir, head: headSHA, tree: treeSHA}
	r, err := NewRunner(Dependencies{
		Workflow:  config.Workflow{Config: cfg},
		Workspace: ws,
		Store:     sessions,
		AgentBackendFactory: AgentBackendFactoryFunc(func(config.AgentBackend) (AgentBackend, error) {
			return backend, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := workspace.WithAttemptWorkspace(t.Context(), workspace.AttemptWorkspace{
		Organization: "org_example",
		Project:      "prj_example",
		Attempt:      "attempt_example",
	})
	ver := &tracker.ChangeVersion{ID: "ver_1", Number: 1}
	ver.Repository = "example-org/example-project"
	ver.BaseSHA = headSHA
	ver.HeadSHA = headSHA
	ver.Policy.Gates.Validator = true
	req := ValidatorRequest{
		retainedReview: &retainedReviewWorkspace{backend: ws, info: workspace.Info{Path: repoDir}},
		Issue:          connector.Issue{ID: "wi_example", Identifier: "EXAMPLE-1", Title: "Check snapshot"},
		NativeVersion:  ver,
		Commands:       []gate.CommandResult{{Command: "go test", HeadSHA: headSHA, TreeSHA: treeSHA, ExitCode: 0}},
		Diff:           &connector.ValidationDiff{Repository: "example-org/example-project", BaseSHA: headSHA, HeadSHA: headSHA, Digest: "sha256:test", Patch: "diff --git a/README.md b/README.md\n"},
	}
	res, err := r.validate(ctx, req)
	if err != nil {
		t.Fatalf("validate() error = %v", err)
	}
	if res.Verdict != "pass" {
		t.Fatalf("Verdict = %q, want pass", res.Verdict)
	}
	if observedWorkspace == "" || observedWorkspace == repoDir {
		t.Fatalf("validator did not run in standalone snapshot: workspace=%q repo=%q", observedWorkspace, repoDir)
	}
	if len(sessions.registrations) < 2 {
		t.Fatalf("registrations = %d, want >= 2 (reserveScratch + acknowledgeProcess)", len(sessions.registrations))
	}
	for i, reg := range sessions.registrations {
		if reg.CleanupRoot != observedWorkspace {
			t.Fatalf("registration[%d].CleanupRoot = %q, want snapshot %q", i, reg.CleanupRoot, observedWorkspace)
		}
	}
}
