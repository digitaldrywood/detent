package runnercache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type BuildCache struct {
	cache             atomic.Pointer[toolcache.Managed]
	root              string
	inactive          *InactiveCaches
	inactiveNamespace func() (string, error)
	startup           *StartupVerifier
	activate          func(context.Context) (*toolcache.Managed, string, error)
	resolveNative     func(context.Context) (toolcache.Paths, error)
	lintRoot          func() string
	activating        atomic.Bool
	lintTrimming      atomic.Bool
	mu                sync.Mutex
	report            atomic.Pointer[toolcache.Report]
}

func newRunnerBuildCache(managed *toolcache.Managed, root string, inactive *InactiveCaches) *BuildCache {
	cache := &BuildCache{root: root, inactive: inactive}
	cache.cache.Store(managed)
	return cache
}

func (c *BuildCache) Current() *toolcache.Managed {
	if c == nil {
		return nil
	}
	return c.cache.Load()
}

func (c *BuildCache) TrackAttempt(attemptID string) func() {
	if c == nil || c.startup == nil || c.cache.Load() != nil {
		return func() {}
	}
	return c.startup.trackAttempt(attemptID)
}

const cacheStartupTickBudget = 32

var errCacheStartupBudgetExhausted = errors.New("cache rollout startup verification tick budget exhausted")

type cacheStartupProgress struct {
	projects    []tracker.ProjectID
	projectIdx  int
	after       string
	verifiedIDs map[string]struct{}
}

func (p *cacheStartupProgress) syncProjects(projects []tracker.ProjectID) {
	if slices.Equal(p.projects, projects) {
		return
	}
	p.projects = projects
	p.projectIdx = 0
	p.after = ""
	clear(p.verifiedIDs)
}

func (p *cacheStartupProgress) reset() {
	p.projects = nil
	p.projectIdx = 0
	p.after = ""
	p.verifiedIDs = nil
}

type cacheStartupOwnership struct {
	leases   map[tracker.LeaseID]struct{}
	attempts map[string]struct{}
}

type StartupVerifier struct {
	verify    func(context.Context, cacheStartupOwnership, *cacheStartupProgress, int) error
	leases    func() map[tracker.LeaseID]struct{}
	logger    *slog.Logger
	budget    int
	inFlight  atomic.Bool
	progress  cacheStartupProgress
	attemptMu sync.Mutex
	attempts  map[string]int
	verified  atomic.Bool
}

func NewStartupVerifier(client *api.Client, leases func() map[tracker.LeaseID]struct{}, logger *slog.Logger) *StartupVerifier {
	return &StartupVerifier{
		verify: func(ctx context.Context, ownership cacheStartupOwnership, progress *cacheStartupProgress, budget int) error {
			return verifyCacheStartupBounded(ctx, client, ownership, progress, budget)
		},
		leases: leases,
		logger: logger,
		budget: cacheStartupTickBudget,
	}
}

func (v *StartupVerifier) trackAttempt(attemptID string) func() {
	if v == nil || attemptID == "" {
		return func() {}
	}
	v.attemptMu.Lock()
	if v.attempts == nil {
		v.attempts = make(map[string]int)
	}
	v.attempts[attemptID]++
	v.attemptMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			v.attemptMu.Lock()
			defer v.attemptMu.Unlock()
			if count := v.attempts[attemptID]; count <= 1 {
				delete(v.attempts, attemptID)
			} else {
				v.attempts[attemptID] = count - 1
			}
		})
	}
}

func (v *StartupVerifier) ownership() cacheStartupOwnership {
	var owned cacheStartupOwnership
	if v.leases != nil {
		owned.leases = v.leases()
	}
	v.attemptMu.Lock()
	if len(v.attempts) > 0 {
		owned.attempts = make(map[string]struct{}, len(v.attempts))
		for attemptID := range v.attempts {
			owned.attempts[attemptID] = struct{}{}
		}
	}
	v.attemptMu.Unlock()
	return owned
}

