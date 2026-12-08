package project

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/store"
)

const (
	runnerSetupOutputLimit    = 1500
	runnerSetupCleanupTimeout = 15 * time.Second
)

var runnerSetupURLCredentials = regexp.MustCompile(`https?://[^\s/@]+@`)

type runnerSetupGitLock struct {
	permit chan struct{}
	refs   int
}

var runnerSetupGitLocks = struct {
	mu     sync.Mutex
	byPath map[string]*runnerSetupGitLock
}{byPath: make(map[string]*runnerSetupGitLock)}

func acquireRunnerSetupGitLock(ctx context.Context, commonDir string) (func(), error) {
	key := filepath.Clean(commonDir)
	runnerSetupGitLocks.mu.Lock()
	lock, ok := runnerSetupGitLocks.byPath[key]
	if !ok {
		lock = &runnerSetupGitLock{permit: make(chan struct{}, 1)}
		lock.permit <- struct{}{}
		runnerSetupGitLocks.byPath[key] = lock
	}
	lock.refs++
	runnerSetupGitLocks.mu.Unlock()

	releaseRef := func() {
		runnerSetupGitLocks.mu.Lock()
		lock.refs--
		if lock.refs == 0 && runnerSetupGitLocks.byPath[key] == lock {
			delete(runnerSetupGitLocks.byPath, key)
		}
		runnerSetupGitLocks.mu.Unlock()
	}

	select {
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	case <-lock.permit:
		var once sync.Once
		return func() {
			once.Do(func() {
				lock.permit <- struct{}{}
				releaseRef()
			})
		}, nil
	}
}

type runnerSetupOutput struct {
	mu        sync.Mutex
	data      []byte
	truncated bool
}

func (b *runnerSetupOutput) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= runnerSetupOutputLimit {
		b.data = append(b.data[:0], p[len(p)-runnerSetupOutputLimit:]...)
		b.truncated = true
		return len(p), nil
	}
	if overflow := len(b.data) + len(p) - runnerSetupOutputLimit; overflow > 0 {
		copy(b.data, b.data[overflow:])
		b.data = b.data[:len(b.data)-overflow]
		b.truncated = true
	}
	b.data = append(b.data, p...)
	return len(p), nil
}

func (b *runnerSetupOutput) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.data) == 0 {
		return ""
	}
	raw := b.data
	if b.truncated {
		for len(raw) > 0 && !utf8.RuneStart(raw[0]) {
			raw = raw[1:]
		}
		return "[output truncated]\n" + string(raw)
	}
	return string(raw)
}

func sanitizeRunnerSetupOutput(raw string) string {
	redacted := runnerSetupURLCredentials.ReplaceAllString(raw, "https://[redacted]@")
	return runnerauth.SanitizeProblem(runnerauth.Problem{ErrorOutput: redacted}).ErrorOutput
}

type RunnerSetup struct {
	runnerID string
	store    store.ProjectRunnerSetupStore
	logger   *slog.Logger
	mu       sync.Mutex
	projects map[string]*sync.Mutex
}

func NewRunnerSetup(runnerID string, localStore store.ProjectRunnerSetupStore, logger *slog.Logger) *RunnerSetup {
	if logger == nil {
		logger = slog.Default()
	}
	return &RunnerSetup{runnerID: runnerID, store: localStore, logger: logger, projects: make(map[string]*sync.Mutex)}
}

