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
	file, err := OpenRegularServiceLog(path)
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close service log: %w", err)
	}
	return nil
}

func OpenRegularServiceLog(path string) (*os.File, error) {
	return openRegularServiceLogWithHooks(path, nil, nil)
}

func openRegularServiceLogWithHooks(path string, beforeOpenRoot, beforeOpenFile func()) (retFile *os.File, retErr error) {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	dirBefore, err := ensureRegularLogDir(dir)
	if err != nil {
		return nil, err
	}
	if beforeOpenRoot != nil {
		beforeOpenRoot()
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open service log directory: %w", err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			if retFile != nil {
				closeErr = errors.Join(closeErr, retFile.Close())
				retFile = nil
			}
			retErr = errors.Join(retErr, closeErr)
		}
	}()
	openedDir, statErr := root.Stat(".")
	afterDir, lstatErr := os.Lstat(dir)
	if err := errors.Join(statErr, lstatErr); err != nil {
		return nil, fmt.Errorf("verify service log directory: %w", err)
	}
	if !openedDir.IsDir() || !afterDir.IsDir() || !os.SameFile(dirBefore, openedDir) || !os.SameFile(openedDir, afterDir) {
		return nil, fmt.Errorf("create service log directory: %s changed during open", filepath.Base(dir))
	}
	before, err := root.Lstat(base)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect service log: %w", err)
	}
	if before != nil && !before.Mode().IsRegular() {
		return nil, fmt.Errorf("create service log: %s is not a regular file", base)
	}
	if before != nil && !SingleLinkInRoot(root, base, before) {
		return nil, fmt.Errorf("create service log: %s has multiple links", base)
	}
	if beforeOpenFile != nil {
		beforeOpenFile()
	}
	if !sameRegularLogDir(dir, dirBefore) {
		return nil, fmt.Errorf("create service log directory: %s changed during open", filepath.Base(dir))
	}
	var file *os.File
	if before == nil {
		file, err = root.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600)
		if err != nil {
			return nil, fmt.Errorf("create service log: %w", err)
		}
	} else {
		file, err = root.OpenFile(base, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open service log: %w", err)
		}
	}
	opened, statErr := file.Stat()
	singleLink := statErr == nil && SingleLinkFile(file, opened)
	after, lstatErr := root.Lstat(base)
	dirAfter, dirLstatErr := os.Lstat(dir)
	if err := errors.Join(statErr, lstatErr, dirLstatErr); err != nil {
		return nil, errors.Join(fmt.Errorf("verify service log: %w", err), file.Close())
	}
	if !dirAfter.IsDir() || !os.SameFile(dirBefore, dirAfter) {
		return nil, errors.Join(fmt.Errorf("create service log directory: %s changed during open", filepath.Base(dir)), file.Close())
	}
	if !opened.Mode().IsRegular() || !after.Mode().IsRegular() || !os.SameFile(opened, after) || (before != nil && !os.SameFile(before, opened)) {
		return nil, errors.Join(fmt.Errorf("create service log: %s changed during open", base), file.Close())
	}
	if !singleLink || !SingleLinkFileInfo(after) {
		return nil, errors.Join(fmt.Errorf("create service log: %s has multiple links", base), file.Close())
	}
	return file, nil
}

func sameRegularLogDir(dir string, expected os.FileInfo) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && os.SameFile(expected, info)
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
