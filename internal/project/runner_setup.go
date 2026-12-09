package project

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/workspace"
)

const (
	runnerSetupOutputLimit    = 1500
	runnerSetupCleanupTimeout = 15 * time.Second
	runnerSetupMaxSymlinkHops = 40
	runnerSetupMarkerOverlap  = 128
)

var (
	runnerSetupURLCredentials  = regexp.MustCompile(`https?://[^\s/@]+@`)
	runnerSetupPrivateKeyBegin = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	runnerSetupPrivateKeyEnd   = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	runnerSetupSourceLock      = workspace.AcquireSourceOperation
)

type runnerSetupOutput struct {
	mu               sync.Mutex
	data             []byte
	pending          []byte
	truncated        bool
	inPrivateKey     bool
	pendingOversized bool
}

func (b *runnerSetupOutput) Write(p []byte) (int, error) {
	b.append(p)
	return len(p), nil
}

func (b *runnerSetupOutput) append(p []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for len(p) > 0 {
		idx := bytes.IndexByte(p, '\n')
		if idx >= 0 {
			chunk := p[:idx+1]
			p = p[idx+1:]
			if b.pendingOversized {
				b.scanOversizedFragment(chunk)
				b.pending = b.pending[:0]
				b.pendingOversized = false
				continue
			}
			if len(b.pending) == 0 {
				if len(chunk) > runnerSetupOutputLimit {
					b.truncated = true
					b.scanOversizedFragment(chunk)
				} else {
					b.processLine(chunk)
				}
				continue
			}
			if len(b.pending)+len(chunk) > runnerSetupOutputLimit {
				b.truncated = true
				b.scanOversizedFragment(chunk)
				b.pending = b.pending[:0]
				continue
			}
			b.pending = append(b.pending, chunk...)
			b.processLine(b.pending)
			b.pending = b.pending[:0]
			continue
		}
		if b.pendingOversized {
			b.scanOversizedFragment(p)
			return
		}
		if len(b.pending)+len(p) > runnerSetupOutputLimit {
			b.truncated = true
			b.pendingOversized = true
			b.scanOversizedFragment(p)
			return
		}
		b.pending = append(b.pending, p...)
		return
	}
}

func (b *runnerSetupOutput) scanOversizedFragment(chunk []byte) {
	for len(chunk) > 0 {
		take := min(len(chunk), runnerSetupOutputLimit)
		b.pending = append(b.pending, chunk[:take]...)
		chunk = chunk[take:]
		for {
			if b.inPrivateKey {
				loc := runnerSetupPrivateKeyEnd.FindIndex(b.pending)
				if loc == nil {
					break
				}
				b.inPrivateKey = false
				b.pending = append(b.pending[:0], b.pending[loc[1]:]...)
			} else {
				loc := runnerSetupPrivateKeyBegin.FindIndex(b.pending)
				if loc == nil {
					break
				}
				b.inPrivateKey = true
				b.pending = append(b.pending[:0], b.pending[loc[1]:]...)
			}
		}
		if len(b.pending) > runnerSetupMarkerOverlap {
			copy(b.pending, b.pending[len(b.pending)-runnerSetupMarkerOverlap:])
			b.pending = b.pending[:runnerSetupMarkerOverlap]
		}
	}
}

func (b *runnerSetupOutput) processLine(line []byte) {
	for len(line) > 0 {
		if b.inPrivateKey {
			loc := runnerSetupPrivateKeyEnd.FindIndex(line)
			if loc == nil {
				return
			}
			b.inPrivateKey = false
			line = line[loc[1]:]
			if len(line) == 0 || (len(line) == 1 && line[0] == '\n') || (len(line) == 2 && line[0] == '\r' && line[1] == '\n') {
				return
			}
			continue
		}
		loc := runnerSetupPrivateKeyBegin.FindIndex(line)
		if loc == nil {
			b.appendTail(line)
			return
		}
		prefix := line[:loc[0]]
		rest := line[loc[1]:]
		if endLoc := runnerSetupPrivateKeyEnd.FindIndex(rest); endLoc != nil {
			var combined []byte
			combined = append(combined, prefix...)
			combined = append(combined, "[redacted]"...)
			combined = append(combined, rest[endLoc[1]:]...)
			line = combined
			continue
		}
		b.inPrivateKey = true
		var redacted []byte
		redacted = append(redacted, prefix...)
		redacted = append(redacted, "[redacted]\n"...)
		b.appendTail(redacted)
		return
	}
}

func (b *runnerSetupOutput) appendTail(line []byte) {
	if len(line) == 0 {
		return
	}
	if len(line) > runnerSetupOutputLimit {
		b.data = b.data[:0]
		b.truncated = true
		return
	}
	if overflow := len(b.data) + len(line) - runnerSetupOutputLimit; overflow > 0 {
		b.truncated = true
		if overflow >= len(b.data) {
			b.data = b.data[:0]
		} else if b.data[overflow-1] == '\n' {
			copy(b.data, b.data[overflow:])
			b.data = b.data[:len(b.data)-overflow]
		} else if idx := bytes.IndexByte(b.data[overflow:], '\n'); idx >= 0 {
			cut := overflow + idx + 1
			copy(b.data, b.data[cut:])
			b.data = b.data[:len(b.data)-cut]
		} else {
			b.data = b.data[:0]
		}
	}
	b.data = append(b.data, line...)
}

