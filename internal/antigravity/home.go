package antigravity

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/digitaldrywood/detent/internal/procgroup"
)

func (b *AgentBackend) applyHomeEnvironment(cmd *exec.Cmd) error {
	if b.options.Home == "" {
		return nil
	}
	if err := ensureDarwinKeychains(runtime.GOOS, b.options.Home, os.UserHomeDir); err != nil {
		return err
	}
	procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{"HOME": b.options.Home}})
	return nil
}

func ensureDarwinKeychains(goos, customHome string, userHomeDir func() (string, error)) error {
	if goos != "darwin" {
		return nil
	}
	customHome = strings.TrimSpace(customHome)
	if customHome == "" || userHomeDir == nil {
		return nil
	}
	userHome, err := userHomeDir()
	if err != nil || strings.TrimSpace(userHome) == "" {
		return nil
	}
	if sameDirectory(customHome, userHome) {
		return nil
	}
	src := filepath.Join(userHome, "Library", "Keychains")
	if _, err := os.Stat(src); err != nil {
		return nil
	}
	dst := filepath.Join(customHome, "Library", "Keychains")
	if _, err := os.Lstat(dst); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect Antigravity keychains path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return fmt.Errorf("create Antigravity Library directory: %w", err)
	}
	if err := os.Symlink(src, dst); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("link Antigravity keychains: %w", err)
	}
	return nil
}

func sameDirectory(a, b string) bool {
	aClean := filepath.Clean(a)
	bClean := filepath.Clean(b)
	if aClean == bClean {
		return true
	}
	aEval, aErr := filepath.EvalSymlinks(aClean)
	bEval, bErr := filepath.EvalSymlinks(bClean)
	if aErr == nil && bErr == nil && aEval == bEval {
		return true
	}
	aInfo, aStatErr := os.Stat(aClean)
	bInfo, bStatErr := os.Stat(bClean)
	return aStatErr == nil && bStatErr == nil && os.SameFile(aInfo, bInfo)
}
