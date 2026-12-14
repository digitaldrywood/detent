// Package toolcache manages the host Go caches shared by workers and operators.
package toolcache

import (
	"context"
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

	commandshell "github.com/digitaldrywood/detent/internal/shell"
)

// Paths are resolved by Go, including operator environment and GOENV settings.
type Paths struct {
	Build   string `json:"GOCACHE"`
	Modules string `json:"GOMODCACHE"`
	Program string `json:"GOCACHEPROG"`
}

// Resolve discovers the daemon's host caches once, independently of any worker
// module or cancellation. Discovery failure never prevents a worker from starting.
func Resolve(ctx context.Context) (Paths, error) {
	paths, err := hostPaths()
	if root := WorkerBuildCache(ctx); root != "" {
		paths.Build = root
		if modules := managedModuleCache(root); modules != "" {
			paths.Modules = modules
		}
	}
	return paths, err
}

var hostPaths = sync.OnceValues(func() (Paths, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	paths, err := resolve(ctx)
	if err != nil {
		slog.Warn("host Go cache discovery unavailable; continuing without cache roots", "error", err)
	}
	return paths, err
})

const BuildCacheNamespaceEnvironment = "DETENT_GO_BUILD_CACHE_NAMESPACE"

func ProjectBuildCacheNamespace() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve project cache home: %w", err)
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return "", fmt.Errorf("resolve project cache home path: %w", err)
	}
	return filepath.Join(home, ".detent", "project-go-cache"), nil
}

func resolve(ctx context.Context) (Paths, error) {
	paths := Paths{Build: os.Getenv("GOCACHE"), Modules: os.Getenv("GOMODCACHE"), Program: os.Getenv("GOCACHEPROG")}
	if paths.Build != "" && paths.Modules != "" && (paths.Program != "" || os.Getenv("GOENV") == "off") {
		return paths, nil
	}
	cmd := exec.CommandContext(ctx, "go", "env", "-json", "GOCACHE", "GOMODCACHE", "GOCACHEPROG")
	cmd.Dir = os.TempDir()
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	if output, err := commandshell.CommandOutput(ctx, cmd, false); err == nil {
		var discovered Paths
		if json.Unmarshal(output, &discovered) == nil {
			if paths.Build == "" {
				paths.Build = discovered.Build
			}
			if paths.Modules == "" {
				paths.Modules = discovered.Modules
			}
			if paths.Program == "" {
				paths.Program = discovered.Program
			}
		}
	}
	if paths.Build == "" {
		if root, err := os.UserCacheDir(); err == nil {
			paths.Build = filepath.Join(root, "go-build")
		}
	}
	if paths.Modules == "" {
		root := os.Getenv("GOPATH")
		if root == "" {
			if home, err := os.UserHomeDir(); err == nil {
				root = filepath.Join(home, "go")
			}
		}
		if roots := filepath.SplitList(root); len(roots) > 0 && roots[0] != "" {
			paths.Modules = filepath.Join(roots[0], "pkg", "mod")
		}
	}
	if paths.Build == "" && paths.Modules == "" {
		return paths, errors.New("no host Go cache paths available")
	}
	return paths, nil
}

// Size counts regular files without following symlinks.
func Size(root string) (int64, error) { return size(context.Background(), root) }

func size(ctx context.Context, root string) (int64, error) {
	if root == "" || root == "off" {
		return 0, nil
	}
	return walkSize(ctx, func(visit fs.WalkDirFunc) error { return filepath.WalkDir(root, visit) })
}

func sizeFS(ctx context.Context, filesystem fs.FS, root string) (int64, error) {
	return walkSize(ctx, func(visit fs.WalkDirFunc) error { return fs.WalkDir(filesystem, root, visit) })
}

func walkSize(ctx context.Context, walk func(fs.WalkDirFunc) error) (int64, error) {
	var size int64
	err := walk(func(path string, entry fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil {
				return err
			}
			size += info.Size()
		}
		return nil
	})
	return size, err
}

// RemoveLegacy removes only the former Detent-owned cache root and returns
// reclaimed bytes and the absolute, home-expanded workspace root.
func RemoveLegacy(workspaceRoot string) (reclaimed int64, resolvedRoot string, err error) {
	return RemoveLegacyContext(context.Background(), workspaceRoot)
}

func RemoveLegacyContext(ctx context.Context, workspaceRoot string) (reclaimed int64, resolvedRoot string, err error) {
	return removeLegacy(ctx, workspaceRoot, (*os.Root).Chmod)
}

