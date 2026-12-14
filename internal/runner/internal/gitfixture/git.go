package gitfixture

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

type command func(t *testing.T, dir string, args ...string) string

var (
	sourceSeedOnce sync.Once
	sourceSeedDir  string
	sourceSeedErr  error

	bareSeedOnce sync.Once
	bareSeedDir  string
	bareSeedErr  error
)

func Cleanup() error {
	var errs []error
	if sourceSeedDir != "" {
		errs = append(errs, os.RemoveAll(sourceSeedDir))
	}
	if bareSeedDir != "" {
		errs = append(errs, os.RemoveAll(bareSeedDir))
	}
	return errors.Join(errs...)
}

func runSeedGit(dir string, args ...string) error {
	_, err := gitexec.WithEnvCapture(context.Background(), dir, nil, false, args...)
	var failure *gitexec.CommandError
	if errors.As(err, &failure) {
		return fmt.Errorf("%w\n%s", err, failure.Output)
	}
	return err
}

type seedCopyFS struct{ fs.FS }

func (f seedCopyFS) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := fs.ReadDir(f.FS, name)
	if err != nil {
		return nil, err
	}
	filtered := make([]fs.DirEntry, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".lock") {
			continue
		}
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sample") && (name == "hooks" || strings.HasSuffix(name, "/hooks")) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered, nil
}

func SourceRepo(t *testing.T, _ command) string {
	t.Helper()

	sourceSeedOnce.Do(func() {
		dir, err := os.MkdirTemp("", "runner-source-seed-")
		if err != nil {
			sourceSeedErr = err
			return
		}
		sourceSeedDir = dir
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("source repo\n"), 0o600); err != nil {
			sourceSeedErr = err
			return
		}
		for _, args := range [][]string{
			{"init", "-b", "main"},
			{"config", "maintenance.autoDetach", "false"},
			{"config", "core.autocrlf", "false"},
			{"config", "user.name", "Test User"},
			{"config", "user.email", "test@example.com"},
			{"config", "commit.gpgsign", "false"},
			{"add", "README.md"},
			{"commit", "-m", "initial"},
		} {
			if err := runSeedGit(dir, args...); err != nil {
				sourceSeedErr = err
				return
			}
		}
	})
	if sourceSeedErr != nil {
		t.Fatalf("build runner source repo seed: %v", sourceSeedErr)
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, seedCopyFS{os.DirFS(sourceSeedDir)}); err != nil {
		t.Fatalf("copy runner source repo seed: %v", err)
	}
	return dir
}

func AddOrigin(t *testing.T, source string, git command) string {
	t.Helper()
	bareSeedOnce.Do(func() {
		dir, err := os.MkdirTemp("", "runner-bare-seed-")
		if err != nil {
			bareSeedErr = err
			return
		}
		bareSeedDir = dir
		if err := runSeedGit(dir, "init", "--bare", "-b", "main"); err != nil {
			bareSeedErr = err
		}
	})
	if bareSeedErr != nil {
		t.Fatalf("build runner bare remote seed: %v", bareSeedErr)
	}
	remote := filepath.Join(t.TempDir(), "origin.git")
	if err := os.Mkdir(remote, 0o700); err != nil {
		t.Fatalf("mkdir bare remote: %v", err)
	}
	if err := os.CopyFS(remote, seedCopyFS{os.DirFS(bareSeedDir)}); err != nil {
		t.Fatalf("copy runner bare remote seed: %v", err)
	}
	git(t, source, "remote", "add", "origin", remote)
	git(t, source, "push", "-u", "origin", "main")
	return remote
}

func ReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
