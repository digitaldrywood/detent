package remotecheck

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	defaultMinFreeBytes        uint64 = 4 << 30
	defaultMaxGoCacheBytes     uint64 = 2 << 30
	defaultMaxLintCacheBytes   uint64 = 1 << 30
	defaultMaxCacheBytes       uint64 = 4 << 30
	defaultMaxSharedCacheBytes uint64 = 6 << 30
	defaultMaxGitObjectsBytes  uint64 = 2 << 30
	defaultStaleArtifactAge           = 30 * time.Minute
	maxPruneScanEntries               = 512
	gitGCTimeout                      = 30 * time.Second
)

var sharedCachePruneOrder = []string{
	"detent",
	"golangci-lint",
	"go-build",
	"npm",
	"go-mod",
}

var ownCacheRelTargets = [][]string{
	{"golangci-lint-cache"},
	{"gocache"},
	{"home", ".cache"},
	{"home", ".npm"},
	{"home", ".local", "share"},
	{"home", "go", "pkg", "mod"},
}

type ActiveTracker struct {
	mu     sync.Mutex
	counts map[string]int
}

func NewActiveTracker() *ActiveTracker {
	return &ActiveTracker{counts: make(map[string]int)}
}

func (t *ActiveTracker) Acquire(paths ...string) func() {
	if t == nil {
		return func() {}
	}
	normalized := make([]string, 0, len(paths))
	for _, p := range paths {
		if norm := normalizeTrackPath(p); norm != "" {
			normalized = append(normalized, norm)
		}
	}
	if len(normalized) == 0 {
		return func() {}
	}
	t.mu.Lock()
	if t.counts == nil {
		t.counts = make(map[string]int)
	}
	for _, p := range normalized {
		t.counts[p]++
	}
	t.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			for _, p := range normalized {
				if n := t.counts[p]; n <= 1 {
					delete(t.counts, p)
				} else {
					t.counts[p] = n - 1
				}
			}
		})
	}
}

func (t *ActiveTracker) IsActive(path string) bool {
	if t == nil {
		return false
	}
	target := normalizeTrackPath(path)
	if target == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for active := range t.counts {
		if pathsOverlap(active, target) {
			return true
		}
	}
	return false
}

func (t *ActiveTracker) HasOtherActive(excluded ...string) bool {
	if t == nil {
		return false
	}
	own := make([]string, 0, len(excluded))
	for _, p := range excluded {
		if norm := normalizeTrackPath(p); norm != "" {
			own = append(own, norm)
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for active, count := range t.counts {
		if count <= 0 {
			continue
		}
		matchedOwn := false
		for _, p := range own {
			if pathsOverlap(active, p) {
				matchedOwn = true
				break
			}
		}
		if !matchedOwn {
			return true
		}
	}
	return false
}

func normalizeTrackPath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	cleaned := filepath.Clean(trimmed)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	ancestor := existingAncestor(cleaned)
	if ancestor == "" {
		return cleaned
	}
	resolvedAncestor, err := filepath.EvalSymlinks(ancestor)
	if err != nil {
		return cleaned
	}
	rel, err := filepath.Rel(ancestor, cleaned)
	if err != nil {
		return cleaned
	}
	return filepath.Clean(filepath.Join(resolvedAncestor, rel))
}

func pathsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	return pathContains(a, b) || pathContains(b, a)
}

func pathContains(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isTempArtifactName(name string) bool {
	return strings.HasPrefix(name, ".tmp") || strings.HasSuffix(name, ".tmp")
}

func isGitTempObjectName(name string) bool {
	return strings.HasPrefix(name, "tmp_pack_") || strings.HasPrefix(name, "tmp_obj_")
}

func closeRootBestEffort(root *os.Root) {
	if root == nil {
		return
	}
	if err := root.Close(); err != nil {
		return
	}
}

func openRealRoot(dir string) (*os.Root, bool) {
	cleaned := filepath.Clean(strings.TrimSpace(dir))
	if cleaned == "" || cleaned == "." {
		return nil, false
	}
	info, err := os.Lstat(cleaned)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, false
	}
	root, err := os.OpenRoot(cleaned)
	if err != nil {
		return nil, false
	}
	return root, true
}