func removeLegacy(ctx context.Context, workspaceRoot string, chmod func(*os.Root, string, os.FileMode) error) (reclaimed int64, resolvedRoot string, err error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return 0, "", nil
	}
	if workspaceRoot == "~" || strings.HasPrefix(workspaceRoot, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return 0, "", fmt.Errorf("resolve workspace home: %w", err)
		}
		workspaceRoot = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(workspaceRoot, "~"), "/"))
	}
	resolved, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return 0, "", fmt.Errorf("resolve workspace root: %w", err)
	}
	// Keep both traversal and deletion beneath the workspace, even when an
	// intermediate component is a symlink or is replaced during cleanup.
	workspace, err := os.OpenRoot(resolved)
	if os.IsNotExist(err) {
		return 0, resolved, nil
	}
	if err != nil {
		return 0, resolved, err
	}
	defer func() {
		err = errors.Join(err, workspace.Close())
	}()
	const root = ".detent/cache"
	// Go module caches contain read-only directories. Restore owner access
	// before unlinking their contents, without following directory symlinks.
	if err := fs.WalkDir(workspace.FS(), root, func(path string, entry fs.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if err := chmod(workspace, path, info.Mode()|0700); err != nil {
			slog.Warn("cannot repair legacy cache directory permissions; continuing removal", "path", path, "error", err)
			return fs.SkipDir
		}
		return nil
	}); err != nil {
		return 0, resolved, err
	}
	// Measure after restoring traversal permissions. An inaccessible subtree
	// must not prevent RemoveAll from removing accessible siblings.
	size, err := sizeFS(ctx, workspace.FS(), root)
	if err != nil && !os.IsPermission(err) {
		return 0, resolved, err
	}
	if err := workspace.RemoveAll(root); err != nil {
		return 0, resolved, err
	}
	return size, resolved, nil
}

// Report describes the locally resolved caches for doctor and status.
type Report struct {
	Deferred         bool   `json:"deferred,omitempty"`
	AgeExpiredBytes  int64  `json:"age_expired_bytes"`
	SizeEvictedBytes int64  `json:"size_evicted_bytes"`
	RetainedBytes    int64  `json:"retained_bytes"`
	BuildPath        string `json:"build_path"`
	BuildBytes       int64  `json:"build_bytes"`
	ModulePath       string `json:"module_path,omitempty"`
	ModuleBytes      int64  `json:"module_bytes,omitempty"`
	Error            string `json:"error,omitempty"`
	LastTrim         string `json:"last_trim,omitempty"`
}

func Inspect(ctx context.Context) Report { return inspect(ctx, Resolve) }

func inspect(ctx context.Context, resolvePaths func(context.Context) (Paths, error)) Report {
	paths, err := resolvePaths(ctx)
	if err != nil {
		return Report{Error: err.Error()}
	}
	report := ReadTrimReport(paths.Build)
	report.ModulePath = paths.Modules
	report.BuildBytes, err = size(ctx, paths.Build)
	if err != nil {
		report.Error = err.Error()
		return report
	}
	report.ModuleBytes, err = size(ctx, paths.Modules)
	if err != nil {
		report.Error = err.Error()
	}
	return report
}

func ReadTrimReport(root string) Report {
	report := Report{BuildPath: root}
	if root != "" && root != "off" {
		data, readErr := readTrimMarker(root)
		if readErr == nil {
			stamp, counts, _ := strings.Cut(strings.TrimSpace(string(data)), "\n")
			at, parseErr := time.Parse(time.RFC3339Nano, stamp)
			if parseErr == nil && counts != "" {
				_, parseErr = fmt.Sscanf(counts, "%d %d %d", &report.AgeExpiredBytes, &report.SizeEvictedBytes, &report.RetainedBytes)
			}
			if parseErr != nil {
				report.Error = "read last reaper trim: " + parseErr.Error()
			} else {
				report.LastTrim = at.UTC().Format(time.RFC3339Nano)
			}
		} else if !os.IsNotExist(readErr) {
			report.Error = "read last reaper trim: " + readErr.Error()
		}
	}
	return report
}

func readTrimMarker(root string) ([]byte, error) {
	const maxBytes = 4096
	file, err := openCacheFile(filepath.Join(root, trimMarkerName), os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.Join(errors.New("cache trim marker must be a regular file"), err, file.Close())
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if len(data) > maxBytes {
		err = errors.Join(err, errors.New("cache trim marker exceeds size limit"))
	}
	return data, errors.Join(err, file.Close())
}

func (r Report) String() string {
	detail := fmt.Sprintf("GOCACHE=%s (%s); GOMODCACHE=%s (%s)", r.BuildPath, FormatBytes(r.BuildBytes), r.ModulePath, FormatBytes(r.ModuleBytes))
	if r.Error != "" {
		detail += "; " + r.Error
	}
	return detail
}

// FormatBytes formats cache sizes in binary units for operator diagnostics.
func FormatBytes(n int64) string {
	value := float64(n)
	for _, unit := range []string{"bytes", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"} {
		if value < 1024 || unit == "EiB" {
			if unit == "bytes" {
				return fmt.Sprintf("%d bytes", n)
			}
			return fmt.Sprintf("%.1f %s", value, unit)
		}
		value /= 1024
	}
	return ""
}
