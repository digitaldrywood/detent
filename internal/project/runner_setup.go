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
)

var (
	runnerSetupURLCredentials = regexp.MustCompile(`https?://[^\s/@]+@`)
	runnerSetupPEMBegin       = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)
	runnerSetupPEMEnd         = regexp.MustCompile(`-----END [A-Z ]*PRIVATE KEY-----`)
	runnerSetupSourceLock     = workspace.AcquireSourceOperation
)

type runnerSetupOutput struct {
	mu             sync.Mutex
	data           []byte
	lineBuf        []byte
	lineOverflowed bool
	inPrivateKey   bool
	truncated      bool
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
		if idx < 0 {
			b.appendLineChunk(p)
			return
		}
		b.appendLineChunk(p[:idx+1])
		p = p[idx+1:]
		if b.lineOverflowed {
			_, b.inPrivateKey = redactRunnerSetupPEMLine(b.lineBuf, true, b.inPrivateKey)
			b.truncated = true
		} else {
			var sanitized []byte
			sanitized, b.inPrivateKey = redactRunnerSetupPEMLine(b.lineBuf, true, b.inPrivateKey)
			b.appendTail(sanitized)
		}
		b.lineBuf = b.lineBuf[:0]
		b.lineOverflowed = false
	}
}

func (b *runnerSetupOutput) appendLineChunk(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	if len(b.lineBuf)+len(chunk) <= runnerSetupOutputLimit {
		b.lineBuf = append(b.lineBuf, chunk...)
		return
	}
	b.lineOverflowed = true
	b.truncated = true
	const delimiterOverlap = 64
	if len(chunk) >= runnerSetupOutputLimit {
		_, b.inPrivateKey = redactRunnerSetupPEMLine(b.lineBuf, false, b.inPrivateKey)
		discard := len(chunk) - runnerSetupOutputLimit
		scanEnd := min(len(chunk), discard+delimiterOverlap)
		_, b.inPrivateKey = redactRunnerSetupPEMLine(chunk[:scanEnd], false, b.inPrivateKey)
		b.lineBuf = append(b.lineBuf[:0], chunk[discard:]...)
		return
	}
	overflow := len(b.lineBuf) + len(chunk) - runnerSetupOutputLimit
	scanEnd := min(len(b.lineBuf), overflow+delimiterOverlap)
	_, b.inPrivateKey = redactRunnerSetupPEMLine(b.lineBuf[:scanEnd], false, b.inPrivateKey)
	copy(b.lineBuf, b.lineBuf[overflow:])
	b.lineBuf = b.lineBuf[:len(b.lineBuf)-overflow]
	b.lineBuf = append(b.lineBuf, chunk...)
}

func (b *runnerSetupOutput) appendTail(p []byte) {
	if len(p) == 0 {
		return
	}
	if len(p) > runnerSetupOutputLimit {
		b.data = append(b.data[:0], p[len(p)-runnerSetupOutputLimit:]...)
		b.truncated = true
		return
	}
	if overflow := len(b.data) + len(p) - runnerSetupOutputLimit; overflow > 0 {
		copy(b.data, b.data[overflow:])
		b.data = b.data[:len(b.data)-overflow]
		b.truncated = true
	}
	b.data = append(b.data, p...)
}

func redactRunnerSetupPEMLine(line []byte, hasNewline bool, inKey bool) ([]byte, bool) {
	if !inKey && !bytes.Contains(line, []byte("-----BEGIN ")) {
		return line, false
	}
	var out []byte
	rem := line
	for len(rem) > 0 {
		if inKey {
			loc := runnerSetupPEMEnd.FindIndex(rem)
			if loc == nil {
				return out, true
			}
			inKey = false
			rem = rem[loc[1]:]
			if len(rem) == 0 || (len(rem) == 1 && rem[0] == '\n') || (len(rem) == 2 && rem[0] == '\r' && rem[1] == '\n') {
				return out, false
			}
			continue
		}
		loc := runnerSetupPEMBegin.FindIndex(rem)
		if loc == nil {
			out = append(out, rem...)
			return out, false
		}
		out = append(out, rem[:loc[0]]...)
		out = append(out, "[redacted]"...)
		inKey = true
		rem = rem[loc[1]:]
		if endLoc := runnerSetupPEMEnd.FindIndex(rem); endLoc != nil {
			inKey = false
			rem = rem[endLoc[1]:]
			continue
		}
		if hasNewline {
			out = append(out, '\n')
		}
		return out, true
	}
	return out, inKey
}

func (b *runnerSetupOutput) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw := b.data
	truncated := b.truncated
	if len(b.lineBuf) > 0 {
		if b.lineOverflowed {
			truncated = true
		} else {
			tailLine, _ := redactRunnerSetupPEMLine(b.lineBuf, false, b.inPrivateKey)
			if len(tailLine) > 0 {
				combined := make([]byte, 0, len(raw)+len(tailLine))
				combined = append(combined, raw...)
				combined = append(combined, tailLine...)
				if len(combined) > runnerSetupOutputLimit {
					combined = combined[len(combined)-runnerSetupOutputLimit:]
					truncated = true
				}
				raw = combined
			}
		}
	}
	if len(raw) == 0 {
		if truncated {
			return "[output truncated]"
		}
		return ""
	}
	if truncated {
		if idx := bytes.IndexByte(raw, '\n'); idx >= 0 {
			raw = raw[idx+1:]
		} else {
			raw = nil
		}
		if len(raw) == 0 {
			return "[output truncated]"
		}
		return "[output truncated]\n" + string(raw)
	}
	return string(raw)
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
	toplevel := strings.TrimSpace(string(output))
	if toplevel == "" {
		return "", nil
	}
	resolvedTop := toplevel
	if resolved, err := filepath.EvalSymlinks(toplevel); err == nil {
		resolvedTop = filepath.Clean(resolved)
	}
	resolvedDir := dir
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		resolvedDir = filepath.Clean(resolved)
	}
	if resolvedTop == resolvedDir {
		return toplevel, nil
	}
	if rel, err := filepath.Rel(resolvedTop, resolvedDir); err == nil && filepath.IsLocal(rel) {
		if runRunnerSetupGit(ctx, toplevel, "check-ignore", "-q", "--", rel) == nil {
			return "", nil
		}
	}
	return toplevel, nil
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
		if runnerSetupPathExists(filepath.Join(workflowDir, script)) {
			return workflowDir, nil
		}
		if workdir != "" && runnerSetupPathExists(filepath.Join(workdir, script)) {
			return workdir, nil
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
