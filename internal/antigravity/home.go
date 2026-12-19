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

const ForceFileTokenStorageEnv = "AGY_CLI_FORCE_FILE_TOKEN_STORAGE"

func ApplyHomeEnvironment(cmd *exec.Cmd, home string) error {
	if home == "" {
		return nil
	}
	if err := ensureDarwinKeychains(runtime.GOOS, home, os.UserHomeDir); err != nil {
		return err
	}
	procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{
		"HOME":                   home,
		ForceFileTokenStorageEnv: "1",
	}})
	return nil
}

func (b *AgentBackend) applyHomeEnvironment(cmd *exec.Cmd) error {
	return ApplyHomeEnvironment(cmd, b.options.Home)
}

func ensureDarwinKeychains(goos, customHome string, userHomeDir func() (string, error)) error {
	if goos != "darwin" {
		return nil
	}
	if customHome == "" || userHomeDir == nil {
		return nil
	}
	userHome, err := userHomeDir()
	if err != nil || userHome == "" {
		return nil
	}
	if sameDirectory(customHome, userHome) {
		return nil
	}
	src := joinSubpath(userHome, "Library", "Keychains")
	if _, err := os.Stat(src); err != nil {
		return nil
	}
	dstLibrary := joinSubpath(customHome, "Library")
	dst := joinSubpath(dstLibrary, "Keychains")
	if _, err := os.Lstat(dst); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect Antigravity keychains path: %w", err)
	}
	if err := os.MkdirAll(dstLibrary, 0o700); err != nil {
		return fmt.Errorf("create Antigravity Library directory: %w", err)
	}
	if err := os.Symlink(src, dst); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("link Antigravity keychains: %w", err)
	}
	return nil
}

func joinSubpath(base string, elems ...string) string {
	sep := string(filepath.Separator)
	trimmed := strings.TrimRight(base, sep)
	if trimmed == "" && base != "" {
		trimmed = sep
	}
	var b strings.Builder
	b.WriteString(trimmed)
	for _, elem := range elems {
		if elem == "" {
			continue
		}
		if b.Len() > 0 && !strings.HasSuffix(b.String(), sep) {
			b.WriteString(sep)
		}
		b.WriteString(elem)
	}
	return b.String()
}

func sameDirectory(a, b string) bool {
	if a == b {
		return true
	}
	aInfo, aStatErr := os.Stat(a)
	bInfo, bStatErr := os.Stat(b)
	return aStatErr == nil && bStatErr == nil && os.SameFile(aInfo, bInfo)
}
