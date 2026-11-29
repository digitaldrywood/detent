//go:build !windows

package workspace

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/gotestreceipt"
)

func TestRunReviewCommandReusesGoTestReceiptsAcrossWorkspaces(t *testing.T) {

	t.Setenv("CGO_ENABLED", "0")
	const runtimeInput = "pkg/testdata/runtime-input.txt"
	source := initSourceRepo(t)
	for name, content := range map[string]string{
		".gitignore":             "/" + runtimeInput + "\n",
		"go.mod":                 "module example.test/receipts\n\ngo 1.26.0\n",
		"pkg/testdata/input.txt": "ok",
		"pkg/pkg_test.go": `package pkg
import ("os"; "testing")
func TestInputs(t *testing.T) {
 local, err := os.ReadFile("testdata/input.txt")
 if err != nil || string(local) != "ok" { t.Fatalf("local input: %q %v", local, err) }
 runtimeInput, err := os.ReadFile("testdata/runtime-input.txt")
 if err != nil || string(runtimeInput) != "ready" { t.Fatalf("runtime input: %q %v", runtimeInput, err) }
}
`,
	} {
		path := filepath.Join(source, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, source, "add", ".")
	runGit(t, source, "commit", "-m", "receipt fixture")
	var receiptLog bytes.Buffer
	backend, err := NewLocalGit(LocalGitOptions{Logger: slog.New(slog.NewTextHandler(&receiptLog, nil)), Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	wrapper, err := gotestreceipt.Install(t.TempDir(), executable)
	if err != nil {
		t.Fatal(err)
	}
	store := &memoryGoTestReceipts{}
	ctx := gotestreceipt.WithContext(t.Context(), gotestreceipt.Config{Store: store, Wrapper: wrapper})
	run := func(identifier, content string) (int, string) {
		t.Helper()
		issue := Issue{Identifier: identifier}
		info, err := backend.Create(ctx, issue)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(info.Path, runtimeInput), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		head, err := backend.Head(ctx, info, issue)
		if err != nil {
			t.Fatal(err)
		}
		issue.PullRequestHeadSHA = strings.TrimSpace(head)
		result, err := backend.RunReviewCommand(ctx, info, issue, "go test ./...")
		if err != nil {
			t.Fatal(err)
		}
		return result.ExitCode, result.Output
	}

	steps := []struct {
		name       string
		identifier string
		content    string
		wantCode   int
		wantOutput string
	}{
		{name: "first workspace executes and records", identifier: "receipts-1", content: "ready", wantOutput: "0 of 1 test binaries reused, 1 recorded, 0 not recordable"},
		{name: "second workspace reuses the receipt", identifier: "receipts-2", content: "ready", wantOutput: "1 of 1 test binaries reused, 0 recorded, 0 not recordable"},
		{name: "changed runtime input executes again", identifier: "receipts-3", content: "changed", wantCode: 1, wantOutput: "runtime input"},
	}
	for _, step := range steps {
		code, output := run(step.identifier, step.content)
		if code != step.wantCode || !strings.Contains(output, step.wantOutput) {
			t.Fatalf("%s: exit %d, want %d; output missing %q:\n%s\nreceipt log:\n%s", step.name, code, step.wantCode, step.wantOutput, output, receiptLog.String())
		}
	}
}
