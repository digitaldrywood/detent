package rework

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
)

func TestVerifyCommitRedundantStillRejectsEarlierDroppedNonConflictedChanges(t *testing.T) {
	t.Parallel()
	source := gitfixture.SourceRepo(t)
	writeFile := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(source, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runGit := func(args ...string) string {
		t.Helper()
		out, err := gitexec.Run(t.Context(), source, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}

	writeFile("conflict.txt", "base\n")
	writeFile("helper_test.go", "package app\n// base\n")
	runGit("add", "conflict.txt", "helper_test.go")
	runGit("commit", "-m", "base")
	base := strings.TrimSpace(runGit("rev-parse", "HEAD"))

	runGit("checkout", "-b", "feature")
	writeFile("conflict.txt", "feature\n")
	writeFile("helper_test.go", "package app\n// feature\n")
	runGit("add", "conflict.txt", "helper_test.go")
	runGit("commit", "-m", "first commit with conflict and helper")
	first := strings.TrimSpace(runGit("rev-parse", "HEAD"))
	writeFile("second.txt", "second\n")
	runGit("add", "second.txt")
	runGit("commit", "-m", "second commit")

	runGit("checkout", base)
	writeFile("conflict.txt", "upstream\n")
	runGit("add", "conflict.txt")
	runGit("commit", "-m", "upstream conflict")
	upstream := strings.TrimSpace(runGit("rev-parse", "HEAD"))

	if err := verifyCommitRedundant(t.Context(), source, upstream, first); !errors.Is(err, model.ErrMergeResolutionInvalid) {
		t.Fatalf("verifyCommitRedundant() = %v, want ErrMergeResolutionInvalid", err)
	}
	if err := verifyActiveCommitCanSkipEmpty(t.Context(), source, upstream, first); err != nil {
		t.Fatalf("verifyActiveCommitCanSkipEmpty() = %v, want nil", err)
	}
}
