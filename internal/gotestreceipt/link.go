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

func openOSDir(root *os.Root, _ string) (dirReader, error) {
	return root.Open(".")
}

func closeRoot(root *os.Root) {
	if root == nil {
		return
	}
	if err := root.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		slog.Debug("close go test wrapper root", "error", err)
	}
}

func closeFile(file *os.File) {
	if file == nil {
		return
	}
	if err := file.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		slog.Debug("close go test wrapper root file", "error", err)
	}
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

func (c *dirCursor) readBatchVerified(root *os.Root, path string, expected os.FileInfo, limit int, openDir func(*os.Root, string) (dirReader, error)) ([]string, bool, bool) {
	if limit <= 0 {
		return nil, false, false
	}
	if c.file != nil && c.path != path {
		c.close()
	}
	if c.file == nil {
		f, err := openDir(root, path)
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
	root       *os.Root
	info       os.FileInfo
	cursor     dirCursor
	key        string
	removedAny bool
	keptAny    bool
}

type wrapperRetirer struct {
	mu                 sync.Mutex
	openDir            func(*os.Root, string) (dirReader, error)
	beforeRemoveDir    func(string)
	afterIdentityCheck func(string)
	rootDir            string
	rootScan           dirCursor
	pendingRoot        []string
	currentScan        dirCursor
	entryScan          entryScanState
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
	closeRoot(r.entryScan.root)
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
	if current, err := os.Readlink(path); err != nil || current != executable {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("create go test wrapper root: %w", err)
		}
		unlock := lockWrapperRootShared(dir)
		err := installWrapperLink(path, executable)
		unlock()
		if err != nil {
			return "", err
		}
	}
	r.retire(dir, key, name, now(), budget, childBudget)
	return path, nil
}

