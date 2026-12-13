package service

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const activeLogMarkerMaxBytes = 256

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
	return openRegularServiceLogWithHooks(path, nil, nil, nil)
}

func openRegularServiceLogWithHooks(path string, beforeOpenRoot, beforeOpenFile func(), fileIdentity func(*os.File, os.FileInfo) (string, bool)) (retFile *os.File, retErr error) {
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
	installID, idErr := ActiveLogInstallIdentity(dir, base)
	if idErr != nil {
		return nil, fmt.Errorf("resolve service log installation identity: %w", idErr)
	}
	recorded, markerExists, valid, readErr := ReadActiveLogMarkerInRoot(root, base)
	if readErr != nil {
		return nil, fmt.Errorf("verify service log identity: %w", readErr)
	}
	if markerExists {
		if !valid {
			return nil, fmt.Errorf("verify service log identity: active log marker %s is not a valid marker", ActiveLogMarkerName(base))
		}
		if recorded.InstallID != installID {
			return nil, fmt.Errorf("verify service log identity: active log marker %s belongs to another installation", ActiveLogMarkerName(base))
		}
	}
	if beforeOpenFile != nil {
		beforeOpenFile()
	}
	if !sameRegularLogDir(dir, dirBefore) {
		return nil, fmt.Errorf("create service log directory: %s changed during open", filepath.Base(dir))
	}
	var preservedName string
	var preservedInfo os.FileInfo
	if before != nil && !markerExists {
		preservedName, preservedInfo, err = preserveUnmarkedServiceLogInRoot(dir, dirBefore, root, base, before)
		if err != nil {
			return nil, err
		}
		before = nil
	}
	var file *os.File
	created := before == nil
	if created {
		file, err = root.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600)
		if err != nil {
			if preservedName != "" && preservedInfo != nil && sameOwnedRegularFileInRoot(dir, dirBefore, root, preservedName, preservedInfo) {
				if restoreErr := MoveFileNoReplaceInRoot(root, preservedName, base); restoreErr != nil && !errors.Is(restoreErr, os.ErrExist) && !errors.Is(restoreErr, os.ErrNotExist) {
					err = errors.Join(err, restoreErr)
				}
			}
			return nil, fmt.Errorf("create service log: %w", err)
		}
	} else {
		file, err = root.OpenFile(base, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open service log: %w", err)
		}
	}
	opened, statErr := file.Stat()
	fail := func(err error) error {
		ret := errors.Join(err, file.Close())
		if created && statErr == nil && opened != nil && sameOwnedRegularFileInRoot(dir, dirBefore, root, base, opened) {
			if removeErr := root.Remove(base); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				ret = errors.Join(ret, removeErr)
			}
		}
		if preservedName != "" && preservedInfo != nil && sameOwnedRegularFileInRoot(dir, dirBefore, root, preservedName, preservedInfo) {
			if restoreErr := MoveFileNoReplaceInRoot(root, preservedName, base); restoreErr != nil && !errors.Is(restoreErr, os.ErrExist) && !errors.Is(restoreErr, os.ErrNotExist) {
				ret = errors.Join(ret, restoreErr)
			}
		}
		return ret
	}
	singleLink := statErr == nil && SingleLinkFile(file, opened)
	after, lstatErr := root.Lstat(base)
	dirAfter, dirLstatErr := os.Lstat(dir)
	if err := errors.Join(statErr, lstatErr, dirLstatErr); err != nil {
		return nil, fail(fmt.Errorf("verify service log: %w", err))
	}
	if !dirAfter.IsDir() || !os.SameFile(dirBefore, dirAfter) {
		return nil, fail(fmt.Errorf("create service log directory: %s changed during open", filepath.Base(dir)))
	}
	if !opened.Mode().IsRegular() || !after.Mode().IsRegular() || !os.SameFile(opened, after) || (before != nil && !os.SameFile(before, opened)) {
		return nil, fail(fmt.Errorf("create service log: %s changed during open", base))
	}
	if !singleLink || !SingleLinkFileInfo(after) {
		return nil, fail(fmt.Errorf("create service log: %s has multiple links", base))
	}
	if fileIdentity == nil {
		fileIdentity = FileIdentity
	}
	fileID, ok := fileIdentity(file, opened)
	if !ok || fileID == "" {
		return nil, fail(fmt.Errorf("verify service log identity: %s identity unavailable", base))
	}
	if !created {
		recorded, exists, valid, readErr := ReadActiveLogMarkerInRoot(root, base)
		if readErr != nil {
			return nil, fail(fmt.Errorf("verify service log identity: %w", readErr))
		}
		if !exists {
			return nil, fail(fmt.Errorf("verify service log identity: active log marker %s is missing", ActiveLogMarkerName(base)))
		}
		if !valid {
			return nil, fail(fmt.Errorf("verify service log identity: active log marker %s is not a valid marker", ActiveLogMarkerName(base)))
		}
		if recorded.InstallID != installID || recorded.FileID != fileID {
			return nil, fail(fmt.Errorf("verify service log identity: %s does not match active log identity", base))
		}
		if !sameOwnedRegularFileInRoot(dir, dirBefore, root, base, opened) {
			return nil, fail(fmt.Errorf("verify service log identity: %s changed during open", base))
		}
		return file, nil
	}
	written, markerErr := WriteActiveLogMarkerInRoot(dir, dirBefore, root, base, installID, fileID, opened, preservedName == "")
	if markerErr != nil {
		return nil, fail(fmt.Errorf("record service log identity: %w", markerErr))
	}
	if !written {
		return nil, fail(fmt.Errorf("record service log identity: %s changed during open", base))
	}
	return file, nil
}

func preserveUnmarkedServiceLogInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base string, expected os.FileInfo) (string, os.FileInfo, error) {
	return preserveUnmarkedServiceLogInRootWithHook(dir, dirInfo, dirRoot, base, expected, nil)
}

func preserveUnmarkedServiceLogInRootWithHook(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base string, expected os.FileInfo, afterMove func(preservedName string)) (string, os.FileInfo, error) {
	if expected == nil || !validRootEntryName(base) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, expected) {
		return "", nil, fmt.Errorf("preserve service log: %s changed during open", base)
	}
	_, exists, _, readErr := ReadActiveLogMarkerInRoot(dirRoot, base)
	if readErr != nil {
		return "", nil, fmt.Errorf("verify service log identity: %w", readErr)
	}
	if exists {
		return "", nil, fmt.Errorf("verify service log identity: active log marker %s appeared during open", ActiveLogMarkerName(base))
	}
	var token [8]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", nil, fmt.Errorf("preserve service log: %w", err)
	}
	preservedName := fmt.Sprintf("%s.preserved-%s", base, hex.EncodeToString(token[:]))
	if err := MoveFileNoReplaceInRoot(dirRoot, base, preservedName); err != nil {
		return "", nil, fmt.Errorf("preserve unmarked service log %s: %w", base, err)
	}
	if afterMove != nil {
		afterMove(preservedName)
	}
	preservedInfo, err := dirRoot.Lstat(preservedName)
	rootInfo, rootErr := dirRoot.Stat(".")
	sameDir := rootErr == nil && rootInfo.IsDir() && os.SameFile(dirInfo, rootInfo) && sameRegularLogDir(dir, dirInfo)
	if err != nil || !sameDir || !preservedInfo.Mode().IsRegular() || !SingleLinkInRoot(dirRoot, preservedName, preservedInfo) || !os.SameFile(expected, preservedInfo) {
		preserveErr := fmt.Errorf("preserve service log: %s changed during preserve", base)
		if err == nil && sameDir && preservedInfo.Mode().IsRegular() && os.SameFile(expected, preservedInfo) {
			if restoreErr := MoveFileNoReplaceInRoot(dirRoot, preservedName, base); restoreErr != nil && !errors.Is(restoreErr, os.ErrExist) && !errors.Is(restoreErr, os.ErrNotExist) {
				preserveErr = errors.Join(preserveErr, restoreErr)
			}
		}
		return "", nil, preserveErr
	}
	return preservedName, preservedInfo, nil
}

func UpgradeUnmarkedServiceLogInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, installID string, existingInfo os.FileInfo) (bool, error) {
	return upgradeUnmarkedServiceLogInRootWithHook(dir, dirInfo, dirRoot, base, installID, existingInfo, nil)
}

