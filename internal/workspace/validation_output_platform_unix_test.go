//go:build !windows

package workspace

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/gotestreceipt"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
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
			scriptDir := filepath.Join("..", "..", "scripts")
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

func writeLandingComparisonFixture(t *testing.T, path string, body []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, mode); err != nil {
		t.Fatal(err)
	}
}

func TestPrivateReworkValidationResolvesPinnedTarget(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			source := gitfixture.SourceRepo(t)
			base := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
			runGit(t, source, "commit", "--allow-empty", "-m", "candidate")
			head := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
			runGit(t, source, "update-ref", "refs/remotes/origin/integration", head)
			if legacy {
				runGit(t, source, "update-ref", worktreeReworkDefaultRef, base)
				runGit(t, source, "update-ref", worktreeReworkBranchRef("integration"), base)
			} else if err := recordWorktreeReworkBase(t.Context(), source, "", "integration", base); err != nil {
				t.Fatal(err)
			} else {
				runGit(t, source, "update-ref", worktreeReworkBranchRef("other"), base)
			}
			issue := Issue{NativeRework: true, BaseRef: base, PullRequestHeadSHA: head}
			checkout, err := preparePrivateValidationSource(t.Context(), source, t.TempDir(), issue)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Fields(runGit(t, checkout, "rev-parse", "--verify", "HEAD^{commit}")); len(got) != 1 || got[0] != head {
				t.Fatalf("validation head = %q, want %s", got, head)
			}
			if got := strings.TrimSpace(runGit(t, checkout, "rev-parse", "--verify", "origin/integration^{commit}")); got != base {
				t.Fatalf("validation target = %s, want pinned base %s", got, base)
			}
		})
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
		selection           *ReviewOutputRange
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
		{name: "bounded source capture before host completion", output: strings.Repeat("a", 2*1024*1024), command: "cat output.txt", selection: &ReviewOutputRange{Offset: 1024 * 1024, Length: 1}, truncated: true},
		{name: "paged failure retains diagnostics", output: strings.Repeat("a", 2*1024*1024), command: "cat output.txt; echo source-failure >&2; exit 7", exit: 7, selection: &ReviewOutputRange{Offset: 1024 * 1024, Length: 1}, truncated: true},
		{name: "paged diagnostics are bounded", output: strings.Repeat("a", 2*1024*1024), command: "echo source-failure >&2; cat output.txt >&2; exit 7", exit: 7, selection: &ReviewOutputRange{Offset: 1024 * 1024, Length: 1}, truncated: true},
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
			backend, err := NewLocalGit(LocalGitOptions{Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true})
			if err != nil {
				t.Fatal(err)
			}
			issue := Issue{Identifier: "review-output"}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			head, err := backend.Head(t.Context(), info, issue)
			if err != nil {
				t.Fatal(err)
			}
			issue.PullRequestHeadSHA = strings.TrimSpace(head)
			reserved, registered, finished := false, false, false
			reservationErr := errors.New("reservation unavailable")
			ctx := WithValidationProcessOwner(t.Context(), func(_ context.Context, observed Info, _ Issue, scratch string) (ValidationProcess, error) {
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
			if test.selection != nil {
				ctx = WithReviewOutputRange(ctx, *test.selection)
			}
			command := `test -f "$TMPDIR/reserved" || exit 91; ` + test.command
			if !test.registrationFailure {
				command = `test -f "$TMPDIR/registered" || exit 92; ` + command
			}
			receipt, err := backend.RunReviewCommand(ctx, info, issue, command)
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
			if decoded.Output != receipt.Output || decoded.ExitCode != test.exit || decoded.Command != command || decoded.HeadSHA != issue.PullRequestHeadSHA || decoded.TreeSHA == "" {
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

func TestIndependentValidationProbeBeforeReceipt(t *testing.T) {
	root := t.TempDir()
	script := filepath.Join(root, "sh")
	marker := filepath.Join(root, "started")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> '"+marker+"'\nexec /bin/sh \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	backend, err := NewLocalGit(LocalGitOptions{Root: t.TempDir(), SourceRoot: initSourceRepo(t), AutoBranch: true, Hooks: Hooks{Shell: script}})
	if err != nil {
		t.Fatal(err)
	}
	issue := Issue{ID: "wi_example", Identifier: "prj_example#1", AttemptWorkspace: AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"}}
	info, err := backend.Create(t.Context(), issue)
	if err != nil {
		t.Fatal(err)
	}
	issue.PullRequestHeadSHA = strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD"))
	backend.ReviewCommandEvidence(t.Context(), info, issue, "go version")
	denied := errors.New("session write unavailable")
	process := validationProcessFixture{started: func(procgroup.Identity) error { return denied }, finished: func(gate.CommandResult, error) error { return nil }}
	ctx := WithValidationProcessOwner(WithAttemptWorkspace(t.Context(), issue.AttemptWorkspace), func(context.Context, Info, Issue, string) (ValidationProcess, error) { return process, nil })
	_, err = backend.RunReviewCommand(ctx, info, issue, "go version")
	if !errors.Is(err, denied) {
		t.Fatalf("did not reach denied registration: %v", err)
	}
	if trace, err := os.ReadFile(marker); err == nil {
		t.Errorf("configured validation shell already executed before receipt denial: %s", trace)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestValidationUsesFreshManagedGoCache(t *testing.T) {
	for _, inherited := range []bool{false, true} {
		t.Run(fmt.Sprint("inherited=", inherited), func(t *testing.T) {
			namespace := filepath.Join(t.TempDir(), "projects")
			workerCache := filepath.Join(namespace, "current")
			managed, err := toolcache.NewManaged(t.Context(), workerCache, filepath.Join(t.TempDir(), "owner"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(workerCache, "worker-entry"), []byte("worker cache"), 0o600); err != nil {
				t.Fatal(err)
			}
			sibling := filepath.Join(namespace, "sibling")
			if err := os.Mkdir(sibling, 0o700); err != nil {
				t.Fatal(err)
			}
			siblingArchive := filepath.Join(sibling, "archive")
			if err := os.WriteFile(siblingArchive, []byte("sibling cache"), 0o600); err != nil {
				t.Fatal(err)
			}
			hostFiles := t.TempDir()
			identity := filepath.Join(hostFiles, "identity.json")
			hostModules := filepath.Join(hostFiles, "modules")
			if err := os.Mkdir(hostModules, 0o700); err != nil {
				t.Fatal(err)
			}
			hostModule := filepath.Join(hostModules, "host-only")
			for _, path := range []string{identity, hostModule} {
				if err := os.WriteFile(path, []byte("host-only fixture"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("GOMODCACHE", hostModules)
			t.Setenv("GOTOOLCHAIN", "local")
			t.Setenv("GOENV", "off")
			t.Setenv("GOWORK", "off")
			t.Setenv("GOSUMDB", "off")
			t.Setenv("ANTHROPIC_API_KEY", "disposable-validation-fixture")
			hostRuntime := ""
			if runtime.GOOS == "linux" {
				hostRuntime = filepath.Join(t.TempDir(), "service-state")
				if err := os.WriteFile(hostRuntime, []byte("host service state"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("HOME", t.TempDir())
			t.Setenv(toolcache.BuildCacheNamespaceEnvironment, namespace)
			pinRoot, err := PrepareExecutionScratchRoot()
			if err != nil {
				t.Fatal(err)
			}
			ownScratch := filepath.Join(pinRoot, "own")
			peerScratch := filepath.Join(pinRoot, "peer")
			for _, dir := range []string{ownScratch, peerScratch} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			peerPin := filepath.Join(peerScratch, "pin")
			if err := os.WriteFile(peerPin, []byte("live sibling pin"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(toolcache.PinScratchRootEnvironment, pinRoot)
			source := initSourceRepo(t)
			writeValidationModuleProxy(t, source)
			if err := os.WriteFile(filepath.Join(source, ".gitignore"), []byte(".git-validation.sock\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GOPROXY", "file://"+filepath.Join(source, "proxy"))
			runCommand(t, source, "go", "mod", "download", "-modcacherw", "example.test/dependency")
			runGit(t, source, "add", ".gitignore", "go.mod", "go.sum", "proxy")
			runGit(t, source, "commit", "-m", "add module fixture")
			t.Setenv("TMPDIR", ownScratch)
			ctx := managed.WithContext(t.Context())
			if inherited {
				for name, value := range toolcache.ManagedEnvironment(ctx) {
					t.Setenv(name, value)
				}
				t.Setenv(toolcache.PinScratchEnvironment, ownScratch)
				if err := os.Symlink(string(filepath.Separator), filepath.Join(workerCache, "modules")); err != nil {
					t.Fatal(err)
				}
				ctx = t.Context()
			}
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx = gotestreceipt.WithContext(ctx, gotestreceipt.Config{Store: &memoryGoTestReceipts{}, Wrapper: executable})
			backend, err := NewLocalGit(LocalGitOptions{Root: t.TempDir(), SourceRoot: source, AutoBranch: true})
			if err != nil {
				t.Fatal(err)
			}
			for index, project := range []string{"first", "second"} {
				issue := Issue{ID: project, Identifier: project + "-1"}
				info, err := backend.Create(ctx, issue)
				if err != nil {
					t.Fatal(err)
				}
				issue.PullRequestHeadSHA = strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD"))
				hostDevice := ""
				if runtime.GOOS == "darwin" {
					hostDevice = strings.TrimSpace(runCommand(t, info.Path, "/usr/bin/stat", "-f", "%d", "."))
				}
				if runtime.GOOS == "linux" {
					t.Chdir(info.Path)
					listener, err := net.Listen("unix", ".git-validation.sock")
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = listener.Close() })
					if _, err := os.Stat(filepath.Join(info.Path, ".git-validation.sock")); err != nil {
						t.Fatal(err)
					}
				}
				var script strings.Builder
				helperDeadline := ""
				if deadline, ok := t.Deadline(); ok {
					helperDeadline = deadline.Add(-time.Until(deadline) / 5).Format(time.RFC3339Nano)
				}
				for _, fixture := range []struct{ name, value string }{
					{"EXAMPLE_PROJECT", project},
					{"EXAMPLE_HOST_RUNTIME", hostRuntime},
					{"EXAMPLE_HOST_DEVICE", hostDevice},
					{"EXAMPLE_SIBLING_CACHE_ARCHIVE", siblingArchive},
					{"EXAMPLE_SIBLING_PIN", peerPin},
					{"EXAMPLE_RUNNER_IDENTITY", identity},
					{"EXAMPLE_HOST_MODULE", hostModule},
					{"EXAMPLE_VALIDATION_PLATFORM", runtime.GOOS},
					{"EXAMPLE_VALIDATION_BINARY", executable},
					{"EXAMPLE_VALIDATION_DEADLINE", helperDeadline},
					{"EXAMPLE_CACHE_PARENT", filepath.Dir(namespace)},
					{"EXAMPLE_PIN_PARENT", filepath.Dir(pinRoot)},
					{"EXAMPLE_EXECUTION_ROOT", pinRoot},
					{"EXAMPLE_WORKER_TMP", ownScratch},
				} {
					fmt.Fprintf(&script, "%s=%s\n", fixture.name, shellQuote(fixture.value))
				}
				script.WriteString(`
test "${ANTHROPIC_API_KEY+x}" != x || exit 87
test -z "${DETENT_GO_TEST_RECEIPTS:-}" || exit 86
test -z "${EXAMPLE_HOST_RUNTIME:-}" || test ! -e "$EXAMPLE_HOST_RUNTIME" || exit 72
test ! -S .git-validation.sock || exit 71
for protected in "$EXAMPLE_SIBLING_CACHE_ARCHIVE" "$EXAMPLE_SIBLING_PIN" "$EXAMPLE_RUNNER_IDENTITY" "$EXAMPLE_HOST_MODULE"; do
	if /bin/sh -c 'cat "$1"' check "$protected" 2>/dev/null; then
		exit 73
	fi
	if [ -e "$protected" ] && (printf replacement > "$protected") 2>/dev/null; then
		exit 74
	fi
done
if [ "$EXAMPLE_VALIDATION_PLATFORM" = darwin ]; then
	checkout_device=$(/usr/bin/stat -f %d "$PWD") || exit 88
	temp_device=$(/usr/bin/stat -f %d "$TMPDIR") || exit 88
	if [ "$checkout_device" != "$temp_device" ] || [ "$temp_device" = "$EXAMPLE_HOST_DEVICE" ]; then
		echo 'validation checkout and temporary files must share a private filesystem'
		exit 88
	fi
	for parent in "$EXAMPLE_CACHE_PARENT" "$EXAMPLE_PIN_PARENT"; do
		if mv "$parent" "$parent-moved" 2>/dev/null; then
			mv "$parent-moved" "$parent"
			exit 75
		fi
	done
fi
git rev-parse --verify HEAD >/dev/null || exit 77
export GOPROXY="file://$PWD/proxy"
go build -p=2 -mod=mod example.test/dependency || exit 78
if [ "$EXAMPLE_PROJECT" = second ]; then
	exported=$(go list -p=2 -mod=mod -export -f '{{.Export}}' example.test/dependency) || exit 89
	case "$exported" in "$DETENT_GO_PIN_SCRATCH"/go-build-pins/*) ;; *) exit 90 ;; esac
	printf 'packagefile example.test/dependency=%s\n' "$exported" > "$TMPDIR/export.importcfg"
	printf 'package consumer\nimport _ "example.test/dependency"\n' > "$TMPDIR/consumer.go"
	go tool compile -importcfg "$TMPDIR/export.importcfg" -o "$TMPDIR/consumer.o" "$TMPDIR/consumer.go" || exit 92
	nested="$TMPDIR/interrupted-build"
	mkdir -p "$nested/lib" || exit 94
	printf 'module example.test/interrupted\n\ngo 1.26\n' > "$nested/go.mod"
	printf 'package lib\nconst Value = 7\n' > "$nested/lib/lib.go"
	printf 'package interrupted\nimport "example.test/interrupted/lib"\nconst Value = lib.Value\n' > "$nested/build.go"
	cat > "$TMPDIR/interrupt-compiler" <<'INTERRUPT_COMPILER'
#!/bin/sh
case "$TOOLEXEC_IMPORTPATH:$1" in
	example.test/interrupted:*/compile)
		set -- "$DETENT_GO_PIN_SCRATCH"/go-build-pins/"$EXAMPLE_BUILD_GROUP-$EXAMPLE_BUILD_GROUP"-*
		test "$#" -eq 1 && test -d "$1" || exit 95
		find "$1" -type f -name '*-d' -size +0c | grep -q . || exit 95
		printf '%s\n' "$1" > "$TMPDIR/abandoned-pin" || exit 95
		kill -KILL "-$EXAMPLE_BUILD_GROUP"
		exit 94 ;;
esac
exec "$@"
INTERRUPT_COMPILER
	chmod +x "$TMPDIR/interrupt-compiler" || exit 94
	mkdir "$TMPDIR/helper-coverage" || exit 94
	GOCOVERDIR="$TMPDIR/helper-coverage" EXAMPLE_VALIDATION_PIN_FIXTURE="$nested" EXAMPLE_VALIDATION_DEADLINE="$EXAMPLE_VALIDATION_DEADLINE" \
		"$EXAMPLE_VALIDATION_BINARY" -test.run='^TestValidationNestedBuildPinsHelper$' || exit 94
	test "$(head -c 8 "$exported")" = '!<arch>' || exit 96
fi
dependency="$GOMODCACHE/example.test/dependency@v1.0.0/dependency.go"
test "$(cat "$dependency")" = "package dependency" || exit 79
if [ "$EXAMPLE_PROJECT" = first ]; then
	chmod u+w "$dependency" && printf 'invalid source\n' > "$dependency" || exit 80
fi
touch .validation-write && rm .validation-write || exit 76
test -n "$GOCACHEPROG" && test ! -e "$GOCACHE/worker-entry" && test ! -e "$GOCACHE/validation-entry" && touch "$GOCACHE/validation-entry" || exit 81
case "$GOMODCACHE" in "$TMPDIR"/*) ;; *) exit 82 ;; esac
case "$GOCACHE" in "$TMPDIR"/*) ;; *) exit 83 ;; esac
case "$TMPDIR" in "$EXAMPLE_WORKER_TMP"/*) exit 84 ;; "$EXAMPLE_EXECUTION_ROOT"/*) ;; *) exit 85 ;; esac
if [ "$EXAMPLE_VALIDATION_PLATFORM" = linux ] && [ "$EXAMPLE_PROJECT" = second ]; then
	echo 'interrupting validation after export consumption'
	kill -TERM "$$"
	exit 93
fi
`)
				result, err := backend.RunReviewCommand(ctx, info, issue, script.String())
				wantExit := 0
				if runtime.GOOS == "linux" && project == "second" {
					wantExit = 128 + int(syscall.SIGTERM)
					if !strings.Contains(result.Output, "interrupting validation after export consumption") {
						t.Fatalf("validation was interrupted before consuming the export: %s, %v", result.Output, err)
					}
				}
				if err != nil || result.ExitCode != wantExit {
					t.Fatalf("validation project %d failed: %s, exit %d, %v", index, result.Output, result.ExitCode, err)
				}
				scratchEntries, err := os.ReadDir(validationScratchRoot(pinRoot, bestEffortCanonicalPath(info.Path)))
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
				if len(scratchEntries) != 0 {
					t.Fatalf("validation left %d scratch directories", len(scratchEntries))
				}
			}
			for _, fixture := range []string{identity, hostModule} {
				if data, err := os.ReadFile(fixture); err != nil || string(data) != "host-only fixture" {
					t.Fatalf("validation modified a host-only fixture: %v", err)
				}
			}
			if _, err := os.Stat(filepath.Join(workerCache, "validation-entry")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("validation wrote into worker cache: %v", err)
			}
			if data, err := os.ReadFile(siblingArchive); err != nil || string(data) != "sibling cache" {
				t.Fatalf("validation modified sibling archive: %q, %v", data, err)
			}
			if data, err := os.ReadFile(peerPin); err != nil || string(data) != "live sibling pin" {
				t.Fatalf("validation modified live sibling pin: %q, %v", data, err)
			}
		})
	}
}

func TestValidationNestedBuildPinsHelper(t *testing.T) {
	nested := os.Getenv("EXAMPLE_VALIDATION_PIN_FIXTURE")
	if nested == "" {
		return
	}
	ctx := t.Context()
	if value := os.Getenv("EXAMPLE_VALIDATION_DEADLINE"); value != "" {
		deadline, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			t.Fatal(err)
		}
		bounded, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		ctx = bounded
	}
	scratch := os.Getenv(toolcache.PinScratchEnvironment)
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c",
		`export EXAMPLE_BUILD_GROUP=$$; exec go -C "$1" build -p=1 -toolexec "$2" .`,
		"build", nested, filepath.Join(scratch, "interrupt-compiler"))
	procgroup.Configure(ctx, cmd)
	procgroup.SetTempDir(cmd, scratch)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("nested build should be interrupted: %s, %v", output, err)
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	if !ok || status.Signal() != syscall.SIGKILL {
		t.Fatalf("nested build should be killed after publishing private pins: %s, %v", output, err)
	}
	path, err := os.ReadFile(filepath.Join(scratch, "abandoned-pin"))
	if err != nil {
		t.Fatal(err)
	}
	pins := strings.TrimSpace(string(path))
	if filepath.Dir(pins) != filepath.Join(scratch, "go-build-pins") {
		t.Fatalf("unexpected nested build pin path %q", pins)
	}
	testenv.WaitUntil(t, ctx, func() error {
		_, statErr := os.Stat(pins)
		if errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
		if statErr != nil {
			return statErr
		}
		return errors.New("validation maintenance retained interrupted build pins")
	})
}

func writeValidationModuleProxy(t *testing.T, checkout string) {
	t.Helper()
	proxy := filepath.Join(checkout, "proxy", "example.test", "dependency", "@v")
	if err := os.MkdirAll(proxy, 0o700); err != nil {
		t.Fatal(err)
	}
	const mod = "module example.test/dependency\n\ngo 1.20\n"
	for path, body := range map[string]string{
		filepath.Join(checkout, "go.mod"):   "module example.test/project\n\ngo 1.20\n\nrequire example.test/dependency v1.0.0\n",
		filepath.Join(proxy, "v1.0.0.mod"):  mod,
		filepath.Join(proxy, "v1.0.0.info"): `{"Version":"v1.0.0","Time":"2024-01-01T00:00:00Z"}`,
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	file, err := os.Create(filepath.Join(proxy, "v1.0.0.zip"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	archive := zip.NewWriter(file)
	for name, body := range map[string]string{"go.mod": mod, "dependency.go": "package dependency\n"} {
		entry, err := archive.Create("example.test/dependency@v1.0.0/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(archive.Close(), file.Close()); err != nil {
		t.Fatal(err)
	}
}

func TestNativeHookLaunch(t *testing.T) {
	for _, denied := range []bool{true, false} {
		t.Run(fmt.Sprint("denied=", denied), func(t *testing.T) {
			issue := Issue{ID: "wi_example", Identifier: "prj_example#1", AttemptWorkspace: AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"}}
			backend, err := NewFilesystem(FilesystemOptions{Root: t.TempDir(), Hooks: Hooks{BeforeRun: "touch hook-effect"}})
			if err != nil {
				t.Fatal(err)
			}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(info.Path, "hook-effect")
			registered := false
			deny := errors.New("hook registration refused")
			ctx := WithValidationProcessOwner(WithAttemptWorkspace(t.Context(), issue.AttemptWorkspace), func(context.Context, Info, Issue, string) (ValidationProcess, error) {
				return validationProcessFixture{started: func(id procgroup.Identity) error {
					if id.PID <= 0 || id.GroupID <= 0 || id.StartedAt.IsZero() {
						return errors.New("missing hook identity")
					}
					if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
						return errors.New("hook ran before receipt")
					}
					registered = true
					if denied {
						return deny
					}
					return nil
				}, finished: func(gate.CommandResult, error) error { return nil }}, nil
			})
			err = backend.BeforeRun(ctx, info, issue)
			_, statErr := os.Stat(marker)
			if !registered || denied && (!errors.Is(err, deny) || !errors.Is(statErr, os.ErrNotExist)) || !denied && (err != nil || statErr != nil) {
				t.Fatalf("registered=%t error=%v effect=%v", registered, err, statErr)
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
	pinRoot, err := PrepareExecutionScratchRoot()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(toolcache.BuildCacheNamespaceEnvironment, namespace)
	t.Setenv(toolcache.PinScratchRootEnvironment, pinRoot)

	source := initSourceRepo(t)
	backend, err := NewLocalGit(LocalGitOptions{Root: t.TempDir(), SourceRoot: source, AutoBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	issue := Issue{ID: "native-trusted-1", Identifier: "owner/repo#1"}
	info, err := backend.Create(t.Context(), issue)
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx := isolation.WithPolicy(t.Context(), isolation.Policy{Tier: isolation.NativeTrusted})
	cmd := fmt.Sprintf("DETENT_NATIVE_TRUSTED_VALIDATION_PROBE=%q GOCOVERDIR=%q %q -test.run=^TestRunValidationCommandNativeTrustedSkipsOSCacheSandbox$", hostHome, t.TempDir(), executable)
	result, err := backend.runValidationCommand(ctx, info, issue, cmd)
	if err != nil {
		t.Fatalf("runValidationCommand error: %v\noutput:\n%s", err, result.Output)
	}
	if result.ExitCode != 0 {
		t.Fatalf("exit=%d, want 0\noutput:\n%s", result.ExitCode, result.Output)
	}
}
