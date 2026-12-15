package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/internal/workpath"
)

const (
	maxAttemptRetentionScans    = 32
	retentionFailureBaseBackoff = 5 * time.Minute
	retentionFailureMaxBackoff  = time.Hour
)

// RetentionRequest supplies authoritative tracker and process ownership evidence.
// Missing or failed evidence never authorizes deleting a workspace or scratch.
type RetentionRequest struct {
	Now              time.Time
	Organization     string
	Project          string
	Active           []Issue
	ActivePaths      []string
	Completed        func(context.Context, []Issue) (map[string]time.Time, error)
	ScratchState     func(context.Context, string) (registered, terminal bool, err error)
	ProjectCheckouts *ProjectCheckoutRetention
}

type RemovalTotal struct {
	Count int   `json:"count"`
	Bytes int64 `json:"bytes"`
}

type RetentionTotals struct {
	Workdir    string       `json:"workdir"`
	At         time.Time    `json:"at"`
	Workspaces RemovalTotal `json:"workspaces"`
	Quarantine RemovalTotal `json:"quarantine"`
	HookLogs   RemovalTotal `json:"hook_logs"`
	Attempts   RemovalTotal `json:"attempts"`
	Ownership  RemovalTotal `json:"ownership"`
	Landing    RemovalTotal `json:"landing"`
	Clones     RemovalTotal `json:"clones,omitempty"`
	Staging    RemovalTotal `json:"staging,omitempty"`
	Scanned    int          `json:"scanned,omitempty"`
}

type RetentionSweeper interface {
	SweepRetention(context.Context, RetentionRequest) (RetentionTotals, error)
}

