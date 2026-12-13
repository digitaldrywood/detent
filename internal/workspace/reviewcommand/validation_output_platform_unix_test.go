//go:build !windows

package reviewcommand_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
	"github.com/digitaldrywood/detent/internal/workspace/reviewcommand"
	"github.com/digitaldrywood/detent/internal/workspace/validationcmd"
)

func TestLandingComparisonInPrivateValidationCheckout(t *testing.T) {
	source := gitfixture.SourceRepo(t)
	base := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
	runGit(t, source, "commit", "--allow-empty", "-m", "candidate")
	head := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))

	for _, test := range []struct {
		name, ref, branch       string
		worker, extra, wantBase bool
	}{
		{name: "pinned base from older worker", ref: "origin/develop", worker: true, wantBase: true},
		{name: "named base from current worker", ref: "origin/develop", branch: "develop", worker: true, wantBase: true},
		{name: "unrelated checkout", ref: "origin/develop"},
		{name: "ambiguous fetch", ref: "origin/develop", worker: true, extra: true},
		{name: "explicit other target", ref: "origin/release", worker: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkout, err := validationcmd.PreparePrivateSource(t.Context(), source, t.TempDir(), head, base, test.branch)
			if err != nil {
				t.Fatal(err)
			}
			scriptDir := filepath.Join("..", "..", "..", "scripts")
			for _, file := range []string{"check-landing.sh", "lib/disposable-postgres.sh"} {
				body, err := os.ReadFile(filepath.Join(scriptDir, file))
				if err != nil {
					t.Fatal(err)
				}
				writeLandingComparisonFixture(t, filepath.Join(checkout, file), body, 0o600)
			}
			writeLandingComparisonFixture(t, filepath.Join(checkout, "go.mod"), []byte("module example.test\n"), 0o600)
			bin := t.TempDir()
			writeLandingComparisonFixture(t, filepath.Join(bin, "python3"), []byte("#!/bin/sh\nexit 73\n"), 0o700)
			if test.extra {
				fetchHead := filepath.Join(checkout, ".git", "FETCH_HEAD")
				body, err := os.ReadFile(fetchHead)
				if err != nil {
					t.Fatal(err)
				}
				writeLandingComparisonFixture(t, fetchHead, append(body, body...), 0o600)
			}

			cmd := exec.CommandContext(t.Context(), "bash", "check-landing.sh", test.ref, "1", "unused")
			cmd.Dir = checkout
			workspace := ""
			if test.worker {
				workspace = checkout
			}
			cmd.Env = append(cmd.Environ(), "DETENT_WORKSPACE="+workspace, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			wantCode := 128
			if test.wantBase {
				wantCode = 73
				want := fmt.Sprintf("Landing comparison: base=%s head=%s target=%s\n", base, head, base)
				if !strings.Contains(string(out), want) {
					t.Errorf("gate comparison = %q, want %q", out, want)
				}
			} else if strings.Contains(string(out), "Landing comparison:") {
				t.Errorf("gate selected an unverified comparison: %s", out)
			}
			if exit := (*exec.ExitError)(nil); !errors.As(err, &exit) || exit.ExitCode() != wantCode {
				t.Fatalf("gate exit = %v, want %d: %s", err, wantCode, out)
			}
		})
	}
}

