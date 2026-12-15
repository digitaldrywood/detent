package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/internal/workpath"
)

const (
	maxAttemptRetentionScans       = 32
	maxAttemptRootScans            = 64
	maxOwnershipRegistryScans      = 32
	maxLandingRegistrationScans    = 32
	maxScratchChildScans           = 32
	maxRetentionCooldownEntries    = 256
	initialRetentionFailureBackoff = 30 * time.Minute
	maxRetentionFailureBackoff     = 4 * time.Hour
)

type retentionDirPager struct {
	mu               sync.Mutex
	dir              *os.File
	scratchClean     bool
	scratchProtected bool
}

func (p *retentionDirPager) scratchState() (bool, bool) {
	if p == nil {
		return false, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.scratchClean, p.scratchProtected
}

func (p *retentionDirPager) setScratchState(clean, protected bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.scratchClean = clean
	p.scratchProtected = protected
	p.mu.Unlock()
}

func (p *retentionDirPager) nextPage(root *os.Root, relPath string, limit int, wrap bool) ([]fs.DirEntry, bool, bool, error) {
	if p == nil || limit <= 0 {
		return nil, false, true, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	reused := p.dir != nil
	if p.dir == nil {
		dir, err := root.Open(relPath)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, true, nil
		}
		if err != nil {
			return nil, false, false, err
		}
		p.dir = dir
		p.scratchClean = false
		p.scratchProtected = false
	}
	entries, err := p.dir.ReadDir(limit)
	if err != nil && !errors.Is(err, io.EOF) {
		closeErr := p.dir.Close()
		p.dir = nil
		return nil, reused, false, errors.Join(err, closeErr)
	}
	if len(entries) == 0 && reused {
		closeErr := p.dir.Close()
		p.dir = nil
		if closeErr != nil {
			return nil, reused, false, closeErr
		}
		if !wrap {
			return nil, true, true, nil
		}
		dir, openErr := root.Open(relPath)
		if errors.Is(openErr, fs.ErrNotExist) {
			return nil, false, true, nil
		}
		if openErr != nil {
			return nil, false, false, openErr
		}
		p.dir = dir
		p.scratchClean = false
		p.scratchProtected = false
		reused = false
		entries, err = p.dir.ReadDir(limit)
		if err != nil && !errors.Is(err, io.EOF) {
			closeErr := p.dir.Close()
			p.dir = nil
			return nil, false, false, errors.Join(err, closeErr)
		}
	}
	if errors.Is(err, io.EOF) || len(entries) < limit {
		closeErr := p.dir.Close()
		p.dir = nil
		return entries, reused, true, closeErr
	}
	return entries, reused, false, nil
}

type attemptExecCandidate struct {
	name  string
	scope string
}

type pendingAttemptExec struct {
	name      string
	fullCycle bool
}

type attemptExecTracker struct {
	mu      sync.Mutex
	pending map[string]pendingAttemptExec
}

func (t *attemptExecTracker) reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	clear(t.pending)
	t.mu.Unlock()
}

func (t *attemptExecTracker) advance(observed []attemptExecCandidate, blockedScopes map[string]bool, reused, eof bool, maxPending int) []attemptExecCandidate {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pending == nil {
		t.pending = make(map[string]pendingAttemptExec)
	}
	for scope := range blockedScopes {
		delete(t.pending, scope)
	}
	for _, candidate := range observed {
		if blockedScopes[candidate.scope] {
			continue
		}
		if _, exists := t.pending[candidate.scope]; exists {
			continue
		}
		if len(t.pending) >= maxPending {
			continue
		}
		t.pending[candidate.scope] = pendingAttemptExec{
			name:      candidate.name,
			fullCycle: !reused,
		}
	}
	if !eof {
		return nil
	}
	ready := make([]attemptExecCandidate, 0, len(t.pending))
	for scope, entry := range t.pending {
		if entry.fullCycle {
			ready = append(ready, attemptExecCandidate{name: entry.name, scope: scope})
			delete(t.pending, scope)
		} else {
			entry.fullCycle = true
			t.pending[scope] = entry
		}
	}
	return ready
}

type retentionFailureCooldown struct {
	attempts   int
	retryAfter time.Time
}

