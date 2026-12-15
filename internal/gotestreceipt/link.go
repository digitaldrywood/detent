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
	"sync"
	"sync/atomic"
	"time"
)

const (
	retireEntriesPerPass  = 64
	retireChildrenPerDir  = 32
	maxRetireScanPerPass  = 1024
	stagedLinkGracePeriod = time.Minute
)

type childScanCursor struct {
	mu     sync.Mutex
	key    string
	offset int
}

func (c *childScanCursor) load(key string, maxScan int) int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.key != key || c.offset <= 0 || c.offset >= maxScan {
		return 0
	}
	return c.offset
}

func (c *childScanCursor) store(key string, next, maxScan int, reachedEOF bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if reachedEOF || next <= 0 || next >= maxScan {
		if c.key == key {
			c.key = ""
			c.offset = 0
		}
		return
	}
	c.key = key
	c.offset = next
}

var (
	retireEntryCursor atomic.Int64
	retireChildCursor childScanCursor
)

type retireOptions struct {
	now         func() time.Time
	maxEntries  int
	maxChildren int
	maxScan     int
	stagedGrace time.Duration
	entryCursor *atomic.Int64
	childCursor *childScanCursor
}

func defaultRetireOptions() retireOptions {
	return retireOptions{
		now:         time.Now,
		maxEntries:  retireEntriesPerPass,
		maxChildren: retireChildrenPerDir,
		maxScan:     maxRetireScanPerPass,
		stagedGrace: stagedLinkGracePeriod,
		entryCursor: &retireEntryCursor,
		childCursor: &retireChildCursor,
	}
}

func Install(dir, executable string) (string, error) {
	return installWithOptions(dir, executable, defaultRetireOptions())
}

func installWithOptions(dir, executable string, opts retireOptions) (string, error) {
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
	if current, err := os.Readlink(path); err == nil && current == executable {
		retireObsoleteWrappers(dir, key, name, opts)
		return path, nil
	}
	staged := path + "." + rand.Text()
	if err := os.Symlink(executable, staged); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("link go test wrapper: %w", err)
		}
		if mkErr := os.MkdirAll(filepath.Dir(path), 0o700); mkErr != nil {
			return "", fmt.Errorf("create go test wrapper directory: %w", mkErr)
		}
		if err := os.Symlink(executable, staged); err != nil {
			return "", fmt.Errorf("link go test wrapper: %w", err)
		}
	}
	if err := os.Rename(staged, path); err != nil {
		return "", errors.Join(fmt.Errorf("install go test wrapper: %w", err), os.Remove(staged))
	}
	retireObsoleteWrappers(dir, key, name, opts)
	return path, nil
}

func wrapperFileName() string {
	if runtime.GOOS == "windows" {
		return WrapperName + ".exe"
	}
	return WrapperName
}

func openVerifiedRoot(parent *os.Root, name string, expected os.FileInfo) (*os.Root, *os.File, error) {
	childRoot, err := parent.OpenRoot(name)
	if err != nil {
		return nil, nil, err
	}
	handle, err := childRoot.Open(".")
	if err != nil {
		if closeErr := childRoot.Close(); closeErr != nil {
			return nil, nil, errors.Join(err, closeErr)
		}
		return nil, nil, err
	}
	openedInfo, err := handle.Stat()
	if err != nil {
		return nil, nil, errors.Join(err, handle.Close(), childRoot.Close())
	}
	if !openedInfo.IsDir() || !os.SameFile(expected, openedInfo) {
		return nil, nil, errors.Join(errors.New("directory changed while opening"), handle.Close(), childRoot.Close())
	}
	return childRoot, handle, nil
}