func (v *StartupVerifier) TryVerify(ctx context.Context, initial bool) bool {
	if v == nil || v.verified.Load() {
		return true
	}
	if !v.inFlight.CompareAndSwap(false, true) {
		return false
	}
	defer v.inFlight.Store(false)
	if v.verified.Load() {
		return true
	}
	budget := v.budget
	if budget <= 0 {
		budget = cacheStartupTickBudget
	}
	if err := v.verify(ctx, v.ownership(), &v.progress, budget); err != nil {
		if initial && v.logger != nil {
			v.logger.Warn("using native cache while prior execution ownership is unverified", "error", err)
		}
		return false
	}
	v.progress.reset()
	v.verified.Store(true)
	if !initial && v.logger != nil {
		v.logger.Info("activated managed Go build cache after verifying prior execution ownership")
	}
	return true
}

var ErrNative = errors.New("runner uses the native Go build cache")

func Requested(cfg globalconfig.Config) bool {
	return ManagedSupported && cfg.Client.Configured() && cfg.Client.IdentityFile != "" && os.Getenv("GOCACHEPROG") == ""
}

func verifyCacheStartupBounded(ctx context.Context, client *api.Client, ownership cacheStartupOwnership, progress *cacheStartupProgress, budget int) error {
	file, err := runnerauth.Load(client.IdentityFile())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	identity := file.Identity
	org, err := api.RunnerOrganizationPath(identity.OrganizationID)
	if err != nil {
		return err
	}
	remaining := budget
	if budget > 0 {
		if remaining <= 0 {
			return errCacheStartupBudgetExhausted
		}
		remaining--
	}
	var owner runnerauth.Runner
	if err := client.Request(ctx, http.MethodGet, org+"/runners/"+identity.RunnerID+"/routing", nil, &owner); err != nil {
		return err
	}
	if owner.RunnerID != identity.RunnerID || owner.MachineID != identity.MachineID {
		return errors.New("cache rollout inventory identity mismatch")
	}
	for _, lease := range owner.Leases {
		if _, owned := ownership.leases[lease.ID]; !owned {
			return errors.New("cache rollout still has prior runner leases")
		}
	}
	projects := append(slices.Clone(identity.ProjectIDs), owner.ProjectIDs...)
	slices.Sort(projects)
	projects = slices.Compact(projects)
	if progress == nil {
		progress = &cacheStartupProgress{}
	}
	progress.syncProjects(projects)
	for progress.projectIdx < len(progress.projects) {
		if budget > 0 && remaining <= 0 {
			return errCacheStartupBudgetExhausted
		}
		project := progress.projects[progress.projectIdx]
		native, err := client.Native(identity.OrganizationID, project)
		if err != nil {
			return err
		}
		var budgetPtr *int
		if budget > 0 {
			budgetPtr = &remaining
		}
		if err := verifyCacheWorkersBounded(ctx, native.AttemptWorkers, native.ReleasedProvidersStopped, runner.VerifyRecoveredAttemptWorkerExited, ownership.attempts, progress, budgetPtr); err != nil {
			return err
		}
		progress.projectIdx++
		progress.after = ""
		clear(progress.verifiedIDs)
	}
	return nil
}

func verifyCacheWorkersWithOwned(ctx context.Context, inventory func(context.Context, string) (runnerauth.AttemptWorkerPage, error), providersStopped func(context.Context, string) (bool, error), verifyExited func(tracker.NativeAttemptWorker) error, ownedAttempts map[string]struct{}) error {
	var progress cacheStartupProgress
	return verifyCacheWorkersBounded(ctx, inventory, providersStopped, verifyExited, ownedAttempts, &progress, nil)
}