func TestCheckLandingSetsDefaultPostgresFixtureEnv(t *testing.T) {
	scriptPath := filepath.Join("..", "..", "..", "scripts", "check-landing.sh")
	scriptBody, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name           string
		envSet         bool
		envValue       string
		wantPostgres   string
		wantTokenUnset bool
	}{
		{
			name:           "defaults to binary when unset",
			envSet:         false,
			wantPostgres:   "binary",
			wantTokenUnset: true,
		},
		{
			name:           "defaults to binary when empty",
			envSet:         true,
			envValue:       "",
			wantPostgres:   "binary",
			wantTokenUnset: true,
		},
		{
			name:           "preserves caller configured value",
			envSet:         true,
			envValue:       "postgres://127.0.0.1:5432/detent_test",
			wantPostgres:   "postgres://127.0.0.1:5432/detent_test",
			wantTokenUnset: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := gitfixture.SourceRepo(t)
			writeLandingComparisonFixture(t, filepath.Join(repo, "scripts", "check-landing.sh"), scriptBody, 0o600)
			writeLandingComparisonFixture(t, filepath.Join(repo, "go.mod"), []byte("module example.test\n"), 0o600)
			writeLandingComparisonFixture(t, filepath.Join(repo, "pkg", "pkg.go"), []byte("package pkg\n"), 0o600)
			runGit(t, repo, "add", ".")
			runGit(t, repo, "commit", "-m", "base")
			base := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))

			writeLandingComparisonFixture(t, filepath.Join(repo, "pkg", "pkg.go"), []byte("package pkg\n\nconst Version = 1\n"), 0o600)
			runGit(t, repo, "add", "pkg/pkg.go")
			runGit(t, repo, "commit", "-m", "change pkg")

			bin := t.TempDir()
			capture := filepath.Join(t.TempDir(), "go-test.env")
			goStub := fmt.Sprintf(`#!/bin/sh
case "$1" in
list)
  printf '{"ImportPath":"example.test/pkg","Dir":"%%s/pkg"}\n' "$PWD"
  ;;
test)
  printf 'DETENT_TEST_POSTGRES=%%s\nDETENT_API_TOKEN=%%s\nARGS=%%s\n' "${DETENT_TEST_POSTGRES-__UNSET__}" "${DETENT_API_TOKEN-__UNSET__}" "$*" > %q
  ;;
build|vet)
  ;;
*)
  printf 'unexpected go subcommand: %%s\n' "$1" >&2
  exit 1
  ;;
esac
`, capture)
			writeLandingComparisonFixture(t, filepath.Join(bin, "go"), []byte(goStub), 0o700)
			linter := filepath.Join(bin, "golangci-lint")
			writeLandingComparisonFixture(t, linter, []byte("#!/bin/sh\nexit 0\n"), 0o700)

			cmd := exec.CommandContext(t.Context(), "bash", "scripts/check-landing.sh", base, "1", linter)
			cmd.Dir = repo
			env := make([]string, 0, len(os.Environ())+3)
			for _, entry := range os.Environ() {
				if strings.HasPrefix(entry, "DETENT_TEST_POSTGRES=") || strings.HasPrefix(entry, "DETENT_API_TOKEN=") || strings.HasPrefix(entry, "PATH=") {
					continue
				}
				env = append(env, entry)
			}
			env = append(env, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "DETENT_API_TOKEN=secret")
			if test.envSet {
				env = append(env, "DETENT_TEST_POSTGRES="+test.envValue)
			}
			cmd.Env = env

			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("check-landing.sh failed: %v\n%s", err, out)
			}
			gotBytes, err := os.ReadFile(capture)
			if err != nil {
				t.Fatalf("read captured go test env: %v", err)
			}
			got := string(gotBytes)
			wantPG := "DETENT_TEST_POSTGRES=" + test.wantPostgres + "\n"
			if !strings.Contains(got, wantPG) {
				t.Errorf("go test env = %q, want %q", got, wantPG)
			}
			if test.wantTokenUnset && !strings.Contains(got, "DETENT_API_TOKEN=__UNSET__\n") {
				t.Errorf("go test env = %q, want DETENT_API_TOKEN unset", got)
			}
			if !strings.Contains(got, "ARGS=test -p 1 -short -timeout=5m ./pkg\n") {
				t.Errorf("go test env = %q, want short test args for ./pkg", got)
			}
		})
	}
}

func writeLandingComparisonFixture(t *testing.T, path string, body []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, mode); err != nil {
		t.Fatal(err)
	}
}

