//go:build !windows

package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/gobudget"
	"github.com/digitaldrywood/detent/internal/toolcache"
)

func TestReviewCommandSharesGoBudget(t *testing.T) {
	for _, key := range []string{toolcache.PinScratchEnvironment, toolcache.PinScratchRootEnvironment, toolcache.BuildCacheNamespaceEnvironment} {
		t.Setenv(key, "")
	}
	for _, test := range []struct {
		name, flags, procs, tests, wantFlags, wantProcs, wantTests string
		enabled, isolated                                          bool
	}{
		{name: "nested module", enabled: true, wantFlags: "-p=2 -trimpath", wantProcs: "2", wantTests: "2"},
		{name: "isolated validation can launch the compiler", enabled: true, isolated: true, wantFlags: "-p=2 -trimpath", wantProcs: "2", wantTests: "2"},
		{name: "operator limits", enabled: true, flags: "-p=1 -trimpath=false", procs: "1", tests: "1", wantFlags: "-p=1 -trimpath=false", wantProcs: "1", wantTests: "1"},
		{name: "disabled", flags: "-p=1", procs: "3", wantFlags: "-p=1", wantProcs: "3"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("GOFLAGS", test.flags)
			for key, value := range map[string]string{"GOMAXPROCS": test.procs, gobudget.TestProcsEnvironment: test.tests} {
				t.Setenv(key, value)
				if value == "" {
					if err := os.Unsetenv(key); err != nil {
						t.Fatal(err)
					}
				}
			}
			t.Setenv(gobudget.DirEnvironment, "")
			t.Setenv(gobudget.SlotsEnvironment, "")
			if test.isolated {
				t.Setenv("HOME", t.TempDir())
				t.Setenv("GOTOOLCHAIN", "local")
				t.Setenv(toolcache.BuildCacheNamespaceEnvironment, t.TempDir())
			}
			source := initSourceRepo(t)
			if err := os.MkdirAll(filepath.Join(source, "apps", "api"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(source, "apps", "api", "go.mod"), []byte("module example.com/api\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(source, "apps", "api", "api.go"), []byte("package api\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runGit(t, source, "add", "apps")
			runGit(t, source, "commit", "-m", "nested module fixture")
			backend, err := NewLocalGit(LocalGitOptions{Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true})
			if err != nil {
				t.Fatal(err)
			}
			issue := Issue{Identifier: "nested-module-validation"}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			head, err := backend.Head(t.Context(), info, issue)
			if err != nil {
				t.Fatal(err)
			}
			issue.PullRequestHeadSHA = strings.TrimSpace(head)
			ctx := t.Context()
			budget := gobudget.New(8, filepath.Join(t.TempDir(), "budget"), "/opt/example/detent").WithJobs(4)
			wantFlags := test.wantFlags
			wantDir, wantSlots := "", ""
			if test.enabled {
				ctx = gobudget.WithContext(ctx, budget)
				if !test.isolated {
					wantFlags += " -toolexec=" + budget.WrapperPath()
					wantDir, wantSlots = budget.Dir, "8"
				}
			}
			command := `cd apps/api && `
			if test.isolated {
				command += `go list -export ./... >/dev/null && `
			}
			command += fmt.Sprintf(`test "$GOFLAGS" = %s && test "$GOMAXPROCS" = %s && test "${TEST_PROCS:-}" = %s && test "$DETENT_GO_BUDGET_DIR" = %s && test "$DETENT_GO_BUDGET_SLOTS" = %s && printf 'budget environment verified\n'`,
				shellQuote(wantFlags), shellQuote(test.wantProcs), shellQuote(test.wantTests), shellQuote(wantDir), shellQuote(wantSlots))
			receipt, err := backend.RunReviewCommand(ctx, info, issue, command)
			if err != nil {
				t.Fatal(err)
			}
			want := "budget environment verified\n"
			if receipt.ExitCode != 0 || receipt.Output != want {
				t.Fatalf("child environment: exit=%d output=%q, want %q", receipt.ExitCode, receipt.Output, want)
			}
		})
	}
}