func openRealSubroot(parent *os.Root, parts ...string) (*os.Root, bool) {
	if parent == nil || len(parts) == 0 {
		return nil, false
	}
	current := parent
	owned := false
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || filepath.Base(part) != part {
			if owned {
				closeRootBestEffort(current)
			}
			return nil, false
		}
		info, err := current.Lstat(part)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			if owned {
				closeRootBestEffort(current)
			}
			return nil, false
		}
		next, err := current.OpenRoot(part)
		if err != nil {
			if owned {
				closeRootBestEffort(current)
			}
			return nil, false
		}
		if owned {
			closeRootBestEffort(current)
		}
		current = next
		owned = true
	}
	return current, true
}

func openContainedSubdir(anchor, target string) (*os.Root, bool) {
	anchorRoot, ok := openRealRoot(anchor)
	if !ok {
		return nil, false
	}
	rel, err := filepath.Rel(anchor, target)
	if err != nil {
		closeRootBestEffort(anchorRoot)
		return nil, false
	}
	if rel == "." {
		return anchorRoot, true
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	subRoot, ok := openRealSubroot(anchorRoot, parts...)
	closeRootBestEffort(anchorRoot)
	return subRoot, ok
}

func splitRemoteCheckDetentAnchor(cleaned string) (string, []string, bool) {
	var tail []string
	cur := cleaned
	for {
		base := filepath.Base(cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", nil, false
		}
		if base == ".detent" && (len(tail) == 0 || tail[len(tail)-1] == "remote-check") {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, base)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return parent, parts, true
		}
		tail = append(tail, base)
		cur = parent
	}
}

func (w *WarmCheckout) openContainedDir(dir string) (*os.Root, bool) {
	cleaned := filepath.Clean(strings.TrimSpace(dir))
	if cleaned == "" || cleaned == "." {
		return nil, false
	}
	if w != nil {
		if wsRoot := filepath.Clean(strings.TrimSpace(w.WorkspaceRoot)); wsRoot != "" && wsRoot != "." && pathContains(wsRoot, cleaned) {
			return openContainedSubdir(wsRoot, cleaned)
		}
	}
	if anchor, parts, ok := splitRemoteCheckDetentAnchor(cleaned); ok {
		anchorRoot, ok := openRealRoot(anchor)
		if !ok {
			return nil, false
		}
		defer closeRootBestEffort(anchorRoot)
		return openRealSubroot(anchorRoot, parts...)
	}
	if w != nil {
		for _, candidate := range []string{w.CacheBaseDir, w.Dir, w.SharedCacheDir} {
			anchor := filepath.Clean(strings.TrimSpace(candidate))
			if anchor == "" || anchor == "." || anchor == cleaned {
				continue
			}
			if pathContains(anchor, cleaned) {
				return openContainedSubdir(anchor, cleaned)
			}
		}
	}
	return openRealRoot(cleaned)
}

func dirSizeBytesInRoot(root *os.Root, limit uint64) (uint64, bool) {
	if root == nil {
		return 0, false
	}
	var total uint64
	if err := fs.WalkDir(root.FS(), ".", func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil || info.Size() <= 0 {
			return nil
		}
		total += uint64(info.Size())
		if limit > 0 && total > limit {
			return fs.SkipAll
		}
		return nil
	}); err != nil {
		return total, true
	}
	return total, true
}

func subDirSizeBytesInRoot(parent *os.Root, limit uint64, parts ...string) (uint64, bool) {
	subRoot, ok := openRealSubroot(parent, parts...)
	if !ok {
		return 0, false
	}
	defer closeRootBestEffort(subRoot)
	return dirSizeBytesInRoot(subRoot, limit)
}

func makeDirWritableInRoot(root *os.Root) {
	if root == nil {
		return
	}
	if walkErr := fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink == 0 && d.IsDir() {
			info, infoErr := d.Info()
			if infoErr == nil {
				if chmodErr := root.Chmod(rel, info.Mode().Perm()|0o700); chmodErr != nil {
					return nil
				}
			}
		}
		return nil
	}); walkErr != nil {
		return
	}
}

func removePathInRootBestEffort(parent *os.Root, name string) {
	if parent == nil {
		return
	}
	cleaned := strings.TrimSpace(name)
	if cleaned == "" || cleaned == "." || cleaned == ".." || filepath.Base(cleaned) != cleaned {
		return
	}
	if err := parent.RemoveAll(cleaned); err == nil || os.IsNotExist(err) {
		return
	}
	if info, lstatErr := parent.Lstat(cleaned); lstatErr == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
		if root, openErr := parent.OpenRoot(cleaned); openErr == nil {
			makeDirWritableInRoot(root)
			closeRootBestEffort(root)
		}
	}
	if err := parent.RemoveAll(cleaned); err != nil {
		return
	}
}