func TestReviewCommandOutputSurvivesJSONByteBudget(t *testing.T) {
	t.Parallel()
	const limit = 64 * 1024
	for _, test := range []struct {
		name                string
		output              string
		command             string
		exit                int
		truncated           bool
		reservationFailure  bool
		registrationFailure bool
		selection           *reviewcommand.OutputRange
		wantDiagnostics     []string
	}{
		{
			name: "separated failures survive both limits",
			output: "assertion setup\nAssertionError: expected range\nexpected selection\nactual null\n--- FAIL: TestFirst (0.01s)\nTOKEN=private-assignment\n" +
				strings.Repeat("ok example.org/passing\n", 4000) +
				"--- FAIL: TestSecond/世界 (0.02s)\nFAIL\texample.org/second\t1s\n" +
				strings.Repeat("ok example.org/passing\n", 4000) +
				"panic: test timed out after 1m0s\nrunning tests:\n\tTestThird (1m0s)\n\tTestFourth (1m0s)\n\n" +
				strings.Repeat("goroutine stack\n", 4000) +
				"internal/example.go:12:3: unchecked result (errcheck)\nfatal error: concurrent map writes\n" +
				strings.Repeat("ok example.org/passing\n", 4000) + "FAIL\texample.org/third\t61s\nend\n",
			command: "cat output.txt; exit 1", exit: 1, truncated: true,
			wantDiagnostics: []string{"assertion setup", "AssertionError: expected range", "expected selection", "actual null", "--- FAIL: TestFirst (0.01s)\n", "--- FAIL: TestSecond/世界 (0.02s)\n", "FAIL\texample.org/second\t1s\n", "panic: test timed out after 1m0s\n", "running tests:\n\tTestThird (1m0s)\n\tTestFourth (1m0s)\n", "internal/example.go:12:3: unchecked result (errcheck)\n", "fatal error: concurrent map writes\n", "FAIL\texample.org/third\t61s\n"},
		},
		{
			name: "secret assignment crosses retention boundaries",
			output: "panic: example failure\n" + strings.Repeat("context line\n", 20) +
				strings.Repeat("ok example.org/passing\n", 4000) + "TOKEN=" + strings.Repeat("private-fragment", 12000) + "\nend\n",
			command: "cat output.txt; exit 1", exit: 1, truncated: true,
			wantDiagnostics: []string{"panic: example failure", "TOKEN=[redacted]"},
		},
		{name: "reservation failure prevents command", command: "touch should-not-run", reservationFailure: true},
		{name: "registration failure prevents command", command: "touch should-not-run", registrationFailure: true, exit: -1},
		{name: "bounded source capture before host completion", output: strings.Repeat("a", 2*1024*1024), command: "cat output.txt", selection: &reviewcommand.OutputRange{Offset: 1024 * 1024, Length: 1}, truncated: true},
		{name: "paged failure retains diagnostics", output: strings.Repeat("a", 2*1024*1024), command: "cat output.txt; echo source-failure >&2; exit 7", exit: 7, selection: &reviewcommand.OutputRange{Offset: 1024 * 1024, Length: 1}, truncated: true},
		{name: "paged diagnostics are bounded", output: strings.Repeat("a", 2*1024*1024), command: "echo source-failure >&2; cat output.txt >&2; exit 7", exit: 7, selection: &reviewcommand.OutputRange{Offset: 1024 * 1024, Length: 1}, truncated: true},
		{name: "short unicode", output: "verified ✓\n", command: "cat output.txt"},
		{name: "exact byte budget", output: strings.Repeat("a", limit-6) + "✓end", command: "cat output.txt"},
		{name: "three byte rune at tail boundary", output: strings.Repeat("✓", 32*1024) + "end\n", command: "cat output.txt", truncated: true},
		{name: "four byte rune at tail boundary", output: strings.Repeat("🙂", 24*1024) + "end\n", command: "cat output.txt", truncated: true},
		{name: "invalid bytes within budget", output: "before\xff\xffafter\n", command: "cat output.txt"},
		{name: "replacement crosses byte budget", output: strings.Repeat("a", limit-1) + "\xff", command: "cat output.txt", truncated: true},
		{name: "failed command preserves unicode tail", output: strings.Repeat("✓", 32*1024) + "end\n", command: "cat output.txt; exit 7", exit: 7, truncated: true},
		{
			name: "terminal make failure preserves preceding diagnostic",
			output: strings.Repeat(" PASS frontend suite 世界\n", 8000) +
				"./scripts/check-repository.sh\nRepository schema mismatch 世界\nmigrations/example.sql: missing delivery column\nexpected column: delivery_id\nactual column: legacy_id\nTOKEN=private-assignment\n/home/private/project/build.log\nmake: *** [check-repository] Error 2\nend\n",
			command: "cat output.txt; exit 2", exit: 2, truncated: true,
			wantDiagnostics: []string{"./scripts/check-repository.sh", "Repository schema mismatch 世界", "migrations/example.sql: missing delivery column", "expected column: delivery_id", "actual column: legacy_id", "make: *** [check-repository] Error 2"},
		},
		{
			name: "early migration repository stage survives public receipt",
			output: strings.Repeat("ok repository setup\n", 300) + "./scripts/check-migration-order.sh dev\nMIGRATION ORDERING CONFLICT DETECTED!\nmigrations/20261017090000_example.sql is below dev migration 20261017100000_other.sql\ncheck-fast-stage stage=repository exit_status=1\n" +
				"TOKEN=private-assignment\n/home/private/project/build.log\n" +
				strings.Repeat(" PASS frontend suite 世界\n", 8000) + "make: *** [check-fast] Error 2\nend\n",
			command: "cat output.txt; exit 2", exit: 2, truncated: true,
			wantDiagnostics: []string{"./scripts/check-migration-order.sh dev", "MIGRATION ORDERING CONFLICT DETECTED!", "20261017090000_example.sql", "stage=repository exit_status=1"},
		},
		{
			name: "early make target survives public receipt",
			output: strings.Repeat("ok repository setup\n", 300) + "make[1]: *** [check-migrations] Error 1\n" +
				"TOKEN=private-assignment\n/home/private/project/build.log\n" +
				strings.Repeat(" PASS frontend suite 世界\n", 8000) + "make: *** [check-fast] Error 2\nend\n",
			command: "cat output.txt; exit 2", exit: 2, truncated: true,
			wantDiagnostics: []string{"make[1]: *** [check-migrations] Error 1"},
		},
		{
			name: "early stage exit survives public receipt",
			output: strings.Repeat("ok repository setup\n", 300) + "[check-fast-stage] stage=repository command=check-repository exit_status=2\n" +
				"TOKEN=private-assignment\n/home/private/project/build.log\n" +
				strings.Repeat(" PASS frontend suite 世界\n", 8000) + "make: *** [check-fast] Error 2\nend\n",
			command: "cat output.txt; exit 2", exit: 2, truncated: true,
			wantDiagnostics: []string{"stage=repository command=check-repository exit_status=2"},
		},
		{
			name: "early TypeScript compiler survives public receipt",
			output: strings.Repeat("ok repository setup\n", 300) + "src/widget.ts(12,7): error TS2322: Type 'string' is not assignable to type 'number'.\n" +
				"TOKEN=private-assignment\n/home/private/project/build.log\n" +
				strings.Repeat(" PASS frontend suite 世界\n", 8000) + "make: *** [check-fast] Error 2\nend\n",
			command: "cat output.txt; exit 2", exit: 2, truncated: true,
			wantDiagnostics: []string{"src/widget.ts(12,7): error TS2322"},
		},
		{
			name: "early bundler survives public receipt",
			output: strings.Repeat("ok repository setup\n", 300) + "✘ [ERROR] Could not resolve \"./missing\"\n    src/widget.tsx:12:7\n" +
				"TOKEN=private-assignment\n/home/private/project/build.log\n" +
				strings.Repeat(" PASS frontend suite 世界\n", 8000) + "make: *** [check-fast] Error 2\nend\n",
			command: "cat output.txt; exit 2", exit: 2, truncated: true,
			wantDiagnostics: []string{"[ERROR] Could not resolve \"./missing\"", "src/widget.tsx:12:7"},
		},
		{
			name: "early npm build survives public receipt",
			output: strings.Repeat("ok repository setup\n", 300) + "npm error code ELIFECYCLE\nnpm error command failed: npm run build\n" +
				"TOKEN=private-assignment\n/home/private/project/build.log\n" +
				strings.Repeat(" PASS frontend suite 世界\n", 8000) + "make: *** [check-fast] Error 2\nend\n",
			command: "cat output.txt; exit 2", exit: 2, truncated: true,
			wantDiagnostics: []string{"npm error code ELIFECYCLE", "npm error command failed: npm run build"},
		},
		{
			name: "early Go timeout survives public receipt",
			output: strings.Repeat("ok example.org/build\n", 100) +
				"panic: test timed out after 1m0s\nrunning tests:\n\tTestWorker/世界 (1m0s)\n" +
				"TOKEN=private-assignment\n/home/private/project/worker_test.go:42\n" +
				strings.Repeat("goroutine 99 [select]: diagnostic 世界\n", 4000) + "FAIL example.org/worker 61s\nend\n",
			command: "cat output.txt; exit 7", exit: 7, truncated: true,
			wantDiagnostics: []string{"panic: test timed out after 1m0s", "TestWorker/世界", "FAIL example.org/worker 61s"},
		},
		{
			name: "early colored frontend failure survives public receipt",
			output: "\x1b[31m FAIL \x1b[0m packages/ui/selection.test.tsx > selects a range\n" +
				"AssertionError: expected range but received null\n\x1b[31mTOK\x1b[0mEN=private-assignment\n" +
				"/home/private/project/selection.test.tsx:42\n" +
				strings.Repeat(" PASS later suite 世界\n", 4000) + "Tests 1 failed | 4000 passed\nend\n",
			command: "cat output.txt; exit 7", exit: 7, truncated: true,
			wantDiagnostics: []string{"packages/ui/selection.test.tsx > selects a range", "AssertionError: expected range but received null", "Tests 1 failed | 4000 passed"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := initSourceRepo(t)
			if err := os.WriteFile(filepath.Join(source, "output.txt"), []byte(test.output), 0o600); err != nil {
				t.Fatal(err)
			}
			runGit(t, source, "add", "output.txt")
			runGit(t, source, "commit", "-m", "validation output fixture")
			head := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
			info := model.Info{Path: source}
			req := reviewcommand.Request{HeadSHA: head}
			reserved, registered, finished := false, false, false
			reservationErr := errors.New("reservation unavailable")
			runner := newTestRunner(t, "", func(_ context.Context, observed model.Info, scratch string) (reviewcommand.Process, error) {
				reserved = true
				if observed.Path != info.Path {
					t.Fatalf("reserved another workspace: %q", observed.Path)
				}
				if test.reservationFailure {
					return nil, reservationErr
				}
				if err := os.WriteFile(filepath.Join(scratch, "reserved"), nil, 0o600); err != nil {
					return nil, err
				}
				return validationProcessFixture{
					started: func(identity procgroup.Identity) error {
						if identity.PID <= 0 || identity.GroupID <= 0 || identity.StartedAt.IsZero() {
							t.Fatalf("invalid process identity: %+v", identity)
						}
						registered = true
						if test.registrationFailure {
							return reservationErr
						}
						return os.WriteFile(filepath.Join(scratch, "registered"), nil, 0o600)
					},
					finished: func(result gate.CommandResult, cleanupErr error) error {
						finished = true
						if test.selection == nil && strings.Contains(result.Output, "private") {
							t.Fatal("host completion retained unredacted output")
						}
						if cleanupErr != nil {
							t.Fatalf("cleanup: %v", cleanupErr)
						}
						if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("scratch retained after successful cleanup: %v", err)
						}
						if test.selection != nil && len(result.Output) > 64*1024 {
							t.Fatalf("host completion retained %d bytes for a %d-byte page", len(result.Output), test.selection.Length)
						}
						if result.ExitCode != test.exit {
							t.Fatalf("host completion exit=%d want=%d", result.ExitCode, test.exit)
						}
						return nil
					},
				}, nil
			})
			ctx := t.Context()
			if test.selection != nil {
				ctx = reviewcommand.WithOutputRange(ctx, *test.selection)
			}
			command := `test -f "$TMPDIR/reserved" || exit 91; ` + test.command
			if !test.registrationFailure {
				command = `test -f "$TMPDIR/registered" || exit 92; ` + command
			}
			receipt, err := runner.RunReview(ctx, info, req, command)
			if test.reservationFailure {
				if !errors.Is(err, reservationErr) || !reserved || registered || finished {
					t.Fatalf("reservation failure execution: err=%v reserved=%t registered=%t finished=%t", err, reserved, registered, finished)
				}
				if _, err := os.Stat(filepath.Join(info.Path, "should-not-run")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("command ran without reservation: %v", err)
				}
				return
			}
			if test.registrationFailure {
				if !errors.Is(err, reservationErr) || !reserved || !registered || !finished {
					t.Fatalf("registration failure execution: err=%v reserved=%t registered=%t finished=%t", err, reserved, registered, finished)
				}
				if _, err := os.Stat(filepath.Join(info.Path, "should-not-run")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("command ran without registration: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reserved || !registered || !finished {
				t.Fatalf("incomplete host lifecycle: reserved=%t registered=%t finished=%t", reserved, registered, finished)
			}
			if !utf8.ValidString(receipt.Output) {
				t.Errorf("receipt output is not valid UTF-8")
			}
			encoded, err := json.Marshal(receipt)
			if err != nil {
				t.Fatal(err)
			}
			var decoded gate.CommandResult
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatal(err)
			}
			if len(decoded.Output) > limit {
				t.Errorf("transported output is %d bytes, exceeds %d", len(decoded.Output), limit)
			}
			if decoded.Output != receipt.Output || decoded.ExitCode != test.exit || decoded.Command != command || decoded.HeadSHA != req.HeadSHA || decoded.TreeSHA == "" {
				t.Errorf("transport changed validation output or command identity")
			}
			if decoded.OutputTruncated != test.truncated {
				t.Errorf("truncated = %v, want %v", decoded.OutputTruncated, test.truncated)
			}
			if test.selection != nil {
				if test.exit == 0 {
					prefix := fmt.Sprintf("[source bytes 1048576:1048577 of %d; next_offset=1048577; eof=false]\n", len(test.output))
					if decoded.Output != prefix+"a" {
						t.Fatalf("wrong source page: %q", decoded.Output)
					}
				} else if !strings.Contains(decoded.Output, "source-failure") {
					t.Fatalf("failure lost stderr: %q", decoded.Output)
				}
				return
			}
			if test.truncated && test.wantDiagnostics == nil && !strings.HasPrefix(decoded.Output, "[earlier output truncated]\n") {
				t.Errorf("truncation marker missing")
			}
			if test.wantDiagnostics != nil {
				if !strings.Contains(decoded.Output, "output truncated]") {
					t.Errorf("diagnostic truncation marker missing")
				}
				public := tracker.PublicGateResult(decoded)
				for _, want := range test.wantDiagnostics {
					if !strings.Contains(decoded.Output, want) || !strings.Contains(public.Output, want) {
						t.Errorf("original diagnostic missing from command or public receipt: %q", want)
					}
				}
				if strings.Contains(decoded.Output, "private") || strings.Contains(public.Output, "private") || strings.Contains(public.Output, "\x1b") || !strings.Contains(public.Output, "[redacted]") {
					t.Errorf("public receipt did not redact normalized diagnostic")
				}
				if len(public.Output) > tracker.NativeFinalizationTextLimit || !utf8.ValidString(public.Output) || !public.OutputTruncated || public.ExitCode != decoded.ExitCode || public.HeadSHA != decoded.HeadSHA || public.TreeSHA != decoded.TreeSHA {
					t.Errorf("public receipt lost byte bounds, truncation or command identity")
				}
			}
			if strings.HasSuffix(test.output, "end\n") && !strings.HasSuffix(decoded.Output, "end\n") {
				t.Errorf("useful command tail was discarded")
			}
			if !test.truncated && !strings.Contains(test.output, "\xff") && decoded.Output != test.output {
				t.Errorf("untruncated output changed")
			}
		})
	}
}

