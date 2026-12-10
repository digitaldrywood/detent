package gotestreceipt

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	defaultRetireBudget = 64
	maxEntryDirEntries  = 32
	stagedGrace         = time.Minute
)

func Install(dir, executable string) (string, error) {
	return install(dir, executable, time.Now, defaultRetireBudget)
}

func install(dir, executable string, now func() time.Time, budget int) (string, error) {
	if dir == "" || executable == "" {
		return "", errors.New("wrapper directory and executable are required")
	}
	name := wrapperFileName()
	key := sum([]byte(executable))[:16]
	path := filepath.Join(dir, key, name)
	if strings.ContainsAny(path, " \t\r\n'\"") {
		return "", errors.New("wrapper path cannot be passed through GOFLAGS")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("create go test wrapper directory: %w", err)
	}
	if current, err := os.Readlink(path); err != nil || current != executable {
		staged := path + "." + rand.Text()
		if err := os.Symlink(executable, staged); err != nil {
			return "", fmt.Errorf("link go test wrapper: %w", err)
		}
		if err := os.Rename(staged, path); err != nil {
			return "", errors.Join(fmt.Errorf("install go test wrapper: %w", err), os.Remove(staged))
		}
	}
	retireWrapperLinks(dir, key, name, now(), budget)
	return path, nil
}

func wrapperFileName() string {
	if runtime.GOOS == "windows" {
		return WrapperName + ".exe"
	}
	return WrapperName
}

func retireWrapperLinks(dir, currentKey, name string, now time.Time, budget int) {
	if budget <= 0 {
		return
	}
	retireEntryDir(filepath.Join(dir, currentKey), currentKey, name, true, now)
	handle, err := os.Open(dir)
	if err != nil {
		return
	}
	entries, readErr := handle.ReadDir(budget)
	closeErr := handle.Close()
	if (readErr != nil && !errors.Is(readErr, io.EOF)) || closeErr != nil {
		return
	}
	for _, entry := range entries {
		entryName := entry.Name()
		if entryName == currentKey || !isWrapperKey(entryName) {
			continue
		}
		retireEntryDir(filepath.Join(dir, entryName), entryName, name, false, now)
	}
}

func retireEntryDir(entryDir, key, name string, isCurrent bool, now time.Time) {
	dirInfo, err := os.Lstat(entryDir)
	if err != nil || !dirInfo.IsDir() {
		return
	}
	handle, err := os.Open(entryDir)
	if err != nil {
		return
	}
	children, readErr := handle.ReadDir(maxEntryDirEntries)
	closeErr := handle.Close()
	if (readErr != nil && !errors.Is(readErr, io.EOF)) || closeErr != nil {
		return
	}
	removedAny := false
	keptAny := false
	sawAny := false
	for _, child := range children {
		sawAny = true
		childName := child.Name()
		isLink := childName == name
		isStaged := isStagedWrapper(childName, name)
		if (!isLink && !isStaged) || (isCurrent && isLink) {
			keptAny = true
			continue
		}
		childPath := filepath.Join(entryDir, childName)
		childInfo, err := os.Lstat(childPath)
		if err != nil || childInfo.Mode()&os.ModeSymlink == 0 {
			keptAny = true
			continue
		}
		target, err := os.Readlink(childPath)
		if err != nil || sum([]byte(target))[:16] != key {
			keptAny = true
			continue
		}
		_, statErr := os.Stat(childPath)
		dangling := errors.Is(statErr, os.ErrNotExist)
		expiredStaged := statErr == nil && isStaged && !now.Before(childInfo.ModTime().Add(stagedGrace))
		if dangling || expiredStaged {
			if os.Remove(childPath) == nil {
				removedAny = true
			} else {
				keptAny = true
			}
			continue
		}
		keptAny = true
	}
	if !isCurrent && !keptAny && (removedAny || (!sawAny && !now.Before(dirInfo.ModTime().Add(stagedGrace)))) {
		if err := os.Remove(entryDir); err != nil {
			return
		}
	}
}

func isWrapperKey(name string) bool {
	if len(name) != 16 {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isStagedWrapper(entryName, wrapperName string) bool {
	suffix, ok := strings.CutPrefix(entryName, wrapperName+".")
	return ok && suffix != ""
}

func Goflags(inherited, wrapper string) string {
	flags := strings.Fields(inherited)
	if !hasFlag(flags, "trimpath") {
		flags = append(flags, "-trimpath")
	}
	if !hasFlag(flags, "exec") {
		flags = append(flags, "-exec="+wrapper)
	}
	return strings.Join(flags, " ")
}

func hasFlag(flags []string, name string) bool {
	for _, flag := range flags {
		flag = strings.TrimLeft(flag, "-")
		if flag == name || strings.HasPrefix(flag, name+"=") {
			return true
		}
	}
	return false
}
