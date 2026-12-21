//go:build darwin

package runner

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runner/internal/gitfixture"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestRunnerSandboxValidationHonorsWorkflowAllowLocalBindingDarwin(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Darwin sandbox subprocess integration test in -short mode")
	}
	source := gitfixture.SourceRepo(t, runRunnerGit)
	base := strings.TrimSpace(runRunnerGit(t, source, "rev-parse", "HEAD"))
	attemptDiffFile(t, source, "go.mod", "module example.invalid/sandboxloopback\n\ngo 1.24\n")
	attemptDiffFile(t, source, "loopback_test.go", `package sandboxloopback

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"
	"time"
)

func TestLoopbackAndExternal(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		if errors.Is(err, syscall.EPERM) {
			t.Fatalf("loopback-bind-eperm: %v", err)
		}
		t.Fatalf("loopback-bind-other: %v", err)
	}
	srv := &httptest.Server{
		Listener: ln,
		Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "sandbox-ok")
		})},
	}
	srv.Start()
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatalf("GET %s: %v", srv.URL, err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "sandbox-ok" {
		t.Fatalf("response = (%d, %q, %v)", resp.StatusCode, string(body), err)
	}
	conn, err := net.DialTimeout("tcp4", "192.0.2.1:80", 2*time.Second)
	if err == nil {
		_ = conn.Close()
		t.Fatal("external TCP dial unexpectedly succeeded")
	}
	if !errors.Is(err, syscall.EPERM) {
		t.Fatalf("external TCP dial error = %v, want EPERM", err)
	}
}
`)
	runRunnerGit(t, source, "add", ".")
	runRunnerGit(t, source, "commit", "-m", "add loopback validation test")
	head := strings.TrimSpace(runRunnerGit(t, source, "rev-parse", "HEAD"))
	tree := strings.TrimSpace(runRunnerGit(t, source, "rev-parse", "HEAD^{tree}"))

	namespace := t.TempDir()
	pinRoot, err := workspace.PrepareExecutionScratchRoot()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOFLAGS", "")
	t.Setenv(toolcache.BuildCacheNamespaceEnvironment, namespace)
	t.Setenv(toolcache.PinScratchRootEnvironment, pinRoot)

	for _, test := range []struct {
		name              string
		issuePolicy       *isolation.Policy
		allowLocalBinding *bool
		wantExitZero      bool
	}{
		{
			name:              "sandbox workflow allow_local_binding=false denies loopback bind",
			issuePolicy:       &isolation.Policy{Tier: isolation.Sandbox},
			allowLocalBinding: new(false),
			wantExitZero:      false,
		},
		{
			name:              "sandbox workflow allow_local_binding=true permits ephemeral loopback and denies external",
			issuePolicy:       &isolation.Policy{Tier: isolation.Sandbox},
			allowLocalBinding: new(true),
			wantExitZero:      true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			local, err := workspace.NewLocalGit(workspace.LocalGitOptions{
				ProcessSource: emptyProcessSource,
				Root:          filepath.Dir(source),
				SourceRoot:    source,
			})
			if err != nil {
				t.Fatal(err)
			}
			worktree := &implementationReviewWorkspace{
				attachmentValidatorWorkspace: attachmentValidatorWorkspace{
					reviewMutationWorkspace: reviewMutationWorkspace{
						fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: source}},
						heads:                []string{head},
					},
				},
				local: local,
			}
			input, err := (&attachmentValidatorExecution{}).ValidatorVersion(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			input.Version.HeadSHA, input.Version.BaseSHA = head, base
			input.Version.Validation.TreeSHA = tree
			input.Diff.HeadSHA, input.Diff.BaseSHA = head, base

			backend := &diagnosticCommandBackend{
				t: t,
				calls: []AgentToolCall{
					{Name: "detent_run_validation", Arguments: json.RawMessage(`{"command":"go test -v -run '^TestLoopbackAndExternal$' ."}`)},
				},
			}
			r, err := NewRunner(Dependencies{
				ProcessSource: emptyProcessSource,
				Workflow: config.Workflow{
					Config: config.Config{
						Gate:   gate.Config{Validator: gate.ValidatorConfig{Enabled: true}},
						Worker: config.Worker{AllowLocalBinding: test.allowLocalBinding},
						Agents: config.Agents{
							Backends: []config.AgentBackend{{ID: "codex", Kind: "codex", Protocol: "app-server", Command: "codex app-server"}},
							Routes:   []config.AgentRoute{{Name: "validator", Role: RoleValidator, Backend: "codex", Model: "example-model"}},
						},
					},
					Prompt: "Review",
				},
				Workspace:    worktree,
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := r.Validate(t.Context(), ValidatorRequest{
				Issue: connector.Issue{
					ID:              "wi_example",
					Identifier:      "prj_example#1",
					Description:     "## Acceptance criteria\n- Sandbox validation honors workflow AllowLocalBinding.\n",
					IsolationPolicy: test.issuePolicy,
				},
				NativeVersion:  input.Version,
				Diff:           input.Diff,
				retainedReview: &retainedReviewWorkspace{backend: worktree, info: worktree.info},
			})
			if err != nil {
				t.Fatalf("Runner.Validate() error = %v", err)
			}
			if len(backend.receipts) != 1 {
				t.Fatalf("validator receipts = %d, want 1 (result=%+v)", len(backend.receipts), result)
			}
			receipt := backend.receipts[0]
			if test.wantExitZero {
				if receipt.ExitCode != 0 {
					t.Fatalf("sandbox validation exit = %d, want 0\noutput:\n%s", receipt.ExitCode, receipt.Output)
				}
				return
			}
			if receipt.ExitCode == 0 {
				t.Fatalf("sandbox validation unexpectedly succeeded with AllowLocalBinding=false\noutput:\n%s", receipt.Output)
			}
			if !strings.Contains(receipt.Output, "loopback-bind-eperm:") {
				t.Fatalf("sandbox validation failure output = %q, want loopback-bind-eperm", receipt.Output)
			}
		})
	}
}