func TestRunValidationCommandNativeTrustedSkipsOSCacheSandbox(t *testing.T) {
	if wantHome := os.Getenv("DETENT_NATIVE_TRUSTED_VALIDATION_PROBE"); wantHome != "" {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("bind 127.0.0.1:0 in native-trusted validation: %v", err)
		}
		_ = ln.Close()
		if got := os.Getenv("HOME"); got != wantHome {
			t.Fatalf("HOME = %q, want %q", got, wantHome)
		}
		return
	}

	namespace := t.TempDir()
	hostHome := t.TempDir()
	t.Setenv("HOME", hostHome)
	pinRoot := t.TempDir()
	t.Setenv(toolcache.BuildCacheNamespaceEnvironment, namespace)
	t.Setenv(toolcache.PinScratchRootEnvironment, pinRoot)

	source := initSourceRepo(t)
	runner := newTestRunner(t, "", nil)
	info := model.Info{Path: source}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx := isolation.WithPolicy(t.Context(), isolation.Policy{Tier: isolation.NativeTrusted})
	cmd := fmt.Sprintf("DETENT_NATIVE_TRUSTED_VALIDATION_PROBE=%q GOCOVERDIR=%q %q -test.run=^TestRunValidationCommandNativeTrustedSkipsOSCacheSandbox$", hostHome, t.TempDir(), executable)
	result, err := runner.RunValidation(ctx, info, reviewcommand.Request{}, cmd)
	if err != nil {
		t.Fatalf("RunValidation error: %v\noutput:\n%s", err, result.Output)
	}
	if result.ExitCode != 0 {
		t.Fatalf("exit=%d, want 0\noutput:\n%s", result.ExitCode, result.Output)
	}
}