func verifyCacheWorkersBounded(ctx context.Context, inventory func(context.Context, string) (runnerauth.AttemptWorkerPage, error), providersStopped func(context.Context, string) (bool, error), verifyExited func(tracker.NativeAttemptWorker) error, ownedAttempts map[string]struct{}, progress *cacheStartupProgress, remaining *int) error {
	if progress == nil {
		progress = &cacheStartupProgress{}
	}
	consume := func() error {
		if remaining == nil {
			return nil
		}
		if *remaining <= 0 {
			return errCacheStartupBudgetExhausted
		}
		*remaining--
		return nil
	}
	markVerified := func(attempt string) {
		if progress.verifiedIDs == nil {
			progress.verifiedIDs = make(map[string]struct{})
		}
		progress.verifiedIDs[attempt] = struct{}{}
	}
	checkProviders := func(attempt string) error {
		if err := consume(); err != nil {
			return err
		}
		stopped, err := providersStopped(ctx, attempt)
		if err == nil && !stopped {
			err = errors.New("prior cache rollout providers are still active or unverified")
		}
		return err
	}
	for {
		if err := consume(); err != nil {
			return err
		}
		page, err := inventory(ctx, progress.after)
		if err != nil {
			return err
		}
		for _, record := range page.Workers {
			if _, owned := ownedAttempts[record.AttemptID]; owned {
				continue
			}
			if _, done := progress.verifiedIDs[record.AttemptID]; done {
				continue
			}
			if err := verifyExited(record.Worker); err != nil {
				return err
			}
			if err := checkProviders(record.AttemptID); err != nil {
				return err
			}
			markVerified(record.AttemptID)
		}
		for _, record := range page.PendingTerminations {
			if _, done := progress.verifiedIDs[record.AttemptID]; done {
				continue
			}
			if err := checkProviders(record.AttemptID); err != nil {
				return err
			}
			markVerified(record.AttemptID)
		}
		if page.Next == "" {
			progress.after = ""
			clear(progress.verifiedIDs)
			return nil
		}
		if page.Next <= progress.after {
			return errors.New("cache rollout inventory did not advance")
		}
		progress.after = page.Next
		clear(progress.verifiedIDs)
	}
}

func Resolve(ctx context.Context, cfg globalconfig.Config, native *api.NativeClient, temporaryRoots []string, resolve func(context.Context) (toolcache.Paths, error)) (*BuildCache, error) {
	if !Requested(cfg) {
		return nil, ErrNative
	}
	paths, err := resolve(ctx)
	if err != nil {
		return nil, err
	}
	if paths.Build == "off" || paths.Program != "" {
		return nil, ErrNative
	}
	if native == nil || !filepath.IsAbs(paths.Build) {
		return nil, errors.New("managed Go build cache requires a Hub project and an absolute cache path")
	}
	namespace, err := Namespace(paths, cfg.WorkspaceRoot, temporaryRoots, os.Lstat)
	if err != nil {
		return nil, err
	}
	root := ProjectPath(namespace, cfg.Client.URL, native.Scope())
	if err := prepareProjectCacheDirectories(namespace, root); err != nil {
		return nil, err
	}
	owner, err := filepath.Abs(cfg.Client.IdentityFile)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cache, err := toolcache.NewManaged(ctx, root, owner)
	if err != nil {
		return nil, err
	}
	buildCache := newRunnerBuildCache(cache, root, nil)
	buildCache.lintRoot = toolcache.ResolveLintCache
	return buildCache, nil
}

func ProjectPath(namespace, hub, scope string) string {
	key := sha256.Sum256([]byte(hub + "\x00" + scope))
	return filepath.Join(namespace, hex.EncodeToString(key[:]))
}

func TemporaryRoots() []string {
	return []string{"/tmp", "/var/tmp", os.TempDir()}
}

type cachePathLookup func(string) (os.FileInfo, error)

func (lookup cachePathLookup) memoized() cachePathLookup {
	type observation struct {
		info os.FileInfo
		err  error
	}
	seen := make(map[string]observation)
	return func(path string) (os.FileInfo, error) {
		entry, ok := seen[path]
		if !ok {
			entry.info, entry.err = lookup(path)
			seen[path] = entry
		}
		return entry.info, entry.err
	}
}

func Namespace(paths toolcache.Paths, workspaceRoot string, temporaryRoots []string, lookup cachePathLookup) (string, error) {
	lookup = lookup.memoized()
	var tempRoots []string
	for _, root := range temporaryRoots {
		absolute, err := filepath.Abs(root)
		if err != nil {
			return "", fmt.Errorf("resolve temporary cache boundary: %w", err)
		}
		resolved, err := canonicalCachePath(absolute)
		if err != nil {
			return "", fmt.Errorf("resolve temporary cache boundary: %w", err)
		}
		tempRoots = append(tempRoots, absolute, resolved)
	}
	var workspace string
	writableRoots := tempRoots
	if paths.Modules != "" && paths.Modules != "off" {
		resolved, err := canonicalCachePath(paths.Modules)
		if err != nil {
			return "", err
		}
		writableRoots = append(writableRoots, filepath.Clean(paths.Modules), resolved)
	}
	if workspaceRoot != "" {
		resolved, err := canonicalCachePath(workspaceRoot)
		if err != nil {
			return "", err
		}
		workspace = resolved
		writableRoots = append(writableRoots, filepath.Clean(workspaceRoot), workspace)
	}
	build, err := lookup.beforeRoots(paths.Build, writableRoots)
	if err != nil {
		return "", err
	}
	if workspace != "" && (lookup.within(workspace, build) || lookup.within(workspaceRoot, build)) {
		return "", errors.New("project Go build cache path traverses the runner workspace root")
	}
	namespace, err := toolcache.ProjectBuildCacheNamespace()
	if err != nil {
		return "", err
	}
	writableRoots = append(writableRoots, build, filepath.Clean(paths.Build))
	for _, root := range writableRoots {
		if lookup.within(root, namespace) || lookup.within(namespace, root) {
			return "", errors.New("project Go build cache directory overlaps a worker-writable root")
		}
	}
	return namespace, nil
}

