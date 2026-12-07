package rework

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func TestMain(m *testing.M) {
	os.Exit(gitfixture.RunTests(m))
}

type testCommandError struct {
	exitCode int
	output   string
	err      error
}

func (e *testCommandError) Error() string {
	return e.err.Error()
}

func (e *testCommandError) Unwrap() error {
	return e.err
}

func runTestGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		exitCode := -1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		}
		return string(out), &testCommandError{exitCode: exitCode, output: string(out), err: err}
	}
	return string(out), nil
}

func testValidHead(sha string) bool {
	if len(sha) != 40 && len(sha) != 64 {
		return false
	}
	for i := range len(sha) {
		c := sha[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func testGit() Git {
	return Git{
		DefaultRemote: "origin",
		CommandError: func(err error) (int, string, bool) {
			var cmdErr *testCommandError
			if !errors.As(err, &cmdErr) {
				return 0, "", false
			}
			return cmdErr.exitCode, cmdErr.output, true
		},
		ValidHead:             testValidHead,
		Run:                   runTestGit,
		ReadPublicationSource: runTestGit,
		PathFor: func(ctx context.Context, dir, rel string) (string, error) {
			out, err := runTestGit(ctx, dir, "rev-parse", "--path-format=absolute", "--git-path", rel)
			if err != nil {
				return "", err
			}
			return strings.TrimSpace(out), nil
		},
		IsolatedMergeTree: func(ctx context.Context, path, base, current, other string, fn func(read func(...string) (string, error), merged string, mErr error) error) error {
			read := func(args ...string) (string, error) {
				return runTestGit(ctx, path, args...)
			}
			merged, mergeErr := read("merge-tree", "--write-tree", "--name-only", "-z", "--merge-base="+base, current, other)
			return fn(read, merged, mergeErr)
		},
	}
}
