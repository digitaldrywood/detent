package retention

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/internal/workpath"
)

func (h *Host) SweepRetention(ctx context.Context, request Request) (RetentionTotals, error) {
	totals := RetentionTotals{Workdir: h.Root, At: request.Now}
	root, err := os.OpenRoot(h.Root)
	if err != nil {
		return totals, err
	}
	defer CloseRoot(h.Logger, root)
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
		active[issue.Key] = true
		active[issue.LegacyKey] = true
		if scope := issue.AttemptScope; scope != "" {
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
		if scope, _ := h.SplitCheckoutIssueKey(base); scope != "" {
			activeAttemptScopes[scope] = true
		} else if trimmed, ok := strings.CutSuffix(base, "-execution"); ok && workpath.ValidAttemptScope(trimmed, request.Organization, request.Project) {
			activeAttemptScopes[trimmed] = true
		}
	}
	attemptScoped := workpath.AttemptScopePrefix(request.Organization, request.Project) != ""
	entries, err := os.ReadDir(filepath.Join(h.Root, CleanupOwnershipRegistryDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		recordError(err)
	}
	var records []OwnershipRecord
	var issues []Issue
	type attemptCandidate struct {
		relativePath string
		fullPath     string
		scope        string
		record       *OwnershipRecord
	}
	attemptByPath := map[string]attemptCandidate{}
	checkoutCountByScope := map[string]int{}
	countedCheckouts := map[string]bool{}
	for _, entry := range entries {
		relative := filepath.Join(CleanupOwnershipRegistryDir, entry.Name())
		record, err := h.ReadOwnershipRecord(relative)
		if err != nil || !h.ValidOwnershipRecord(ctx, relative, record) {
			continue
		}
		relativePath, err := filepath.Rel(h.Root, record.Path)
		if err != nil {
			recordError(err)
			continue
		}
		if h.RequiresAttemptOwner(record) {
			if !attemptScoped {
				continue
			}
			scope, _ := h.SplitCheckoutIssueKey(record.Key)
			if !workpath.ValidAttemptScope(scope, request.Organization, request.Project) {
				continue
			}
			if (record.IssueID != "" && activeForeignIssueIDs[record.IssueID]) || (record.Identifier != "" && activeForeignIdentifiers[record.Identifier]) {
				activeAttemptScopes[scope] = true
				continue
			}
			if _, err := root.Lstat(relativePath); errors.Is(err, fs.ErrNotExist) {
				if !record.CleanupStarted && record.StagedRetirePath == "" {
					recordError(RemovePath(root, relative, &totals.Ownership))
					continue
				}
			} else if err != nil {
				activeAttemptScopes[scope] = true
				recordError(err)
				continue
			}
			if activeAttemptScopes[scope] || h.NativeOwnershipActive(record) || h.SessionHeld(record.Path) {
				activeAttemptScopes[scope] = true
				continue
			}
			rec := record
			attemptByPath[relativePath] = attemptCandidate{relativePath: relativePath, fullPath: record.Path, scope: scope, record: &rec}
			continue
		}
		if _, err := root.Lstat(relativePath); errors.Is(err, fs.ErrNotExist) {
			if !record.CleanupStarted && record.StagedRetirePath == "" {
				recordError(RemovePath(root, relative, &totals.Ownership))
				continue
			}
		} else if err != nil {
			recordError(err)
			continue
		}
		if active[record.Key] || h.NativeOwnershipActive(record) {
			continue
		}
		if record.InRetryBackoff(request.Now) {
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
			if scope, _ := h.SplitCheckoutIssueKey(name); workpath.ValidAttemptScope(scope, request.Organization, request.Project) {
				checkoutCountByScope[scope]++
				countedCheckouts[name] = true
				fullPath := filepath.Join(h.Root, name)
				if activeAttemptScopes[scope] || h.SessionHeld(fullPath) {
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
	checkoutScans := MaxAttemptRetentionScans / 2
	checkoutCursor, execCursorBefore := h.Cursors.getAttempt()
	attemptRecords = rotateScopeCandidates(attemptRecords, checkoutCursor, func(c attemptCandidate) string { return c.scope })
	var lastScannedScope string
	attemptBudgetStopped := false
	for _, item := range attemptRecords {
		if checkoutScans <= 0 || h.CleanupBatchExhausted(ctx) {
			attemptBudgetStopped = true
			break
		}
		if activeAttemptScopes[item.scope] {
			continue
		}
		if item.record != nil && item.record.InRetryBackoff(request.Now) {
			activeAttemptScopes[item.scope] = true
			continue
		}
		execPath := filepath.Join(h.Root, item.scope+"-execution")
		release, ok := h.acquireAttemptScopeCleanup(item.fullPath, execPath)
		if !ok {
			activeAttemptScopes[item.scope] = true
			continue
		}
		live, exhausted, scanErr := h.attemptScopeBusy(ctx, &checkoutScans, item.fullPath, execPath)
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
		removed, removeErr := h.removeExpiredWorkspaceLocked(ctx, root, item.fullPath, item.record, true, request, &totals.Workspaces, &totals.Attempts, &totals.Ownership)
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
			completedCursorBefore := h.Cursors.getCompleted()
			records = rotateScopeCandidates(records, completedCursorBefore, func(r OwnershipRecord) string { return r.Path })
			completedScans := MaxAttemptRetentionScans
			var lastCompletedPath string
			completedStopped := false
			for _, record := range records {
				if completedScans <= 0 || h.CleanupBatchExhausted(ctx) {
					completedStopped = true
					break
				}
				since, ok := completed[record.IssueID]
				if !ok || since.IsZero() || request.Now.Before(since.Add(time.Hour)) {
					continue
				}
				completedScans--
				lastCompletedPath = record.Path
				pids, err := h.ScanOwnedWorkspaceProcessIDs(ctx, record.Path)
				if err != nil {
					recordError(err)
					continue
				}
				if len(pids) > 0 {
					continue
				}
				_, removeErr := h.removeExpiredWorkspace(ctx, root, record, request, &totals.Workspaces, &totals.Attempts, &totals.Ownership)
				recordError(removeErr)
			}
			h.Cursors.setCompleted(nextRetentionCursor(completedStopped, lastCompletedPath, completedCursorBefore))
		}
	}
	recordError(h.sweepQuarantine(ctx, root, request.Now, &totals.Quarantine))
	recordError(SweepHookLogs(root, request.Now, &totals.HookLogs))
	if !h.CleanupBatchExhausted(ctx) {
		recordError(h.sweepAttempts(ctx, root, request, &totals.Attempts))
	}
	if attemptScoped {
		execScans := (MaxAttemptRetentionScans - MaxAttemptRetentionScans/2) + checkoutScans
		execStopped, execCursorAfter, execErr := h.sweepAttemptExecutionDirs(ctx, root, execCandidates, checkoutCountByScope, activeAttemptScopes, execCursorBefore, &execScans, &totals.Attempts)
		recordError(execErr)
		h.Cursors.setAttempt(
			nextRetentionCursor(attemptBudgetStopped, lastScannedScope, checkoutCursor),
			nextRetentionCursor(execStopped, execCursorAfter, execCursorBefore),
		)
	}
	recordError(h.sweepLanding(ctx, root, request, attemptScoped, activeAttemptScopes, &totals.Landing))
	if request.ProjectCheckouts != nil {
		recordError(sweepProjectCheckouts(ctx, *request.ProjectCheckouts, h.ScanOwnedWorkspaceProcessIDs, h.AcquireSourceCommonDirLock, &totals.Clones, &totals.Staging, &totals.Scanned))
	}
	recordError(h.MaintainSourceRepo(ctx, request.Now))
	h.Logger.Info("workspace retention sweep", "workdir", h.Root, "totals", totals, "errors", len(failures))
	return totals, errors.Join(failures...)
}

func (h *Host) acquireAttemptScopeCleanup(paths ...string) (func(), bool) {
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
		wtRelease, ok := h.TryAcquireWorktreeOperation(clean)
		if !ok {
			releaseAll()
			return nil, false
		}
		releases = append(releases, wtRelease)
		release, ok := h.TryCleanupUse(clean)
		if !ok {
			releaseAll()
			return nil, false
		}
		releases = append(releases, release)
		execRelease, ok := h.TryCleanupExecutionUse(clean)
		if !ok {
			releaseAll()
			return nil, false
		}
		releases = append(releases, execRelease)
		sessionRelease, ok := h.TryCleanupOpenSession(clean)
		if !ok {
			releaseAll()
			return nil, false
		}
		releases = append(releases, sessionRelease)
	}
	return releaseAll, true
}

func (h *Host) attemptScopeBusy(ctx context.Context, remainingScans *int, paths ...string) (bool, bool, error) {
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
		pids, err := h.ScanOwnedWorkspaceProcessIDs(ctx, path)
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

func (h *Host) sweepAttemptExecutionDirs(ctx context.Context, root *os.Root, candidates []struct{ name, scope string }, checkoutCountByScope map[string]int, activeAttemptScopes map[string]bool, cursor string, remainingScans *int, total *RemovalTotal) (bool, string, error) {
	candidates = rotateScopeCandidates(candidates, cursor, func(c struct{ name, scope string }) string { return c.scope })
	var failures []error
	var lastScope string
	stopped := false
	for _, candidate := range candidates {
		if *remainingScans <= 0 || h.CleanupBatchExhausted(ctx) {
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
		execPath := filepath.Join(h.Root, candidate.name)
		release, ok := h.acquireAttemptScopeCleanup(execPath)
		if !ok {
			continue
		}
		live, exhausted, err := h.attemptScopeBusy(ctx, remainingScans, execPath)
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
		if !h.TakeCleanupSlot(ctx) {
			release()
			stopped = true
			break
		}
		if err := CleanupScratchVolumes(ctx, root, candidate.name, execPath, h.CleanupScratchVolumes); err != nil {
			release()
			failures = append(failures, err)
			continue
		}
		if err := RemovePath(root, candidate.name, total); err != nil {
			failures = append(failures, err)
		}
		release()
	}
	return stopped, lastScope, errors.Join(failures...)
}

func FailureBackoff(failures int) time.Duration {
	if failures <= 1 {
		return FailureBaseBackoff
	}
	backoff := FailureBaseBackoff
	for i := 1; i < failures && backoff < FailureMaxBackoff; i++ {
		backoff *= 2
	}
	return min(backoff, FailureMaxBackoff)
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

func (h *Host) sweepLanding(ctx context.Context, root *os.Root, request Request, attemptScoped bool, activeAttemptScopes map[string]bool, total *RemovalTotal) error {
	release, err := h.AcquireSourceOperation(ctx)
	if err != nil {
		return err
	}
	output, err := h.ReadGitAt(ctx, h.SourceRoot, "worktree", "list", "--porcelain", "-z")
	release()
	if err != nil {
		return err
	}
	active := map[string]bool{}
	for _, issue := range request.Active {
		active[issue.Key] = true
		active[issue.LegacyKey] = true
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
		if locked || path == "" || !h.PathWithin(h.Root, path) {
			continue
		}
		landing := h.IsLandingWorkspacePath(path) && filepath.Dir(filepath.Dir(filepath.Dir(path))) == filepath.Join(h.Root, ".detent")
		staging := filepath.Dir(path) == h.Root && strings.HasPrefix(filepath.Base(path), "landing-")
		if !landing && !staging {
			continue
		}
		key := filepath.Base(path)
		if filepath.Dir(path) == h.Root {
			if trimmed, ok := stripLandingWorktreePrefix(key); ok {
				key = trimmed
			}
		}
		scope, issueKey := h.SplitCheckoutIssueKey(key)
		if scope != "" {
			if !attemptScoped || !workpath.ValidAttemptScope(scope, request.Organization, request.Project) || activeAttemptScopes[scope] {
				continue
			}
		} else if h.MatchesNativeWorkspaceKey(key) || active[issueKey] {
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
			fullPath := filepath.Join(h.Root, name)
			if seenPaths[filepath.Clean(fullPath)] {
				continue
			}
			scope, _ := h.SplitCheckoutIssueKey(key)
			if !workpath.ValidAttemptScope(scope, request.Organization, request.Project) || activeAttemptScopes[scope] {
				continue
			}
			candidates = append(candidates, landingRetentionCandidate{path: fullPath, name: name, attemptScoped: true, orphan: true})
		}
	}
	cursorBefore := h.Cursors.getLanding()
	candidates = rotateScopeCandidates(candidates, cursorBefore, func(c landingRetentionCandidate) string { return c.path })
	remainingScans := MaxAttemptRetentionScans
	var lastPath string
	stopped := false
	for _, candidate := range candidates {
		if remainingScans <= 0 || h.CleanupBatchExhausted(ctx) {
			stopped = true
			break
		}
		var budgetStopped bool
		var sweepErr error
		if candidate.orphan {
			budgetStopped, sweepErr = h.sweepOrphanLandingDir(ctx, root, request, candidate.name, candidate.path, &remainingScans, total)
		} else {
			budgetStopped, sweepErr = h.sweepLandingEntry(ctx, root, request, candidate.path, candidate.attemptScoped, &remainingScans, total)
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
	h.Cursors.setLanding(nextRetentionCursor(stopped, lastPath, cursorBefore))
	pruneRelease, err := h.AcquireSourceOperation(ctx)
	if err != nil {
		failures = append(failures, err)
	} else {
		_, pruneErr := h.RunGit(ctx, "worktree", "prune")
		pruneRelease()
		if pruneErr != nil {
			failures = append(failures, pruneErr)
		}
	}
	return errors.Join(failures...)
}

func (h *Host) sweepLandingEntry(ctx context.Context, root *os.Root, request Request, path string, attemptScoped bool, remainingScans *int, total *RemovalTotal) (bool, error) {
	if attemptScoped {
		release, ok := h.acquireAttemptScopeCleanup(path)
		if !ok {
			return false, nil
		}
		defer release()
	}
	relative, err := filepath.Rel(h.Root, path)
	if err != nil {
		return false, err
	}
	info, err := root.Lstat(relative)
	var at time.Time
	exists := false
	if errors.Is(err, fs.ErrNotExist) {
		at, err = h.missingLandingWorktreeTime(ctx, path)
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
	pids, err := h.ScanOwnedWorkspaceProcessIDs(ctx, path)
	if err != nil {
		return false, err
	}
	if len(pids) > 0 {
		return false, nil
	}
	if !h.TakeCleanupSlot(ctx) {
		return true, nil
	}
	var size int64
	if exists {
		size, err = retentionBytesWritable(root, relative)
		if err != nil {
			return false, err
		}
	}
	if err := h.PreserveLandingRecord(ctx, path); err != nil {
		return false, err
	}
	release, err := h.AcquireSourceOperation(ctx)
	if err != nil {
		return false, err
	}
	removeErr := h.RemoveLandingWorktree(ctx, h.SourceRoot, path)
	release()
	if removeErr != nil {
		return false, removeErr
	}
	total.Count++
	total.Bytes += size
	return false, h.RemoveOwnershipRecord(path)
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

func (h *Host) orphanLandingOwnedOrPlain(ctx context.Context, root *os.Root, name, fullPath string) (bool, error) {
	owned, err := h.CleanupOwnershipRecorded(ctx, fullPath)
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
	if h.IsSourceWorktree(ctx, fullPath) {
		return true, nil
	}
	sourceCommon, err := h.GitCommonDir(ctx, h.SourceRoot)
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
	return h.PathWithin(filepath.Join(sourceCommon, "worktrees"), h.BestEffortCanonicalPath(target)), nil
}

func (h *Host) sweepOrphanLandingDir(ctx context.Context, root *os.Root, request Request, name, fullPath string, remainingScans *int, total *RemovalTotal) (bool, error) {
	release, ok := h.acquireAttemptScopeCleanup(fullPath)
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
	eligible, err := h.orphanLandingOwnedOrPlain(ctx, root, name, fullPath)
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
	pids, err := h.ScanOwnedWorkspaceProcessIDs(ctx, fullPath)
	if err != nil {
		return false, err
	}
	if len(pids) > 0 {
		return false, nil
	}
	if !h.TakeCleanupSlot(ctx) {
		return true, nil
	}
	if err := h.PreserveLandingRecord(ctx, fullPath); err != nil {
		return false, err
	}
	if err := CleanupScratchVolumes(ctx, root, name, fullPath, h.CleanupScratchVolumes); err != nil {
		return false, err
	}
	if err := RemovePath(root, name, total); err != nil {
		return false, err
	}
	return false, h.RemoveOwnershipRecord(fullPath)
}

func (h *Host) missingLandingWorktreeTime(ctx context.Context, path string) (time.Time, error) {
	common, err := h.GitCommonDir(ctx, h.SourceRoot)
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

func CloseRoot(logger *slog.Logger, root *os.Root) {
	if err := root.Close(); err != nil && logger != nil {
		logger.Warn("close retention root", "error", err)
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

func CleanupScratchVolumes(ctx context.Context, root *os.Root, relPath, fullPath string, cleanup func(context.Context, string) error) error {
	err := cleanup(ctx, fullPath)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	if chmodErr := makeRetentionTreeWritable(root, relPath); chmodErr != nil {
		return errors.Join(err, chmodErr)
	}
	return cleanup(ctx, fullPath)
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

func RemovePath(root *os.Root, path string, total *RemovalTotal) error {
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

func (h *Host) sweepQuarantine(ctx context.Context, root *os.Root, now time.Time, total *RemovalTotal) error {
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
		name := entry.Name()
		for i := range name {
			if name[i] != '-' || len(name[i+1:]) < len(QuarantineTimestampFormat) {
				continue
			}
			at, err := time.Parse(QuarantineTimestampFormat, name[i+1:i+1+len(QuarantineTimestampFormat)])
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
		if h.CleanupBatchExhausted(ctx) {
			break
		}
		if i < 5 && now.Before(candidate.at.Add(3*24*time.Hour)) {
			continue
		}
		relative := filepath.Join(parent, candidate.name)
		path := filepath.Join(h.Root, relative)
		pids, err := h.ScanOwnedWorkspaceProcessIDs(ctx, path)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if len(pids) > 0 {
			continue
		}
		if err := RemovePath(root, relative, total); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func SweepHookLogs(root *os.Root, now time.Time, total *RemovalTotal) error {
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
		return RemovePath(root, path, total)
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (h *Host) sweepAttempts(ctx context.Context, root *os.Root, request Request, total *RemovalTotal) error {
	orphanErr := h.PruneOrphanedExecutionScratch(ctx, request.Now, total)
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return errors.Join(orphanErr, err)
	}
	var parents []string
	for _, entry := range entries {
		if entry.IsDir() && entry.Name() != ".detent" {
			parents = append(parents, filepath.Join(entry.Name(), h.WorkerScratchRelativePath))
		}
	}
	failures := []error{orphanErr, h.SweepScratchParents(ctx, root, h.Root, parents, request, total)}
	failures = append(failures, h.sweepExternalScratch(ctx, request, total))
	return errors.Join(failures...)
}

func (h *Host) sweepExternalScratch(ctx context.Context, request Request, total *RemovalTotal) error {
	current := h.WorkerScratchBase()
	err := h.sweepScratchBase(ctx, current, request, total)
	if base, baseErr := h.ExistingExecutionScratchRoot(); baseErr == nil && base != "" {
		err = errors.Join(err, h.sweepScratchBase(ctx, base, request, total))
	}
	if shared := h.SharedWorkerScratchBase(); shared != current {
		if _, statErr := os.Lstat(h.WorkerScratchGroupIn(shared, h.Root)); !errors.Is(statErr, fs.ErrPermission) {
			err = errors.Join(err, h.sweepScratchBase(ctx, shared, request, total))
		}
	}
	return err
}

func (h *Host) sweepScratchBase(ctx context.Context, base string, request Request, total *RemovalTotal) error {
	group := h.WorkerScratchGroupIn(base, h.Root)
	if _, err := os.Lstat(group); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := h.EnsurePrivateDirectories(base, group); err != nil {
		return err
	}
	root, err := os.OpenRoot(group)
	if err != nil {
		return err
	}
	defer CloseRoot(h.Logger, root)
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
	err = h.SweepScratchParents(ctx, root, group, parents, request, total)
	for _, parent := range parents {
		if _, statErr := os.Lstat(filepath.Join(h.Root, parent)); !errors.Is(statErr, fs.ErrNotExist) {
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

func (h *Host) SweepScratchParents(ctx context.Context, root *os.Root, base string, parents []string, request Request, total *RemovalTotal) error {
	activeScopes := make(map[string]struct{}, len(request.Active))
	for _, issue := range request.Active {
		if scope := strings.TrimSpace(issue.AttemptScope); scope != "" {
			activeScopes[scope] = struct{}{}
		}
	}
	activePaths := make([]string, 0, len(request.ActivePaths))
	for _, path := range request.ActivePaths {
		if trimmed := strings.TrimSpace(path); trimmed != "" {
			if h.BestEffortCanonicalPath != nil {
				trimmed = h.BestEffortCanonicalPath(trimmed)
			}
			activePaths = append(activePaths, trimmed)
		}
	}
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
			if h.CleanupBatchExhausted(ctx) {
				break
			}
			if !attempt.IsDir() || !strings.HasPrefix(attempt.Name(), "attempt-") {
				continue
			}
			if _, active := activeScopes[attempt.Name()]; active {
				continue
			}
			path := filepath.Join(parent, attempt.Name())
			fullPath := filepath.Join(base, path)
			if h.scratchPathOverlapsActive(fullPath, activePaths) {
				continue
			}
			var registered, terminal bool
			if request.ScratchState != nil {
				registered, terminal, err = request.ScratchState(ctx, fullPath)
				if err != nil {
					failures = append(failures, err)
					continue
				}
			}
			info, err := attempt.Info()
			if err != nil {
				failures = append(failures, err)
				continue
			}
			if !terminal && (registered || request.Now.Before(info.ModTime().Add(time.Hour))) {
				continue
			}
			pids, err := h.ScanOwnedWorkspaceProcessIDs(ctx, fullPath)
			if err != nil {
				failures = append(failures, err)
				continue
			}
			if len(pids) > 0 {
				continue
			}
			if err := CleanupScratchVolumes(ctx, root, path, fullPath, h.CleanupScratchVolumes); err != nil {
				failures = append(failures, fmt.Errorf("detach scratch volumes %s: %w", path, err))
				continue
			}
			if err := RemovePath(root, path, total); err != nil {
				failures = append(failures, fmt.Errorf("remove scratch %s: %w", path, err))
			}
		}
	}
	return errors.Join(failures...)
}

func (h *Host) scratchPathOverlapsActive(path string, activePaths []string) bool {
	if len(activePaths) == 0 || h.PathWithin == nil || h.BestEffortCanonicalPath == nil {
		return false
	}
	canonical := h.BestEffortCanonicalPath(path)
	for _, active := range activePaths {
		if h.PathWithin(active, canonical) || h.PathWithin(canonical, active) {
			return true
		}
	}
	return false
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