// RetentionRequest supplies authoritative tracker and process ownership evidence.
// Missing or failed evidence never authorizes deleting a workspace or scratch.
type RetentionRequest struct {
	Now          time.Time
	Organization string
	Project      string
	Active       []Issue
	ActivePaths  []string
	Completed    func(context.Context, []Issue) (map[string]time.Time, error)
	ScratchState func(context.Context, string) (registered, terminal bool, err error)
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
	entries, _, _, err := l.ownershipRegistryPager.nextPage(root, cleanupOwnershipRegistryDir, maxOwnershipRegistryScans, true)
	if err != nil {
		recordError(err)
	}
	if l.onRetentionDirPage != nil {
		l.onRetentionDirPage(cleanupOwnershipRegistryDir, len(entries))
	}
	var sourceCommonDir string
	if len(entries) > 0 || attemptScoped {
		resolvedCommonDir, commonErr := gitCommonDir(ctx, l.sourceRoot)
		if commonErr != nil {
			if len(entries) > 0 {
				recordError(commonErr)
			}
		} else {
			sourceCommonDir = resolvedCommonDir
		}
	}
	sweepNow := request.Now
	if sweepNow.IsZero() {
		sweepNow = time.Now()
	}
	var records []cleanupOwnershipRecord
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
		if cleanupBatchExhausted(ctx) {
			break
		}
		relative := filepath.Join(cleanupOwnershipRegistryDir, entry.Name())
		record, err := readOwnershipRecordFromRoot(root, relative)
		if err != nil || !l.validOwnershipRecordWithSource(relative, record, sourceCommonDir) {
			continue
		}
		relativePath, err := filepath.Rel(l.root, record.Path)
		if err != nil {
			recordError(err)
			continue
		}
		if l.isLandingOrStagingPath(record.Path) && record.IssueID == "" {
			if _, err := root.Lstat(relativePath); errors.Is(err, fs.ErrNotExist) && !hasPendingCleanupArtifacts(record) {
				recordError(removeRetentionPath(root, relative, &totals.Ownership))
			}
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
				if !hasPendingCleanupArtifacts(record) {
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
			if l.retentionCooldownActive(record.Path, sweepNow) {
				activeAttemptScopes[scope] = true
				continue
			}
			recordCopy := record
			attemptByPath[relativePath] = attemptCandidate{relativePath: relativePath, fullPath: record.Path, scope: scope, record: &recordCopy}
			continue
		}
		if _, err := root.Lstat(relativePath); errors.Is(err, fs.ErrNotExist) {
			if !hasPendingCleanupArtifacts(record) {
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
		if l.retentionCooldownActive(record.Path, sweepNow) {
			continue
		}
		records = append(records, record)
	}
	var execCandidates []attemptExecCandidate
	var rootEntries []fs.DirEntry
	var rootReused, rootEOF bool
	var rootPageErr error
	if attemptScoped {
		rootEntries, rootReused, rootEOF, rootPageErr = l.attemptRootPager.nextPage(root, ".", maxAttemptRootScans, false)
		if rootPageErr != nil {
			recordError(rootPageErr)
			l.attemptExecTracker.reset()
		}
		if l.onRetentionDirPage != nil {
			l.onRetentionDirPage(".", len(rootEntries))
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
				execCandidates = append(execCandidates, attemptExecCandidate{name: name, scope: scope})
			}
		}
	}
	attemptRecords := make([]attemptCandidate, 0, len(attemptByPath))
	for _, candidate := range attemptByPath {
		attemptRecords = append(attemptRecords, candidate)
	}
	checkoutScans := maxAttemptRetentionScans / 2
	scratchChildBudget := maxScratchChildScans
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
		if l.retentionCooldownActive(item.fullPath, sweepNow) {
			activeAttemptScopes[item.scope] = true
			continue
		}
		if item.record == nil {
			relRecord := cleanupOwnershipRecordRelativePath(item.fullPath)
			loaded, loadErr := readOwnershipRecordFromRoot(root, relRecord)
			if loadErr != nil {
				activeAttemptScopes[item.scope] = true
				l.recordRetentionFailure(item.fullPath, sweepNow)
				recordError(fmt.Errorf("retire owned worktree %s: read ownership record: %w", item.fullPath, loadErr))
				continue
			}
			if sourceCommonDir == "" || !l.validOwnershipRecordWithSource(relRecord, loaded, sourceCommonDir) {
				activeAttemptScopes[item.scope] = true
				l.recordRetentionFailure(item.fullPath, sweepNow)
				recordError(fmt.Errorf("retire owned worktree %s: ownership record verification failed", item.fullPath))
				continue
			}
			if (loaded.IssueID != "" && activeForeignIssueIDs[loaded.IssueID]) || (loaded.Identifier != "" && activeForeignIdentifiers[loaded.Identifier]) || nativeOwnershipActive(loaded, request.Active) {
				activeAttemptScopes[item.scope] = true
				continue
			}
			recordCopy := loaded
			item.record = &recordCopy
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
		removed, pending, budgetExhausted, removeErr := l.removeExpiredWorkspaceLocked(ctx, root, sourceCommonDir, item.fullPath, item.record, request, &scratchChildBudget, &totals.Workspaces, &totals.Attempts, &totals.Ownership)
		release()
		if removed && countedCheckouts[item.relativePath] {
			checkoutCountByScope[item.scope]--
		}
		if !removed || removeErr != nil {
			activeAttemptScopes[item.scope] = true
		}
		if removeErr != nil || (pending && !budgetExhausted) {
			l.recordRetentionFailure(item.fullPath, sweepNow)
		} else if removed {
			l.clearRetentionFailure(item.fullPath)
		}
		recordError(removeErr)
	}
	if len(records) > 0 && request.Completed != nil {
		sort.Slice(records, func(i, j int) bool { return records[i].Path < records[j].Path })
		issues := make([]Issue, 0, len(records))
		for _, record := range records {
			issues = append(issues, Issue{ProjectID: record.ProjectID, ID: record.IssueID, Identifier: record.Identifier})
		}
		completed, err := request.Completed(ctx, issues)
		recordError(err)
		if err == nil {
			for _, record := range records {
				if cleanupBatchExhausted(ctx) {
					break
				}
				since, ok := completed[record.IssueID]
				if !ok || since.IsZero() || request.Now.Before(since.Add(time.Hour)) {
					continue
				}
				relativePath, relErr := filepath.Rel(l.root, record.Path)
				if relErr != nil {
					recordError(relErr)
					continue
				}
				if _, statErr := root.Lstat(relativePath); statErr == nil {
					pids, err := scanOwnedWorkspaceProcessIDs(ctx, record.Path, l.scanWorkspacePaths)
					if err != nil {
						recordError(err)
						continue
					}
					if len(pids) > 0 {
						continue
					}
				} else if !errors.Is(statErr, fs.ErrNotExist) {
					recordError(statErr)
					continue
				}
				removed, pending, budgetExhausted, removeErr := l.removeExpiredWorkspace(ctx, root, sourceCommonDir, record, request, &scratchChildBudget, &totals.Workspaces, &totals.Attempts, &totals.Ownership)
				if removeErr != nil || (pending && !budgetExhausted) {
					l.recordRetentionFailure(record.Path, sweepNow)
				} else if removed {
					l.clearRetentionFailure(record.Path)
				}
				recordError(removeErr)
			}
		}
	}
	recordError(l.sweepQuarantine(ctx, root, request.Now, &totals.Quarantine))
	recordError(sweepHookLogs(root, request.Now, &totals.HookLogs))
	recordError(l.sweepAttempts(ctx, root, rootEntries, attemptScoped, sourceCommonDir, request, &scratchChildBudget, &totals.Attempts))
	if attemptScoped {
		var readyExecCandidates []attemptExecCandidate
		if rootPageErr == nil {
			blockedScopes := make(map[string]bool, len(activeAttemptScopes)+len(checkoutCountByScope))
			for scope, activeScope := range activeAttemptScopes {
				if activeScope {
					blockedScopes[scope] = true
				}
			}
			for scope, count := range checkoutCountByScope {
				if count > 0 {
					blockedScopes[scope] = true
				}
			}
			if !rootReused && rootEOF {
				l.attemptExecTracker.reset()
				readyExecCandidates = execCandidates
			} else {
				readyExecCandidates = l.attemptExecTracker.advance(execCandidates, blockedScopes, rootReused, rootEOF, maxAttemptRootScans)
			}
		}
		execScans := (maxAttemptRetentionScans - maxAttemptRetentionScans/2) + checkoutScans
		execStopped, execCursorAfter, execErr := l.sweepAttemptExecutionDirs(ctx, root, readyExecCandidates, checkoutCountByScope, activeAttemptScopes, execCursorBefore, &execScans, &totals.Attempts)
		recordError(execErr)
		l.setAttemptRetentionCursors(
			nextRetentionCursor(attemptBudgetStopped, lastScannedScope, checkoutCursor),
			nextRetentionCursor(execStopped, execCursorAfter, execCursorBefore),
		)
	}
	recordError(l.sweepLanding(ctx, root, rootEntries, sourceCommonDir, request, attemptScoped, activeAttemptScopes, &scratchChildBudget, &totals.Landing, &totals.Attempts))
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

func (l *LocalGit) retentionCooldownActive(path string, now time.Time) bool {
	key := filepath.Clean(path)
	l.retentionCursorMu.Lock()
	defer l.retentionCursorMu.Unlock()
	entry, ok := l.retentionCooldowns[key]
	if !ok {
		return false
	}
	if !now.Before(entry.retryAfter) {
		return false
	}
	return true
}

func (l *LocalGit) recordRetentionFailure(path string, now time.Time) {
	key := filepath.Clean(path)
	l.retentionCursorMu.Lock()
	defer l.retentionCursorMu.Unlock()
	if l.retentionCooldowns == nil {
		l.retentionCooldowns = make(map[string]retentionFailureCooldown)
	}
	entry := l.retentionCooldowns[key]
	entry.attempts++
	backoff := initialRetentionFailureBackoff
	for i := 1; i < entry.attempts && backoff < maxRetentionFailureBackoff; i++ {
		backoff *= 2
		if backoff > maxRetentionFailureBackoff {
			backoff = maxRetentionFailureBackoff
		}
	}
	entry.retryAfter = now.Add(backoff)
	if _, exists := l.retentionCooldowns[key]; !exists && len(l.retentionCooldowns) >= maxRetentionCooldownEntries {
		for existingKey, existing := range l.retentionCooldowns {
			if !now.Before(existing.retryAfter) {
				delete(l.retentionCooldowns, existingKey)
			}
		}
		if len(l.retentionCooldowns) >= maxRetentionCooldownEntries {
			var oldestKey string
			var oldestTime time.Time
			for existingKey, existing := range l.retentionCooldowns {
				if oldestKey == "" || existing.retryAfter.Before(oldestTime) {
					oldestKey = existingKey
					oldestTime = existing.retryAfter
				}
			}
			if oldestKey != "" {
				delete(l.retentionCooldowns, oldestKey)
			}
		}
	}
	l.retentionCooldowns[key] = entry
}

func (l *LocalGit) clearRetentionFailure(path string) {
	key := filepath.Clean(path)
	l.retentionCursorMu.Lock()
	delete(l.retentionCooldowns, key)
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

func (l *LocalGit) sweepAttemptExecutionDirs(ctx context.Context, root *os.Root, candidates []attemptExecCandidate, checkoutCountByScope map[string]int, activeAttemptScopes map[string]bool, cursor string, remainingScans *int, total *RemovalTotal) (bool, string, error) {
	candidates = rotateScopeCandidates(candidates, cursor, func(c attemptExecCandidate) string { return c.scope })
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

func stripLandingWorktreePrefix(name string) (string, bool) {
	if trimmed, ok := strings.CutPrefix(name, "landing-audit-"); ok {
		return trimmed, true
	}
	return strings.CutPrefix(name, "landing-")
}

type landingRetentionCandidate struct {
	path          string
	name          string
	adminName     string
	gitdirModTime time.Time
	attemptScoped bool
	orphan        bool
}

func (l *LocalGit) sweepLanding(ctx context.Context, root *os.Root, rootEntries []fs.DirEntry, sourceCommonDir string, request RetentionRequest, attemptScoped bool, activeAttemptScopes map[string]bool, scratchBudget *int, total, attempts *RemovalTotal) error {
	if cleanupBatchExhausted(ctx) {
		return nil
	}
	if sourceCommonDir == "" {
		var err error
		sourceCommonDir, err = gitCommonDir(ctx, l.sourceRoot)
		if err != nil {
			return err
		}
	}
	sweepNow := request.Now
	if sweepNow.IsZero() {
		sweepNow = time.Now()
	}
	active := map[string]bool{}
	for _, issue := range request.Active {
		active[issueKey(issue)] = true
		active[legacyIssueKey(issue)] = true
	}
	seenPaths := map[string]bool{}
	var candidates []landingRetentionCandidate
	var failures []error

	adminParent := filepath.Join(filepath.Clean(sourceCommonDir), "worktrees")
	adminRoot, err := os.OpenRoot(adminParent)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if adminRoot != nil {
		defer l.closeRetentionRoot(adminRoot)
		entries, _, _, pageErr := l.landingWorktreePager.nextPage(adminRoot, ".", maxLandingRegistrationScans, true)
		if l.onRetentionDirPage != nil {
			l.onRetentionDirPage(adminParent, len(entries))
		}
		if pageErr != nil {
			return pageErr
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			name := entry.Name()
			gitdirRel := filepath.Join(name, "gitdir")
			gitdirInfo, statErr := adminRoot.Lstat(gitdirRel)
			if errors.Is(statErr, fs.ErrNotExist) {
				continue
			}
			if statErr != nil {
				failures = append(failures, statErr)
				continue
			}
			if !gitdirInfo.Mode().IsRegular() {
				continue
			}
			data, readErr := adminRoot.ReadFile(gitdirRel)
			if readErr != nil {
				failures = append(failures, readErr)
				continue
			}
			target := filepath.Clean(strings.TrimSpace(string(data)))
			if target == "" || !filepath.IsAbs(target) || filepath.Base(target) != ".git" {
				continue
			}
			path := filepath.Dir(target)
			seenPaths[filepath.Clean(path)] = true
			if _, lockErr := adminRoot.Lstat(filepath.Join(name, "locked")); lockErr == nil {
				continue
			} else if !errors.Is(lockErr, fs.ErrNotExist) {
				failures = append(failures, lockErr)
				continue
			}
			if !l.isLandingOrStagingPath(path) {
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
			candidates = append(candidates, landingRetentionCandidate{
				path:          path,
				adminName:     name,
				gitdirModTime: gitdirInfo.ModTime(),
				attemptScoped: scope != "",
			})
		}
	}
	if attemptScoped {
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
			budgetStopped, sweepErr = l.sweepOrphanLandingDir(ctx, root, sourceCommonDir, request, candidate.name, candidate.path, &remainingScans, total)
		} else {
			budgetStopped, sweepErr = l.sweepRegisteredLandingCandidate(ctx, root, adminRoot, adminParent, sourceCommonDir, request, sweepNow, candidate, &remainingScans, scratchBudget, total, attempts)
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
	return errors.Join(failures...)
}

func (l *LocalGit) sweepRegisteredLandingCandidate(ctx context.Context, root, adminRoot *os.Root, adminParent, sourceCommonDir string, request RetentionRequest, sweepNow time.Time, candidate landingRetentionCandidate, remainingScans, scratchBudget *int, total, attempts *RemovalTotal) (bool, error) {
	path := candidate.path
	relRecord := cleanupOwnershipRecordRelativePath(path)
	record, recErr := readOwnershipRecordFromRoot(root, relRecord)
	hasOwnedRecord := recErr == nil &&
		l.validOwnershipRecordWithSource(relRecord, record, sourceCommonDir) &&
		record.WorktreeGitDir != "" &&
		record.WorktreeIdentity != "" &&
		filepath.Clean(record.WorktreeGitDir) == filepath.Join(adminParent, candidate.adminName)
	if hasOwnedRecord {
		matched, regErr := verifyOwnedWorktreeRegistrationInRootForCleanup(adminRoot, candidate.adminName, record)
		hasOwnedRecord = regErr == nil && matched
	}
	if !hasOwnedRecord {
		return false, nil
	}
	if candidate.attemptScoped {
		release, ok := l.acquireAttemptScopeCleanup(path)
		if !ok {
			return false, nil
		}
		defer release()
	}
	if l.retentionCooldownActive(path, sweepNow) {
		return false, nil
	}
	relative, err := filepath.Rel(l.root, path)
	if err != nil {
		return false, err
	}
	info, err := root.Lstat(relative)
	checkoutExists := true
	var size int64
	var at time.Time
	if errors.Is(err, fs.ErrNotExist) {
		checkoutExists = false
		at = candidate.gitdirModTime
		err = nil
	} else if err == nil {
		err = retentionDirectory(root, relative)
		at = info.ModTime()
		if err == nil && !request.Now.Before(at.Add(time.Hour)) {
			var gitFileExists bool
			gitFileExists, err = verifyCheckoutGitFile(root, relative, path, record.WorktreeGitDir)
			if err == nil && !gitFileExists {
				return false, nil
			}
			if err == nil {
				size, err = retentionBytes(root, relative)
			}
		}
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
	if checkoutExists {
		if err := preserveLandingRecord(ctx, path); err != nil {
			l.recordRetentionFailure(path, sweepNow)
			return false, err
		}
	}
	pending, budgetExhausted, removeErr := l.removeOwnedLandingWorktree(ctx, root, relative, sourceCommonDir, record, checkoutExists, request, scratchBudget, attempts)
	if removeErr != nil || (pending && !budgetExhausted) {
		l.recordRetentionFailure(path, sweepNow)
	}
	if removeErr != nil {
		return false, removeErr
	}
	if pending {
		return false, nil
	}
	l.clearRetentionFailure(path)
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

func (l *LocalGit) orphanLandingOwnedOrPlain(ctx context.Context, root *os.Root, sourceCommon, name, fullPath string, dirInfo fs.FileInfo) (bool, error) {
	if sourceCommon == "" {
		var err error
		sourceCommon, err = gitCommonDir(ctx, l.sourceRoot)
		if err != nil {
			return false, err
		}
	}
	relRecord := cleanupOwnershipRecordRelativePath(fullPath)
	record, recErr := readOwnershipRecordFromRoot(root, relRecord)
	hasRecord := false
	if recErr == nil {
		if !l.validOwnershipRecordWithSource(relRecord, record, sourceCommon) {
			return false, nil
		}
		hasRecord = true
		if record.WorktreeGitDir != "" {
			if !validWorktreeGitDirPath(sourceCommon, record.WorktreeGitDir) {
				return false, nil
			}
			if _, statErr := os.Lstat(record.WorktreeGitDir); statErr == nil {
				return false, nil
			} else if !errors.Is(statErr, fs.ErrNotExist) {
				return false, statErr
			}
		}
		if record.CheckoutIdentity != "" {
			currentID, idErr := checkoutDirIdentityFromRoot(root, name, dirInfo)
			if idErr != nil {
				return false, idErr
			}
			if currentID != record.CheckoutIdentity {
				return false, nil
			}
		}
	} else if !errors.Is(recErr, fs.ErrNotExist) {
		return false, recErr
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
	if gitInfo.IsDir() || !gitInfo.Mode().IsRegular() {
		return false, nil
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
	canonicalTarget := bestEffortCanonicalPath(target)
	if !pathWithin(filepath.Join(sourceCommon, "worktrees"), canonicalTarget) {
		return false, nil
	}
	if hasRecord && record.WorktreeGitDir != "" && canonicalTarget != bestEffortCanonicalPath(record.WorktreeGitDir) {
		return false, nil
	}
	if _, statErr := os.Lstat(target); statErr == nil {
		return false, nil
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return false, statErr
	}
	return true, nil
}

func (l *LocalGit) sweepOrphanLandingDir(ctx context.Context, root *os.Root, sourceCommon string, request RetentionRequest, name, fullPath string, remainingScans *int, total *RemovalTotal) (bool, error) {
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
	eligible, err := l.orphanLandingOwnedOrPlain(ctx, root, sourceCommon, name, fullPath, info)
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
	removed, err := l.removeVerifiedRetentionDirPath(root, name, info, total)
	if err != nil {
		return false, err
	}
	if !removed {
		return false, nil
	}
	return false, l.removeOwnershipRecord(fullPath)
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

func openVerifiedRetentionDir(root *os.Root, relativePath string, expectedInfo fs.FileInfo) (*os.Root, fs.FileInfo, error) {
	currentInfo, err := root.Lstat(relativePath)
	if err != nil {
		return nil, nil, err
	}
	if expectedInfo != nil && !os.SameFile(expectedInfo, currentInfo) {
		return nil, nil, fmt.Errorf("%w: checkout directory was replaced", ErrWorkspacePreserved)
	}
	if !currentInfo.IsDir() {
		return nil, nil, fmt.Errorf("%w: checkout path is not a directory", ErrWorkspacePreserved)
	}
	dirRoot, err := root.OpenRoot(relativePath)
	if err != nil {
		return nil, nil, err
	}
	dirInfo, err := dirRoot.Stat(".")
	if err != nil {
		return nil, nil, errors.Join(err, dirRoot.Close())
	}
	if !dirInfo.IsDir() {
		return nil, nil, errors.Join(fmt.Errorf("%w: checkout path is not a directory", ErrWorkspacePreserved), dirRoot.Close())
	}
	if !os.SameFile(currentInfo, dirInfo) || (expectedInfo != nil && !os.SameFile(expectedInfo, dirInfo)) {
		return nil, nil, errors.Join(fmt.Errorf("%w: checkout directory was replaced", ErrWorkspacePreserved), dirRoot.Close())
	}
	return dirRoot, dirInfo, nil
}

func (l *LocalGit) removeVerifiedRetentionDir(root *os.Root, relativePath string, dirRoot *os.Root, dirInfo fs.FileInfo, closeDir func() error, total *RemovalTotal) error {
	fullPath := filepath.Clean(filepath.Join(l.root, relativePath))
	return l.removeVerifiedRetentionDirWithDeferred(root, relativePath, fullPath, dirRoot, dirInfo, closeDir, total, []string{".git"})
}

func (l *LocalGit) removeVerifiedRetentionDirWithDeferred(root *os.Root, relativePath, fullPath string, dirRoot *os.Root, dirInfo fs.FileInfo, closeDir func() error, total *RemovalTotal, deferredNames []string) error {
	currentInfo, err := root.Lstat(relativePath)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: checkout directory disappeared before removal", ErrWorkspacePreserved)
	}
	if err != nil {
		return err
	}
	if !os.SameFile(dirInfo, currentInfo) {
		return fmt.Errorf("%w: checkout directory was replaced", ErrWorkspacePreserved)
	}
	var size int64
	if total != nil {
		size, err = retentionBytesWritable(dirRoot, ".")
		if err != nil {
			return err
		}
	}
	if err := l.removeRetentionDirContents(fullPath, dirRoot, deferredNames); err != nil {
		return err
	}
	if err := closeDir(); err != nil {
		return err
	}
	currentInfo, err = root.Lstat(relativePath)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: checkout directory disappeared before removal", ErrWorkspacePreserved)
	}
	if err != nil {
		return err
	}
	if !os.SameFile(dirInfo, currentInfo) {
		return fmt.Errorf("%w: checkout directory was replaced", ErrWorkspacePreserved)
	}
	if err := root.Remove(relativePath); err != nil {
		if !errors.Is(err, fs.ErrPermission) {
			if afterInfo, statErr := root.Lstat(relativePath); statErr == nil && !os.SameFile(dirInfo, afterInfo) {
				return fmt.Errorf("%w: checkout directory was replaced", ErrWorkspacePreserved)
			}
			return err
		}
		if chmodErr := makeRetentionParentWritable(root, relativePath); chmodErr != nil {
			return errors.Join(err, chmodErr)
		}
		currentInfo, statErr := root.Lstat(relativePath)
		if errors.Is(statErr, fs.ErrNotExist) {
			return fmt.Errorf("%w: checkout directory disappeared before removal", ErrWorkspacePreserved)
		}
		if statErr != nil {
			return errors.Join(err, statErr)
		}
		if !os.SameFile(dirInfo, currentInfo) {
			return fmt.Errorf("%w: checkout directory was replaced", ErrWorkspacePreserved)
		}
		if retryErr := root.Remove(relativePath); retryErr != nil {
			if afterInfo, afterStatErr := root.Lstat(relativePath); afterStatErr == nil && !os.SameFile(dirInfo, afterInfo) {
				return fmt.Errorf("%w: checkout directory was replaced", ErrWorkspacePreserved)
			}
			return retryErr
		}
	}
	if total != nil {
		total.Count++
		total.Bytes += size
	}
	return nil
}

func (l *LocalGit) removeVerifiedRetentionDirPath(root *os.Root, relativePath string, expectedInfo fs.FileInfo, total *RemovalTotal) (removed bool, returnErr error) {
	dirRoot, dirInfo, err := openVerifiedRetentionDir(root, relativePath, expectedInfo)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	dirClosed := false
	closeDir := func() error {
		if dirClosed {
			return nil
		}
		dirClosed = true
		return dirRoot.Close()
	}
	defer func() {
		returnErr = errors.Join(returnErr, closeDir())
	}()
	if err := l.removeVerifiedRetentionDir(root, relativePath, dirRoot, dirInfo, closeDir, total); err != nil {
		return false, err
	}
	return true, nil
}

func (l *LocalGit) removeRetentionDirContents(fullPath string, dirRoot *os.Root, deferredNames []string) error {
	entries, err := fs.ReadDir(dirRoot.FS(), ".")
	if errors.Is(err, fs.ErrPermission) {
		if chmodErr := makeRetentionDirSelfWritable(dirRoot); chmodErr != nil {
			return errors.Join(err, chmodErr)
		}
		entries, err = fs.ReadDir(dirRoot.FS(), ".")
	}
	if err != nil {
		return err
	}
	deferredSet := make(map[string]struct{}, len(deferredNames))
	for _, name := range deferredNames {
		deferredSet[name] = struct{}{}
	}
	presentDeferred := make(map[string]struct{}, len(deferredNames))
	for _, entry := range entries {
		name := entry.Name()
		if _, ok := deferredSet[name]; ok {
			presentDeferred[name] = struct{}{}
			continue
		}
		if err := l.removeRetentionDirEntry(fullPath, dirRoot, name); err != nil {
			return err
		}
	}
	for _, name := range deferredNames {
		if _, ok := presentDeferred[name]; !ok {
			continue
		}
		if err := l.removeRetentionDirEntry(fullPath, dirRoot, name); err != nil {
			return err
		}
	}
	return nil
}

func (l *LocalGit) removeRetentionDirEntry(fullPath string, dirRoot *os.Root, name string) error {
	if l.beforeRetentionRemoveEntry != nil {
		if hookErr := l.beforeRetentionRemoveEntry(fullPath, name); hookErr != nil {
			return hookErr
		}
	}
	if err := dirRoot.RemoveAll(name); err != nil {
		if !errors.Is(err, fs.ErrPermission) {
			return err
		}
		if chmodErr := errors.Join(makeRetentionDirSelfWritable(dirRoot), makeRetentionTreeWritable(dirRoot, name)); chmodErr != nil {
			return errors.Join(err, chmodErr)
		}
		if retryErr := dirRoot.RemoveAll(name); retryErr != nil {
			return retryErr
		}
	}
	return nil
}

func makeRetentionDirSelfWritable(dirRoot *os.Root) error {
	info, err := dirRoot.Stat(".")
	if err != nil {
		return err
	}
	perm := info.Mode().Perm()
	if perm&0o700 == 0o700 {
		return nil
	}
	return dirRoot.Chmod(".", perm|0o700)
}

func makeRetentionParentWritable(root *os.Root, relativePath string) error {
	parent := filepath.Dir(relativePath)
	info, err := root.Stat(parent)
	if err != nil {
		return err
	}
	perm := info.Mode().Perm()
	if perm&0o700 == 0o700 {
		return nil
	}
	return root.Chmod(parent, perm|0o700)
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

func (p *retentionDirPager) close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dir == nil {
		return nil
	}
	err := p.dir.Close()
	p.dir = nil
	p.scratchClean = false
	p.scratchProtected = false
	return err
}

func (l *LocalGit) closeScratchPager(p *retentionDirPager) {
	if err := p.close(); err != nil {
		l.logger.Warn("close retention pager", "error", err)
	}
}

func (l *LocalGit) scratchBasePager(group string) *retentionDirPager {
	key := filepath.Clean(group)
	l.retentionCursorMu.Lock()
	var evicted *retentionDirPager
	if l.scratchBasePagers == nil {
		l.scratchBasePagers = make(map[string]*retentionDirPager)
	}
	pager, ok := l.scratchBasePagers[key]
	if !ok {
		if len(l.scratchBasePagers) >= maxRetentionCooldownEntries {
			for existingKey, existing := range l.scratchBasePagers {
				evicted = existing
				delete(l.scratchBasePagers, existingKey)
				break
			}
		}
		pager = &retentionDirPager{}
		l.scratchBasePagers[key] = pager
	}
	l.retentionCursorMu.Unlock()
	if evicted != nil {
		l.closeScratchPager(evicted)
	}
	return pager
}

func (l *LocalGit) releaseScratchPager(path string) {
	key := filepath.Clean(path)
	l.retentionCursorMu.Lock()
	pager, ok := l.scratchBasePagers[key]
	if ok {
		delete(l.scratchBasePagers, key)
	}
	l.retentionCursorMu.Unlock()
	if ok {
		l.closeScratchPager(pager)
	}
}

func dirEmpty(root *os.Root, name string) (bool, error) {
	dir, err := root.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	entries, readErr := dir.ReadDir(1)
	closeErr := dir.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return false, errors.Join(readErr, closeErr)
	}
	return len(entries) == 0, closeErr
}

func (l *LocalGit) sweepAttempts(ctx context.Context, root *os.Root, rootEntries []fs.DirEntry, rootPaged bool, sourceCommonDir string, request RetentionRequest, scratchBudget *int, total *RemovalTotal) error {
	orphanErr := l.pruneOrphanedExecutionScratch(ctx, request, total)
	if request.ScratchState == nil {
		return orphanErr
	}
	var err error
	if !rootPaged {
		rootEntries, _, _, err = l.attemptRootPager.nextPage(root, ".", maxAttemptRootScans, true)
		if l.onRetentionDirPage != nil {
			l.onRetentionDirPage(".", len(rootEntries))
		}
		if err != nil {
			return errors.Join(orphanErr, err)
		}
	}
	var parents []scratchParent
	for _, entry := range rootEntries {
		if !entry.IsDir() || entry.Name() == ".detent" {
			continue
		}
		record, ok := l.ownedInCheckoutScratchWorkspace(root, entry.Name(), sourceCommonDir)
		if !ok {
			continue
		}
		parents = append(parents, scratchParent{
			relPath: filepath.Join(entry.Name(), workerScratchRelativePath),
			record:  record,
		})
	}
	failures := []error{orphanErr, l.sweepScratchParents(ctx, root, l.root, sourceCommonDir, parents, request, scratchBudget, total)}
	failures = append(failures, l.sweepExternalScratch(ctx, request, scratchBudget, total))
	return errors.Join(failures...)
}

type scratchParent struct {
	relPath string
	record  cleanupOwnershipRecord
}

func (l *LocalGit) ownedInCheckoutScratchWorkspace(root *os.Root, dirName, sourceCommonDir string) (cleanupOwnershipRecord, bool) {
	if sourceCommonDir == "" {
		return cleanupOwnershipRecord{}, false
	}
	fullPath := filepath.Join(l.root, dirName)
	recordRel := cleanupOwnershipRecordRelativePath(fullPath)
	record, err := l.readOwnershipRecord(recordRel)
	if err != nil {
		return cleanupOwnershipRecord{}, false
	}
	if !l.validOwnershipRecordWithSource(recordRel, record, sourceCommonDir) || record.WorktreeGitDir == "" || record.WorktreeIdentity == "" {
		return cleanupOwnershipRecord{}, false
	}
	regExists, err := verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, fullPath, record.WorktreeIdentity)
	if err != nil || !regExists {
		return cleanupOwnershipRecord{}, false
	}
	gitFileExists, err := verifyCheckoutGitFile(root, dirName, fullPath, record.WorktreeGitDir)
	if err != nil || !gitFileExists {
		return cleanupOwnershipRecord{}, false
	}
	return record, true
}

// sweepExternalScratch sweeps the OS temp scratch of every workspace under
// this root, including workspaces that no longer exist, and the scratch an
// earlier runner left under the base shared by every user.
func (l *LocalGit) sweepExternalScratch(ctx context.Context, request RetentionRequest, scratchBudget *int, total *RemovalTotal) error {
	current := workerScratchBase()
	err := l.sweepScratchBase(ctx, current, request, scratchBudget, total)
	if base, baseErr := ExistingExecutionScratchRoot(); baseErr == nil && base != "" {
		err = errors.Join(err, l.sweepScratchBase(ctx, base, request, scratchBudget, total))
	}
	if shared := sharedWorkerScratchBase(); shared != current {
		if _, statErr := os.Lstat(workerScratchGroupIn(shared, l.root)); !errors.Is(statErr, fs.ErrPermission) {
			err = errors.Join(err, l.sweepScratchBase(ctx, shared, request, scratchBudget, total))
		}
	}
	return err
}

func (l *LocalGit) sweepScratchBase(ctx context.Context, base string, request RetentionRequest, scratchBudget *int, total *RemovalTotal) error {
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
	entries, _, _, err := l.scratchBasePager(group).nextPage(root, ".", maxAttemptRootScans, true)
	if l.onRetentionDirPage != nil {
		l.onRetentionDirPage(group, len(entries))
	}
	if err != nil {
		return err
	}
	var parents []scratchParent
	for _, entry := range entries {
		if entry.IsDir() {
			parents = append(parents, scratchParent{relPath: entry.Name()})
		}
	}
	err = l.sweepScratchParents(ctx, root, group, "", parents, request, scratchBudget, total)
	for _, parent := range parents {
		if _, statErr := os.Lstat(filepath.Join(l.root, parent.relPath)); !errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		if empty, readErr := dirEmpty(root, parent.relPath); readErr != nil || !empty {
			continue
		}
		if removeErr := root.Remove(parent.relPath); removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	return err
}

func (l *LocalGit) sweepScratchParents(ctx context.Context, root *os.Root, base, sourceCommonDir string, parents []scratchParent, request RetentionRequest, scratchBudget *int, total *RemovalTotal) error {
	var failures []error
	for _, parent := range parents {
		if scratchBudget != nil && *scratchBudget <= 0 {
			break
		}
		if err := retentionDirectory(root, parent.relPath); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				failures = append(failures, err)
			}
			continue
		}
		limit := maxScratchChildScans
		if scratchBudget != nil && *scratchBudget < limit {
			limit = *scratchBudget
		}
		fullParent := filepath.Join(base, parent.relPath)
		pager := l.scratchBasePager(fullParent)
		attempts, _, eof, err := pager.nextPage(root, filepath.ToSlash(parent.relPath), limit, false)
		if l.onRetentionDirPage != nil {
			l.onRetentionDirPage(fullParent, len(attempts))
		}
		if eof || err != nil {
			l.releaseScratchPager(fullParent)
		} else {
			pager.setScratchState(false, false)
		}
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if scratchBudget != nil {
			*scratchBudget = max(0, *scratchBudget-len(attempts))
		}
		var (
			protectedLoaded   bool
			protectedChildren map[string]struct{}
			protectedErr      error
		)
		for _, attempt := range attempts {
			if !attempt.IsDir() || !strings.HasPrefix(attempt.Name(), "attempt-") {
				continue
			}
			path := filepath.Join(parent.relPath, attempt.Name())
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
			if parent.record.Path != "" {
				if !protectedLoaded {
					protectedLoaded = true
					protectedChildren, protectedErr = l.trackedInCheckoutScratchChildren(ctx, sourceCommonDir, parent.record)
				}
				if protectedErr != nil {
					failures = append(failures, protectedErr)
					break
				}
				if _, protected := protectedChildren[attempt.Name()]; protected {
					continue
				}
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
