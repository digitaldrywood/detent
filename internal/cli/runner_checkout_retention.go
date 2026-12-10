package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/hookproc"
)

const defaultRunnerCheckoutRetentionBudget = 8

type runnerCheckoutRetentionReport struct {
	WorkspaceRoot string                 `json:"workspace_root"`
	At            time.Time              `json:"at"`
	Scanned       int                    `json:"scanned"`
	Clones        workspace.RemovalTotal `json:"clones"`
	Staging       workspace.RemovalTotal `json:"staging"`
}

func (r runnerCheckoutRetentionReport) totalBytes() int64 {
	return r.Clones.Bytes + r.Staging.Bytes
}

func (r runnerCheckoutRetentionReport) totalCount() int {
	return r.Clones.Count + r.Staging.Count
}

type runnerCheckoutRetentionRequest struct {
	Now              time.Time
	WorkspaceRoot    string
	ActiveWorkdirs   map[string]struct{}
	ActiveProjectIDs map[string]struct{}
	Logger           *slog.Logger
	ProcessScanner   hookproc.Scanner
}

type runnerCheckoutRetention struct {
	mu         sync.Mutex
	budget     int
	scan       *os.File
	scanRoot   string
	lastReport runnerCheckoutRetentionReport
}

func (r *runnerCheckoutRetention) sweep(ctx context.Context, req runnerCheckoutRetentionRequest) (runnerCheckoutRetentionReport, error) {
	if req.WorkspaceRoot == "" {
		return runnerCheckoutRetentionReport{}, nil
	}
	if !r.mu.TryLock() {
		return runnerCheckoutRetentionReport{}, nil
	}
	defer r.mu.Unlock()

	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	canonicalRoot := canonicalCheckoutPath(req.WorkspaceRoot)
	report := runnerCheckoutRetentionReport{WorkspaceRoot: canonicalRoot, At: now}

	entries, err := r.nextEntriesLocked(canonicalRoot)
	if err != nil {
		return report, err
	}
	if len(entries) == 0 {
		r.lastReport = report
		return report, nil
	}

	root, err := os.OpenRoot(canonicalRoot)
	if errors.Is(err, os.ErrNotExist) {
		r.lastReport = report
		return report, nil
	}
	if err != nil {
		return report, err
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil && req.Logger != nil {
			req.Logger.Warn("close runner checkout retention root", "workspace_root", canonicalRoot, "error", closeErr)
		}
	}()

	scanner := req.ProcessScanner
	if scanner == nil {
		scanner = hookproc.ProcessIDs
	}

	var failures []error
	for _, entry := range entries {
		if ctx.Err() != nil {
			failures = append(failures, ctx.Err())
			break
		}
		name := entry.Name()
		report.Scanned++
		info, statErr := root.Lstat(name)
		if errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		if statErr != nil {
			failures = append(failures, statErr)
			continue
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		fullPath := filepath.Join(canonicalRoot, name)
		if strings.HasPrefix(name, runnerCheckoutStagingPrefix) {
			if err := r.reconcileStaging(ctx, root, name, fullPath, scanner, &report.Staging); err != nil {
				failures = append(failures, err)
			}
			continue
		}
		if strings.HasPrefix(name, ".") {
			continue
		}
		if err := r.retireClone(ctx, root, canonicalRoot, name, fullPath, req, scanner, &report.Clones); err != nil {
			failures = append(failures, err)
		}
	}

	r.lastReport = report
	if req.Logger != nil && (report.totalCount() > 0 || len(failures) > 0) {
		req.Logger.Info("runner checkout retention sweep",
			"workspace_root", canonicalRoot,
			"scanned", report.Scanned,
			"clones_removed", report.Clones.Count,
			"clones_bytes_reclaimed", report.Clones.Bytes,
			"staging_removed", report.Staging.Count,
			"staging_bytes_reclaimed", report.Staging.Bytes,
			"bytes_reclaimed", report.totalBytes(),
			"errors", len(failures),
		)
	}
	if len(failures) > 0 {
		err = errors.Join(failures...)
		if req.Logger != nil {
			req.Logger.Warn("runner checkout retention failed", "workspace_root", canonicalRoot, "error", err)
		}
		return report, err
	}
	return report, nil
}

func (r *runnerCheckoutRetention) last() runnerCheckoutRetentionReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastReport
}