func removeRelPathInRootBestEffort(root *os.Root, parts ...string) {
	if root == nil || len(parts) == 0 {
		return
	}
	if len(parts) == 1 {
		removePathInRootBestEffort(root, parts[0])
		return
	}
	parent, ok := openRealSubroot(root, parts[:len(parts)-1]...)
	if !ok {
		return
	}
	defer closeRootBestEffort(parent)
	removePathInRootBestEffort(parent, parts[len(parts)-1])
}

func clearDirContentsInRootBestEffort(root *os.Root) {
	entries := readDirBoundedInRoot(root, maxPruneScanEntries)
	for _, entry := range entries {
		removePathInRootBestEffort(root, entry.Name())
	}
}

func readDirBoundedInRoot(root *os.Root, limit int) []os.DirEntry {
	if root == nil {
		return nil
	}
	f, err := root.Open(".")
	if err != nil {
		return nil
	}
	entries, err := f.ReadDir(limit)
	if closeErr := f.Close(); closeErr != nil && len(entries) == 0 {
		return nil
	}
	if err != nil && len(entries) == 0 {
		return nil
	}
	return entries
}

func entryStale(entry os.DirEntry, cutoff time.Time) bool {
	info, err := entry.Info()
	if err != nil {
		return false
	}
	return info.ModTime().Before(cutoff)
}

func (w *WarmCheckout) now() time.Time {
	if w != nil && w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *WarmCheckout) staleAge() time.Duration {
	if w != nil && w.StaleAge > 0 {
		return w.StaleAge
	}
	return defaultStaleArtifactAge
}

func (w *WarmCheckout) AcquireActive() func() {
	if w == nil || w.Active == nil {
		return func() {}
	}
	return w.Active.Acquire(w.Dir, w.CacheBaseDir)
}

func (w *WarmCheckout) isProtectedPath(path string) bool {
	norm := normalizeTrackPath(path)
	if norm == "" {
		return true
	}
	if ownDir := normalizeTrackPath(w.Dir); ownDir != "" && pathsOverlap(ownDir, norm) {
		return true
	}
	if ownCache := normalizeTrackPath(w.CacheBaseDir); ownCache != "" && pathsOverlap(ownCache, norm) {
		return true
	}
	if w.Active != nil && w.Active.IsActive(norm) {
		return true
	}
	return false
}

func (w *WarmCheckout) touchActiveDirs() {
	ts := w.now()
	for _, dir := range []string{strings.TrimSpace(w.Dir), strings.TrimSpace(w.CacheBaseDir)} {
		if dir == "" {
			continue
		}
		dirRoot, ok := w.openContainedDir(dir)
		if !ok {
			continue
		}
		if chtimesErr := dirRoot.Chtimes(".", ts, ts); chtimesErr != nil {
			closeRootBestEffort(dirRoot)
			continue
		}
		closeRootBestEffort(dirRoot)
	}
}

