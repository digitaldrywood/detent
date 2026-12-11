package gotestreceipt

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	defaultRetireBudget = 64
	maxEntryDirEntries  = 32
	stagedGrace         = time.Minute
	stagedRandTextLen   = 26
)

var defaultWrapperRetirer wrapperRetirer

type dirReader interface {
	Readdirnames(n int) ([]string, error)
	Stat() (os.FileInfo, error)
	Close() error
}

func openOSDir(path string) (dirReader, error) {
	return os.Open(path)
}

type dirCursor struct {
	path string
	file dirReader
}

func (c *dirCursor) close() {
	if c.file != nil {
		if err := c.file.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			slog.Debug("close go test wrapper directory", "error", err)
		}
		c.file = nil
	}
	c.path = ""
}

func (c *dirCursor) readBatch(path string, limit int, openDir func(string) (dirReader, error)) ([]string, bool, bool) {
	if limit <= 0 {
		return nil, false, false
	}
	if c.file != nil && c.path != path {
		c.close()
	}
	if c.file == nil {
		f, err := openDir(path)
		if err != nil {
			return nil, false, false
		}
		c.path = path
		c.file = f
	}
	return c.readNames(limit)
}

func (c *dirCursor) readBatchVerified(path string, expected os.FileInfo, limit int, openDir func(string) (dirReader, error)) ([]string, bool, bool) {
	if limit <= 0 {
		return nil, false, false
	}
	if c.file != nil && c.path != path {
		c.close()
	}
	if c.file == nil {
		f, err := openDir(path)
		if err != nil {
			return nil, false, false
		}
		c.path = path
		c.file = f
	}
	openedInfo, err := c.file.Stat()
	if err != nil || !os.SameFile(expected, openedInfo) {
		c.close()
		return nil, false, false
	}
	return c.readNames(limit)
}

func (c *dirCursor) readNames(limit int) ([]string, bool, bool) {
	names, err := c.file.Readdirnames(limit)
	if errors.Is(err, io.EOF) {
		c.close()
		return names, true, true
	}
	if err != nil {
		c.close()
		return nil, false, false
	}
	if len(names) < limit {
		c.close()
		return names, true, true
	}
	return names, false, true
}

type entryScanState struct {
	cursor     dirCursor
	key        string
	removedAny bool
	keptAny    bool
}

type wrapperRetirer struct {
	mu          sync.Mutex
	openDir     func(string) (dirReader, error)
	rootDir     string
	rootScan    dirCursor
	pendingRoot []string
	currentScan dirCursor
	entryScan   entryScanState
}

func (r *wrapperRetirer) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeLocked()
}

func (r *wrapperRetirer) closeLocked() {
	r.rootScan.close()
	r.currentScan.close()
	r.resetEntryScan()
	r.pendingRoot = nil
	r.rootDir = ""
}

func (r *wrapperRetirer) resetEntryScan() {
	r.entryScan.cursor.close()
	r.entryScan = entryScanState{}
}

func Install(dir, executable string) (string, error) {
	return defaultWrapperRetirer.install(dir, executable, time.Now, defaultRetireBudget, maxEntryDirEntries)
}

func (r *wrapperRetirer) install(dir, executable string, now func() time.Time, budget, childBudget int) (string, error) {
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
		staged := stagedWrapperPath(path)
		if err := os.Symlink(executable, staged); err != nil {
			return "", fmt.Errorf("link go test wrapper: %w", err)
		}
		if err := os.Rename(staged, path); err != nil {
			return "", errors.Join(fmt.Errorf("install go test wrapper: %w", err), os.Remove(staged))
		}
	}
	r.retire(dir, key, name, now(), budget, childBudget)
	return path, nil
}

func stagedWrapperPath(path string) string {
	return path + "." + rand.Text()
}

func wrapperFileName() string {
	if runtime.GOOS == "windows" {
		return WrapperName + ".exe"
	}
	return WrapperName
}