func (r *runnerCheckoutRetention) close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closeScanLocked()
}

func (r *runnerCheckoutRetention) closeScanLocked() error {
	if r.scan == nil {
		return nil
	}
	err := r.scan.Close()
	r.scan = nil
	r.scanRoot = ""
	return err
}

func (r *runnerCheckoutRetention) nextEntriesLocked(canonicalRoot string) ([]os.DirEntry, error) {
	budget := r.budget
	if budget <= 0 {
		budget = defaultRunnerCheckoutRetentionBudget
	}
	if r.scan != nil && r.scanRoot != canonicalRoot {
		if err := r.closeScanLocked(); err != nil {
			return nil, err
		}
	}
	if r.scan == nil {
		dir, err := os.Open(canonicalRoot)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		r.scan = dir
		r.scanRoot = canonicalRoot
	}
	entries, err := r.scan.ReadDir(budget)
	if errors.Is(err, io.EOF) {
		return entries, r.closeScanLocked()
	}
	if err != nil {
		return nil, errors.Join(err, r.closeScanLocked())
	}
	if len(entries) < budget {
		return entries, r.closeScanLocked()
	}
	return entries, nil
}

func (r *runnerCheckoutRetention) reconcileStaging(
	ctx context.Context,
	root *os.Root,
	name string,
	fullPath string,
	scanner hookproc.Scanner,
	total *workspace.RemovalTotal,
) error {
	if isRunnerCheckoutPathActive(fullPath) {
		return nil
	}
	pids, err := hookproc.ScanOwned(ctx, fullPath, scanner)
	if err != nil {
		return fmt.Errorf("scan processes for interrupted staging %s: %w", name, err)
	}
	if len(pids) > 0 {
		return nil
	}
	if hasWorktreeEntries(filepath.Join(fullPath, ".git", "worktrees")) {
		return nil
	}
	return removeCheckoutDir(root, name, total)
}

func (r *runnerCheckoutRetention) retireClone(
	ctx context.Context,
	root *os.Root,
	canonicalRoot string,
	name string,
	fullPath string,
	req runnerCheckoutRetentionRequest,
	scanner hookproc.Scanner,
	total *workspace.RemovalTotal,
) error {
	if isRunnerCheckoutPathActive(fullPath) {
		return nil
	}
	if _, active := req.ActiveWorkdirs[fullPath]; active {
		return nil
	}
	identity, ok := readVerifiedCheckoutIdentity(root, name, fullPath)
	if !ok {
		return nil
	}
	if identity.ProjectID != "" {
		if _, active := req.ActiveProjectIDs[identity.ProjectID]; active {
			return nil
		}
	}

	commonDir, release, err := workspace.AcquireSourceCommonDirLock(ctx, fullPath)
	if err != nil {
		return nil
	}
	defer release()

	expectedGitDir := canonicalCheckoutPath(filepath.Join(fullPath, ".git"))
	if commonDir != expectedGitDir {
		return nil
	}
	if isRunnerCheckoutPathActive(fullPath) {
		return nil
	}
	if !checkoutRepositoryMatches(ctx, canonicalRoot, fullPath, identity.Repository) {
		return nil
	}
	if !checkoutSafeToRetire(ctx, canonicalRoot, fullPath, scanner) {
		return nil
	}

	size, err := checkoutDirBytesWritable(root, name)
	if err != nil {
		return fmt.Errorf("measure retired checkout %s: %w", name, err)
	}
	retireName, err := newRunnerCheckoutRetireName()
	if err != nil {
		return fmt.Errorf("allocate retire staging name for %s: %w", name, err)
	}
	releaseRetire := trackRunnerCheckoutPath(filepath.Join(canonicalRoot, retireName))
	defer releaseRetire()

	if err := root.Rename(name, retireName); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stage retired checkout %s: %w", name, err)
	}
	if err := removeCheckoutTree(root, retireName); err != nil {
		return fmt.Errorf("remove retired checkout %s: %w", name, err)
	}
	total.Count++
	total.Bytes += size
	return nil
}