func (lookup cachePathLookup) beforeRoots(path string, roots []string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("shared Go cache path must be absolute")
	}
	const sep = string(filepath.Separator)
	resolved, remaining := sep, strings.TrimPrefix(filepath.Clean(path), sep)
	links := 0
	for remaining != "" {
		var part string
		part, remaining, _ = strings.Cut(remaining, sep)
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			resolved = filepath.Dir(resolved)
			continue
		}
		candidate := filepath.Join(resolved, part)
		for _, root := range roots {
			if lookup.within(root, candidate) {
				return candidate, nil
			}
		}
		info, err := lookup(candidate)
		if errors.Is(err, os.ErrNotExist) || err == nil && info.IsDir() {
			resolved = candidate
			continue
		}
		if err != nil {
			return "", fmt.Errorf("inspect shared Go cache path: %w", err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return "", errors.New("shared Go cache path must contain only directories")
		}
		target, err := os.Readlink(candidate)
		if err != nil {
			return "", fmt.Errorf("read shared Go cache path link: %w", err)
		}
		links++
		if links > 255 {
			return "", errors.New("shared Go cache path has too many symbolic links")
		}
		if filepath.IsAbs(target) {
			resolved = sep
		}
		remaining = target + sep + remaining
	}
	return resolved, nil
}