func upgradeUnmarkedServiceLogInRootWithHook(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, installID string, existingInfo os.FileInfo, afterPreserveMove func(preservedName string)) (bool, error) {
	if installID == "" || existingInfo == nil || !validRootEntryName(base) || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, existingInfo) {
		return false, nil
	}
	preservedName, preservedInfo, err := preserveUnmarkedServiceLogInRootWithHook(dir, dirInfo, dirRoot, base, existingInfo, afterPreserveMove)
	if err != nil {
		return false, err
	}
	restorePreserved := func() error {
		if sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, preservedName, preservedInfo) {
			if restoreErr := MoveFileNoReplaceInRoot(dirRoot, preservedName, base); restoreErr != nil && !errors.Is(restoreErr, os.ErrExist) && !errors.Is(restoreErr, os.ErrNotExist) {
				return restoreErr
			}
		}
		return nil
	}
	newFile, err := dirRoot.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600)
	if err != nil {
		return false, errors.Join(fmt.Errorf("create service log: %w", err), restorePreserved())
	}
	newInfo, statErr := newFile.Stat()
	singleLink := statErr == nil && SingleLinkFile(newFile, newInfo)
	fileID := ""
	idOK := false
	if statErr == nil {
		fileID, idOK = FileIdentity(newFile, newInfo)
	}
	closeErr := newFile.Close()
	failNew := func(cause error) error {
		ret := cause
		if statErr == nil && newInfo != nil && sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, newInfo) {
			if removeErr := dirRoot.Remove(base); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				ret = errors.Join(ret, removeErr)
			}
		}
		return errors.Join(ret, restorePreserved())
	}
	if err := errors.Join(statErr, closeErr); err != nil {
		return false, failNew(fmt.Errorf("verify service log: %w", err))
	}
	if !newInfo.Mode().IsRegular() || !singleLink || !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, newInfo) {
		return false, failNew(fmt.Errorf("create service log: %s changed during open", base))
	}
	if !idOK || fileID == "" {
		return false, failNew(fmt.Errorf("verify service log identity: %s identity unavailable", base))
	}
	written, markerErr := WriteActiveLogMarkerInRoot(dir, dirInfo, dirRoot, base, installID, fileID, newInfo, false)
	if markerErr != nil {
		return false, failNew(fmt.Errorf("record service log identity: %w", markerErr))
	}
	if !written {
		return false, failNew(fmt.Errorf("record service log identity: %s changed during open", base))
	}
	return true, nil
}

type ActiveLogMarker struct {
	InstallID string
	FileID    string
}

func ActiveLogInstallIdentity(dir, base string) (string, error) {
	if !validRootEntryName(base) {
		return "", fmt.Errorf("invalid service log name %q", base)
	}
	absDir, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		return "", fmt.Errorf("resolve service log directory: %w", err)
	}
	canonicalDir, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return "", fmt.Errorf("canonicalize service log directory: %w", err)
	}
	sum := sha256.Sum256([]byte(canonicalDir + "\x00" + base))
	return hex.EncodeToString(sum[:]), nil
}

func ActiveLogMarkerName(base string) string {
	return base + ".active"
}

func parseActiveLogMarker(raw []byte) (ActiveLogMarker, bool) {
	fields := strings.Fields(string(raw))
	if len(fields) != 3 {
		return ActiveLogMarker{}, false
	}
	if fields[0] != "active" || fields[1] == "" || fields[2] == "" {
		return ActiveLogMarker{}, false
	}
	return ActiveLogMarker{
		InstallID: fields[1],
		FileID:    fields[2],
	}, true
}