func (l *LocalGit) SweepRetention(ctx context.Context, request RetentionRequest) (RetentionTotals, error) {
	totals := RetentionTotals{Workdir: l.root, At: request.Now}
	root, err := os.OpenRoot(l.root)
	if err != nil {
		return totals, err
	}
	defer l.closeRetentionRoot(root)
	if err := retentionDirectory(root, ".detent"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return totals, err
	}
	var failures []error
	recordError := func(err error) {
		if err != nil {
			failures = append(failures, err)
		}
	}
	active := map[string]bool{}
	activeAttemptScopes := map[string]bool{}
	activeForeignIssueIDs := map[string]bool{}
	activeForeignIdentifiers := map[string]bool{}
	for _, issue := range request.Active {
		active[issueKey(issue)] = true
		active[legacyIssueKey(issue)] = true
		if scope := issue.AttemptWorkspace.Key(); scope != "" {
			activeAttemptScopes[scope] = true
		} else if issue.CleanupInUse {
			if issue.ID != "" {
				activeForeignIssueIDs[issue.ID] = true
			}
			if issue.Identifier != "" {
				activeForeignIdentifiers[issue.Identifier] = true
			}
		}
	}
	for _, path := range request.ActivePaths {
		base := filepath.Base(filepath.Clean(path))
		if trimmed, ok := stripLandingWorktreePrefix(base); ok {
			base = trimmed
		}
		if scope, _ := splitCheckoutIssueKey(base); scope != "" {
			activeAttemptScopes[scope] = true
		} else if trimmed, ok := strings.CutSuffix(base, "-execution"); ok && workpath.ValidAttemptScope(trimmed, request.Organization, request.Project) {
			activeAttemptScopes[trimmed] = true
		}
	}
	attemptScoped := workpath.AttemptScopePrefix(request.Organization, request.Project) != ""
	entries, err := os.ReadDir(filepath.Join(l.root, cleanupOwnershipRegistryDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		recordError(err)
	}
	var records []cleanupOwnershipRecord
	var issues []Issue
	type attemptCandidate struct {
		relativePath string
		fullPath     string
		scope        string
		record       *cleanupOwnershipRecord
	}
	attemptByPath := map[string]attemptCandidate{}
	checkoutCountByScope := map[string]int{}
	countedCheckouts := map[string]bool{}
	for _, entry := range entries {
		relative := filepath.Join(cleanupOwnershipRegistryDir, entry.Name())
		record, err := l.readOwnershipRecord(relative)
		if err != nil || !l.validOwnershipRecord(ctx, relative, record) {
			continue
		}
		relativePath, err := filepath.Rel(l.root, record.Path)
		if err != nil {
			recordError(err)
			continue
		}
		if record.requiresAttemptOwner() {
			if !attemptScoped {
				continue
			}
			scope, _ := splitCheckoutIssueKey(record.Key)
			if !workpath.ValidAttemptScope(scope, request.Organization, request.Project) {
				continue
			}
			if (record.IssueID != "" && activeForeignIssueIDs[record.IssueID]) || (record.Identifier != "" && activeForeignIdentifiers[record.Identifier]) {
				activeAttemptScopes[scope] = true
				continue
			}
			if _, err := root.Lstat(relativePath); errors.Is(err, fs.ErrNotExist) {
				if !record.CleanupStarted && record.StagedRetirePath == "" {
					recordError(removeRetentionPath(root, relative, &totals.Ownership))
					continue
				}
			} else if err != nil {
				activeAttemptScopes[scope] = true
				recordError(err)
				continue
			}
			if activeAttemptScopes[scope] || nativeOwnershipActive(record, request.Active) || sessionHeld(record.Path) {
				activeAttemptScopes[scope] = true
				continue
			}
			rec := record
			attemptByPath[relativePath] = attemptCandidate{relativePath: relativePath, fullPath: record.Path, scope: scope, record: &rec}
			continue
		}
		if _, err := root.Lstat(relativePath); errors.Is(err, fs.ErrNotExist) {
			if !record.CleanupStarted && record.StagedRetirePath == "" {
				recordError(removeRetentionPath(root, relative, &totals.Ownership))
				continue
			}
		} else if err != nil {
			recordError(err)
			continue
		}
		if active[record.Key] || nativeOwnershipActive(record, request.Active) {
			continue
		}
		if record.inRetryBackoff(request.Now) {
			continue
		}
		records = append(records, record)
		issues = append(issues, Issue{ProjectID: record.ProjectID, ID: record.IssueID, Identifier: record.Identifier})
	}
	var execCandidates []struct{ name, scope string }
	if attemptScoped {
		rootEntries, err := fs.ReadDir(root.FS(), ".")
		if err != nil {
			recordError(err)
		}
		for _, entry := range rootEntries {
			if !entry.IsDir() {
				continue
			}
			name := entry.Name()
			if scope, _ := splitCheckoutIssueKey(name); workpath.ValidAttemptScope(scope, request.Organization, request.Project) {
				checkoutCountByScope[scope]++
				countedCheckouts[name] = true
				fullPath := filepath.Join(l.root, name)
				if activeAttemptScopes[scope] || sessionHeld(fullPath) {
					activeAttemptScopes[scope] = true
					continue
				}
				if _, exists := attemptByPath[name]; !exists {
					attemptByPath[name] = attemptCandidate{relativePath: name, fullPath: fullPath, scope: scope}
				}
				continue
			}
			if scope, ok := strings.CutSuffix(name, "-execution"); ok && workpath.ValidAttemptScope(scope, request.Organization, request.Project) {
				execCandidates = append(execCandidates, struct{ name, scope string }{name: name, scope: scope})
			}
		}
	}
	attemptRecords := make([]attemptCandidate, 0, len(attemptByPath))
	for _, candidate := range attemptByPath {
		attemptRecords = append(attemptRecords, candidate)
	}
	checkoutScans := maxAttemptRetentionScans / 2
	checkoutCursor, execCursorBefore := l.getAttemptRetentionCursors()
	attemptRecords = rotateScopeCandidates(attemptRecords, checkoutCursor, func(c attemptCandidate) string { return c.scope })
	var lastScannedScope string
	attemptBudgetStopped := false
	for _, item := range attemptRecords {
		if checkoutScans <= 0 || cleanupBatchExhausted(ctx) {
			attemptBudgetStopped = true
			break
		}
		if activeAttemptScopes[item.scope] {
			continue
		}
		if item.record != nil && item.record.inRetryBackoff(request.Now) {
			activeAttemptScopes[item.scope] = true
			continue
		}
		execPath := filepath.Join(l.root, item.scope+"-execution")
		release, ok := l.acquireAttemptScopeCleanup(item.fullPath, execPath)
		if !ok {
			activeAttemptScopes[item.scope] = true
			continue
		}
		live, exhausted, scanErr := l.attemptScopeBusy(ctx, &checkoutScans, item.fullPath, execPath)
		if scanErr != nil {
			release()
			lastScannedScope = item.scope
			activeAttemptScopes[item.scope] = true
			recordError(scanErr)
			continue
		}
		if exhausted {
			release()
			activeAttemptScopes[item.scope] = true
			attemptBudgetStopped = true
			break
		}
		lastScannedScope = item.scope
		if live {
			release()
			activeAttemptScopes[item.scope] = true
			continue
		}
		removed, removeErr := l.removeExpiredWorkspaceLocked(ctx, root, item.fullPath, item.record, true, request, &totals.Workspaces, &totals.Attempts, &totals.Ownership)
		release()
		if removed && countedCheckouts[item.relativePath] {
			checkoutCountByScope[item.scope]--
		}
		if !removed || removeErr != nil {
			activeAttemptScopes[item.scope] = true
		}
		recordError(removeErr)
	}
	if len(issues) > 0 && request.Completed != nil {
		completed, err := request.Completed(ctx, issues)
		recordError(err)
		if err == nil {
			completedCursorBefore := l.getCompletedRetentionCursor()
			records = rotateScopeCandidates(records, completedCursorBefore, func(r cleanupOwnershipRecord) string { return r.Path })
			completedScans := maxAttemptRetentionScans
			var lastCompletedPath string
			completedStopped := false
			for _, record := range records {
				if completedScans <= 0 || cleanupBatchExhausted(ctx) {
					completedStopped = true
					break
				}
				since, ok := completed[record.IssueID]
				if !ok || since.IsZero() || request.Now.Before(since.Add(time.Hour)) {
					continue
				}
				completedScans--
				lastCompletedPath = record.Path
				pids, err := scanOwnedWorkspaceProcessIDs(ctx, record.Path, l.scanWorkspacePaths)
				if err != nil {
					recordError(err)
					continue
				}
				if len(pids) > 0 {
					continue
				}
				_, removeErr := l.removeExpiredWorkspace(ctx, root, record, request, &totals.Workspaces, &totals.Attempts, &totals.Ownership)
				recordError(removeErr)
			}
			l.setCompletedRetentionCursor(nextRetentionCursor(completedStopped, lastCompletedPath, completedCursorBefore))
		}
	}
	recordError(l.sweepQuarantine(ctx, root, request.Now, &totals.Quarantine))
	recordError(sweepHookLogs(root, request.Now, &totals.HookLogs))
	if !cleanupBatchExhausted(ctx) {
		recordError(l.sweepAttempts(ctx, root, request, &totals.Attempts))
	}
	if attemptScoped {
		execScans := (maxAttemptRetentionScans - maxAttemptRetentionScans/2) + checkoutScans
		execStopped, execCursorAfter, execErr := l.sweepAttemptExecutionDirs(ctx, root, execCandidates, checkoutCountByScope, activeAttemptScopes, execCursorBefore, &execScans, &totals.Attempts)
		recordError(execErr)
		l.setAttemptRetentionCursors(
			nextRetentionCursor(attemptBudgetStopped, lastScannedScope, checkoutCursor),
			nextRetentionCursor(execStopped, execCursorAfter, execCursorBefore),
		)
	}
	recordError(l.sweepLanding(ctx, root, request, attemptScoped, activeAttemptScopes, &totals.Landing))
	if request.ProjectCheckouts != nil {
		recordError(sweepProjectCheckouts(ctx, *request.ProjectCheckouts, l.scanWorkspacePaths, &totals.Clones, &totals.Staging, &totals.Scanned))
	}
	recordError(l.maintainSourceRepo(ctx, request.Now))
	l.logger.Info("workspace retention sweep", "workdir", l.root, "totals", totals, "errors", len(failures))
	return totals, errors.Join(failures...)
}

func (l *LocalGit) acquireAttemptScopeCleanup(paths ...string) (func(), bool) {
	seen := make(map[string]struct{}, len(paths))
	releases := make([]func(), 0, len(paths))
	releaseAll := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for _, path := range paths {
		if path == "" {
			continue
		}
		clean := filepath.Clean(path)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		wtRelease, ok := tryAcquireWorktreeOperation(clean)
		if !ok {
			releaseAll()
			return nil, false
		}
		releases = append(releases, wtRelease)
		release, ok := l.uses.TryCleanup(clean)
		if !ok {
			releaseAll()
			return nil, false
		}
		releases = append(releases, release)
		execRelease, ok := executionUses.TryCleanup(clean)
		if !ok {
			releaseAll()
			return nil, false
		}
		releases = append(releases, execRelease)
		sessionRelease, ok := openSessions.TryCleanup(clean)
		if !ok {
			releaseAll()
			return nil, false
		}
		releases = append(releases, sessionRelease)
	}
	return releaseAll, true
}

const quarantineTimestampFormat = "20060102T150405.000000000Z"

func (l *LocalGit) getAttemptRetentionCursors() (string, string) {
	l.retentionCursorMu.Lock()
	defer l.retentionCursorMu.Unlock()
	return l.attemptCheckoutCursor, l.attemptExecCursor
}

func (l *LocalGit) setAttemptRetentionCursors(checkoutCursor, execCursor string) {
	l.retentionCursorMu.Lock()
	l.attemptCheckoutCursor = checkoutCursor
	l.attemptExecCursor = execCursor
	l.retentionCursorMu.Unlock()
}

func (l *LocalGit) attemptScopeBusy(ctx context.Context, remainingScans *int, paths ...string) (bool, bool, error) {
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return true, false, err
		}
		if *remainingScans <= 0 {
			return true, true, nil
		}
		*remainingScans--
		pids, err := scanOwnedWorkspaceProcessIDs(ctx, path, l.scanWorkspacePaths)
		if err != nil {
			return true, false, err
		}
		if len(pids) > 0 {
			return true, false, nil
		}
	}
	return false, false, nil
}

