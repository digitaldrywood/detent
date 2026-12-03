package validationcmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/digitaldrywood/detent/internal/gobudget"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/procgroup"
)

type reviewSourceKey struct{}

func WithReviewSource(ctx context.Context) context.Context {
	return context.WithValue(ctx, reviewSourceKey{}, true)
}

func protectsReviewSource(ctx context.Context) bool {
	protected, ok := ctx.Value(reviewSourceKey{}).(bool)
	return ok && protected
}

func IsolateBuildCache(ctx context.Context, cmd *exec.Cmd, cache, namespace, pinRoot, moduleCache, scratch string, readOnly ...string) (func() error, error) {
	boundaries, writable, mounts, err := cacheSandboxPaths(cmd.Dir, cache, namespace, pinRoot, moduleCache, scratch, readOnly)
	if err != nil {
		return nil, err
	}
	moduleProxy := resolveModuleDownloadProxy(moduleCache, pinRoot)
	return buildCacheSandbox(ctx, cmd, boundaries, writable, mounts, pinRoot, moduleProxy)
}

func resolveModuleDownloadProxy(moduleCache, pinRoot string) string {
	var candidates []string
	if moduleCache != "" && moduleCache != "off" {
		candidates = append(candidates, filepath.Join(moduleCache, "cache", "download"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, "go", "pkg", "mod", "cache", "download"))
	}
	var resolvedPinRoot string
	if pinRoot != "" {
		if resolved, err := filepath.EvalSymlinks(pinRoot); err == nil {
			resolvedPinRoot = resolved
		}
	}
	for _, candidate := range candidates {
		info, err := os.Lstat(candidate)
		if err != nil || !info.IsDir() {
			continue
		}
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil || !filepath.IsAbs(resolved) {
			continue
		}
		if filepath.Base(resolved) != "download" || filepath.Base(filepath.Dir(resolved)) != "cache" {
			continue
		}
		if resolvedPinRoot != "" && overlaps(resolved, resolvedPinRoot) {
			continue
		}
		return resolved
	}
	return ""
}

func setDefaultEnv(cmd *exec.Cmd, key, value string) {
	prefix := key + "="
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	for _, entry := range cmd.Env {
		if strings.HasPrefix(entry, prefix) {
			if strings.TrimSpace(strings.TrimPrefix(entry, prefix)) != "" {
				return
			}
		}
	}
	cmd.Env = append(cmd.Env, prefix+value)
}

