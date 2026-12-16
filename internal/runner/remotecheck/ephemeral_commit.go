package remotecheck

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type SnapshotCommit struct {
	HeadSHA string
	BaseSHA string
	Dirty   bool
}

func cryptoJitter(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return 0
	}
	return time.Duration(binary.LittleEndian.Uint64(raw[:]) % uint64(max))
}

func CreateEphemeralCommit(ctx context.Context, workspacePath string) (snap SnapshotCommit, err error) {
	baseSHA, err := runGit(ctx, workspacePath, nil, "rev-parse", "HEAD")
	if err != nil {
		return SnapshotCommit{}, fmt.Errorf("resolve HEAD: %w", err)
	}
	statusOut, err := runGit(ctx, workspacePath, nil, "status", "--porcelain")
	if err != nil {
		return SnapshotCommit{}, fmt.Errorf("git status: %w", err)
	}
	if strings.TrimSpace(statusOut) == "" {
		return SnapshotCommit{HeadSHA: baseSHA, BaseSHA: baseSHA, Dirty: false}, nil
	}

	tmpDir, err := os.MkdirTemp("", "detent-ephemeral-index-*")
	if err != nil {
		return SnapshotCommit{}, fmt.Errorf("create temp index dir: %w", err)
	}
	defer func() {
		if rmErr := os.RemoveAll(tmpDir); rmErr != nil && err == nil {
			err = errors.Join(err, rmErr)
		}
	}()

	indexFile := filepath.Join(tmpDir, "index")
	env := append(os.Environ(), "GIT_INDEX_FILE="+indexFile)
	if _, err := runGit(ctx, workspacePath, env, "read-tree", baseSHA); err != nil {
		return SnapshotCommit{}, fmt.Errorf("seed temp index: %w", err)
	}
	if _, err := runGit(ctx, workspacePath, env, "add", "-A"); err != nil {
		return SnapshotCommit{}, fmt.Errorf("stage temp index: %w", err)
	}
	treeSHA, err := runGit(ctx, workspacePath, env, "write-tree")
	if err != nil {
		return SnapshotCommit{}, fmt.Errorf("write ephemeral tree: %w", err)
	}
	commitEnv := append(env,
		"GIT_AUTHOR_NAME=Detent Check Snapshot",
		"GIT_AUTHOR_EMAIL=detent-check@example.invalid",
		"GIT_COMMITTER_NAME=Detent Check Snapshot",
		"GIT_COMMITTER_EMAIL=detent-check@example.invalid",
	)
	commitSHA, err := runGit(ctx, workspacePath, commitEnv, "commit-tree", treeSHA, "-p", baseSHA, "-m", "detent ephemeral check snapshot")
	if err != nil {
		return SnapshotCommit{}, fmt.Errorf("create ephemeral commit: %w", err)
	}
	return SnapshotCommit{HeadSHA: commitSHA, BaseSHA: baseSHA, Dirty: true}, nil
}

func ResolveTreeSHA(ctx context.Context, workspacePath, commitSHA string) (string, error) {
	sha := strings.TrimSpace(commitSHA)
	if sha == "" || strings.HasPrefix(sha, "-") {
		return "", fmt.Errorf("resolve tree: invalid commit %q", sha)
	}
	treeSHA, err := runGit(ctx, workspacePath, nil, "rev-parse", "--verify", sha+"^{tree}")
	if err != nil {
		return "", fmt.Errorf("resolve tree for %s: %w", sha, err)
	}
	return strings.TrimSpace(treeSHA), nil
}

func PushScratchRef(ctx context.Context, workspacePath, remote, sha, ref string) error {
	if strings.TrimSpace(remote) == "" {
		remote = "origin"
	}
	if _, err := runGit(ctx, workspacePath, nil, "push", "--no-verify", "--force", remote, sha+":"+ref); err != nil {
		return fmt.Errorf("push scratch ref %s: %w", ref, err)
	}
	return nil
}

const defaultGitOutputLimit = 64 << 10

func runGit(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	// #nosec G204 -- fixed git binary with validated arguments
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	buf := &boundedBuffer{limit: defaultGitOutputLimit}
	cmd.Stdout = buf
	cmd.Stderr = buf
	err := cmd.Run()
	trimmed := strings.TrimSpace(buf.String())
	if err != nil {
		if buf.Truncated() {
			if trimmed != "" {
				return "", fmt.Errorf("git %s: %w (output truncated to last %d bytes: %s)", strings.Join(args, " "), err, buf.limit, trimmed)
			}
			return "", fmt.Errorf("git %s: %w (output truncated to last %d bytes)", strings.Join(args, " "), err, buf.limit)
		}
		if trimmed != "" {
			return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, trimmed)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return trimmed, nil
}
