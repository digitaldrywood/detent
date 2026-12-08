//go:build !windows

package reviewcommand_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/gobudget"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
	"github.com/digitaldrywood/detent/internal/workspace/reviewcommand"
)

func TestReviewCommandSharesGoBudget(t *testing.T) {
	for _, test := range []struct {
		name, flags, procs, tests, wantFlags, wantProcs, wantTests string
		enabled                                                    bool
	}{
		{name: "nested module", enabled: true, wantFlags: "-p=2 -trimpath", wantProcs: "2", wantTests: "2"},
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
			source := initSourceRepo(t)
			if err := os.MkdirAll(filepath.Join(source, "apps", "api"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(source, "apps", "api", "go.mod"), []byte("module example.com/api\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runGit(t, source, "add", "apps")
			runGit(t, source, "commit", "-m", "nested module fixture")
			head := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
			runner := newTestRunner(t, "", nil)
			info := model.Info{Path: source}
			req := reviewcommand.Request{HeadSHA: head}
			ctx := t.Context()
			budget := gobudget.New(8, filepath.Join(t.TempDir(), "budget"), "/opt/example/detent").WithJobs(4)
			wantFlags := test.wantFlags
			wantDir, wantSlots := "", ""
			if test.enabled {
				ctx = gobudget.WithContext(ctx, budget)
				wantFlags += " -toolexec=" + budget.WrapperPath()
				wantDir, wantSlots = budget.Dir, "8"
			}
			t.Setenv("EXPECTED_GOFLAGS", wantFlags)
			t.Setenv("EXPECTED_GOMAXPROCS", test.wantProcs)
			t.Setenv("EXPECTED_BUDGET_DIR", wantDir)
			t.Setenv("EXPECTED_BUDGET_SLOTS", wantSlots)
			t.Setenv("EXPECTED_TEST_PROCS", test.wantTests)
			command := `cd apps/api && test "$GOFLAGS" = "$EXPECTED_GOFLAGS" && test "$GOMAXPROCS" = "$EXPECTED_GOMAXPROCS" && test "${TEST_PROCS:-}" = "$EXPECTED_TEST_PROCS" && test "$DETENT_GO_BUDGET_DIR" = "$EXPECTED_BUDGET_DIR" && test "$DETENT_GO_BUDGET_SLOTS" = "$EXPECTED_BUDGET_SLOTS" && printf 'budget environment verified\n'`
			receipt, err := runner.RunReview(ctx, info, req, command)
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