func (b *runnerSetupOutput) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	snapshot := runnerSetupOutput{
		data:             append([]byte(nil), b.data...),
		truncated:        b.truncated,
		inPrivateKey:     b.inPrivateKey,
		pendingOversized: b.pendingOversized,
	}
	if len(b.pending) > 0 && !b.pendingOversized {
		snapshot.processLine(b.pending)
	}
	if len(snapshot.data) == 0 {
		if snapshot.truncated {
			return "[output truncated]"
		}
		return ""
	}
	if snapshot.truncated {
		return "[output truncated]\n" + string(snapshot.data)
	}
	return string(snapshot.data)
}

func sanitizeRunnerSetupOutput(raw string) string {
	redacted := runnerSetupURLCredentials.ReplaceAllString(raw, "https://[redacted]@")
	return runnerauth.SanitizeProblem(runnerauth.Problem{ErrorOutput: redacted}).ErrorOutput
}

func runRunnerSetupGit(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git")
	cmd.Args = append([]string{"git", "-C", dir}, args...)
	cmd.WaitDelay = workflowGitWaitDelay
	var output runnerSetupOutput
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Run(); err != nil {
		return formatRunnerSetupGitError(ctx, args, err, output.String())
	}
	return nil
}

func runRunnerSetupGitOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git")
	cmd.Args = append([]string{"git", "-C", dir}, args...)
	cmd.WaitDelay = workflowGitWaitDelay
	var stdout bytes.Buffer
	var stderr runnerSetupOutput
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, formatRunnerSetupGitError(ctx, args, err, stderr.String())
	}
	return stdout.Bytes(), nil
}

func formatRunnerSetupGitError(ctx context.Context, args []string, err error, rawOutput string) error {
	op := runnerSetupGitOp(args)
	joined := errors.Join(err, ctx.Err())
	detail := sanitizeRunnerSetupOutput(rawOutput)
	switch {
	case op != "" && detail != "":
		return fmt.Errorf("git %s: %w: %s", op, joined, detail)
	case op != "":
		return fmt.Errorf("git %s: %w", op, joined)
	case detail != "":
		return fmt.Errorf("git: %w: %s", joined, detail)
	default:
		return fmt.Errorf("git: %w", joined)
	}
}

