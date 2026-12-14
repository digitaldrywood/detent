package toolcache

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const defaultLintCacheMaxBytes int64 = 1 << 30

func ResolveLintCache() string {
	return resolveLintCache(os.Getenv, os.UserCacheDir)
}

func resolveLintCache(getenv func(string) string, userCacheDir func() (string, error)) string {
	if raw := strings.TrimSpace(getenv("GOLANGCI_LINT_CACHE")); raw != "" {
		if raw == "off" {
			return ""
		}
		return filepath.Clean(raw)
	}
	dir, err := userCacheDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		return ""
	}
	return filepath.Join(filepath.Clean(dir), "golangci-lint")
}

func TrimHostLintCache(ctx context.Context, policy Policy, now time.Time) (int64, error) {
	return TrimLintCache(ctx, ResolveLintCache(), policy, now)
}

func TrimLintCache(ctx context.Context, root string, policy Policy, now time.Time) (reclaimed int64, err error) {
	root = strings.TrimSpace(root)
	if root == "" || root == "off" {
		return 0, nil
	}
	if !filepath.IsAbs(root) {
		return 0, errors.New("golangci-lint cache root must be an absolute path")
	}
	root = filepath.Clean(root)
	info, err := os.Lstat(root)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return 0, errors.New("golangci-lint cache root must be a real directory")
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return 0, err
	}
	if resolved != root {
		return 0, errors.New("golangci-lint cache root must not traverse symlinks")
	}

	policy = lintCachePolicy(policy)
	capacity, capacityErr := CapacityBytes(root)
	if capacityErr != nil {
		capacity = 0
	}
	policy = policy.NormalizedForCapacity(capacity)

	cache, err := os.OpenRoot(root)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, cache.Close()) }()

	marked := false
	for _, name := range []string{"README", "trim.txt"} {
		if markerInfo, statErr := cache.Lstat(name); statErr == nil && markerInfo.Mode().IsRegular() {
			marked = true
			break
		}
	}
	if !marked {
		return 0, nil
	}

	topEntries, err := fs.ReadDir(cache.FS(), ".")
	if err != nil {
		return 0, err
	}

	var total int64
	var candidates []trimEntry
	evictionCutoff := now.Add(-nativeSizeEvictionWindow)
	for _, bucket := range topEntries {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if !cacheShardName.MatchString(bucket.Name()) {
			continue
		}
		bucketInfo, statErr := cache.Lstat(bucket.Name())
		if os.IsNotExist(statErr) {
			continue
		}
		if statErr != nil {
			return 0, statErr
		}
		if bucketInfo.Mode()&os.ModeSymlink != 0 || !bucketInfo.IsDir() {
			continue
		}
		children, readErr := fs.ReadDir(cache.FS(), bucket.Name())
		if os.IsNotExist(readErr) {
			continue
		}
		if readErr != nil {
			return 0, readErr
		}
		for _, child := range children {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if !cacheEntryName.MatchString(child.Name()) || !child.Type().IsRegular() {
				continue
			}
			rel := path.Join(bucket.Name(), child.Name())
			entryInfo, infoErr := cache.Lstat(rel)
			if os.IsNotExist(infoErr) {
				continue
			}
			if infoErr != nil {
				return 0, infoErr
			}
			if !entryInfo.Mode().IsRegular() {
				continue
			}
			size := entryInfo.Size()
			total += size
			if entryInfo.ModTime().Before(evictionCutoff) {
				candidates = append(candidates, trimEntry{
					name:     rel,
					bytes:    size,
					modified: entryInfo.ModTime(),
				})
			}
		}
	}

	if policy.reclaimBytes > 0 {
		retained := total
		for _, candidate := range candidates {
			if candidate.modified.Before(now.Add(-policy.MaxAge)) {
				retained -= candidate.bytes
			}
		}
		policy.MaxBytes = min(policy.MaxBytes, max(1, retained-policy.reclaimBytes))
	}
	slices.SortFunc(candidates, func(a, b trimEntry) int { return a.modified.Compare(b.modified) })

	ageCutoff := now.Add(-policy.MaxAge)
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return reclaimed, err
		}
		aged := candidate.modified.Before(ageCutoff)
		if !aged && total <= policy.MaxBytes {
			continue
		}
		current, statErr := cache.Lstat(candidate.name)
		if os.IsNotExist(statErr) {
			continue
		}
		if statErr != nil {
			return reclaimed, statErr
		}
		if !current.Mode().IsRegular() || !current.ModTime().Equal(candidate.modified) {
			continue
		}
		if removeErr := cache.Remove(candidate.name); removeErr != nil && !os.IsNotExist(removeErr) {
			return reclaimed, removeErr
		}
		reclaimed += candidate.bytes
		total -= candidate.bytes
	}
	return reclaimed, nil
}

func lintCachePolicy(policy Policy) Policy {
	if policy.MaxBytes == 0 {
		policy.MaxBytes = defaultLintCacheMaxBytes
	}
	return policy
}