func (w *WarmCheckout) pruneDisk(ctx context.Context) {
	base := strings.TrimSpace(w.CacheBaseDir)
	w.pruneGitTempObjects()

	var baseRoot *os.Root
	if base != "" {
		if opened, ok := w.openContainedDir(base); ok {
			baseRoot = opened
			defer closeRootBestEffort(baseRoot)

			removePathInRootBestEffort(baseRoot, "gotmp")
			w.pruneTempEntriesInRoot(baseRoot, base, true, time.Time{})

			maxGoCache := w.MaxGoCacheBytes
			if maxGoCache == 0 {
				maxGoCache = defaultMaxGoCacheBytes
			}
			if size, ok := subDirSizeBytesInRoot(baseRoot, maxGoCache, "gocache"); ok && size > maxGoCache {
				removePathInRootBestEffort(baseRoot, "gocache")
			}

			maxLintCache := defaultMaxLintCacheBytes
			if size, ok := subDirSizeBytesInRoot(baseRoot, maxLintCache, "golangci-lint-cache"); ok && size > maxLintCache {
				removePathInRootBestEffort(baseRoot, "golangci-lint-cache")
			}

			maxCache := w.MaxCacheBytes
			if maxCache == 0 {
				maxCache = defaultMaxCacheBytes
			}
			if size, ok := dirSizeBytesInRoot(baseRoot, maxCache); ok && size > maxCache {
				w.pruneOwnCachesToBudget(baseRoot, maxCache)
			}
		}
	}

	if checkRoot := w.remoteCheckRoot(); checkRoot != "" {
		w.pruneTempEntriesInDir(checkRoot, true, time.Time{})
	}

	w.pruneSharedCacheToBudget()

	cutoff := w.now().Add(-w.staleAge())
	w.pruneWorkspaceArtifacts(false, cutoff)

	minFree := w.MinFreeBytes
	if minFree == 0 {
		minFree = defaultMinFreeBytes
	}
	freeFn := w.FreeBytes
	if freeFn == nil {
		freeFn = filesystemFreeBytes
	}
	probePath := w.diskProbePath()
	lowDisk := false
	if probePath != "" {
		if free, err := freeFn(probePath); err == nil && free < minFree {
			lowDisk = true
		}
	}

	if lowDisk {
		w.pruneOwnCachesAll(baseRoot)
		if dir := strings.TrimSpace(w.Dir); dir != "" {
			if dirRoot, ok := w.openContainedDir(dir); ok {
				removePathInRootBestEffort(dirRoot, ".cache")
				closeRootBestEffort(dirRoot)
			}
		}
		if free, err := freeFn(probePath); err == nil && free < minFree {
			w.pruneSharedCacheAll()
		}
		if free, err := freeFn(probePath); err == nil && free < minFree {
			w.pruneWorkspaceArtifacts(true, time.Time{})
		}
		if free, err := freeFn(probePath); err == nil && free < minFree {
			w.runGitGC(ctx)
		}
		return
	}

	if dir := strings.TrimSpace(w.Dir); dir != "" {
		if dirRoot, ok := w.openContainedDir(dir); ok {
			size, sizeOK := subDirSizeBytesInRoot(dirRoot, defaultMaxGitObjectsBytes, ".git", "objects")
			closeRootBestEffort(dirRoot)
			if sizeOK && size > defaultMaxGitObjectsBytes {
				w.runGitGC(ctx)
			}
		}
	}
}

func (w *WarmCheckout) diskProbePath() string {
	for _, candidate := range []string{w.CacheBaseDir, w.Dir, w.SharedCacheDir, w.WorkspaceRoot} {
		if probe := existingAncestor(candidate); probe != "" {
			return probe
		}
	}
	return ""
}

func (w *WarmCheckout) remoteCheckRoot() string {
	dir := strings.TrimSpace(w.Dir)
	if dir == "" {
		return ""
	}
	parent := filepath.Dir(filepath.Clean(dir))
	if filepath.Base(parent) == "checkout" {
		return filepath.Dir(parent)
	}
	return ""
}

func (w *WarmCheckout) pruneOwnCachesToBudget(baseRoot *os.Root, maxBytes uint64) {
	if baseRoot == nil {
		return
	}
	for _, target := range ownCacheRelTargets {
		removeRelPathInRootBestEffort(baseRoot, target...)
		if size, ok := dirSizeBytesInRoot(baseRoot, maxBytes); !ok || size <= maxBytes {
			return
		}
	}
}

func (w *WarmCheckout) pruneOwnCachesAll(baseRoot *os.Root) {
	if baseRoot == nil {
		return
	}
	removePathInRootBestEffort(baseRoot, "gotmp")
	for _, target := range ownCacheRelTargets {
		removeRelPathInRootBestEffort(baseRoot, target...)
	}
}

func (w *WarmCheckout) pruneSharedCacheToBudget() {
	shared := strings.TrimSpace(w.SharedCacheDir)
	if shared == "" {
		return
	}
	if w.Active != nil && w.Active.HasOtherActive(w.Dir, w.CacheBaseDir) {
		return
	}
	sharedRoot, ok := w.openContainedDir(shared)
	if !ok {
		return
	}
	defer closeRootBestEffort(sharedRoot)

	w.pruneTempEntriesInRoot(sharedRoot, shared, true, time.Time{})
	maxShared := w.MaxSharedCacheBytes
	if maxShared == 0 {
		maxShared = defaultMaxSharedCacheBytes
	}
	if size, ok := dirSizeBytesInRoot(sharedRoot, maxShared); !ok || size <= maxShared {
		return
	}
	for _, sub := range sharedCachePruneOrder {
		if subRoot, ok := openRealSubroot(sharedRoot, sub); ok {
			clearDirContentsInRootBestEffort(subRoot)
			closeRootBestEffort(subRoot)
		}
		if size, ok := dirSizeBytesInRoot(sharedRoot, maxShared); !ok || size <= maxShared {
			return
		}
	}
}