func runnerSetupGitOp(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "-c" {
			i++
			continue
		}
		if strings.HasPrefix(args[i], "-") {
			continue
		}
		return args[i]
	}
	return ""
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
		content, err = readRunnerSetupFromRevision(ctx, cfg.Workdir, workflow.Definition.Revision, hooks.RunnerSetup)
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
		execDir, cleanup, err = prepareRunnerSetupRevisionCheckout(ctx, cfg.Workdir, workflow.Definition.Revision, hooks.RunnerSetup, s.logger)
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
	output, err := runRunnerSetupGitOutput(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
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
	output, err := runRunnerSetupGitOutput(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

type runnerSetupTreeEntry struct {
	mode string
	kind string
	oid  string
}

func lookupRunnerSetupTreeEntry(ctx context.Context, repoDir, revision, treePath string) (runnerSetupTreeEntry, bool, error) {
	output, err := runRunnerSetupGitOutput(ctx, repoDir, "--literal-pathspecs", "ls-tree", "--full-tree", "-z", revision, "--", treePath)
	if err != nil {
		return runnerSetupTreeEntry{}, false, err
	}
	if len(output) == 0 {
		return runnerSetupTreeEntry{}, false, nil
	}
	record := output
	if idx := bytes.IndexByte(record, 0); idx >= 0 {
		record = record[:idx]
	}
	meta, name, ok := bytes.Cut(record, []byte{'\t'})
	if !ok || string(name) != treePath {
		return runnerSetupTreeEntry{}, false, nil
	}
	fields := strings.Fields(string(meta))
	if len(fields) != 3 {
		return runnerSetupTreeEntry{}, false, fmt.Errorf("unexpected git tree entry for %s", treePath)
	}
	return runnerSetupTreeEntry{mode: fields[0], kind: fields[1], oid: fields[2]}, true, nil
}

func readRunnerSetupFromRevision(ctx context.Context, repoDir, revision, script string) ([]byte, error) {
	relPath := path.Clean(filepath.ToSlash(script))
	if relPath == "" || relPath == "." || strings.HasPrefix(relPath, "/") || relPath == ".." || strings.HasPrefix(relPath, "../") {
		return nil, errors.New("runner project setup must remain inside the repository")
	}

	if entry, ok, err := lookupRunnerSetupTreeEntry(ctx, repoDir, revision, relPath); err != nil {
		return nil, err
	} else if ok && entry.kind == "blob" && entry.mode != "120000" {
		return runRunnerSetupGitOutput(ctx, repoDir, "cat-file", "blob", entry.oid)
	}

	resolved := make([]string, 0, 8)
	remaining := strings.Split(relPath, "/")
	hops := 0

	for len(remaining) > 0 {
		comp := remaining[0]
		remaining = remaining[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if len(resolved) == 0 {
				return nil, errors.New("runner project setup must remain inside the repository")
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}

		candidate := strings.Join(append(resolved, comp), "/")
		entry, ok, err := lookupRunnerSetupTreeEntry(ctx, repoDir, revision, candidate)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("runner project setup %s not found in revision %s", script, revision)
		}

		if entry.mode == "120000" {
			hops++
			if hops > runnerSetupMaxSymlinkHops {
				return nil, fmt.Errorf("resolve runner project setup %s: too many symbolic links", script)
			}
			targetBytes, err := runRunnerSetupGitOutput(ctx, repoDir, "cat-file", "blob", entry.oid)
			if err != nil {
				return nil, err
			}
			target := string(targetBytes)
			if target == "" || strings.HasPrefix(target, "/") {
				return nil, errors.New("runner project setup must remain inside the repository")
			}
			if strings.HasSuffix(target, "/") && !hasRemainingPathComponents(remaining) {
				return nil, fmt.Errorf("runner project setup %s must be a file", script)
			}
			targetParts := strings.Split(target, "/")
			next := make([]string, 0, len(targetParts)+len(remaining))
			next = append(next, targetParts...)
			next = append(next, remaining...)
			remaining = next
			continue
		}

		if !hasRemainingPathComponents(remaining) {
			if entry.kind != "blob" {
				return nil, fmt.Errorf("runner project setup %s must be a file", script)
			}
			return runRunnerSetupGitOutput(ctx, repoDir, "cat-file", "blob", entry.oid)
		}

		if entry.kind != "tree" {
			return nil, fmt.Errorf("runner project setup %s has non-directory path component %s", script, candidate)
		}
		resolved = append(resolved, comp)
	}

	return nil, fmt.Errorf("runner project setup %s must be a file", script)
}

func hasRemainingPathComponents(parts []string) bool {
	for _, p := range parts {
		if p != "" && p != "." {
			return true
		}
	}
	return false
}

func prepareRunnerSetupRevisionCheckout(ctx context.Context, repoDir, revision, script string, logger *slog.Logger) (string, func(), error) {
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

	unlock, err := runnerSetupSourceLock(ctx, repoDir)
	if err != nil {
		removeTempDir()
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", nil, fmt.Errorf("lock runner project repository: %w", err)
		}
		return "", nil, fmt.Errorf("lock runner project repository: %s", sanitizeRunnerSetupOutput(err.Error()))
	}
	addErr := runRunnerSetupGit(ctx, repoDir, "-c", "core.hooksPath="+os.DevNull, "worktree", "add", "--detach", worktreeDir, revision)
	unlock()
	if addErr != nil {
		removeTempDir()
		return "", nil, fmt.Errorf("prepare runner project setup checkout: %w", addErr)
	}

	cleanup := func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runnerSetupCleanupTimeout)
		defer cancel()
		unlockCleanup, lockErr := runnerSetupSourceLock(cleanupCtx, repoDir)
		if lockErr == nil {
			if removeErr := runRunnerSetupGit(cleanupCtx, repoDir, "worktree", "remove", "--force", worktreeDir); removeErr != nil {
				removeTempDir()
				if pruneErr := runRunnerSetupGit(cleanupCtx, repoDir, "worktree", "prune"); pruneErr != nil && logger != nil {
					logger.Warn("prune runner project setup worktree failed", "error", pruneErr)
				}
			}
			unlockCleanup()
		} else if logger != nil {
			logger.Warn("lock runner project setup worktree cleanup failed", "error", sanitizeRunnerSetupOutput(lockErr.Error()))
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
	if workdir != "" && runnerSetupPathExists(filepath.Join(workdir, ".git")) {
		return workdir, nil
	}
	if workflowPath, err := plainWorkflowPath(cfg.Workflow); err == nil {
		workflowDir := filepath.Dir(workflowPath)
		if runnerSetupPathExists(filepath.Join(workflowDir, ".git")) {
			return workflowDir, nil
		}
		if toplevel, err := runnerSetupGitToplevel(ctx, workflowDir); err == nil && toplevel != "" {
			return toplevel, nil
		}
		if workdir != "" {
			if toplevel, err := runnerSetupGitToplevel(ctx, workdir); err == nil && toplevel != "" {
				return toplevel, nil
			}
		}
		if runnerSetupPathExists(filepath.Join(workflowDir, script)) {
			return workflowDir, nil
		}
		if workdir != "" && runnerSetupPathExists(filepath.Join(workdir, script)) {
			return workdir, nil
		}
		return workflowDir, nil
	}
	if workdir != "" {
		if toplevel, err := runnerSetupGitToplevel(ctx, workdir); err == nil && toplevel != "" {
			return toplevel, nil
		}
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