func cacheSandboxPaths(checkout, cache, namespace, pinRoot, moduleCache, scratch string, readOnly []string) ([]buildCacheBoundary, []string, []string, error) {
	if cache != "" {
		if !filepath.IsAbs(cache) {
			return nil, nil, nil, errors.New("validation requires an absolute managed Go cache")
		}
		if namespace == "" {
			namespace = filepath.Dir(cache)
		} else if filepath.Dir(cache) != namespace {
			return nil, nil, nil, errors.New("validation cache is outside its managed namespace")
		}
	}
	var restricted []string
	if namespace != "" {
		restricted = append(restricted, namespace)
	}
	if pinRoot != "" {
		restricted = append(restricted, pinRoot)
	}
	if moduleCache != "" && moduleCache != "off" && (namespace == "" || !containsPath(namespace, filepath.Clean(moduleCache))) {
		restricted = append(restricted, moduleCache)
	}
	boundaries := make([]buildCacheBoundary, 0, len(restricted))
	scratchInfo, err := os.Lstat(scratch)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("inspect validation scratch: %w", err)
	}
	if !scratchInfo.IsDir() {
		return nil, nil, nil, errors.New("validation scratch must be a directory")
	}
	scratch, err = filepath.EvalSymlinks(scratch)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("resolve validation scratch: %w", err)
	}
	if pinRoot != "" && !isolation.Within(pinRoot, scratch) {
		return nil, nil, nil, errors.New("validation scratch escaped its protected root")
	}
	for _, root := range restricted {
		namespace, err := filepath.EvalSymlinks(root)
		if errors.Is(err, os.ErrNotExist) && root != pinRoot {
			namespace = root
		} else if err != nil {
			return nil, nil, nil, fmt.Errorf("resolve validation cache namespace: %w", err)
		}
		if !filepath.IsAbs(namespace) || filepath.Clean(namespace) != namespace || filepath.Dir(namespace) == namespace {
			return nil, nil, nil, errors.New("validation requires a dedicated cache namespace")
		}
		boundary := buildCacheBoundary{namespace: namespace}
		if root == pinRoot && isolation.Within(namespace, scratch) {
			boundary.scratch = scratch
		}
		boundaries = append(boundaries, boundary)
	}
	checkout, err = filepath.EvalSymlinks(checkout)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("resolve validation checkout: %w", err)
	}
	writable := []string{scratch}
	if checkout != scratch && !isolation.Within(scratch, checkout) {
		writable = append(writable, checkout)
	}
	for _, dir := range writable {
		if !filepath.IsAbs(dir) || filepath.Dir(dir) == dir {
			return nil, nil, nil, errors.New("validation writable directory must be below the filesystem root")
		}
		for _, boundary := range boundaries {
			if dir == boundary.scratch {
				continue
			}
			if dir == boundary.namespace || isolation.Within(dir, boundary.namespace) || isolation.Within(boundary.namespace, dir) {
				return nil, nil, nil, errors.New("validation writable directory overlaps a protected namespace")
			}
		}
	}
	var mounts []string
	for _, dir := range readOnly {
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("resolve validation input mount: %w", err)
		}
		if slices.ContainsFunc(writable, func(root string) bool {
			return (dir == root || isolation.Within(root, dir)) && (resolved == root || isolation.Within(root, resolved))
		}) {
			continue
		}
		if !filepath.IsAbs(dir) || filepath.Dir(dir) == dir ||
			slices.ContainsFunc(boundaries, func(boundary buildCacheBoundary) bool {
				return overlaps(dir, boundary.namespace) || overlaps(resolved, boundary.namespace)
			}) {
			return nil, nil, nil, errors.New("validation input mount overlaps a protected namespace")
		}
		mounts = append(mounts, dir)
	}
	return boundaries, writable, mounts, nil
}

func wrapCacheSandbox(cmd *exec.Cmd, path string, args []string) {
	cmd.Args = append(append(args, cmd.Path), cmd.Args[1:]...)
	cmd.Path = path
}

func overlaps(first, second string) bool {
	return first == second || isolation.Within(first, second) || isolation.Within(second, first)
}

func containsPath(root, path string) bool {
	return path == root || isolation.Within(root, path)
}

type buildCacheBoundary struct {
	namespace string
	scratch   string
}

func RestrictedEnvironment(inherited []string, scratch string) []string {
	env := []string{"HOME=" + scratch, "GOENV=off", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
	for _, entry := range inherited {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch key {
		case "PATH", "LANG", "LC_ALL", "LC_CTYPE", "TERM",
			"GOROOT", "GOTOOLCHAIN", "GOOS", "GOARCH", "GOFLAGS", "GOEXPERIMENT", "GOWORK",
			"GOMAXPROCS", gobudget.TestProcsEnvironment, "CGO_ENABLED", "CC", "CXX", "SDKROOT", "DEVELOPER_DIR":
			env = append(env, entry)
		case "GOSUMDB":
			if value == "off" {
				env = append(env, entry)
			}
		}
	}
	return env
}

func PrepareBuildCacheEnvironment(cmd *exec.Cmd, scratch string, managed bool) {
	variables := map[string]string{
		"GOMODCACHE":       filepath.Join(scratch, "go-modules"),
		"XDG_CACHE_HOME":   filepath.Join(scratch, "cache"),
		"npm_config_cache": filepath.Join(scratch, "npm-cache"),
	}
	if !managed {
		variables["GOCACHE"] = filepath.Join(scratch, "go-build")
	}
	procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: variables})
}
