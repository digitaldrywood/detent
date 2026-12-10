package workspace

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
)

const (
	CheckoutStagingPrefix          = ".runner-checkout-"
	checkoutRetirePrefix           = ".runner-checkout-retire-"
	CheckoutIdentityFile           = "detent-runner-checkout.json"
	checkoutIdentitySchema         = 1
	defaultCheckoutRetentionBudget = 8
)

type CheckoutIdentity struct {
	Schema     int       `json:"schema"`
	ProjectID  string    `json:"project_id,omitempty"`
	Workdir    string    `json:"workdir"`
	StagingDir string    `json:"staging_dir,omitempty"`
	Repository string    `json:"repository,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

type ProjectCheckoutRetention struct {
	WorkspaceRoot    string
	ActiveWorkdirs   map[string]struct{}
	ActiveProjectIDs map[string]struct{}
	Budget           int
}

var activeCheckoutPaths = struct {
	mu     sync.Mutex
	counts map[string]int
}{counts: make(map[string]int)}

func TrackActiveCheckoutPath(paths ...string) func() {
	tracked := make([]string, 0, len(paths))
	activeCheckoutPaths.mu.Lock()
	for _, path := range paths {
		if path == "" {
			continue
		}
		key := canonicalCheckoutRetentionPath(path)
		activeCheckoutPaths.counts[key]++
		tracked = append(tracked, key)
	}
	activeCheckoutPaths.mu.Unlock()
	return func() {
		activeCheckoutPaths.mu.Lock()
		for _, key := range tracked {
			if activeCheckoutPaths.counts[key] <= 1 {
				delete(activeCheckoutPaths.counts, key)
			} else {
				activeCheckoutPaths.counts[key]--
			}
		}
		activeCheckoutPaths.mu.Unlock()
	}
}

func isActiveCheckoutPath(path string) bool {
	key := canonicalCheckoutRetentionPath(path)
	activeCheckoutPaths.mu.Lock()
	defer activeCheckoutPaths.mu.Unlock()
	return activeCheckoutPaths.counts[key] > 0
}

func WriteCheckoutStagingIdentity(stagingDir, workdir, projectID, repository string) error {
	record := CheckoutIdentity{
		Schema:     checkoutIdentitySchema,
		ProjectID:  projectID,
		Workdir:    canonicalCheckoutRetentionPath(workdir),
		StagingDir: canonicalCheckoutRetentionPath(stagingDir),
		Repository: strings.ToLower(strings.TrimSpace(repository)),
		CreatedAt:  time.Now().UTC(),
	}
	return writeCheckoutIdentityFile(filepath.Join(stagingDir, CheckoutIdentityFile), record)
}

func WriteCheckoutIdentity(checkoutDir, workdir, projectID, repository string) error {
	gitDir := filepath.Join(checkoutDir, ".git")
	info, err := os.Lstat(gitDir)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.Mkdir(gitDir, 0o700); mkErr != nil {
			return fmt.Errorf("create checkout metadata directory: %w", mkErr)
		}
	} else if err != nil {
		return fmt.Errorf("inspect checkout git directory: %w", err)
	} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("checkout git metadata is not a directory: %s", gitDir)
	}
	record := CheckoutIdentity{
		Schema:     checkoutIdentitySchema,
		ProjectID:  projectID,
		Workdir:    canonicalCheckoutRetentionPath(workdir),
		Repository: strings.ToLower(strings.TrimSpace(repository)),
		CreatedAt:  time.Now().UTC(),
	}
	return writeCheckoutIdentityFile(filepath.Join(gitDir, CheckoutIdentityFile), record)
}

func writeCheckoutIdentityFile(path string, record CheckoutIdentity) error {
	payload, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode checkout identity: %w", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("write checkout identity: %w", err)
	}
	_, writeErr := file.Write(payload)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return fmt.Errorf("persist checkout identity: %w", err)
	}
	return nil
}

type checkoutRetentionRootState struct {
	mu     sync.Mutex
	cursor string
}

var checkoutRetentionRoots = struct {
	mu     sync.Mutex
	byRoot map[string]*checkoutRetentionRootState
}{byRoot: make(map[string]*checkoutRetentionRootState)}

func checkoutRetentionStateFor(canonicalRoot string) *checkoutRetentionRootState {
	checkoutRetentionRoots.mu.Lock()
	defer checkoutRetentionRoots.mu.Unlock()
	state, ok := checkoutRetentionRoots.byRoot[canonicalRoot]
	if !ok {
		state = &checkoutRetentionRootState{}
		checkoutRetentionRoots.byRoot[canonicalRoot] = state
	}
	return state
}

func releaseCheckoutRetentionStateIfIdle(canonicalRoot string, state *checkoutRetentionRootState) {
	if state.cursor != "" {
		return
	}
	checkoutRetentionRoots.mu.Lock()
	if checkoutRetentionRoots.byRoot[canonicalRoot] == state {
		delete(checkoutRetentionRoots.byRoot, canonicalRoot)
	}
	checkoutRetentionRoots.mu.Unlock()
}

func SweepProjectCheckouts(ctx context.Context, request RetentionRequest, logger *slog.Logger) (RetentionTotals, error) {
	now := request.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if request.ProjectCheckouts == nil || strings.TrimSpace(request.ProjectCheckouts.WorkspaceRoot) == "" {
		return RetentionTotals{At: now}, nil
	}
	canonicalRoot := canonicalCheckoutRetentionPath(request.ProjectCheckouts.WorkspaceRoot)
	totals := RetentionTotals{Workdir: canonicalRoot, At: now}
	err := sweepProjectCheckouts(ctx, *request.ProjectCheckouts, workspaceProcessIDs, &totals.Clones, &totals.Staging)
	if logger != nil && (totals.Clones.Count > 0 || totals.Staging.Count > 0 || err != nil) {
		var errCount int
		if err != nil {
			errCount = 1
			if joined, ok := err.(interface{ Unwrap() []error }); ok {
				errCount = len(joined.Unwrap())
			}
		}
		logger.Info("workspace retention sweep", "workdir", canonicalRoot, "totals", totals, "errors", errCount)
	}
	return totals, err
}

func sweepProjectCheckouts(
	ctx context.Context,
	cfg ProjectCheckoutRetention,
	scanWorkspacePaths workspaceProcessScanner,
	clones *RemovalTotal,
	staging *RemovalTotal,
) (resultErr error) {
	if strings.TrimSpace(cfg.WorkspaceRoot) == "" {
		return nil
	}
	canonicalRoot := canonicalCheckoutRetentionPath(cfg.WorkspaceRoot)
	state := checkoutRetentionStateFor(canonicalRoot)
	if !state.mu.TryLock() {
		return nil
	}
	defer func() {
		releaseCheckoutRetentionStateIfIdle(canonicalRoot, state)
		state.mu.Unlock()
	}()

	root, err := os.OpenRoot(canonicalRoot)
	if errors.Is(err, os.ErrNotExist) {
		state.cursor = ""
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()

	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		state.cursor = ""
		return nil
	}

	activeWorkdirs := make(map[string]struct{}, len(cfg.ActiveWorkdirs))
	for workdir := range cfg.ActiveWorkdirs {
		if workdir != "" {
			activeWorkdirs[canonicalCheckoutRetentionPath(workdir)] = struct{}{}
		}
	}

	budget := cfg.Budget
	if budget <= 0 {
		budget = defaultCheckoutRetentionBudget
	}
	prevCursor := state.cursor
	ordered := rotateScopeCandidates(entries, prevCursor, func(entry fs.DirEntry) string { return entry.Name() })
	var lastScanned string
	stopped := false
	scanned := 0
	var failures []error

	for _, entry := range ordered {
		if scanned >= budget {
			stopped = true
			break
		}
		if ctx.Err() != nil {
			stopped = true
			failures = append(failures, ctx.Err())
			break
		}
		name := entry.Name()
		lastScanned = name
		scanned++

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
		if strings.HasPrefix(name, CheckoutStagingPrefix) {
			if err := reconcileInterruptedStaging(ctx, root, name, fullPath, activeWorkdirs, scanWorkspacePaths, staging); err != nil {
				failures = append(failures, err)
			}
			continue
		}
		if strings.HasPrefix(name, ".") {
			continue
		}
		if err := retireDetachedClone(ctx, root, canonicalRoot, name, fullPath, activeWorkdirs, cfg.ActiveProjectIDs, scanWorkspacePaths, clones); err != nil {
			failures = append(failures, err)
		}
	}

	state.cursor = nextRetentionCursor(stopped, lastScanned, prevCursor)
	return errors.Join(failures...)
}

func reconcileInterruptedStaging(
	ctx context.Context,
	root *os.Root,
	name string,
	fullPath string,
	activeWorkdirs map[string]struct{},
	scanWorkspacePaths workspaceProcessScanner,
	total *RemovalTotal,
) error {
	if isActiveCheckoutPath(fullPath) {
		return nil
	}
	if _, active := activeWorkdirs[fullPath]; active {
		return nil
	}
	checkoutSubdir := filepath.Join(fullPath, "checkout")
	if isActiveCheckoutPath(checkoutSubdir) {
		return nil
	}
	if _, active := activeWorkdirs[checkoutSubdir]; active {
		return nil
	}
	if _, ok := readVerifiedStagingIdentity(root, name, fullPath); !ok {
		return nil
	}
	pids, err := scanOwnedWorkspaceProcessIDs(ctx, fullPath, scanWorkspacePaths)
	if err != nil {
		return fmt.Errorf("scan processes for interrupted staging %s: %w", name, err)
	}
	if len(pids) > 0 {
		return nil
	}
	if hasWorktreeEntries(filepath.Join(checkoutSubdir, ".git", "worktrees")) || hasWorktreeEntries(filepath.Join(fullPath, ".git", "worktrees")) {
		return nil
	}
	return removeRetentionPath(root, name, total)
}

func retireDetachedClone(
	ctx context.Context,
	root *os.Root,
	canonicalRoot string,
	name string,
	fullPath string,
	activeWorkdirs map[string]struct{},
	activeProjectIDs map[string]struct{},
	scanWorkspacePaths workspaceProcessScanner,
	total *RemovalTotal,
) error {
	if isActiveCheckoutPath(fullPath) {
		return nil
	}
	if _, active := activeWorkdirs[fullPath]; active {
		return nil
	}
	identity, ok := readVerifiedCheckoutIdentity(root, name, fullPath)
	if !ok {
		return nil
	}
	if identity.ProjectID != "" {
		if _, active := activeProjectIDs[identity.ProjectID]; active {
			return nil
		}
	}

	commonDir, release, err := AcquireSourceCommonDirLock(ctx, fullPath)
	if err != nil {
		return nil
	}
	defer release()

	expectedGitDir := canonicalCheckoutRetentionPath(filepath.Join(fullPath, ".git"))
	if commonDir != expectedGitDir {
		return nil
	}
	if isActiveCheckoutPath(fullPath) {
		return nil
	}
	if !checkoutRepositoryMatches(ctx, canonicalRoot, fullPath, identity.Repository) {
		return nil
	}
	if !checkoutSafeToRetire(ctx, canonicalRoot, fullPath, scanWorkspacePaths) {
		return nil
	}

	size, err := retentionBytesWritable(root, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("measure retired checkout %s: %w", name, err)
	}
	retireName, err := newCheckoutRetireName()
	if err != nil {
		return fmt.Errorf("allocate retire staging name for %s: %w", name, err)
	}
	releaseRetire := TrackActiveCheckoutPath(filepath.Join(canonicalRoot, retireName))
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

func readVerifiedStagingIdentity(root *os.Root, name, canonicalPath string) (CheckoutIdentity, bool) {
	markerRel := filepath.Join(name, CheckoutIdentityFile)
	markerInfo, err := root.Lstat(markerRel)
	if err != nil || !markerInfo.Mode().IsRegular() {
		return CheckoutIdentity{}, false
	}
	raw, err := root.ReadFile(markerRel)
	if err != nil {
		return CheckoutIdentity{}, false
	}
	var identity CheckoutIdentity
	if err := json.Unmarshal(raw, &identity); err != nil {
		return CheckoutIdentity{}, false
	}
	if identity.Schema != checkoutIdentitySchema || identity.StagingDir == "" || identity.Workdir == "" {
		return CheckoutIdentity{}, false
	}
	if canonicalCheckoutRetentionPath(identity.StagingDir) != canonicalPath {
		return CheckoutIdentity{}, false
	}
	return identity, true
}

func readVerifiedCheckoutIdentity(root *os.Root, name, canonicalPath string) (CheckoutIdentity, bool) {
	gitRel := filepath.Join(name, ".git")
	gitInfo, err := root.Lstat(gitRel)
	if err != nil || !gitInfo.IsDir() || gitInfo.Mode()&os.ModeSymlink != 0 {
		return CheckoutIdentity{}, false
	}
	markerRel := filepath.Join(gitRel, CheckoutIdentityFile)
	markerInfo, err := root.Lstat(markerRel)
	if err != nil || !markerInfo.Mode().IsRegular() {
		return CheckoutIdentity{}, false
	}
	raw, err := root.ReadFile(markerRel)
	if err != nil {
		return CheckoutIdentity{}, false
	}
	var identity CheckoutIdentity
	if err := json.Unmarshal(raw, &identity); err != nil {
		return CheckoutIdentity{}, false
	}
	if identity.Schema != checkoutIdentitySchema || identity.Workdir == "" {
		return CheckoutIdentity{}, false
	}
	if canonicalCheckoutRetentionPath(identity.Workdir) != canonicalPath {
		return CheckoutIdentity{}, false
	}
	return identity, true
}

func checkoutRepositoryMatches(ctx context.Context, ceiling, fullPath, expectedRepo string) bool {
	if expectedRepo == "" {
		return true
	}
	out, err := runCheckoutRetentionGit(ctx, ceiling, fullPath, "config", "--get", "remote.origin.url")
	if err != nil {
		return false
	}
	linked, _ := checkoutGitHubRepositoryFromRemoteURL(strings.TrimSpace(out))
	return linked != "" && strings.EqualFold(linked, expectedRepo)
}

func checkoutGitHubRepositoryFromRemoteURL(remote string) (string, bool) {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return "", false
	}
	clean := func(path string) (string, bool) {
		path = strings.TrimSpace(strings.TrimSuffix(path, ".git"))
		parts := strings.Split(path, "/")
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			return "", false
		}
		return strings.TrimSpace(parts[0]) + "/" + strings.TrimSpace(parts[1]), true
	}
	if after, ok := strings.CutPrefix(remote, "git@github.com:"); ok {
		return clean(after)
	}
	if parsed, err := url.Parse(remote); err == nil && strings.EqualFold(parsed.Hostname(), "github.com") {
		return clean(strings.TrimPrefix(parsed.Path, "/"))
	}
	return "", false
}

func checkoutSafeToRetire(ctx context.Context, ceiling, fullPath string, scanWorkspacePaths workspaceProcessScanner) bool {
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
	if hasCheckoutLandingRecords(gitDir) {
		return false
	}
	if hasInProgressGitState(gitDir) {
		return false
	}
	status, err := runCheckoutRetentionGit(ctx, ceiling, fullPath, "status", "--porcelain", "--untracked-files=all", "--ignored")
	if err != nil || strings.TrimSpace(status) != "" {
		return false
	}
	if _, err := runCheckoutRetentionGit(ctx, ceiling, fullPath, "rev-parse", "--verify", "--quiet", "refs/stash"); err == nil {
		return false
	}
	heads, err := runCheckoutRetentionGit(ctx, ceiling, fullPath, "for-each-ref", "--format=%(refname)", "refs/heads/")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(heads, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "refs/heads/detent/") {
			return false
		}
	}
	remotes, err := runCheckoutRetentionGit(ctx, ceiling, fullPath, "for-each-ref", "--count=1", "--format=%(refname)", "refs/remotes/")
	if err != nil || strings.TrimSpace(remotes) == "" {
		return false
	}
	unpushed, err := runCheckoutRetentionGit(ctx, ceiling, fullPath, "rev-list", "--count", "HEAD", "--all", "--not", "--remotes")
	if err != nil || strings.TrimSpace(unpushed) != "0" {
		return false
	}
	pids, err := scanOwnedWorkspaceProcessIDs(ctx, fullPath, scanWorkspacePaths)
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
	out, err := runCheckoutRetentionGit(ctx, ceiling, fullPath, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return false
	}
	var worktrees []string
	for _, field := range strings.Split(out, "\x00") {
		if path, ok := strings.CutPrefix(field, "worktree "); ok {
			worktrees = append(worktrees, path)
		}
	}
	return len(worktrees) == 1 && canonicalCheckoutRetentionPath(worktrees[0]) == fullPath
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

func hasCheckoutLandingRecords(gitDir string) bool {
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

func runCheckoutRetentionGit(ctx context.Context, ceiling, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git")
	cmd.Args = append(cmd.Args, args...)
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

func newCheckoutRetireName() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return checkoutRetirePrefix + hex.EncodeToString(raw[:]), nil
}

func removeCheckoutTree(root *os.Root, name string) error {
	if err := root.RemoveAll(name); err != nil {
		if chmodErr := makeRetentionTreeWritable(root, name); chmodErr != nil && !errors.Is(chmodErr, fs.ErrNotExist) {
			return errors.Join(err, chmodErr)
		}
		if retryErr := root.RemoveAll(name); retryErr != nil && !errors.Is(retryErr, fs.ErrNotExist) {
			return retryErr
		}
	}
	return nil
}

func canonicalCheckoutRetentionPath(path string) string {
	clean := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	parent := filepath.Dir(clean)
	if parent != clean {
		if resolvedParent, err := filepath.EvalSymlinks(parent); err == nil {
			return filepath.Join(filepath.Clean(resolvedParent), filepath.Base(clean))
		}
	}
	return clean
}