func TestRunValidationObservesCommandOutputActivity(t *testing.T) {
	source := initSourceRepo(t)
	info := model.Info{Path: source}

	for _, test := range []struct {
		name             string
		command          string
		selection        *reviewcommand.OutputRange
		cancelOnStart    bool
		ownedProcess     bool
		retireErr        error
		wantMin          int64
		wantMax          int64
		wantBeforeClean  int64
		wantBeforeRetire int64
		wantExitObs      int64
		wantContextError bool
	}{
		{name: "stdout triggers observer", command: "printf 'progress\\n'", wantMin: 2, wantMax: 11, wantBeforeClean: 2},
		{name: "stderr triggers observer", command: "printf 'warn\\n' >&2", wantMin: 2, wantMax: 11, wantBeforeClean: 2},
		{name: "paged stdout and stderr trigger observer", command: "printf 'out\\n'; printf 'err\\n' >&2", selection: &reviewcommand.OutputRange{Length: 1024}, wantMin: 2, wantMax: 11, wantBeforeClean: 2},
		{name: "silent command exit triggers observer once before cleanup", command: "true", wantMin: 1, wantMax: 1, wantBeforeClean: 1},
		{name: "owned silent exit triggers exit observer before retirement", command: "true", ownedProcess: true, wantMin: 0, wantMax: 0, wantBeforeRetire: 1, wantExitObs: 1},
		{name: "owned silent exit preserves retirement error", command: "true", ownedProcess: true, retireErr: errors.New("retire failed"), wantMin: 0, wantMax: 0, wantBeforeRetire: 1, wantExitObs: 1},
		{name: "cancelled silent command does not trigger observer", command: "sleep 60", cancelOnStart: true, wantMin: 0, wantMax: 0, wantContextError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var observations atomic.Int64
			var exitObservations atomic.Int64
			var observedBeforeCleanup atomic.Int64
			var observedBeforeRetire atomic.Int64
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = reviewcommand.WithOutputActivityObserver(ctx, func() {
				observations.Add(1)
			})
			if test.ownedProcess {
				ctx = reviewcommand.WithExitActivityObserver(ctx, func() {
					exitObservations.Add(1)
				})
			}
			if test.selection != nil {
				ctx = reviewcommand.WithOutputRange(ctx, *test.selection)
			}
			runner := newTestRunner(t, "", nil)
			origCleanup := runner.CleanupWorkerScratch
			runner.CleanupWorkerScratch = func(cleanupCtx context.Context, workspacePath, scratch string) error {
				observedBeforeCleanup.Store(observations.Load())
				return origCleanup(cleanupCtx, workspacePath, scratch)
			}
			var finishedCleanupErr error
			if test.ownedProcess {
				runner.ReserveProcess = func(context.Context, model.Info, string) (reviewcommand.Process, error) {
					return &recordingValidationProcess{onFinished: func(err error) { finishedCleanupErr = err }}, nil
				}
				runner.RetireProcess = func(retireCtx context.Context, cmd *exec.Cmd, identity procgroup.Identity) error {
					observedBeforeRetire.Store(exitObservations.Load())
					err := procgroup.RetireOwned(retireCtx, cmd, identity)
					if test.retireErr != nil {
						return errors.Join(err, test.retireErr)
					}
					return err
				}
			}
			if test.cancelOnStart {
				runner.ReserveProcess = func(context.Context, model.Info, string) (reviewcommand.Process, error) {
					return &cancelOnStartProcess{cancel: cancel}, nil
				}
			}
			result, err := runner.RunValidation(ctx, info, reviewcommand.Request{}, test.command)
			if test.wantContextError {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("RunValidation() error = %v, want context.Canceled", err)
				}
			} else if test.retireErr != nil {
				if !errors.Is(err, test.retireErr) {
					t.Fatalf("RunValidation() error = %v, want %v", err, test.retireErr)
				}
				if !errors.Is(finishedCleanupErr, test.retireErr) {
					t.Fatalf("process.Finished cleanup error = %v, want %v", finishedCleanupErr, test.retireErr)
				}
			} else {
				if err != nil {
					t.Fatalf("RunValidation() error = %v", err)
				}
				if result.ExitCode != 0 {
					t.Fatalf("exit = %d, want 0", result.ExitCode)
				}
			}
			got := observations.Load()
			if got < test.wantMin || got > test.wantMax {
				t.Fatalf("output activity observations = %d, want [%d,%d]", got, test.wantMin, test.wantMax)
			}
			if beforeClean := observedBeforeCleanup.Load(); beforeClean < test.wantBeforeClean {
				t.Fatalf("observations before scratch cleanup = %d, want >= %d", beforeClean, test.wantBeforeClean)
			}
			if gotExit := exitObservations.Load(); gotExit != test.wantExitObs {
				t.Fatalf("exit activity observations = %d, want %d", gotExit, test.wantExitObs)
			}
			if beforeRetire := observedBeforeRetire.Load(); beforeRetire < test.wantBeforeRetire {
				t.Fatalf("exit observations before retirement = %d, want >= %d", beforeRetire, test.wantBeforeRetire)
			}
		})
	}
}

type recordingValidationProcess struct {
	onFinished func(error)
}

func (p *recordingValidationProcess) Started(context.Context, procgroup.Identity) error {
	return nil
}

func (p *recordingValidationProcess) Finished(_ context.Context, _ gate.CommandResult, cleanupErr error) error {
	if p.onFinished != nil {
		p.onFinished(cleanupErr)
	}
	return nil
}

type cancelOnStartProcess struct {
	cancel context.CancelFunc
}

func (p *cancelOnStartProcess) Started(context.Context, procgroup.Identity) error {
	p.cancel()
	return nil
}

func (p *cancelOnStartProcess) Finished(context.Context, gate.CommandResult, error) error {
	return nil
}