func ReadActiveLogMarkerInRoot(dirRoot *os.Root, base string) (marker ActiveLogMarker, exists bool, valid bool, retErr error) {
	markerName := ActiveLogMarkerName(base)
	if !validRootEntryName(markerName) {
		return ActiveLogMarker{}, false, false, nil
	}
	info, err := dirRoot.Lstat(markerName)
	if errors.Is(err, os.ErrNotExist) {
		return ActiveLogMarker{}, false, false, nil
	}
	if err != nil {
		return ActiveLogMarker{}, true, false, err
	}
	if !info.Mode().IsRegular() || !SingleLinkInRoot(dirRoot, markerName, info) || info.Size() > activeLogMarkerMaxBytes {
		return ActiveLogMarker{}, true, false, nil
	}
	file, err := dirRoot.Open(markerName)
	if errors.Is(err, os.ErrNotExist) {
		return ActiveLogMarker{}, false, false, nil
	}
	if err != nil {
		return ActiveLogMarker{}, true, false, err
	}
	defer func() {
		retErr = errors.Join(retErr, file.Close())
	}()
	openedInfo, err := file.Stat()
	if err != nil {
		return ActiveLogMarker{}, true, false, err
	}
	if !openedInfo.Mode().IsRegular() || !SingleLinkFile(file, openedInfo) || !os.SameFile(openedInfo, info) || openedInfo.Size() > activeLogMarkerMaxBytes {
		return ActiveLogMarker{}, true, false, nil
	}
	raw, err := io.ReadAll(io.LimitReader(file, activeLogMarkerMaxBytes+1))
	if err != nil {
		return ActiveLogMarker{}, true, false, err
	}
	if len(raw) > activeLogMarkerMaxBytes {
		return ActiveLogMarker{}, true, false, nil
	}
	parsed, ok := parseActiveLogMarker(raw)
	if !ok {
		return ActiveLogMarker{}, true, false, nil
	}
	return parsed, true, true, nil
}

func WriteActiveLogMarkerInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, base, installID, fileID string, logInfo os.FileInfo, replace bool) (written bool, retErr error) {
	markerName := ActiveLogMarkerName(base)
	if installID == "" || fileID == "" || logInfo == nil || !validRootEntryName(base) || !validRootEntryName(markerName) {
		return false, nil
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, logInfo) {
		return false, nil
	}
	var existingInfo os.FileInfo
	if info, err := dirRoot.Lstat(markerName); err == nil {
		if !replace {
			return false, nil
		}
		if !info.Mode().IsRegular() || !SingleLinkInRoot(dirRoot, markerName, info) || info.Size() > activeLogMarkerMaxBytes {
			return false, fmt.Errorf("active log marker %s is not a valid marker", markerName)
		}
		recorded, exists, valid, readErr := ReadActiveLogMarkerInRoot(dirRoot, base)
		if readErr != nil {
			return false, readErr
		}
		if exists && !valid {
			return false, fmt.Errorf("active log marker %s is not a valid marker", markerName)
		}
		if exists && recorded.InstallID != installID {
			return false, fmt.Errorf("active log marker %s belongs to another installation", markerName)
		}
		existingInfo = info
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	var token [8]byte
	if _, err := rand.Read(token[:]); err != nil {
		return false, err
	}
	tmpName := fmt.Sprintf("%s.active.tmp-%s", base, hex.EncodeToString(token[:]))
	tmpFile, err := dirRoot.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, err
	}
	tmpInfo, statErr := tmpFile.Stat()
	if statErr != nil {
		return false, errors.Join(statErr, tmpFile.Close())
	}
	published := false
	defer func() {
		if published {
			return
		}
		if sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, tmpName, tmpInfo) {
			if removeErr := dirRoot.Remove(tmpName); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				retErr = errors.Join(retErr, removeErr)
			}
		}
	}()
	content := fmt.Sprintf("active %s %s\n", installID, fileID)
	_, writeErr := io.WriteString(tmpFile, content)
	closeErr := tmpFile.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return false, err
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, base, logInfo) ||
		!sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, tmpName, tmpInfo) {
		return false, nil
	}
	if existingInfo == nil {
		if err := MoveFileNoReplaceInRoot(dirRoot, tmpName, markerName); err != nil {
			if errors.Is(err, os.ErrExist) || errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, err
		}
		published = true
		return true, nil
	}
	if !sameOwnedRegularFileInRoot(dir, dirInfo, dirRoot, markerName, existingInfo) {
		return false, nil
	}
	if err := dirRoot.Rename(tmpName, markerName); err != nil {
		return false, err
	}
	published = true
	return true, nil
}

func sameOwnedRegularFileInRoot(dir string, dirInfo os.FileInfo, dirRoot *os.Root, name string, expected os.FileInfo) bool {
	if !sameRegularLogDir(dir, dirInfo) {
		return false
	}
	rootInfo, err := dirRoot.Stat(".")
	if err != nil || !rootInfo.IsDir() || !os.SameFile(dirInfo, rootInfo) {
		return false
	}
	info, err := dirRoot.Lstat(name)
	return err == nil && info.Mode().IsRegular() && SingleLinkInRoot(dirRoot, name, info) && os.SameFile(expected, info)
}

func validRootEntryName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`)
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
