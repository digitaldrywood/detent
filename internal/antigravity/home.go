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
	return applyHomeEnvironment(cmd, runtime.GOOS, home, os.UserHomeDir, os.UserCacheDir)
}

func (b *AgentBackend) applyHomeEnvironment(cmd *exec.Cmd) error {
	return ApplyHomeEnvironment(cmd, b.options.Home)
}

func applyHomeEnvironment(
	cmd *exec.Cmd,
	goos string,
	home string,
	userHomeDir func() (string, error),
	userCacheDir func() (string, error),
) error {
	if home == "" {
		return nil
	}
	if err := ensureDarwinKeychains(goos, home, userHomeDir); err != nil {
		return err
	}
	if cmd == nil {
		return nil
	}
	variables := map[string]string{
		"HOME":                   home,
		ForceFileTokenStorageEnv: "1",
	}
	preserveGoCacheDefaults(variables, cmd.Environ(), goos, userHomeDir, userCacheDir)
	procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: variables})
	return nil
}

func preserveGoCacheDefaults(
	variables map[string]string,
	current []string,
	goos string,
	userHomeDir func() (string, error),
	userCacheDir func() (string, error),
) {
	existing := environmentValues(current, goos)
	needGoCache := !hasEnvironmentValue(existing, "GOCACHE", goos)
	needLintCache := !hasEnvironmentValue(existing, "GOLANGCI_LINT_CACHE", goos)
	if (needGoCache || needLintCache) && userCacheDir != nil {
		if cacheDir, err := userCacheDir(); err == nil && strings.TrimSpace(cacheDir) != "" {
			cleanCacheDir := filepath.Clean(cacheDir)
			if needGoCache {
				variables["GOCACHE"] = filepath.Join(cleanCacheDir, "go-build")
			}
			if needLintCache {
				variables["GOLANGCI_LINT_CACHE"] = filepath.Join(cleanCacheDir, "golangci-lint")
			}
		}
	}
	if !hasEnvironmentValue(existing, "GOMODCACHE", goos) {
		if modCache := defaultGoModCache(existing, goos, userHomeDir); modCache != "" {
			variables["GOMODCACHE"] = modCache
		}
	}
}

func defaultGoModCache(existing map[string]string, goos string, userHomeDir func() (string, error)) string {
	if gopath := environmentValue(existing, "GOPATH", goos); gopath != "" {
		for _, entry := range filepath.SplitList(gopath) {
			if trimmed := strings.TrimSpace(entry); trimmed != "" {
				return filepath.Join(filepath.Clean(trimmed), "pkg", "mod")
			}
		}
	}
	if userHomeDir == nil {
		return ""
	}
	userHome, err := userHomeDir()
	if err != nil || strings.TrimSpace(userHome) == "" {
		return ""
	}
	return filepath.Join(filepath.Clean(userHome), "go", "pkg", "mod")
}

func environmentValues(env []string, goos string) map[string]string {
	values := make(map[string]string, len(env))
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		values[environmentKey(key, goos)] = value
	}
	return values
}

func environmentValue(values map[string]string, key, goos string) string {
	return strings.TrimSpace(values[environmentKey(key, goos)])
}

func hasEnvironmentValue(values map[string]string, key, goos string) bool {
	return environmentValue(values, key, goos) != ""
}

func environmentKey(key, goos string) string {
	if goos == "windows" {
		return strings.ToUpper(key)
	}
	return key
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