func (r *wrapperRetirer) retire(dir, currentKey, name string, now time.Time, budget, childBudget int) {
	if budget <= 0 || childBudget <= 0 {
		return
	}
	if !r.mu.TryLock() {
		return
	}
	defer r.mu.Unlock()
	if r.rootDir != dir {
		r.closeLocked()
		r.rootDir = dir
	}
	openDir := r.openDir
	if openDir == nil {
		openDir = openOSDir
	}
	r.retireCurrentDir(filepath.Join(dir, currentKey), currentKey, name, now, childBudget, openDir)
	if done, worked := r.continueEntryScan(currentKey, name, now, childBudget, openDir); !done || worked {
		return
	}
	remaining := budget
	if len(r.pendingRoot) > 0 {
		batch := r.pendingRoot
		r.pendingRoot = nil
		for i, entryName := range batch {
			if remaining <= 0 {
				r.pendingRoot = append([]string(nil), batch[i:]...)
				return
			}
			remaining--
			if entryName == currentKey || !isWrapperKey(entryName) {
				continue
			}
			if r.stepSiblingDir(filepath.Join(dir, entryName), entryName, name, now, childBudget, openDir) {
				if i+1 < len(batch) {
					r.pendingRoot = append([]string(nil), batch[i+1:]...)
				}
				return
			}
		}
	}
	if remaining <= 0 {
		return
	}
	names, eof, ok := r.rootScan.readBatch(dir, remaining, openDir)
	if ok && len(names) == 0 && eof {
		names, _, ok = r.rootScan.readBatch(dir, remaining, openDir)
	}
	if !ok || len(names) == 0 {
		return
	}
	for i, entryName := range names {
		if entryName == currentKey || !isWrapperKey(entryName) {
			continue
		}
		if r.stepSiblingDir(filepath.Join(dir, entryName), entryName, name, now, childBudget, openDir) {
			if i+1 < len(names) {
				r.pendingRoot = append([]string(nil), names[i+1:]...)
			}
			return
		}
	}
}

func (r *wrapperRetirer) retireCurrentDir(entryDir, key, name string, now time.Time, childBudget int, openDir func(string) (dirReader, error)) {
	dirInfo, err := os.Lstat(entryDir)
	if err != nil || !dirInfo.IsDir() {
		r.currentScan.close()
		return
	}
	names, eof, ok := r.currentScan.readBatchVerified(entryDir, dirInfo, childBudget, openDir)
	if ok && len(names) == 0 && eof {
		names, _, ok = r.currentScan.readBatchVerified(entryDir, dirInfo, childBudget, openDir)
	}
	if !ok || len(names) == 0 {
		return
	}
	retireChildren(entryDir, key, name, names, true, now)
}

func (r *wrapperRetirer) continueEntryScan(currentKey, name string, now time.Time, childBudget int, openDir func(string) (dirReader, error)) (bool, bool) {
	if r.entryScan.cursor.file == nil {
		return true, false
	}
	if r.entryScan.key == currentKey {
		r.resetEntryScan()
		return true, false
	}
	entryDir := r.entryScan.cursor.path
	dirInfo, err := os.Lstat(entryDir)
	if err != nil || !dirInfo.IsDir() {
		r.resetEntryScan()
		return true, false
	}
	names, eof, ok := r.entryScan.cursor.readBatchVerified(entryDir, dirInfo, childBudget, openDir)
	if !ok {
		r.resetEntryScan()
		return true, false
	}
	removedAny, keptAny := retireChildren(entryDir, r.entryScan.key, name, names, false, now)
	r.entryScan.removedAny = r.entryScan.removedAny || removedAny
	r.entryScan.keptAny = r.entryScan.keptAny || keptAny
	if !eof {
		return false, true
	}
	if !r.entryScan.keptAny && r.entryScan.removedAny {
		removeRetiredWrapperDir(entryDir)
	}
	r.resetEntryScan()
	return true, len(names) > 0
}

func (r *wrapperRetirer) stepSiblingDir(entryDir, key, name string, now time.Time, childBudget int, openDir func(string) (dirReader, error)) bool {
	dirInfo, err := os.Lstat(entryDir)
	if err != nil || !dirInfo.IsDir() {
		return false
	}
	var cursor dirCursor
	names, eof, ok := cursor.readBatchVerified(entryDir, dirInfo, childBudget, openDir)
	if !ok {
		return false
	}
	removedAny, keptAny := retireChildren(entryDir, key, name, names, false, now)
	if eof {
		if !keptAny && removedAny {
			removeRetiredWrapperDir(entryDir)
		}
		return false
	}
	r.entryScan = entryScanState{
		cursor:     cursor,
		key:        key,
		removedAny: removedAny,
		keptAny:    keptAny,
	}
	return true
}

func removeRetiredWrapperDir(entryDir string) {
	if err := os.Remove(entryDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Debug("remove retired go test wrapper directory", "error", err)
	}
}

func retireChildren(entryDir, key, name string, names []string, isCurrent bool, now time.Time) (bool, bool) {
	removedAny := false
	keptAny := false
	for _, childName := range names {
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
	return removedAny, keptAny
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
	if !ok || len(suffix) != stagedRandTextLen {
		return false
	}
	for i := range len(suffix) {
		c := suffix[i]
		if (c < 'A' || c > 'Z') && (c < '2' || c > '7') {
			return false
		}
	}
	return true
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