func (w *WarmCheckout) pruneSharedCacheAll() {
	shared := strings.TrimSpace(w.SharedCacheDir)
	if shared == "" {
		return
	}
	if w.Active != nil && w.Active.HasOtherActive(w.Dir, w.CacheBaseDir) {
		return
	}
	sharedRoot, ok := w.openContainedDir(shared)
	if !ok {
		return
	}
	defer closeRootBestEffort(sharedRoot)

	w.pruneTempEntriesInRoot(sharedRoot, shared, true, time.Time{})
	for _, sub := range sharedCachePruneOrder {
		if subRoot, ok := openRealSubroot(sharedRoot, sub); ok {
			clearDirContentsInRootBestEffort(subRoot)
			closeRootBestEffort(subRoot)
		}
	}
}

func (w *WarmCheckout) pruneTempEntriesInDir(dir string, ignoreAge bool, cutoff time.Time) {
	dirRoot, ok := w.openContainedDir(dir)
	if !ok {
		return
	}
	defer closeRootBestEffort(dirRoot)
	w.pruneTempEntriesInRoot(dirRoot, dir, ignoreAge, cutoff)
}

func (w *WarmCheckout) pruneTempEntriesInRoot(dirRoot *os.Root, dirPath string, ignoreAge bool, cutoff time.Time) {
	for _, entry := range readDirBoundedInRoot(dirRoot, maxPruneScanEntries) {
		name := entry.Name()
		if !isTempArtifactName(name) {
			continue
		}
		full := filepath.Join(dirPath, name)
		if w.Active != nil && w.Active.IsActive(full) {
			continue
		}
		if !ignoreAge && !entryStale(entry, cutoff) {
			continue
		}
		removePathInRootBestEffort(dirRoot, name)
	}
}

func (w *WarmCheckout) pruneGitTempObjects() {
	dir := strings.TrimSpace(w.Dir)
	if dir == "" {
		return
	}
	dirRoot, ok := w.openContainedDir(dir)
	if !ok {
		return
	}
	defer closeRootBestEffort(dirRoot)

	objectsRoot, ok := openRealSubroot(dirRoot, ".git", "objects")
	if !ok {
		return
	}
	defer closeRootBestEffort(objectsRoot)

	for _, entry := range readDirBoundedInRoot(objectsRoot, maxPruneScanEntries) {
		if isGitTempObjectName(entry.Name()) {
			removePathInRootBestEffort(objectsRoot, entry.Name())
		}
	}
	if packRoot, ok := openRealSubroot(objectsRoot, "pack"); ok {
		for _, entry := range readDirBoundedInRoot(packRoot, maxPruneScanEntries) {
			if isGitTempObjectName(entry.Name()) {
				removePathInRootBestEffort(packRoot, entry.Name())
			}
		}
		closeRootBestEffort(packRoot)
	}
}