func openWrapperRoot(dir string) (*os.Root, *os.File, error) {
	clean := filepath.Clean(dir)
	info, err := os.Lstat(clean)
	if err != nil {
		return nil, nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil, errors.New("wrapper root is not a directory")
	}
	parent := filepath.Dir(clean)
	base := filepath.Base(clean)
	if parent == clean || base == "." || base == string(filepath.Separator) {
		root, openErr := os.OpenRoot(clean)
		if openErr != nil {
			return nil, nil, openErr
		}
		handle, err := root.Open(".")
		if err != nil {
			return nil, nil, errors.Join(err, root.Close())
		}
		openedInfo, err := handle.Stat()
		if err != nil {
			return nil, nil, errors.Join(err, handle.Close(), root.Close())
		}
		if !openedInfo.IsDir() || !os.SameFile(info, openedInfo) {
			return nil, nil, errors.Join(errors.New("wrapper root changed while opening"), handle.Close(), root.Close())
		}
		return root, handle, nil
	}
	parentRoot, err := os.OpenRoot(parent)
	if err != nil {
		return nil, nil, err
	}
	baseInfo, err := parentRoot.Lstat(base)
	if err != nil {
		return nil, nil, errors.Join(err, parentRoot.Close())
	}
	if !baseInfo.IsDir() || baseInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(info, baseInfo) {
		return nil, nil, errors.Join(errors.New("wrapper root is not a directory"), parentRoot.Close())
	}
	root, handle, openErr := openVerifiedRoot(parentRoot, base, baseInfo)
	closeErr := parentRoot.Close()
	if openErr != nil {
		return nil, nil, openErr
	}
	if closeErr != nil {
		return nil, nil, errors.Join(closeErr, handle.Close(), root.Close())
	}
	return root, handle, nil
}

func skipDirEntries(handle *os.File, skip int) (bool, error) {
	remaining := skip
	for remaining > 0 {
		chunk := min(remaining, retireEntriesPerPass)
		entries, err := handle.ReadDir(chunk)
		remaining -= len(entries)
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if len(entries) == 0 {
			return true, nil
		}
	}
	return false, nil
}

func retireObsoleteWrappers(dir, activeKey, wrapperName string, opts retireOptions) {
	if opts.maxEntries <= 0 || opts.maxChildren <= 0 {
		return
	}
	nowFn := opts.now
	if nowFn == nil {
		nowFn = time.Now
	}
	maxScan := opts.maxScan
	if maxScan <= 0 {
		maxScan = maxRetireScanPerPass
	}
	root, handle, err := openWrapperRoot(dir)
	if err != nil {
		return
	}
	defer func() {
		handleErr := handle.Close()
		rootErr := root.Close()
		if handleErr != nil || rootErr != nil {
			return
		}
	}()

	now := nowFn()
	retireWrapperDir(root, dir, activeKey, wrapperName, true, now, opts)

	skip := 0
	if opts.entryCursor != nil {
		if loaded := int(opts.entryCursor.Load()); loaded > 0 && loaded < maxScan {
			skip = loaded
		}
	}
	if skip > 0 {
		eof, skipErr := skipDirEntries(handle, skip)
		if skipErr != nil {
			return
		}
		if eof {
			if opts.entryCursor != nil {
				opts.entryCursor.Store(0)
			}
			return
		}
	}

	inspected := 0
	removedDirs := 0
	reachedEOF := false
	for inspected < opts.maxEntries {
		entries, readErr := handle.ReadDir(opts.maxEntries - inspected)
		for _, entry := range entries {
			inspected++
			name := entry.Name()
			if name == activeKey || !isWrapperKey(name) {
				continue
			}
			if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
				continue
			}
			if retireWrapperDir(root, dir, name, wrapperName, false, now, opts) {
				removedDirs++
			}
		}
		if errors.Is(readErr, io.EOF) {
			reachedEOF = true
			break
		}
		if readErr != nil || len(entries) == 0 {
			break
		}
	}
	if opts.entryCursor != nil {
		next := skip + inspected - removedDirs
		if reachedEOF || next <= 0 || next >= maxScan {
			opts.entryCursor.Store(0)
		} else {
			opts.entryCursor.Store(int64(next))
		}
	}
}

