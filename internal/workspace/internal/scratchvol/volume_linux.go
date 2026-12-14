//go:build linux

package scratchvol

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/digitaldrywood/detent/internal/workspace/internal/workpath"
)

const ImageName = ".detent-scratch.dmg"

func Prepare(_ context.Context, _, scratch string, _ uint64) (string, error) { return scratch, nil }
func Cleanup(context.Context, string) error                                  { return nil }
func Detach(context.Context, string) error                                   { return nil }
func HasVolume(string) (bool, error)                                         { return false, nil }

func HasMountedVolume(root string) (bool, error) {
	if strings.TrimSpace(root) == "" {
		return false, nil
	}
	root, err := workpath.CanonicalExistingPath(root)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	rootInfo, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	parentInfo, err := os.Lstat(filepath.Dir(root))
	if err != nil {
		return true, err
	}
	if rootStat, ok := rootInfo.Sys().(*syscall.Stat_t); ok {
		if parentStat, ok := parentInfo.Sys().(*syscall.Stat_t); ok && rootStat.Dev != parentStat.Dev {
			return true, nil
		}
	}
	file, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return true, fmt.Errorf("read mountinfo: %w", err)
	}
	mounted, scanErr := mountinfoHasMount(file, root)
	closeErr := file.Close()
	if err := errors.Join(scanErr, closeErr); err != nil {
		return true, err
	}
	return mounted, nil
}