func (s *RunnerSetup) Prepare(ctx context.Context, cfg globalconfig.Project) (err error) {
	s.mu.Lock()
	lock := s.projects[cfg.ID]
	if lock == nil {
		lock = &sync.Mutex{}
		s.projects[cfg.ID] = lock
	}
	s.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()
	defer func() {
		if err != nil {
			s.logger.Error("runner project setup failed", "runner_id", s.runnerID, "project_id", cfg.ID, "attribution", "instance", "error", err)
		}
	}()
	workflow, err := LoadWorkflowContext(ctx, cfg)
	if errors.Is(err, workflowconfig.ErrNoProjectDefinition) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load runner project setup: %w", err)
	}
	hooks := workflow.Config.Hooks
	if hooks.RunnerSetup == "" {
		return nil
	}
	if s.runnerID == "" {
		return errors.New("runner project setup requires a runner identity")
	}
	if !filepath.IsLocal(hooks.RunnerSetup) {
		return errors.New("runner project setup requires a repository-relative file path")
	}

	useWorkflowRef := strings.TrimSpace(cfg.WorkflowRef) != ""
	var (
		content      []byte
		hashRoot     string
		marker       string
		gitCommonDir string
		execDir      string
		cleanup      func()
	)
	if useWorkflowRef {
		content, err = runWorkflowGit(ctx, cfg.Workdir, "show", workflow.Definition.Revision+":"+filepath.ToSlash(hooks.RunnerSetup))
		if err != nil {
			return fmt.Errorf("read runner project setup from workflow ref: %w", err)
		}
		gitCommonDir, err = runnerSetupGitCommonDir(ctx, cfg.Workdir)
		if err != nil {
			return fmt.Errorf("resolve runner project repository: %w", err)
		}
		hashRoot = filepath.Clean(cfg.Workdir)
		if s.store != nil {
			marker = runnerSetupMarkerForGitDir(gitCommonDir)
		}
	} else {
		sourceDir, err := runnerSetupLocalSourceDir(ctx, cfg, workflow.Config, hooks.RunnerSetup)
		if err != nil {
			return err
		}
		execDir, content, err = runnerSetupLocalContent(sourceDir, hooks.RunnerSetup)
		if err != nil {
			return err
		}
		hashRoot = filepath.Clean(sourceDir)
		if s.store != nil {
			marker = runnerSetupMarker(sourceDir)
		}
	}

	digest := sha256.Sum256(append([]byte(hooks.Shell+"\x00"+hashRoot+"\x00"), content...))
	hash := hex.EncodeToString(digest[:])
	if s.store != nil {
		previous, err := s.store.ProjectRunnerSetupHash(ctx, s.runnerID, cfg.ID)
		if err != nil {
			return err
		}
		if previous == hash && runnerSetupMarkerMatches(marker, hash) {
			return nil
		}
		if err := s.store.SetProjectRunnerSetupHash(ctx, s.runnerID, cfg.ID, ""); err != nil {
			return err
		}
	}

	if useWorkflowRef {
		execDir, cleanup, err = prepareRunnerSetupRevisionCheckout(ctx, cfg.Workdir, gitCommonDir, workflow.Definition.Revision, hooks.RunnerSetup, s.logger)
		if err != nil {
			return err
		}
		defer cleanup()
	}

	setupCtx, cancel := context.WithTimeout(ctx, time.Duration(hooks.TimeoutMS)*time.Millisecond)
	defer cancel()
	cmd := commandshell.Command(setupCtx, string(content), hooks.Shell)
	procgroup.Configure(setupCtx, cmd)
	cmd.Dir = execDir
	cmd.Env = os.Environ()
	cmd.WaitDelay = time.Second
	var output runnerSetupOutput
	cmd.Stdout = &output
	cmd.Stderr = &output
	s.logger.Info("running runner project setup", "runner_id", s.runnerID, "project_id", cfg.ID, "script", hooks.RunnerSetup, "content_hash", hash)
	err = procgroup.Start(cmd)
	if err == nil {
		err = procgroup.Wait(cmd)
	}
	if err != nil {
		if setupCtx.Err() != nil {
			err = setupCtx.Err()
		}
		if detail := sanitizeRunnerSetupOutput(output.String()); detail != "" {
			return fmt.Errorf("runner project setup %s: %w: %s", hooks.RunnerSetup, err, detail)
		}
		return fmt.Errorf("runner project setup %s: %w", hooks.RunnerSetup, err)
	}
	if marker != "" {
		if err := os.WriteFile(marker, []byte(hash), 0o600); err != nil {
			return fmt.Errorf("record runner project setup in checkout: %w", err)
		}
	}
	if s.store != nil {
		if err := s.store.SetProjectRunnerSetupHash(ctx, s.runnerID, cfg.ID, hash); err != nil {
			return err
		}
	}
	s.logger.Info("runner project setup completed", "runner_id", s.runnerID, "project_id", cfg.ID, "content_hash", hash)
	return nil
}

