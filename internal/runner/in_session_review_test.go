package runner

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/tracker"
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
	// Uncommitted edit + brand-new untracked file.
	if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "new_file.txt"), []byte("brand new\n"), 0o600); err != nil {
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
		Preset: new("sol_first"),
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
	inSession := &atomic.Pointer[inSessionReviewRecord]{}
	req := RunRequest{
		Mode:                RunModeImplement,
		Issue:               connector.Issue{Identifier: "example#1", Title: "Update greeting", Description: "Change hello.txt to v2"},
		activeWorkspacePath: activePath,
		inSessionReview:     inSession,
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

	// Verify exact TreeSHA matches after committing the same working tree, and invalidates on mismatch.
	runGit("add", "-A")
	runGit("commit", "-m", "apply changes")
	treeCmd := exec.CommandContext(t.Context(), "git", "rev-parse", "HEAD^{tree}")
	treeCmd.Dir = repo
	treeOut, err := treeCmd.Output()
	if err != nil {
		t.Fatalf("git rev-parse HEAD^{tree}: %v", err)
	}
	committedTree := strings.TrimSpace(string(treeOut))
	version := &tracker.ChangeVersion{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{BaseSHA: "base", HeadSHA: "head"}}
	reused, ok := req.reusableInSessionReview(version, committedTree)
	if !ok || reused.Verdict != gate.ValidatorVerdictPass || !strings.Contains(reused.Summary, "Approved: clean change.") {
		t.Fatalf("expected reusable in-session review for matching tree %q, got ok=%t result=%+v", committedTree, ok, reused)
	}
	if _, ok := req.reusableInSessionReview(version, "different-tree-sha"); ok {
		t.Fatalf("expected mismatched tree SHA to invalidate in-session review reuse")
	}
	if inSessionReviewIsApproved("P1: missing nil check in handler.go") {
		t.Fatalf("expected P1 finding to not count as approved")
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