func retireWrapperDir(root *os.Root, dir, key, wrapperName string, active bool, now time.Time, opts retireOptions) bool {
	dirInfo, err := root.Lstat(key)
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return false
	}
	entryRoot, handle, err := openVerifiedRoot(root, key, dirInfo)
	if err != nil {
		return false
	}

	maxScan := opts.maxScan
	if maxScan <= 0 {
		maxScan = maxRetireScanPerPass
	}
	skip := opts.childCursor.load(key, maxScan)
	truncated := skip > 0
	if skip > 0 {
		eof, skipErr := skipDirEntries(handle, skip)
		if skipErr != nil {
			handleCloseErr := handle.Close()
			rootCloseErr := entryRoot.Close()
			if handleCloseErr != nil || rootCloseErr != nil {
				return false
			}
			return false
		}
		if eof {
			opts.childCursor.store(key, 0, maxScan, true)
			handleCloseErr := handle.Close()
			rootCloseErr := entryRoot.Close()
			if handleCloseErr != nil || rootCloseErr != nil {
				return false
			}
			return false
		}
	}

	stagedPrefix := wrapperName + "."
	inspected := 0
	removedAny := false
	removedCount := 0
	remaining := 0
	reachedEOF := false

	for inspected < opts.maxChildren {
		children, readErr := handle.ReadDir(opts.maxChildren - inspected)
		for _, child := range children {
			inspected++
			childName := child.Name()
			isPrimary := childName == wrapperName
			isStaged := strings.HasPrefix(childName, stagedPrefix) && len(childName) > len(stagedPrefix)
			if !isPrimary && !isStaged {
				remaining++
				continue
			}
			if isPrimary && active {
				remaining++
				continue
			}
			info, lstatErr := entryRoot.Lstat(childName)
			if lstatErr != nil {
				if !errors.Is(lstatErr, os.ErrNotExist) {
					remaining++
				}
				continue
			}
			if info.Mode()&os.ModeSymlink == 0 {
				remaining++
				continue
			}
			target, linkErr := entryRoot.Readlink(childName)
			if linkErr != nil {
				if !errors.Is(linkErr, os.ErrNotExist) {
					remaining++
				}
				continue
			}
			if sum([]byte(target))[:16] != key {
				remaining++
				continue
			}
			dangling := isDanglingTarget(dir, key, target)
			shouldRemove := dangling
			if isStaged {
				shouldRemove = (!active && dangling) || now.Sub(info.ModTime()) >= opts.stagedGrace
			}
			if !shouldRemove {
				remaining++
				continue
			}
			if removeErr := entryRoot.Remove(childName); removeErr == nil || errors.Is(removeErr, os.ErrNotExist) {
				removedAny = true
				removedCount++
			} else {
				remaining++
			}
		}
		if errors.Is(readErr, io.EOF) {
			reachedEOF = true
			break
		}
		if readErr != nil || len(children) == 0 {
			truncated = true
			break
		}
	}
	if !truncated && inspected >= opts.maxChildren {
		if extra, readErr := handle.ReadDir(1); len(extra) > 0 || (readErr != nil && !errors.Is(readErr, io.EOF)) {
			truncated = true
		} else {
			reachedEOF = true
		}
	}
	if truncated {
		next := skip + inspected - removedCount
		opts.childCursor.store(key, next, maxScan, reachedEOF)
	}

	handleCloseErr := handle.Close()
	rootCloseErr := entryRoot.Close()
	if handleCloseErr != nil || rootCloseErr != nil {
		return false
	}

	if active || truncated || remaining > 0 {
		return false
	}
	if removedAny || now.Sub(dirInfo.ModTime()) >= opts.stagedGrace {
		if removeErr := root.Remove(key); removeErr != nil {
			return false
		}
		return true
	}
	return false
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

func isDanglingTarget(dir, key, target string) bool {
	if target == "" {
		return true
	}
	resolved := target
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(dir, key, resolved)
	}
	_, err := os.Stat(resolved)
	return errors.Is(err, os.ErrNotExist)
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
