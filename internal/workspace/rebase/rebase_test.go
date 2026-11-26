package rebase

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func TestMain(m *testing.M) {
	os.Exit(gitfixture.RunTests(m))
}

func TestVerifyCommitRedundantStillRejectsEarlierDroppedNonConflictedChanges(t *testing.T) {
	t.Parallel()
	source := gitfixture.SourceRepo(t)
	gitfixture.WriteFile(t, source, "conflict.txt", "base\n")
	gitfixture.WriteFile(t, source, "helper_test.go", "package app\n// base\n")
	gitfixture.Git(t, source, "add", "conflict.txt", "helper_test.go")
	gitfixture.Git(t, source, "commit", "-m", "base")
	base := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))

	gitfixture.Git(t, source, "checkout", "-b", "feature")
	gitfixture.WriteFile(t, source, "conflict.txt", "feature\n")
	gitfixture.WriteFile(t, source, "helper_test.go", "package app\n// feature\n")
	gitfixture.Git(t, source, "add", "conflict.txt", "helper_test.go")
	gitfixture.Git(t, source, "commit", "-m", "first commit with conflict and helper")
	first := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
	gitfixture.WriteFile(t, source, "second.txt", "second\n")
	gitfixture.Git(t, source, "add", "second.txt")
	gitfixture.Git(t, source, "commit", "-m", "second commit")

	gitfixture.Git(t, source, "checkout", base)
	gitfixture.WriteFile(t, source, "conflict.txt", "upstream\n")
	gitfixture.Git(t, source, "add", "conflict.txt")
	gitfixture.Git(t, source, "commit", "-m", "upstream conflict")
	upstream := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))

	if err := verifyCommitRedundant(t.Context(), source, upstream, first); !errors.Is(err, ErrInvalidResolution) {
		t.Fatalf("verifyCommitRedundant() = %v, want ErrInvalidResolution", err)
	}
	if err := verifyActiveCommitCanSkipEmpty(t.Context(), source, upstream, first); err != nil {
		t.Fatalf("verifyActiveCommitCanSkipEmpty() = %v, want nil", err)
	}
}
