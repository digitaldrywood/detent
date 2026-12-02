//go:build !windows

package landing_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func TestLocalGitRebasedNativeLanding(t *testing.T) {

	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, mode := range []string{gate.LandingPerChange, gate.LandingRollingBarrier} {
		t.Run(mode, func(t *testing.T) {
			f := newLandingFixture(t)
			for name, content := range map[string]string{"go.mod": "module native-landing.test\n\ngo 1.26\n", "calc.go": "package calc\nfunc Value() int { return 1 }\n"} {
				if err := os.WriteFile(filepath.Join(f.info.Path, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			gitfixture.Git(t, f.info.Path, "add", "go.mod", "calc.go")
			gitfixture.Git(t, f.info.Path, "commit", "-m", "add calculator")
			first := strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD"))
			if err := os.WriteFile(filepath.Join(f.info.Path, "calc.go"), []byte("package calc\nfunc Value() int { return 2 }\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(f.info.Path, "calc_test.go"), []byte("package calc\nimport \"testing\"\nfunc TestValue(t *testing.T) { if Value()!=2 { t.Fatal(Value()) } }\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			gitfixture.Git(t, f.info.Path, "add", "calc.go", "calc_test.go")
			gitfixture.Git(t, f.info.Path, "commit", "-m", "change calculator")
			head := strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD"))
			gitfixture.Git(t, f.source, "cherry-pick", first)
			if err := os.WriteFile(filepath.Join(f.source, "extra.go"), []byte("package calc\nfunc Extra() int { return 3 }\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			gitfixture.Git(t, f.source, "add", "extra.go")
			gitfixture.Git(t, f.source, "commit", "-m", "add extra helper on base")
			gitfixture.Git(t, f.source, "push", "origin", "main")
			lint := t.TempDir()
			lintLog := filepath.Join(lint, "arguments")
			if err := os.WriteFile(filepath.Join(lint, "golangci-lint"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" > '"+lintLog+"'\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", lint+string(os.PathListSeparator)+os.Getenv("PATH"))
			tree := strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD^{tree}"))
			baseBefore := f.remoteMain(t)
			options := workspace.LandOptions{LandingMode: mode, Native: true, HeadSHA: head, Method: "squash", TargetBranch: "main", Message: "rebased", ValidationCommand: "exit 73", Validation: &gate.CommandResult{Command: "exit 73", HeadSHA: head, TreeSHA: tree, DurationNS: int64(time.Second)}, Repository: workspace.RepositoryURL(t.Context(), f.info.Path), SecurityAuditRequired: true}
			options.SecurityAudit = func(_ context.Context, diff workspace.FileDiffs) (*tracker.SecurityAuditReview, error) {
				if diff.HeadSHA == head || diff.BaseSHA != baseBefore || diff.Truncated {
					t.Errorf("rebase reused published source identity: %+v", diff)
				}
				now := time.Now()
				return &tracker.SecurityAuditReview{Landing: true, Verdict: "pass", Run: securityaudit.Run{ID: 1, InvocationID: "rebase-audit", ProjectID: "project", Repository: options.Repository, BaseSHA: diff.BaseSHA, HeadSHA: diff.HeadSHA, ReviewerVersion: securityaudit.ReviewerVersion, ReviewerDigest: securityaudit.ReviewerDigest(), ExitStatus: securityaudit.ExitStatusSuccess, OutputDigest: securityaudit.OutputDigest("pass"), OutputBytes: 4, Verdict: "pass", Summary: "No findings", WorkerPID: 1, WorkerPGID: 1, WorkerStartedAt: now, StartedAt: now, CompletedAt: now}}, nil
			}
			result, err := f.backend.LandChange(t.Context(), f.info, f.issue, options)
			if err == nil && (result.SecurityAudit == nil || result.SecurityAudit.Run.BaseSHA != result.BaseBefore || result.SecurityAudit.Run.HeadSHA != result.MergeSHA) {
				t.Fatalf("rebased landing has no exact audit: %+v", result)
			}
			if len(result.Pipeline) < 1 {
				t.Fatalf("missing rebase timing: %+v", result)
			}
			found := false
			for _, timing := range result.Pipeline {
				if timing.Stage == "rebase" {
					found = true
					if timing.StartedAt.IsZero() || timing.FinishedAt.Before(timing.StartedAt) || timing.Outcome != "clean" {
						t.Fatalf("rebase=%+v", timing)
					}
				}
			}
			if !found {
				t.Fatalf("missing rebase=%+v", result.Pipeline)
			}
			if err != nil || !result.Rebased || result.Path != "rebase_short_validation" || !reflect.DeepEqual(result.Packages, []string{"."}) || result.Gate.HeadSHA != result.MergeSHA || !strings.Contains(result.Gate.Command, "go test -p ${TEST_PROCS:-4} -short -timeout=10m '.'") || !strings.Contains(result.Gate.Output, "native-landing.test") || f.remoteMain(t) != result.MergeSHA {
				t.Fatalf("rebase outcome = %#v, %v", result, err)
			}
			data, err := os.ReadFile(lintLog)
			if err != nil || !strings.Contains(string(data), "--new-from-rev="+result.BaseBefore+" --whole-files .") {
				t.Fatalf("lint scope = %q, %v", data, err)
			}
		})
	}
}

func TestLocalGitTrivialRebaseSkipsGateRerun(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	f := newLandingFixture(t)
	for name, content := range map[string]string{"go.mod": "module native-landing.test\n\ngo 1.26\n", "calc.go": "package calc\nfunc Value() int { return 1 }\n"} {
		if err := os.WriteFile(filepath.Join(f.info.Path, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitfixture.Git(t, f.info.Path, "add", "go.mod", "calc.go")
	gitfixture.Git(t, f.info.Path, "commit", "-m", "add calculator")
	first := strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(f.info.Path, "calc.go"), []byte("package calc\nfunc Value() int { return 2 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitfixture.Git(t, f.info.Path, "add", "calc.go")
	gitfixture.Git(t, f.info.Path, "commit", "-m", "change calculator")
	head := strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD"))
	gitfixture.Git(t, f.source, "cherry-pick", first)
	gitfixture.Git(t, f.source, "push", "origin", "main")
	tree := strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD^{tree}"))
	options := workspace.LandOptions{
		LandingMode:       gate.LandingPerChange,
		Native:            true,
		HeadSHA:           head,
		Method:            "squash",
		TargetBranch:      "main",
		Message:           "rebased unchanged tree",
		ValidationCommand: "exit 73",
		Validation:        &gate.CommandResult{Command: "exit 73", HeadSHA: head, TreeSHA: tree, DurationNS: int64(time.Second)},
		Repository:        workspace.RepositoryURL(t.Context(), f.info.Path),
	}
	result, err := f.backend.LandChange(t.Context(), f.info, f.issue, options)
	if err != nil || !result.Rebased || result.Path != "rebase_push" || result.Gate.Command != "" || f.remoteMain(t) != result.MergeSHA {
		t.Fatalf("trivial rebase outcome = %#v, %v", result, err)
	}
}

func TestLocalGitRebaseDoesNotSkipValidationWhenMergeDropsRestoration(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	f := newLandingFixture(t)
	for name, content := range map[string]string{
		"go.mod":       "module native-landing.test\n\ngo 1.26\n",
		"auth.go":      "package auth\nfunc Authorized() bool { return true }\n",
		"auth_test.go": "package auth\nimport \"testing\"\nfunc TestAuthorized(t *testing.T) { if !Authorized() { t.Fatal(\"bypassed\") } }\n",
	} {
		if err := os.WriteFile(filepath.Join(f.source, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitfixture.Git(t, f.source, "add", "go.mod", "auth.go", "auth_test.go")
	gitfixture.Git(t, f.source, "commit", "-m", "add auth check")
	gitfixture.Git(t, f.source, "push", "origin", "main")
	base := f.remoteMain(t)

	gitfixture.Git(t, f.info.Path, "fetch", "origin", "main")
	gitfixture.Git(t, f.info.Path, "reset", "--hard", base)
	gitfixture.Git(t, f.info.Path, "checkout", "-b", "side", base)
	if err := os.WriteFile(filepath.Join(f.info.Path, "note.txt"), []byte("side\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitfixture.Git(t, f.info.Path, "add", "note.txt")
	gitfixture.Git(t, f.info.Path, "commit", "-m", "side commit")
	side := strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD"))

	gitfixture.Git(t, f.info.Path, "checkout", "-B", f.info.Branch, base)
	if err := os.WriteFile(filepath.Join(f.info.Path, "auth.go"), []byte("package auth\nfunc Authorized() bool { return false }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitfixture.Git(t, f.info.Path, "add", "auth.go")
	gitfixture.Git(t, f.info.Path, "commit", "-m", "drop auth check")
	gitfixture.Git(t, f.info.Path, "merge", "--no-commit", "--no-ff", side)
	if err := os.WriteFile(filepath.Join(f.info.Path, "auth.go"), []byte("package auth\nfunc Authorized() bool { return true }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitfixture.Git(t, f.info.Path, "add", "auth.go")
	gitfixture.Git(t, f.info.Path, "commit", "-m", "restore auth check in merge")
	head := strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD"))
	tree := strings.TrimSpace(gitfixture.Git(t, f.info.Path, "rev-parse", "HEAD^{tree}"))

	options := workspace.LandOptions{
		LandingMode:       gate.LandingPerChange,
		Native:            true,
		HeadSHA:           head,
		Method:            "rebase",
		TargetBranch:      "main",
		Message:           "rebased merge commit",
		ValidationCommand: "exit 73",
		Validation:        &gate.CommandResult{Command: "exit 73", HeadSHA: head, TreeSHA: tree, DurationNS: int64(time.Second)},
		Repository:        workspace.RepositoryURL(t.Context(), f.info.Path),
	}
	result, err := f.backend.LandChange(t.Context(), f.info, f.issue, options)
	var valErr *workspace.ValidationError
	if !errors.As(err, &valErr) || valErr.Stage != workspace.ValidationStageLanding {
		t.Fatalf("expected landing workspace.ValidationError when merge restoration was dropped, got result=%#v err=%v", result, err)
	}
	if !result.Rebased || result.Path != "rebase_short_validation" {
		t.Fatalf("expected rebase_short_validation path, got rebased=%t path=%q", result.Rebased, result.Path)
	}
	if result.Gate.ExitCode == 0 || !strings.Contains(result.Gate.Output, "bypassed") {
		t.Fatalf("expected landing gate to fail on dropped auth check, got exit=%d output=%q", result.Gate.ExitCode, result.Gate.Output)
	}
	if f.remoteMain(t) != base {
		t.Fatalf("remote main advanced to %s despite failed validation", f.remoteMain(t))
	}
}