func runnerSetupGitCommonDir(ctx context.Context, dir string) (string, error) {
	output, err := runWorkflowGit(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	commonDir := strings.TrimSpace(string(output))
	if commonDir == "" {
		return "", errors.New("empty git common directory")
	}
	if resolved, err := filepath.EvalSymlinks(commonDir); err == nil {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(commonDir), nil
}

func runnerSetupGitToplevel(ctx context.Context, dir string) (string, error) {
	output, err := runWorkflowGit(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

func prepareRunnerSetupRevisionCheckout(ctx context.Context, repoDir, gitCommonDir, revision, script string, logger *slog.Logger) (string, func(), error) {
	parentDir, err := os.MkdirTemp("", "detent-runner-setup-*")
	if err != nil {
		return "", nil, fmt.Errorf("create runner project setup checkout: %w", err)
	}
	removeTempDir := func() {
		if removeErr := os.RemoveAll(parentDir); removeErr != nil && logger != nil {
			logger.Warn("remove runner project setup temp dir failed", "error", removeErr)
		}
	}
	worktreeDir := filepath.Join(parentDir, "checkout")

	unlock, err := acquireRunnerSetupGitLock(ctx, gitCommonDir)
	if err != nil {
		removeTempDir()
		return "", nil, fmt.Errorf("lock runner project repository: %w", err)
	}
	_, addErr := runWorkflowGit(ctx, repoDir, "-c", "core.hooksPath="+os.DevNull, "worktree", "add", "--detach", worktreeDir, revision)
	unlock()
	if addErr != nil {
		removeTempDir()
		return "", nil, fmt.Errorf("prepare runner project setup checkout: %w", addErr)
	}

	cleanup := func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runnerSetupCleanupTimeout)
		defer cancel()
		unlockCleanup, lockErr := acquireRunnerSetupGitLock(cleanupCtx, gitCommonDir)
		if lockErr == nil {
			if _, removeErr := runWorkflowGit(cleanupCtx, repoDir, "worktree", "remove", "--force", worktreeDir); removeErr != nil {
				removeTempDir()
				if _, pruneErr := runWorkflowGit(cleanupCtx, repoDir, "worktree", "prune"); pruneErr != nil && logger != nil {
					logger.Warn("prune runner project setup worktree failed", "error", pruneErr)
				}
			}
			unlockCleanup()
		} else if logger != nil {
			logger.Warn("lock runner project setup worktree cleanup failed", "error", lockErr)
		}
		removeTempDir()
	}

	resolvedRoot, err := validateRunnerSetupPath(worktreeDir, script)
	if err != nil {
		cleanup()
		return "", nil, err
	}
	return resolvedRoot, cleanup, nil
}

func runnerSetupLocalSourceDir(ctx context.Context, cfg globalconfig.Project, workflow workflowconfig.Config, script string) (string, error) {
	if configured := strings.TrimSpace(workflow.Workspace.SourceRoot); configured != "" {
		resolved := workflowConfigWithProjectPaths(cfg, workflow).Workspace.SourceRoot
		expanded, err := expandRunnerSetupPath(resolved)
		if err != nil {
			return "", fmt.Errorf("resolve runner project checkout: %w", err)
		}
		return expanded, nil
	}
	workdir := strings.TrimSpace(cfg.Workdir)
	if workdir != "" && (runnerSetupPathExists(filepath.Join(workdir, ".git")) || runnerSetupPathExists(filepath.Join(workdir, script))) {
		return workdir, nil
	}
	if workflowPath, err := plainWorkflowPath(cfg.Workflow); err == nil {
		workflowDir := filepath.Dir(workflowPath)
		if toplevel, err := runnerSetupGitToplevel(ctx, workflowDir); err == nil && toplevel != "" {
			return toplevel, nil
		}
		return workflowDir, nil
	}
	return workdir, nil
}

func expandRunnerSetupPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if path == "~" {
			return filepath.Clean(home), nil
		}
		return filepath.Join(home, strings.TrimPrefix(path, "~/")), nil
	}
	return filepath.Clean(path), nil
}

func runnerSetupPathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func validateRunnerSetupPath(dir, script string) (string, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("resolve runner project checkout: %w", err)
	}
	path, err := filepath.EvalSymlinks(filepath.Join(root, script))
	if err != nil {
		return "", fmt.Errorf("resolve runner project setup: %w", err)
	}
	relative, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(relative) {
		return "", errors.New("runner project setup must remain inside the repository")
	}
	return root, nil
}

func runnerSetupLocalContent(dir, script string) (string, []byte, error) {
	root, err := validateRunnerSetupPath(dir, script)
	if err != nil {
		return "", nil, err
	}
	content, err := os.ReadFile(filepath.Join(root, script))
	if err != nil {
		return "", nil, fmt.Errorf("read runner project setup: %w", err)
	}
	return root, content, nil
}

func runnerSetupMarker(workdir string) string {
	return runnerSetupMarkerForGitDir(filepath.Join(workdir, ".git"))
}

func runnerSetupMarkerForGitDir(gitDir string) string {
	if gitDir == "" {
		return ""
	}
	if info, err := os.Stat(gitDir); err != nil || !info.IsDir() {
		return ""
	}
	return filepath.Join(gitDir, "detent-runner-setup")
}

func runnerSetupMarkerMatches(marker string, hash string) bool {
	if marker == "" {
		return true
	}
	recorded, err := os.ReadFile(marker)
	return err == nil && string(recorded) == hash
}
