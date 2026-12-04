package runner

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/tracker"
)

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
}