func readVerifiedCheckoutIdentity(root *os.Root, name, canonicalPath string) (runnerCheckoutIdentity, bool) {
	gitRel := filepath.Join(name, ".git")
	gitInfo, err := root.Lstat(gitRel)
	if err != nil || !gitInfo.IsDir() || gitInfo.Mode()&os.ModeSymlink != 0 {
		return runnerCheckoutIdentity{}, false
	}
	markerRel := filepath.Join(gitRel, runnerCheckoutIdentityFile)
	markerInfo, err := root.Lstat(markerRel)
	if err != nil || !markerInfo.Mode().IsRegular() {
		return runnerCheckoutIdentity{}, false
	}
	raw, err := root.ReadFile(markerRel)
	if err != nil {
		return runnerCheckoutIdentity{}, false
	}
	var identity runnerCheckoutIdentity
	if err := json.Unmarshal(raw, &identity); err != nil {
		return runnerCheckoutIdentity{}, false
	}
	if identity.Schema != runnerCheckoutIdentitySchema || identity.Workdir == "" {
		return runnerCheckoutIdentity{}, false
	}
	if canonicalCheckoutPath(identity.Workdir) != canonicalPath {
		return runnerCheckoutIdentity{}, false
	}
	return identity, true
}

func checkoutRepositoryMatches(ctx context.Context, ceiling, fullPath, expectedRepo string) bool {
	if expectedRepo == "" {
		return true
	}
	out, err := runCheckoutGit(ctx, ceiling, fullPath, "config", "--get", "remote.origin.url")
	if err != nil {
		return false
	}
	linked, _ := doctorGitHubRepositoryFromRemoteURL(strings.TrimSpace(out))
	return linked != "" && strings.EqualFold(linked, expectedRepo)
}

func checkoutSafeToRetire(ctx context.Context, ceiling, fullPath string, scanner hookproc.Scanner) bool {
	gitDir := filepath.Join(fullPath, ".git")
	if hasWorktreeEntries(filepath.Join(gitDir, "worktrees")) {
		return false
	}
	if !hasOnlyMainWorktree(ctx, ceiling, fullPath) {
		return false
	}
	if hasDependentWorkspaces(filepath.Join(fullPath, ".detent", "workspaces")) {
		return false
	}
	if hasLandingRecords(gitDir) {
		return false
	}
	if hasInProgressGitState(gitDir) {
		return false
	}
	status, err := runCheckoutGit(ctx, ceiling, fullPath, "status", "--porcelain", "--untracked-files=all")
	if err != nil || strings.TrimSpace(status) != "" {
		return false
	}
	if _, err := runCheckoutGit(ctx, ceiling, fullPath, "rev-parse", "--verify", "--quiet", "refs/stash"); err == nil {
		return false
	}
	heads, err := runCheckoutGit(ctx, ceiling, fullPath, "for-each-ref", "--format=%(refname)", "refs/heads/")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(heads, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "refs/heads/detent/") {
			return false
		}
	}
	remotes, err := runCheckoutGit(ctx, ceiling, fullPath, "for-each-ref", "--count=1", "--format=%(refname)", "refs/remotes/")
	if err != nil || strings.TrimSpace(remotes) == "" {
		return false
	}
	unpushed, err := runCheckoutGit(ctx, ceiling, fullPath, "rev-list", "--count", "HEAD", "--branches", "--not", "--remotes")
	if err != nil || strings.TrimSpace(unpushed) != "0" {
		return false
	}
	pids, err := hookproc.ScanOwned(ctx, fullPath, scanner)
	if err != nil || len(pids) > 0 {
		return false
	}
	return true
}