func (w *WarmCheckout) pruneWorkspaceArtifacts(ignoreAge bool, cutoff time.Time) {
	root := strings.TrimSpace(w.WorkspaceRoot)
	if root == "" {
		return
	}
	workspaceRoot, ok := openRealRoot(root)
	if !ok {
		return
	}
	defer closeRootBestEffort(workspaceRoot)

	for _, entry := range readDirBoundedInRoot(workspaceRoot, maxPruneScanEntries) {
		name := entry.Name()
		full := filepath.Join(root, name)
		if isTempArtifactName(name) {
			if !w.isProtectedPath(full) && (ignoreAge || entryStale(entry, cutoff)) {
				removePathInRootBestEffort(workspaceRoot, name)
			}
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		projectRoot, ok := openRealSubroot(workspaceRoot, name)
		if !ok {
			continue
		}
		w.pruneTempEntriesInRoot(projectRoot, full, ignoreAge, cutoff)
		if remoteCheckRoot, ok := openRealSubroot(projectRoot, ".detent", "remote-check"); ok {
			remoteCheckDir := filepath.Join(full, ".detent", "remote-check")
			w.pruneTempEntriesInRoot(remoteCheckRoot, remoteCheckDir, ignoreAge, cutoff)
			for _, sub := range []string{"cache", "checkout"} {
				if subRoot, ok := openRealSubroot(remoteCheckRoot, sub); ok {
					w.pruneUnprotectedChildrenInRoot(subRoot, filepath.Join(remoteCheckDir, sub), ignoreAge, cutoff)
					closeRootBestEffort(subRoot)
				}
			}
			closeRootBestEffort(remoteCheckRoot)
		}
		closeRootBestEffort(projectRoot)
	}
}

func (w *WarmCheckout) pruneUnprotectedChildren(dir string, ignoreAge bool, cutoff time.Time) {
	cleaned := filepath.Clean(strings.TrimSpace(dir))
	if cleaned == "" || cleaned == "." {
		return
	}
	if w != nil {
		if wsRoot := filepath.Clean(strings.TrimSpace(w.WorkspaceRoot)); wsRoot != "" && wsRoot != "." && !pathContains(wsRoot, cleaned) {
			return
		}
	}
	dirRoot, ok := w.openContainedDir(cleaned)
	if !ok {
		return
	}
	defer closeRootBestEffort(dirRoot)
	w.pruneUnprotectedChildrenInRoot(dirRoot, cleaned, ignoreAge, cutoff)
}

func (w *WarmCheckout) pruneUnprotectedChildrenInRoot(dirRoot *os.Root, dirPath string, ignoreAge bool, cutoff time.Time) {
	for _, entry := range readDirBoundedInRoot(dirRoot, maxPruneScanEntries) {
		name := entry.Name()
		full := filepath.Join(dirPath, name)
		if w.isProtectedPath(full) {
			continue
		}
		if !ignoreAge && !entryStale(entry, cutoff) {
			continue
		}
		removePathInRootBestEffort(dirRoot, name)
	}
}

func (w *WarmCheckout) runGitGC(ctx context.Context) {
	dir := strings.TrimSpace(w.Dir)
	if dir == "" {
		return
	}
	dirRoot, ok := w.openContainedDir(dir)
	if !ok {
		return
	}
	gitInfo, err := dirRoot.Lstat(".git")
	closeRootBestEffort(dirRoot)
	if err != nil || gitInfo.Mode()&os.ModeSymlink != 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	gcCtx, cancel := context.WithTimeout(ctx, gitGCTimeout)
	defer cancel()
	if _, err := runGit(gcCtx, dir, gitGCEnv(dir), "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "gc", "--prune=now"); err != nil {
		return
	}
}

func gitGCEnv(dir string) []string {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		absDir = filepath.Clean(dir)
	}
	resolvedDir := absDir
	if resolved, evalErr := filepath.EvalSymlinks(absDir); evalErr == nil {
		resolvedDir = filepath.Clean(resolved)
	}
	ceilings := make([]string, 0, 2)
	if parent := filepath.Dir(resolvedDir); parent != "" && parent != resolvedDir {
		ceilings = append(ceilings, parent)
	}
	if absParent := filepath.Dir(absDir); absParent != "" && absParent != absDir && absParent != filepath.Dir(resolvedDir) {
		ceilings = append(ceilings, absParent)
	}

	source := os.Environ()
	env := make([]string, 0, len(source)+3)
	for _, entry := range source {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(key)) {
		case "GIT_DIR",
			"GIT_WORK_TREE",
			"GIT_COMMON_DIR",
			"GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_CEILING_DIRECTORIES",
			"GIT_NAMESPACE",
			"GIT_SUPER_PREFIX",
			"GIT_PREFIX",
			"GIT_SHALLOW_FILE",
			"GIT_GRAFT_FILE",
			"GIT_REPLACE_REF_BASE":
			continue
		}
		env = append(env, entry)
	}
	if len(ceilings) > 0 {
		env = append(env, "GIT_CEILING_DIRECTORIES="+strings.Join(ceilings, string(filepath.ListSeparator)))
	}
	env = append(env,
		"GIT_DIR="+filepath.Join(resolvedDir, ".git"),
		"GIT_WORK_TREE="+resolvedDir,
	)
	return env
}