func rotateScopeCandidates[T any](items []T, cursor string, scope func(T) string) []T {
	sort.Slice(items, func(i, j int) bool { return scope(items[i]) < scope(items[j]) })
	if cursor != "" && len(items) > 1 {
		if pivot := sort.Search(len(items), func(i int) bool { return scope(items[i]) > cursor }); pivot > 0 && pivot < len(items) {
			return append(items[pivot:], items[:pivot]...)
		}
	}
	return items
}

func nextRetentionCursor(stopped bool, last, prev string) string {
	if !stopped {
		return ""
	}
	if last != "" {
		return last
	}
	return prev
}

func (l *LocalGit) sweepAttemptExecutionDirs(ctx context.Context, root *os.Root, candidates []struct{ name, scope string }, checkoutCountByScope map[string]int, activeAttemptScopes map[string]bool, cursor string, remainingScans *int, total *RemovalTotal) (bool, string, error) {
	candidates = rotateScopeCandidates(candidates, cursor, func(c struct{ name, scope string }) string { return c.scope })
	var failures []error
	var lastScope string
	stopped := false
	for _, candidate := range candidates {
		if *remainingScans <= 0 || cleanupBatchExhausted(ctx) {
			stopped = true
			break
		}
		if activeAttemptScopes[candidate.scope] || checkoutCountByScope[candidate.scope] > 0 {
			continue
		}
		info, err := root.Lstat(candidate.name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if !info.IsDir() {
			continue
		}
		execPath := filepath.Join(l.root, candidate.name)
		release, ok := l.acquireAttemptScopeCleanup(execPath)
		if !ok {
			continue
		}
		live, exhausted, err := l.attemptScopeBusy(ctx, remainingScans, execPath)
		if err != nil {
			release()
			lastScope = candidate.scope
			failures = append(failures, err)
			continue
		}
		if exhausted {
			release()
			stopped = true
			break
		}
		lastScope = candidate.scope
		if live {
			release()
			continue
		}
		if !takeCleanupSlot(ctx) {
			release()
			stopped = true
			break
		}
		if err := cleanupRetentionScratchVolumes(ctx, root, candidate.name, execPath); err != nil {
			release()
			failures = append(failures, err)
			continue
		}
		if err := removeRetentionPath(root, candidate.name, total); err != nil {
			failures = append(failures, err)
		}
		release()
	}
	return stopped, lastScope, errors.Join(failures...)
}

func (l *LocalGit) getLandingRetentionCursor() string {
	l.retentionCursorMu.Lock()
	defer l.retentionCursorMu.Unlock()
	return l.attemptLandingCursor
}

func (l *LocalGit) setLandingRetentionCursor(cursor string) {
	l.retentionCursorMu.Lock()
	l.attemptLandingCursor = cursor
	l.retentionCursorMu.Unlock()
}

func (l *LocalGit) getCompletedRetentionCursor() string {
	l.retentionCursorMu.Lock()
	defer l.retentionCursorMu.Unlock()
	return l.completedWorkspaceCursor
}

func (l *LocalGit) setCompletedRetentionCursor(cursor string) {
	l.retentionCursorMu.Lock()
	l.completedWorkspaceCursor = cursor
	l.retentionCursorMu.Unlock()
}

func retentionFailureBackoff(failures int) time.Duration {
	if failures <= 1 {
		return retentionFailureBaseBackoff
	}
	backoff := retentionFailureBaseBackoff
	for i := 1; i < failures && backoff < retentionFailureMaxBackoff; i++ {
		backoff *= 2
	}
	return min(backoff, retentionFailureMaxBackoff)
}

func stripLandingWorktreePrefix(name string) (string, bool) {
	if trimmed, ok := strings.CutPrefix(name, "landing-audit-"); ok {
		return trimmed, true
	}
	return strings.CutPrefix(name, "landing-")
}

type landingRetentionCandidate struct {
	path          string
	name          string
	attemptScoped bool
	orphan        bool
}

func (l *LocalGit) sweepLanding(ctx context.Context, root *os.Root, request RetentionRequest, attemptScoped bool, activeAttemptScopes map[string]bool, total *RemovalTotal) error {
	release, err := l.acquireSourceOperation(ctx)
	if err != nil {
		return err
	}
	output, err := readGitAt(ctx, l.sourceRoot, "worktree", "list", "--porcelain", "-z")
	release()
	if err != nil {
		return err
	}
	active := map[string]bool{}
	for _, issue := range request.Active {
		active[issueKey(issue)] = true
		active[legacyIssueKey(issue)] = true
	}
	seenPaths := map[string]bool{}
	var candidates []landingRetentionCandidate
	var failures []error
	for _, entry := range strings.Split(output, "\x00\x00") {
		var path string
		locked := false
		for _, field := range strings.Split(entry, "\x00") {
			if value, ok := strings.CutPrefix(field, "worktree "); ok {
				path = value
			}
			locked = locked || field == "locked" || strings.HasPrefix(field, "locked ")
		}
		if path != "" {
			seenPaths[filepath.Clean(path)] = true
		}
		if locked || path == "" || !pathWithin(l.root, path) {
			continue
		}
		landing := isLandingWorkspacePath(path) && filepath.Dir(filepath.Dir(filepath.Dir(path))) == filepath.Join(l.root, ".detent")
		staging := filepath.Dir(path) == l.root && strings.HasPrefix(filepath.Base(path), "landing-")
		if !landing && !staging {
			continue
		}
		key := filepath.Base(path)
		if filepath.Dir(path) == l.root {
			if trimmed, ok := stripLandingWorktreePrefix(key); ok {
				key = trimmed
			}
		}
		scope, issueKey := splitCheckoutIssueKey(key)
		if scope != "" {
			if !attemptScoped || !workpath.ValidAttemptScope(scope, request.Organization, request.Project) || activeAttemptScopes[scope] {
				continue
			}
		} else if nativeWorkspaceKeyPattern.MatchString(key) || active[issueKey] {
			continue
		}
		candidates = append(candidates, landingRetentionCandidate{path: path, attemptScoped: scope != ""})
	}
	if attemptScoped {
		rootEntries, err := fs.ReadDir(root.FS(), ".")
		if err != nil {
			failures = append(failures, err)
		}
		for _, entry := range rootEntries {
			if !entry.IsDir() {
				continue
			}
			name := entry.Name()
			key, ok := stripLandingWorktreePrefix(name)
			if !ok {
				continue
			}
			fullPath := filepath.Join(l.root, name)
			if seenPaths[filepath.Clean(fullPath)] {
				continue
			}
			scope, _ := splitCheckoutIssueKey(key)
			if !workpath.ValidAttemptScope(scope, request.Organization, request.Project) || activeAttemptScopes[scope] {
				continue
			}
			candidates = append(candidates, landingRetentionCandidate{path: fullPath, name: name, attemptScoped: true, orphan: true})
		}
	}
	cursorBefore := l.getLandingRetentionCursor()
	candidates = rotateScopeCandidates(candidates, cursorBefore, func(c landingRetentionCandidate) string { return c.path })
	remainingScans := maxAttemptRetentionScans
	var lastPath string
	stopped := false
	for _, candidate := range candidates {
		if remainingScans <= 0 || cleanupBatchExhausted(ctx) {
			stopped = true
			break
		}
		var budgetStopped bool
		var sweepErr error
		if candidate.orphan {
			budgetStopped, sweepErr = l.sweepOrphanLandingDir(ctx, root, request, candidate.name, candidate.path, &remainingScans, total)
		} else {
			budgetStopped, sweepErr = l.sweepLandingEntry(ctx, root, request, candidate.path, candidate.attemptScoped, &remainingScans, total)
		}
		if sweepErr != nil {
			failures = append(failures, sweepErr)
		}
		if budgetStopped {
			stopped = true
			break
		}
		lastPath = candidate.path
	}
	l.setLandingRetentionCursor(nextRetentionCursor(stopped, lastPath, cursorBefore))
	pruneRelease, err := l.acquireSourceOperation(ctx)
	if err != nil {
		failures = append(failures, err)
	} else {
		_, pruneErr := l.runGit(ctx, "worktree", "prune")
		pruneRelease()
		if pruneErr != nil {
			failures = append(failures, pruneErr)
		}
	}
	return errors.Join(failures...)
}

func (l *LocalGit) sweepLandingEntry(ctx context.Context, root *os.Root, request RetentionRequest, path string, attemptScoped bool, remainingScans *int, total *RemovalTotal) (bool, error) {
	if attemptScoped {
		release, ok := l.acquireAttemptScopeCleanup(path)
		if !ok {
			return false, nil
		}
		defer release()
	}
	relative, err := filepath.Rel(l.root, path)
	if err != nil {
		return false, err
	}
	info, err := root.Lstat(relative)
	var at time.Time
	exists := false
	if errors.Is(err, fs.ErrNotExist) {
		at, err = l.missingLandingWorktreeTime(ctx, path)
	} else if err == nil {
		err = retentionDirectory(root, relative)
		at = info.ModTime()
		exists = true
	}
	if err != nil {
		return false, err
	}
	if at.IsZero() || request.Now.Before(at.Add(time.Hour)) {
		return false, nil
	}
	if *remainingScans <= 0 {
		return true, nil
	}
	*remainingScans--
	pids, err := scanOwnedWorkspaceProcessIDs(ctx, path, l.scanWorkspacePaths)
	if err != nil {
		return false, err
	}
	if len(pids) > 0 {
		return false, nil
	}
	if !takeCleanupSlot(ctx) {
		return true, nil
	}
	var size int64
	if exists {
		size, err = retentionBytesWritable(root, relative)
		if err != nil {
			return false, err
		}
	}
	if err := preserveLandingRecord(ctx, path); err != nil {
		return false, err
	}
	release, err := l.acquireSourceOperation(ctx)
	if err != nil {
		return false, err
	}
	removeErr := l.removeLandingWorktree(ctx, l.sourceRoot, path)
	release()
	if removeErr != nil {
		return false, removeErr
	}
	total.Count++
	total.Bytes += size
	return false, l.removeOwnershipRecord(path)
}

func looksLikeBareGitRepo(root *os.Root, name string) (bool, error) {
	headInfo, err := root.Lstat(filepath.Join(name, "HEAD"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if headInfo.IsDir() {
		return false, nil
	}
	objectsInfo, err := root.Lstat(filepath.Join(name, "objects"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return objectsInfo.IsDir(), nil
}

func (l *LocalGit) orphanLandingOwnedOrPlain(ctx context.Context, root *os.Root, name, fullPath string) (bool, error) {
	owned, err := l.cleanupOwnershipRecorded(ctx, fullPath)
	if err != nil {
		return false, err
	}
	if owned {
		return true, nil
	}
	gitInfo, err := root.Lstat(filepath.Join(name, ".git"))
	if errors.Is(err, fs.ErrNotExist) {
		bare, bareErr := looksLikeBareGitRepo(root, name)
		if bareErr != nil {
			return false, bareErr
		}
		return !bare, nil
	}
	if err != nil {
		return false, err
	}
	if gitInfo.IsDir() {
		return false, nil
	}
	if l.isSourceWorktree(ctx, fullPath) {
		return true, nil
	}
	sourceCommon, err := gitCommonDir(ctx, l.sourceRoot)
	if err != nil {
		return false, err
	}
	raw, err := root.ReadFile(filepath.Join(name, ".git"))
	if err != nil {
		return false, err
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir:")
	if !ok {
		return false, nil
	}
	target = strings.TrimSpace(target)
	if !filepath.IsAbs(target) {
		target = filepath.Join(fullPath, target)
	}
	return pathWithin(filepath.Join(sourceCommon, "worktrees"), bestEffortCanonicalPath(target)), nil
}

func (l *LocalGit) sweepOrphanLandingDir(ctx context.Context, root *os.Root, request RetentionRequest, name, fullPath string, remainingScans *int, total *RemovalTotal) (bool, error) {
	release, ok := l.acquireAttemptScopeCleanup(fullPath)
	if !ok {
		return false, nil
	}
	defer release()
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := retentionDirectory(root, name); err != nil {
		return false, err
	}
	if info.ModTime().IsZero() || request.Now.Before(info.ModTime().Add(time.Hour)) {
		return false, nil
	}
	eligible, err := l.orphanLandingOwnedOrPlain(ctx, root, name, fullPath)
	if err != nil {
		return false, err
	}
	if !eligible {
		return false, nil
	}
	if *remainingScans <= 0 {
		return true, nil
	}
	*remainingScans--
	pids, err := scanOwnedWorkspaceProcessIDs(ctx, fullPath, l.scanWorkspacePaths)
	if err != nil {
		return false, err
	}
	if len(pids) > 0 {
		return false, nil
	}
	if !takeCleanupSlot(ctx) {
		return true, nil
	}
	if err := preserveLandingRecord(ctx, fullPath); err != nil {
		return false, err
	}
	if err := cleanupRetentionScratchVolumes(ctx, root, name, fullPath); err != nil {
		return false, err
	}
	if err := removeRetentionPath(root, name, total); err != nil {
		return false, err
	}
	return false, l.removeOwnershipRecord(fullPath)
}

func (l *LocalGit) missingLandingWorktreeTime(ctx context.Context, path string) (time.Time, error) {
	common, err := gitCommonDir(ctx, l.sourceRoot)
	if err != nil {
		return time.Time{}, err
	}
	parent := filepath.Join(common, "worktrees")
	entries, err := os.ReadDir(parent)
	if err != nil {
		return time.Time{}, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		gitdir := filepath.Join(parent, entry.Name(), "gitdir")
		data, err := os.ReadFile(gitdir)
		if err != nil {
			return time.Time{}, err
		}
		if filepath.Clean(strings.TrimSpace(string(data))) == filepath.Join(path, ".git") {
			info, err := os.Stat(gitdir)
			if err != nil {
				return time.Time{}, err
			}
			return info.ModTime(), nil
		}
	}
	return time.Time{}, fmt.Errorf("landing registration metadata missing: %s", path)
}

func (l *LocalGit) closeRetentionRoot(root *os.Root) {
	if err := root.Close(); err != nil {
		l.logger.Warn("close retention root", "error", err)
	}
}

func retentionBytes(root *os.Root, path string) (int64, error) {
	var size int64
	err := fs.WalkDir(root.FS(), filepath.ToSlash(path), func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			size += info.Size()
		}
		return nil
	})
	return size, err
}

func cleanupRetentionScratchVolumes(ctx context.Context, root *os.Root, relPath, fullPath string) error {
	err := CleanupScratchVolumes(ctx, fullPath)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	if chmodErr := makeRetentionTreeWritable(root, relPath); chmodErr != nil {
		return errors.Join(err, chmodErr)
	}
	return CleanupScratchVolumes(ctx, fullPath)
}

func retentionBytesWritable(root *os.Root, path string) (int64, error) {
	size, err := retentionBytes(root, path)
	if errors.Is(err, fs.ErrPermission) {
		if chmodErr := makeRetentionTreeWritable(root, path); chmodErr == nil {
			size, err = retentionBytes(root, path)
		}
	}
	return size, err
}

func removeRetentionPath(root *os.Root, path string, total *RemovalTotal) error {
	size, err := retentionBytesWritable(root, path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := root.RemoveAll(path); err != nil {
		if !errors.Is(err, fs.ErrPermission) {
			return err
		}
		if chmodErr := makeRetentionTreeWritable(root, path); chmodErr != nil {
			return errors.Join(err, chmodErr)
		}
		if retryErr := root.RemoveAll(path); retryErr != nil {
			return retryErr
		}
	}
	total.Count++
	total.Bytes += size
	return nil
}

func makeRetentionTreeWritable(root *os.Root, path string) error {
	return fs.WalkDir(root.FS(), filepath.ToSlash(path), func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		perm := info.Mode().Perm()
		if entry.IsDir() {
			if perm&0o700 == 0o700 {
				return nil
			}
			return root.Chmod(name, perm|0o700)
		}
		if perm&0o200 == 0o200 {
			return nil
		}
		return root.Chmod(name, perm|0o200)
	})
}

func (l *LocalGit) sweepQuarantine(ctx context.Context, root *os.Root, now time.Time, total *RemovalTotal) error {
	const parent = ".detent/quarantine"
	if err := retentionDirectory(root, parent); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	entries, err := fs.ReadDir(root.FS(), parent)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	type candidate struct {
		name string
		at   time.Time
	}
	var candidates []candidate
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		// The rename preserves directory mtime; the quarantine name records entry time.
		name := entry.Name()
		for i := range name {
			if name[i] != '-' || len(name[i+1:]) < len(quarantineTimestampFormat) {
				continue
			}
			at, err := time.Parse(quarantineTimestampFormat, name[i+1:i+1+len(quarantineTimestampFormat)])
			if err == nil {
				candidates = append(candidates, candidate{name, at})
				break
			}
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].at.Equal(candidates[j].at) {
			return candidates[i].name > candidates[j].name
		}
		return candidates[i].at.After(candidates[j].at)
	})
	var failures []error
	for i, candidate := range candidates {
		if cleanupBatchExhausted(ctx) {
			break
		}
		if i < 5 && now.Before(candidate.at.Add(3*24*time.Hour)) {
			continue
		}
		relative := filepath.Join(parent, candidate.name)
		path := filepath.Join(l.root, relative)
		pids, err := scanOwnedWorkspaceProcessIDs(ctx, path, l.scanWorkspacePaths)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if len(pids) > 0 {
			continue
		}
		if err := removeRetentionPath(root, relative, total); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func sweepHookLogs(root *os.Root, now time.Time, total *RemovalTotal) error {
	if err := retentionDirectory(root, ".detent/hook-logs"); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	err := fs.WalkDir(root.FS(), ".detent/hook-logs", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if now.Before(info.ModTime().Add(14 * 24 * time.Hour)) {
			return nil
		}
		return removeRetentionPath(root, path, total)
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (l *LocalGit) sweepAttempts(ctx context.Context, root *os.Root, request RetentionRequest, total *RemovalTotal) error {
	orphanErr := l.pruneOrphanedExecutionScratch(ctx, request, total)
	if request.ScratchState == nil {
		return orphanErr
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return errors.Join(orphanErr, err)
	}
	var parents []string
	for _, entry := range entries {
		if entry.IsDir() && entry.Name() != ".detent" {
			parents = append(parents, filepath.Join(entry.Name(), workerScratchRelativePath))
		}
	}
	failures := []error{orphanErr, l.sweepScratchParents(ctx, root, l.root, parents, request, total)}
	failures = append(failures, l.sweepExternalScratch(ctx, request, total))
	return errors.Join(failures...)
}

// sweepExternalScratch sweeps the OS temp scratch of every workspace under
// this root, including workspaces that no longer exist, and the scratch an
// earlier runner left under the base shared by every user.
func (l *LocalGit) sweepExternalScratch(ctx context.Context, request RetentionRequest, total *RemovalTotal) error {
	current := workerScratchBase()
	err := l.sweepScratchBase(ctx, current, request, total)
	if base, baseErr := ExistingExecutionScratchRoot(); baseErr == nil && base != "" {
		err = errors.Join(err, l.sweepScratchBase(ctx, base, request, total))
	}
	if shared := sharedWorkerScratchBase(); shared != current {
		if _, statErr := os.Lstat(workerScratchGroupIn(shared, l.root)); !errors.Is(statErr, fs.ErrPermission) {
			err = errors.Join(err, l.sweepScratchBase(ctx, shared, request, total))
		}
	}
	return err
}

func (l *LocalGit) sweepScratchBase(ctx context.Context, base string, request RetentionRequest, total *RemovalTotal) error {
	group := workerScratchGroupIn(base, l.root)
	if _, err := os.Lstat(group); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := ensurePrivateDirectories(base, group); err != nil {
		return err
	}
	root, err := os.OpenRoot(group)
	if err != nil {
		return err
	}
	defer l.closeRetentionRoot(root)
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	var parents []string
	for _, entry := range entries {
		if entry.IsDir() {
			parents = append(parents, entry.Name())
		}
	}
	err = l.sweepScratchParents(ctx, root, group, parents, request, total)
	for _, parent := range parents {
		if _, statErr := os.Lstat(filepath.Join(l.root, parent)); !errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		if remaining, readErr := fs.ReadDir(root.FS(), parent); readErr != nil || len(remaining) > 0 {
			continue
		}
		if removeErr := root.Remove(parent); removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	return err
}

func (l *LocalGit) sweepScratchParents(ctx context.Context, root *os.Root, base string, parents []string, request RetentionRequest, total *RemovalTotal) error {
	var failures []error
	for _, parent := range parents {
		if err := retentionDirectory(root, parent); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				failures = append(failures, err)
			}
			continue
		}
		attempts, err := fs.ReadDir(root.FS(), filepath.ToSlash(parent))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		for _, attempt := range attempts {
			if cleanupBatchExhausted(ctx) {
				break
			}
			if !attempt.IsDir() || !strings.HasPrefix(attempt.Name(), "attempt-") {
				continue
			}
			path := filepath.Join(parent, attempt.Name())
			registered, terminal, err := request.ScratchState(ctx, filepath.Join(base, path))
			if err != nil {
				failures = append(failures, err)
				continue
			}
			info, err := attempt.Info()
			if err != nil {
				failures = append(failures, err)
				continue
			}
			if !terminal && (registered || request.Now.Before(info.ModTime().Add(time.Hour))) {
				continue
			}
			pids, err := scanOwnedWorkspaceProcessIDs(ctx, filepath.Join(base, path), l.scanWorkspacePaths)
			if err != nil {
				failures = append(failures, err)
				continue
			}
			if len(pids) > 0 {
				continue
			}
			if err := cleanupRetentionScratchVolumes(ctx, root, path, filepath.Join(base, path)); err != nil {
				failures = append(failures, fmt.Errorf("detach scratch volumes %s: %w", path, err))
				continue
			}
			if err := removeRetentionPath(root, path, total); err != nil {
				failures = append(failures, fmt.Errorf("remove scratch %s: %w", path, err))
			}
		}
	}
	return errors.Join(failures...)
}

// Artifact parents must be real directories: os.Root also permits symlinks
// within its root, which could otherwise redirect retention into user files.
func retentionDirectory(root *os.Root, path string) error {
	current := ""
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		current = filepath.Join(current, part)
		info, err := root.Lstat(current)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("retention directory is not a directory: %s", current)
		}
	}
	return nil
}