func hasWorktreeEntries(worktreesDir string) bool {
	entries, err := os.ReadDir(worktreesDir)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	return len(entries) > 0
}

func hasOnlyMainWorktree(ctx context.Context, ceiling, fullPath string) bool {
	out, err := runCheckoutGit(ctx, ceiling, fullPath, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return false
	}
	var worktrees []string
	for _, field := range strings.Split(out, "\x00") {
		if path, ok := strings.CutPrefix(field, "worktree "); ok {
			worktrees = append(worktrees, path)
		}
	}
	return len(worktrees) == 1 && canonicalCheckoutPath(worktrees[0]) == fullPath
}

func hasDependentWorkspaces(workspacesDir string) bool {
	entries, err := os.ReadDir(workspacesDir)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	for _, entry := range entries {
		if entry.Name() != ".detent" {
			return true
		}
	}
	ownershipDir := filepath.Join(workspacesDir, ".detent", "cleanup-ownership")
	records, err := os.ReadDir(ownershipDir)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	return len(records) > 0
}

func hasLandingRecords(gitDir string) bool {
	entries, err := os.ReadDir(gitDir)
	if err != nil {
		return true
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "detent-landing.json" || strings.HasPrefix(name, "detent-landing-") {
			return true
		}
	}
	return false
}

func hasInProgressGitState(gitDir string) bool {
	for _, marker := range []string{"rebase-merge", "rebase-apply", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_LOG"} {
		if _, err := os.Lstat(filepath.Join(gitDir, marker)); err == nil || !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

func runCheckoutGit(ctx context.Context, ceiling, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never",
		"GIT_CEILING_DIRECTORIES="+ceiling,
	)
	procgroup.Configure(ctx, cmd)
	cmd.WaitDelay = time.Second
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return stdout.String(), nil
}

func newRunnerCheckoutRetireName() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return runnerCheckoutRetirePrefix + hex.EncodeToString(raw[:]), nil
}

func removeCheckoutDir(root *os.Root, name string, total *workspace.RemovalTotal) error {
	size, err := checkoutDirBytesWritable(root, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := removeCheckoutTree(root, name); err != nil {
		return err
	}
	total.Count++
	total.Bytes += size
	return nil
}

func removeCheckoutTree(root *os.Root, name string) error {
	if err := root.RemoveAll(name); err != nil {
		if chmodErr := makeCheckoutTreeWritable(root, name); chmodErr != nil && !errors.Is(chmodErr, fs.ErrNotExist) {
			return errors.Join(err, chmodErr)
		}
		if retryErr := root.RemoveAll(name); retryErr != nil && !errors.Is(retryErr, fs.ErrNotExist) {
			return retryErr
		}
	}
	return nil
}

func checkoutDirBytesWritable(root *os.Root, name string) (int64, error) {
	size, err := checkoutDirBytes(root, name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		if chmodErr := makeCheckoutTreeWritable(root, name); chmodErr == nil {
			size, err = checkoutDirBytes(root, name)
		}
	}
	return size, err
}

func checkoutDirBytes(root *os.Root, name string) (int64, error) {
	var total int64
	err := fs.WalkDir(root.FS(), filepath.ToSlash(name), func(entryPath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}

func makeCheckoutTreeWritable(root *os.Root, name string) error {
	return fs.WalkDir(root.FS(), filepath.ToSlash(name), func(entryPath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrPermission) {
				_ = root.Chmod(filepath.FromSlash(entryPath), 0o700)
			}
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			return root.Chmod(filepath.FromSlash(entryPath), 0o700)
		}
		return root.Chmod(filepath.FromSlash(entryPath), 0o600)
	})
}
