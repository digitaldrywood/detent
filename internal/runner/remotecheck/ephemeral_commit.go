package remotecheck

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type SnapshotCommit struct {
	HeadSHA string
	BaseSHA string
	Dirty   bool
}

func CreateEphemeralCommit(ctx context.Context, workspacePath string) (SnapshotCommit, error) {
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
	defer func() { _ = os.RemoveAll(tmpDir) }()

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

func PushScratchRef(ctx context.Context, workspacePath, remote, sha, ref string) error {
	if strings.TrimSpace(remote) == "" {
		remote = "origin"
	}
	if _, err := runGit(ctx, workspacePath, nil, "push", "--no-verify", "--force", remote, sha+":"+ref); err != nil {
		return fmt.Errorf("push scratch ref %s: %w", ref, err)
	}
	return nil
}

func runGit(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	out, err := cmd.CombinedOutput()
	trimmed := strings.TrimSpace(string(out))
	if err != nil {
		if trimmed != "" {
			return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, trimmed)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return trimmed, nil
}
