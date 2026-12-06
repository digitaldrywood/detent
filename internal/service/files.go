package service

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

func LogPaths(cfg Config) (string, string) {
	if cfg.GOOS == "windows" && strings.Contains(cfg.ConfigPath+cfg.HomeDir, `\`) {
		root := path.Dir(strings.ReplaceAll(cfg.ConfigPath, `\`, "/"))
		if strings.TrimSpace(cfg.ConfigPath) == "" {
			root = path.Join(strings.ReplaceAll(cfg.HomeDir, `\`, "/"), ".config", "detent-runner")
		}
		return strings.ReplaceAll(path.Join(root, "logs", "service.out.log"), "/", `\`), strings.ReplaceAll(path.Join(root, "logs", "service.err.log"), "/", `\`)
	}
	root := filepath.Dir(cfg.ConfigPath)
	if strings.TrimSpace(cfg.ConfigPath) == "" {
		root = filepath.Join(cfg.HomeDir, ".config", "detent-runner")
	}
	return filepath.Join(root, "logs", "service.out.log"), filepath.Join(root, "logs", "service.err.log")
}

func writeDefinition(definition Definition) error {
	for _, path := range []string{definition.StandardOutPath, definition.StandardErrorPath} {
		if path == "" {
			continue
		}
		if err := ensureRegularServiceLog(path); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(definition.Path), 0o755); err != nil {
		return fmt.Errorf("create service definition directory: %w", err)
	}
	file, err := os.OpenFile(definition.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create service definition: %w", err)
	}
	if _, err := file.WriteString(definition.Content); err != nil {
		return errors.Join(fmt.Errorf("write service definition: %w", err), file.Close(), os.Remove(definition.Path))
	}
	if err := file.Close(); err != nil {
		return errors.Join(fmt.Errorf("close service definition: %w", err), os.Remove(definition.Path))
	}
	return nil
}

func ensureRegularServiceLog(path string) error {
	dir := filepath.Dir(path)
	dirBefore, err := ensureRegularLogDir(dir)
	if err != nil {
		return err
	}
	before, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect service log: %w", err)
	}
	if before != nil && !before.Mode().IsRegular() {
		return fmt.Errorf("create service log: %s is not a regular file", filepath.Base(path))
	}
	if before != nil && !SingleLinkFileInfo(before) {
		return fmt.Errorf("create service log: %s has multiple links", filepath.Base(path))
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("create service log: %w", err)
	}
	opened, statErr := file.Stat()
	singleLink := statErr == nil && SingleLinkFile(file, opened)
	after, lstatErr := os.Lstat(path)
	dirAfter, dirLstatErr := os.Lstat(dir)
	closeErr := file.Close()
	if err := errors.Join(statErr, lstatErr, dirLstatErr, closeErr); err != nil {
		return fmt.Errorf("verify service log: %w", err)
	}
	if !dirAfter.IsDir() || !os.SameFile(dirBefore, dirAfter) {
		return fmt.Errorf("create service log directory: %s changed during open", filepath.Base(dir))
	}
	if !opened.Mode().IsRegular() || !after.Mode().IsRegular() || !os.SameFile(opened, after) || (before != nil && !os.SameFile(before, opened)) {
		return fmt.Errorf("create service log: %s changed during open", filepath.Base(path))
	}
	if !singleLink || !SingleLinkFileInfo(after) {
		return fmt.Errorf("create service log: %s has multiple links", filepath.Base(path))
	}
	return nil
}

func ensureRegularLogDir(dir string) (os.FileInfo, error) {
	info, err := os.Lstat(dir)
	if err == nil {
		if !info.IsDir() {
			return nil, fmt.Errorf("create service log directory: %s is not a regular directory", filepath.Base(dir))
		}
		return info, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect service log directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return nil, fmt.Errorf("create service log directory: %w", err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create service log directory: %w", err)
	}
	info, err = os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("verify service log directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("create service log directory: %s is not a regular directory", filepath.Base(dir))
	}
	return info, nil
}

func regularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info != nil && info.Mode().IsRegular()
}