func installWrapperLink(path, executable string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create go test wrapper directory: %w", err)
	}
	if current, err := os.Readlink(path); err == nil && current == executable {
		return nil
	}
	staged := stagedWrapperPath(path)
	if err := os.Symlink(executable, staged); err != nil {
		return fmt.Errorf("link go test wrapper: %w", err)
	}
	if err := os.Rename(staged, path); err != nil {
		return errors.Join(fmt.Errorf("install go test wrapper: %w", err), os.Remove(staged))
	}
	return nil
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
	rootRoot, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer closeRoot(rootRoot)
	rootDirFile, err := rootRoot.Open(".")
	if err != nil {
		return
	}
	defer closeFile(rootDirFile)
	if !tryLockWrapperRootExclusive(rootDirFile) {
		return
	}
	rootInfo, err := rootDirFile.Stat()
	if err != nil {
		return
	}
	openDir := r.openDir
	if openDir == nil {
		openDir = openOSDir
	}
	r.retireCurrentDir(rootRoot, dir, currentKey, name, now, childBudget, openDir)
	if done, worked := r.continueEntryScan(rootRoot, rootDirFile, dir, currentKey, name, now, childBudget, openDir); !done || worked {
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
			if r.stepSiblingDir(rootRoot, rootDirFile, dir, entryName, name, now, childBudget, openDir) {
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
	names, eof, ok := r.rootScan.readBatchVerified(rootRoot, dir, rootInfo, remaining, openDir)
	if ok && len(names) == 0 && eof {
		names, _, ok = r.rootScan.readBatchVerified(rootRoot, dir, rootInfo, remaining, openDir)
	}
	if !ok || len(names) == 0 {
		return
	}
	for i, entryName := range names {
		if entryName == currentKey || !isWrapperKey(entryName) {
			continue
		}
		if r.stepSiblingDir(rootRoot, rootDirFile, dir, entryName, name, now, childBudget, openDir) {
			if i+1 < len(names) {
				r.pendingRoot = append([]string(nil), names[i+1:]...)
			}
			return
		}
	}
}

func (r *wrapperRetirer) retireCurrentDir(rootRoot *os.Root, rootDir, key, name string, now time.Time, childBudget int, openDir func(*os.Root, string) (dirReader, error)) {
	dirInfo, err := rootRoot.Lstat(key)
	if err != nil || !dirInfo.IsDir() {
		r.currentScan.close()
		return
	}
	entryRoot, err := rootRoot.OpenRoot(key)
	if err != nil {
		r.currentScan.close()
		return
	}
	defer closeRoot(entryRoot)
	entryInfo, err := entryRoot.Stat(".")
	if err != nil || !os.SameFile(dirInfo, entryInfo) {
		r.currentScan.close()
		return
	}
	entryDir := filepath.Join(rootDir, key)
	names, eof, ok := r.currentScan.readBatchVerified(entryRoot, entryDir, entryInfo, childBudget, openDir)
	if ok && len(names) == 0 && eof {
		names, _, ok = r.currentScan.readBatchVerified(entryRoot, entryDir, entryInfo, childBudget, openDir)
	}
	if !ok || len(names) == 0 {
		return
	}
	retireChildren(rootRoot, entryRoot, entryDir, key, entryInfo, name, names, true, now)
}

func (r *wrapperRetirer) continueEntryScan(rootRoot *os.Root, rootDirFile *os.File, rootDir, currentKey, name string, now time.Time, childBudget int, openDir func(*os.Root, string) (dirReader, error)) (bool, bool) {
	if r.entryScan.cursor.file == nil || r.entryScan.root == nil {
		r.resetEntryScan()
		return true, false
	}
	if r.entryScan.key == currentKey {
		r.resetEntryScan()
		return true, false
	}
	dirInfo, err := rootRoot.Lstat(r.entryScan.key)
	if err != nil || !dirInfo.IsDir() || !os.SameFile(r.entryScan.info, dirInfo) {
		r.resetEntryScan()
		return true, false
	}
	entryDir := filepath.Join(rootDir, r.entryScan.key)
	names, eof, ok := r.entryScan.cursor.readBatchVerified(r.entryScan.root, entryDir, r.entryScan.info, childBudget, openDir)
	if !ok {
		r.resetEntryScan()
		return true, false
	}
	removedAny, keptAny := retireChildren(rootRoot, r.entryScan.root, entryDir, r.entryScan.key, r.entryScan.info, name, names, false, now)
	r.entryScan.removedAny = r.entryScan.removedAny || removedAny
	r.entryScan.keptAny = r.entryScan.keptAny || keptAny
	if !eof {
		return false, true
	}
	key := r.entryScan.key
	expectedInfo := r.entryScan.info
	shouldRemove := !r.entryScan.keptAny && r.entryScan.removedAny
	r.resetEntryScan()
	if shouldRemove {
		if r.beforeRemoveDir != nil {
			r.beforeRemoveDir(key)
		}
		r.removeRetiredWrapperDir(rootRoot, rootDirFile, key, expectedInfo)
	}
	return true, len(names) > 0
}

func (r *wrapperRetirer) stepSiblingDir(rootRoot *os.Root, rootDirFile *os.File, rootDir, key, name string, now time.Time, childBudget int, openDir func(*os.Root, string) (dirReader, error)) bool {
	dirInfo, err := rootRoot.Lstat(key)
	if err != nil || !dirInfo.IsDir() {
		return false
	}
	entryRoot, err := rootRoot.OpenRoot(key)
	if err != nil {
		return false
	}
	entryInfo, err := entryRoot.Stat(".")
	if err != nil || !os.SameFile(dirInfo, entryInfo) {
		closeRoot(entryRoot)
		return false
	}
	entryDir := filepath.Join(rootDir, key)
	var cursor dirCursor
	names, eof, ok := cursor.readBatchVerified(entryRoot, entryDir, entryInfo, childBudget, openDir)
	if !ok {
		closeRoot(entryRoot)
		return false
	}
	removedAny, keptAny := retireChildren(rootRoot, entryRoot, entryDir, key, entryInfo, name, names, false, now)
	if eof {
		closeRoot(entryRoot)
		if !keptAny && removedAny {
			if r.beforeRemoveDir != nil {
				r.beforeRemoveDir(key)
			}
			r.removeRetiredWrapperDir(rootRoot, rootDirFile, key, entryInfo)
		}
		return false
	}
	r.entryScan = entryScanState{
		root:       entryRoot,
		info:       entryInfo,
		cursor:     cursor,
		key:        key,
		removedAny: removedAny,
		keptAny:    keptAny,
	}
	return true
}

func sameWrapperDir(rootRoot *os.Root, key string, expected os.FileInfo) bool {
	curInfo, err := rootRoot.Lstat(key)
	return err == nil && curInfo.IsDir() && os.SameFile(expected, curInfo)
}

func (r *wrapperRetirer) removeRetiredWrapperDir(rootRoot *os.Root, rootDirFile *os.File, key string, expected os.FileInfo) {
	if !sameWrapperDir(rootRoot, key, expected) {
		return
	}
	if r.afterIdentityCheck != nil {
		r.afterIdentityCheck(key)
	}
	if err := removeEmptyDirInRoot(rootRoot, rootDirFile, key); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Debug("remove retired go test wrapper directory", "error", err)
	}
}

func joinRawPath(base, target string) string {
	if base == "" {
		return target
	}
	if os.IsPathSeparator(target[0]) {
		return filepath.VolumeName(base) + target
	}
	if os.IsPathSeparator(base[len(base)-1]) {
		return base + target
	}
	return base + string(os.PathSeparator) + target
}

func retireChildren(rootRoot, entryRoot *os.Root, entryDir, key string, entryInfo os.FileInfo, name string, names []string, isCurrent bool, now time.Time) (bool, bool) {
	removedAny := false
	keptAny := false
	for _, childName := range names {
		isLink := childName == name
		isStaged := isStagedWrapper(childName, name)
		if (!isLink && !isStaged) || (isCurrent && isLink) {
			keptAny = true
			continue
		}
		childInfo, err := entryRoot.Lstat(childName)
		if err != nil || childInfo.Mode()&os.ModeSymlink == 0 {
			keptAny = true
			continue
		}
		target, err := entryRoot.Readlink(childName)
		if err != nil || target == "" || sum([]byte(target))[:16] != key {
			keptAny = true
			continue
		}
		targetPath := target
		if !filepath.IsAbs(targetPath) {
			if !sameWrapperDir(rootRoot, key, entryInfo) {
				keptAny = true
				continue
			}
			targetPath = joinRawPath(entryDir, targetPath)
		}
		_, statErr := os.Stat(targetPath)
		dangling := errors.Is(statErr, os.ErrNotExist)
		expiredStaged := statErr == nil && isStaged && !now.Before(childInfo.ModTime().Add(stagedGrace))
		if dangling || expiredStaged {
			if entryRoot.Remove(childName) == nil {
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
