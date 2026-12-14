package cli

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

	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type runnerBuildCache struct {
	cache    *toolcache.Managed
	root     string
	inactive *inactiveBuildCaches
	mu       sync.Mutex
	report   atomic.Pointer[toolcache.Report]
}

var errNativeBuildCache = errors.New("runner uses the native Go build cache")

func managedBuildCacheRequested(cfg BootConfig) bool {
	return managedProjectCacheSupported && cfg.Global.Client.Configured() && cfg.Global.Client.IdentityFile != "" && os.Getenv("GOCACHEPROG") == ""
}

func verifyCacheStartup(ctx context.Context, client *api.Client) error {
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
	var owner runnerauth.Runner
	if err := client.Request(ctx, http.MethodGet, org+"/runners/"+identity.RunnerID+"/routing", nil, &owner); err != nil {
		return err
	}
	if owner.RunnerID != identity.RunnerID || owner.MachineID != identity.MachineID {
		return errors.New("cache rollout inventory identity mismatch")
	}
	if len(owner.Leases) != 0 {
		return errors.New("cache rollout still has prior runner leases")
	}
	projects := append(slices.Clone(identity.ProjectIDs), owner.ProjectIDs...)
	slices.Sort(projects)
	for _, project := range slices.Compact(projects) {
		native, err := client.Native(identity.OrganizationID, project)
		if err != nil {
			return err
		}
		if err := verifyCacheWorkers(ctx, native.AttemptWorkers, native.ReleasedProvidersStopped, runner.VerifyRecoveredAttemptWorkerExited); err != nil {
			return err
		}
	}
	return nil
}

func verifyCacheWorkers(ctx context.Context, inventory func(context.Context, string) (runnerauth.AttemptWorkerPage, error), providersStopped func(context.Context, string) (bool, error), verifyExited func(tracker.NativeAttemptWorker) error) error {
	checkProviders := func(attempt string) error {
		stopped, err := providersStopped(ctx, attempt)
		if err == nil && !stopped {
			err = errors.New("prior cache rollout providers are still active or unverified")
		}
		return err
	}
	for after := ""; ; {
		page, err := inventory(ctx, after)
		if err != nil {
			return err
		}
		for _, record := range page.Workers {
			if err := verifyExited(record.Worker); err != nil {
				return err
			}
			if err := checkProviders(record.AttemptID); err != nil {
				return err
			}
		}
		for _, record := range page.PendingTerminations {
			if err := checkProviders(record.AttemptID); err != nil {
				return err
			}
		}
		if page.Next == "" {
			return nil
		}
		if page.Next <= after {
			return errors.New("cache rollout inventory did not advance")
		}
		after = page.Next
	}
}

func resolveRunnerBuildCache(ctx context.Context, cfg BootConfig, native *api.NativeClient, temporaryRoots []string, resolve func(context.Context) (toolcache.Paths, error)) (*runnerBuildCache, error) {
	if !managedBuildCacheRequested(cfg) {
		return nil, errNativeBuildCache
	}
	paths, err := resolve(ctx)
	if err != nil {
		return nil, err
	}
	if paths.Build == "off" || paths.Program != "" {
		return nil, errNativeBuildCache
	}
	if native == nil || !filepath.IsAbs(paths.Build) {
		return nil, errors.New("managed Go build cache requires a Hub project and an absolute cache path")
	}
	namespace, err := projectCacheNamespace(paths, cfg.Global.WorkspaceRoot, temporaryRoots, os.Lstat)
	if err != nil {
		return nil, err
	}
	root := projectBuildCachePath(namespace, cfg.Global.Client.URL, native.Scope())
	if err := prepareProjectCacheDirectories(namespace, root); err != nil {
		return nil, err
	}
	owner, err := filepath.Abs(cfg.Global.Client.IdentityFile)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cache, err := toolcache.NewManaged(ctx, root, owner)
	if err != nil {
		return nil, err
	}
	return &runnerBuildCache{cache: cache, root: root}, nil
}

func projectBuildCachePath(namespace, hub, scope string) string {
	key := sha256.Sum256([]byte(hub + "\x00" + scope))
	return filepath.Join(namespace, hex.EncodeToString(key[:]))
}

func runnerCacheTemporaryRoots() []string {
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

func projectCacheNamespace(paths toolcache.Paths, workspaceRoot string, temporaryRoots []string, lookup cachePathLookup) (string, error) {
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

func (c *runnerBuildCache) maintain(ctx context.Context, policy toolcache.Policy, now time.Time) error {
	return c.trimForVolume(ctx, policy, now, func(path string) (uint64, uint64, error) {
		free, freeErr := toolcache.FreeBytes(path)
		capacity, capacityErr := toolcache.CapacityBytes(path)
		return free, capacity, errors.Join(freeErr, capacityErr)
	})
}

func (c *runnerBuildCache) observe() *toolcache.Report {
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

func (c *runnerBuildCache) trimForVolume(ctx context.Context, policy toolcache.Policy, now time.Time, volume func(string) (uint64, uint64, error)) error {
	if c == nil || !c.mu.TryLock() {
		return nil
	}
	defer c.mu.Unlock()
	ctx = toolcache.WithWaitObserver(ctx, func(lock string, waiting bool) {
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
	report, err := c.cache.Maintain(ctx, policy, now)
	c.report.Store(&report)
	freeAfter, _, freeAfterErr := volume(c.root)
	if pressureReclaim > 0 && freeAfterErr == nil && freeAfter < uint64(reserve) && c.inactive != nil {
		err = errors.Join(err, c.inactive.reclaim(ctx, c.root, reserve-int64(freeAfter)))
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
	return err
}
