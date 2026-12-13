package scratch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/digitaldrywood/detent/internal/toolcache"
)

type RemovalError struct {
	Path            string
	RemediationText string
	Err             error
}

func (e *RemovalError) Error() string {
	return fmt.Sprintf("remove workspace path %q: %v; remediation: %s", e.Path, e.Err, e.RemediationText)
}

func (e *RemovalError) Unwrap() error {
	return e.Err
}

func (e *RemovalError) WorkspacePath() string {
	return e.Path
}

func (e *RemovalError) Remediation() string {
	return e.RemediationText
}

func RemovePath(root, path string, validatePath func(root, path string) (string, error), remediation string) error {
	path, err := validatePath(root, path)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(path); err != nil {
		if !errors.Is(err, fs.ErrPermission) {
			return err
		}
		if chmodErr := MakeTreeRemovable(path); chmodErr != nil {
			return &RemovalError{
				Path:            path,
				RemediationText: remediation,
				Err:             errors.Join(err, fmt.Errorf("remediate workspace permissions: %w", chmodErr)),
			}
		}
		if retryErr := os.RemoveAll(path); retryErr != nil {
			return &RemovalError{
				Path:            path,
				RemediationText: remediation,
				Err:             retryErr,
			}
		}
	}
	exists, err := pathExists(path)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("workspace path still exists after removal: %s", path)
	}
	return nil
}

func RemediatePermissions(root, path string, validatePath func(root, path string) (string, error)) (string, error) {
	validated, err := validatePath(root, path)
	if err != nil {
		return path, err
	}
	return validated, MakeTreeRemovable(validated)
}

func MakeTreeRemovable(path string) error {
	return filepath.WalkDir(path, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect %s: %w", path, err)
		}
		mode := info.Mode().Perm()
		if entry.IsDir() {
			mode |= 0o700
		} else {
			mode |= 0o600
		}
		if err := os.Chmod(path, mode); err != nil { // #nosec G122 -- the path is confined by validatePath and symlinks are skipped before chmod.
			return fmt.Errorf("chmod %s: %w", path, err)
		}
		return nil
	})
}

func RemoveReleased(ctx context.Context, root, path string, validatePath func(root, path string) (string, error), detachVolumes func(context.Context, string) error, remediation string, reclaimTimeout time.Duration) error {
	if runtime.GOOS == "darwin" && detachVolumes != nil {
		checked, err := validatePath(root, path)
		if err != nil {
			return err
		}
		if err := detachVolumes(ctx, checked); err != nil {
			return err
		}
	}
	err := RemovePath(root, path, validatePath, remediation)
	if !errors.Is(err, fs.ErrPermission) || runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return err
	}
	path, checkErr := validatePath(root, path)
	if checkErr != nil {
		return errors.Join(err, checkErr)
	}
	ctx, cancel := context.WithTimeout(ctx, reclaimTimeout)
	defer cancel()
	if reclaimErr := toolcache.ReclaimReleasedScratch(ctx, path); reclaimErr != nil {
		return errors.Join(err, reclaimErr)
	}
	return RemovePath(root, path, validatePath, remediation)
}

func QuarantineReleased(root, name string, expected os.FileInfo) (err error) {
	directory, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, directory.Close()) }()
	current, err := directory.Lstat(name)
	if err != nil {
		return err
	}
	if !os.SameFile(expected, current) {
		return errors.New("released scratch directory changed")
	}
	target := strings.TrimSuffix(name, "-execution") + RetiredExecutionSuffix
	if _, err := directory.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		return os.ErrExist
	}
	return directory.Rename(name, target)
}

type RetireOptions struct {
	Root                 string
	AttemptID            string
	ExecutionScratchPath func(root string) (string, error)
	Canonicalize         func(string) (string, error)
	ValidatePath         func(root, path string) (string, error)
	ScanProcesses        func(context.Context, string) ([]int, error)
	DetachVolumes        func(context.Context, string) error
	Reclaimer            *toolcache.ReleasedScratchReclaimer
	Remediation          string
	ReclaimTimeout       time.Duration
}

func RetireReleased(ctx context.Context, opts RetireOptions) (bool, error) {
	if !filepath.IsAbs(opts.Root) {
		return false, errors.New("released execution scratch requires an absolute root")
	}
	root, err := opts.Canonicalize(opts.Root)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	path, err := opts.ExecutionScratchPath(root)
	if err != nil {
		return false, err
	}
	release, ok := ExecutionUses.TryCleanup(path)
	if !ok {
		return false, nil
	}
	defer release()
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, errors.New("released execution scratch must be a directory")
	}
	pids, err := opts.ScanProcesses(ctx, path)
	if err != nil || len(pids) != 0 {
		return false, err
	}
	if opts.Reclaimer != nil {
		path, err = opts.ValidatePath(root, path)
		if err != nil {
			return false, err
		}
		if opts.DetachVolumes != nil {
			if err := opts.DetachVolumes(ctx, path); err != nil {
				return false, err
			}
		}
		if done, err := opts.Reclaimer.Reclaim(ctx, path); err != nil || !done {
			return false, err
		}
		err = os.Remove(path)
	} else {
		err = RemoveReleased(ctx, root, path, opts.ValidatePath, opts.DetachVolumes, opts.Remediation, opts.ReclaimTimeout)
	}
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if runtime.GOOS != "darwin" || !errors.Is(err, syscall.ENOTEMPTY) {
		return false, err
	}
	if err := QuarantineReleased(root, filepath.Base(path), info); err != nil {
		return false, fmt.Errorf("quarantine released scratch: %w", err)
	}
	slog.WarnContext(ctx, "released execution scratch quarantined", "attempt_id", opts.AttemptID)
	return true, nil
}

func pathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("inspect path: %w", err)
}