func canonicalCachePath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("shared Go cache path must be absolute")
	}
	path = filepath.Clean(path)
	resolved, err := filepath.EvalSymlinks(path)
	if !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) || filepath.Dir(path) == path {
		return "", err
	}
	parent, err := canonicalCachePath(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

func (lookup cachePathLookup) within(root, path string) bool {
	lexicalRoot, lexicalPath := root, path
	darwin := runtime.GOOS == "darwin"
	if darwin {
		lexicalRoot, lexicalPath = strings.ToLower(root), strings.ToLower(path)
	}
	const separator = string(filepath.Separator)
	rel, err := filepath.Rel(lexicalRoot, lexicalPath)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+separator) {
		return true
	}
	if err != nil {
		return false
	}
	root, path = filepath.Clean(root), filepath.Clean(path)
	for {
		if lookup.sameDirectory(root, path) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

func (lookup cachePathLookup) sameDirectory(root, path string) bool {
	for root != path {
		rootInfo, rootErr := lookup(root)
		pathInfo, pathErr := lookup(path)
		if rootErr == nil && pathErr == nil {
			return rootInfo.IsDir() && pathInfo.IsDir() && os.SameFile(rootInfo, pathInfo)
		}
		if !errors.Is(rootErr, os.ErrNotExist) || !errors.Is(pathErr, os.ErrNotExist) {
			return false
		}
		rootName, pathName := filepath.Base(root), filepath.Base(path)
		if rootName != pathName && (runtime.GOOS != "darwin" || !strings.EqualFold(rootName, pathName)) {
			return false
		}
		root, path = filepath.Dir(root), filepath.Dir(path)
	}
	return true
}

func (c *BuildCache) Maintain(ctx context.Context, policy toolcache.Policy, now time.Time) error {
	return c.trimForVolume(ctx, policy, now, func(path string) (uint64, uint64, error) {
		free, freeErr := toolcache.FreeBytes(path)
		capacity, capacityErr := toolcache.CapacityBytes(path)
		return free, capacity, errors.Join(freeErr, capacityErr)
	})
}

func (c *BuildCache) Observe() *toolcache.Report {
	if c == nil {
		return nil
	}
	report := c.report.Load()
	if report == nil {
		return nil
	}
	copy := *report
	return &copy
}

func (c *BuildCache) trimForVolume(ctx context.Context, policy toolcache.Policy, now time.Time, volume func(string) (uint64, uint64, error)) error {
	if c == nil {
		return nil
	}
	if c.cache.Load() == nil && c.activate != nil && c.activating.CompareAndSwap(false, true) {
		func() {
			defer c.activating.Store(false)
			activated, root, err := c.activate(ctx)
			if err == nil && activated != nil {
				c.mu.Lock()
				if c.cache.Load() == nil {
					c.root = root
					c.cache.Store(activated)
				}
				c.mu.Unlock()
			} else if err != nil && !errors.Is(err, ErrNative) {
				slog.Warn("activate managed Go build cache", "error", err)
			}
		}()
	}
	if !c.mu.TryLock() {
		return nil
	}
	var buildRoot string
	var err error
	func() {
		defer c.mu.Unlock()
		managed := c.cache.Load()
		if managed == nil {
			buildRoot, err = c.trimNativeForVolume(ctx, policy, now, volume)
			return
		}
		buildRoot = c.root
		waitCtx := toolcache.WithWaitObserver(ctx, func(lock string, waiting bool) {
			slog.Info("managed Go build cache maintenance wait", "path", c.root, "cache_lock", lock, "waiting", waiting)
		})
		freeBefore, capacity, freeBeforeErr := volume(c.root)
		var pressureReclaim int64
		reserve := toolcache.Policy{}.NormalizedForCapacity(capacity).MaxBytes
		if freeBeforeErr == nil {
			if freeBefore < uint64(reserve) {
				headroom := min(policy.NormalizedForCapacity(capacity).MaxBytes, reserve)
				pressureReclaim = reserve - int64(freeBefore) + headroom
				policy = policy.WithReclaimBytes(pressureReclaim)
			}
		}
		var report toolcache.Report
		report, err = managed.Maintain(waitCtx, policy, now)
		c.report.Store(&report)
		freeAfter, _, freeAfterErr := volume(c.root)
		if pressureReclaim > 0 && freeAfterErr == nil && freeAfter < uint64(reserve) && c.inactive != nil {
			err = errors.Join(err, c.inactive.reclaim(waitCtx, c.root, reserve-int64(freeAfter)))
			freeAfter, _, freeAfterErr = volume(c.root)
		}
		status := "complete"
		if report.Deferred {
			status = "busy"
		}
		if err != nil {
			status = "failed"
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			status = "cancelled"
		}
		slog.Info("managed Go build cache maintenance", "path", c.root, "status", status,
			"retained_bytes", report.RetainedBytes, "age_expired_bytes", report.AgeExpiredBytes,
			"size_evicted_bytes", report.SizeEvictedBytes,
			"pressure_reclaim_bytes", pressureReclaim, "free_bytes_before", freeBefore,
			"free_bytes_after", freeAfter, "disk_observation_error", errors.Join(freeBeforeErr, freeAfterErr))
	}()
	if c.lintRoot != nil && c.lintTrimming.CompareAndSwap(false, true) {
		defer c.lintTrimming.Store(false)
		if lintRoot := c.lintRoot(); lintRoot != "" && lintRoot != buildRoot {
			_, lintErr := toolcache.TrimLintCache(ctx, lintRoot, policy, now)
			err = errors.Join(err, lintErr)
		}
	}
	return err
}

func (c *BuildCache) trimNativeForVolume(ctx context.Context, policy toolcache.Policy, now time.Time, volume func(string) (uint64, uint64, error)) (string, error) {
	resolve := c.resolveNative
	if resolve == nil {
		resolve = toolcache.Resolve
	}
	paths, err := resolve(ctx)
	if err != nil {
		c.report.Store(&toolcache.Report{Error: err.Error()})
		return "", err
	}
	freeBefore, capacity, freeBeforeErr := volume(paths.Build)
	var pressureReclaim int64
	reserve := toolcache.Policy{}.NormalizedForCapacity(capacity).MaxBytes
	if freeBeforeErr == nil && freeBefore < uint64(reserve) {
		headroom := min(policy.NormalizedForCapacity(capacity).MaxBytes, reserve)
		pressureReclaim = reserve - int64(freeBefore) + headroom
		policy = policy.WithReclaimBytes(pressureReclaim)
	}
	report, err := toolcache.TrimWithReport(ctx, paths.Build, policy, now)
	c.report.Store(&report)
	freeAfter, _, freeAfterErr := volume(paths.Build)
	if pressureReclaim > 0 && freeAfterErr == nil && freeAfter < uint64(reserve) && c.inactive != nil {
		namespaceFn := c.inactiveNamespace
		if namespaceFn == nil {
			namespaceFn = toolcache.ProjectBuildCacheNamespace
		}
		if namespace, nsErr := namespaceFn(); nsErr == nil {
			err = errors.Join(err, c.inactive.reclaim(ctx, filepath.Join(namespace, "native"), reserve-int64(freeAfter)))
			freeAfter, _, freeAfterErr = volume(paths.Build)
		}
	}
	status := "complete"
	if err != nil {
		status = "failed"
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		status = "cancelled"
	}
	slog.Info("native Go build cache maintenance", "path", paths.Build, "status", status,
		"retained_bytes", report.RetainedBytes, "age_expired_bytes", report.AgeExpiredBytes,
		"size_evicted_bytes", report.SizeEvictedBytes,
		"pressure_reclaim_bytes", pressureReclaim, "free_bytes_before", freeBefore,
		"free_bytes_after", freeAfter, "disk_observation_error", errors.Join(freeBeforeErr, freeAfterErr))
	return paths.Build, err
}

func (c *BuildCache) Root() string {
	if c == nil {
		return ""
	}
	return c.root
}

func NewRemoteProjectBuildCache(
	ctx context.Context,
	startup *StartupVerifier,
	inactive *InactiveCaches,
	activate func(context.Context) (*toolcache.Managed, string, error),
) (*BuildCache, error) {
	if startup == nil || startup.verified.Load() {
		managed, root, err := activate(ctx)
		if err != nil {
			return nil, err
		}
		cache := newRunnerBuildCache(managed, root, inactive)
		cache.startup = startup
		cache.lintRoot = toolcache.ResolveLintCache
		return cache, nil
	}
	cache := newRunnerBuildCache(nil, "", inactive)
	cache.startup = startup
	cache.activate = activate
	cache.lintRoot = toolcache.ResolveLintCache
	return cache, nil
}

func StorageConstraint(ctx context.Context, cfg globalconfig.Config) string {
	paths, err := toolcache.Resolve(ctx)
	if err != nil {
		return "Host storage is unavailable; waiting for a storage observation."
	}
	if ManagedSupported && cfg.Client.Configured() && cfg.Client.IdentityFile != "" && paths.Build != "off" && paths.Program == "" {
		root, err := Namespace(paths, cfg.WorkspaceRoot, TemporaryRoots(), os.Lstat)
		if err != nil {
			return "Host storage is unavailable; waiting for a storage observation."
		}
		return StorageConstraintForPaths(cfg, paths, storageVolume, root)
	}
	return StorageConstraintForPaths(cfg, paths, storageVolume)
}

func storageVolume(root string) (uint64, uint64, error) {
	free, err := toolcache.FreeBytes(root)
	if err != nil {
		return 0, 0, err
	}
	total, err := toolcache.CapacityBytes(root)
	return free, total, err
}

func StorageConstraintForPaths(cfg globalconfig.Config, paths toolcache.Paths, volume func(string) (uint64, uint64, error), managedRoots ...string) string {
	roots := []string{paths.Build, cfg.WorkspaceRoot}
	if cfg.WorkspaceRoot == "" {
		roots = append(roots, filepath.Dir(cfg.Path))
	}
	roots = append(roots, managedRoots...)
	for _, root := range roots {
		if root == "" || root == "off" {
			continue
		}
		free, total, err := volume(root)
		if err != nil {
			return "Host storage is unavailable; waiting for a storage observation."
		}
		reserve := toolcache.Policy{}.NormalizedForCapacity(total).MaxBytes
		if free < uint64(reserve) {
			return fmt.Sprintf("Host storage has %s free below the %s reserve; waiting for disk space.", toolcache.FormatBytes(int64(min(free, 1<<63-1))), toolcache.FormatBytes(reserve))
		}
	}
	return ""
}
