package gotestreceipt

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultRetireBudget = 64
	maxEntryDirEntries  = 32
	stagedGrace         = time.Minute
	stagedRandTextLen   = 26
)

var (
	retirePassOnce sync.Once
	retirePass     atomic.Int32
)

func nextRetirePass() int {
	retirePassOnce.Do(func() {
		var b [4]byte
		if _, err := rand.Read(b[:]); err == nil {
			seed := int32(b[0]) | int32(b[1])<<8 | int32(b[2])<<16 | int32(b[3]&0x7f)<<24
			retirePass.Store(seed)
		}
	})
	return int(retirePass.Add(1)-1) & 0x7fffffff
}

func Install(dir, executable string) (string, error) {
	return install(dir, executable, time.Now, defaultRetireBudget, maxEntryDirEntries, nextRetirePass())
}

func install(dir, executable string, now func() time.Time, budget, childBudget, pass int) (string, error) {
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
	retireWrapperLinks(dir, key, name, now(), budget, childBudget, pass)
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

func windowStart(pass, budget, total int) int {
	if total <= 0 || budget <= 0 {
		return 0
	}
	if pass < 0 {
		pass = 0
	}
	step := budget % total
	if step == 0 {
		return 0
	}
	return ((pass % total) * step) % total
}

func retireWrapperLinks(dir, currentKey, name string, now time.Time, budget, childBudget, pass int) {
	if budget <= 0 || childBudget <= 0 {
		return
	}
	if pass < 0 {
		pass = 0
	}
	retireEntryDir(filepath.Join(dir, currentKey), currentKey, name, true, now, childBudget, pass)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return
	}
	limit := min(budget, len(entries))
	rootPasses := (len(entries) + budget - 1) / budget
	start := windowStart(pass, budget, len(entries))
	childSweep := pass / rootPasses
	for i := range limit {
		entryName := entries[(start+i)%len(entries)].Name()
		if entryName == currentKey || !isWrapperKey(entryName) {
			continue
		}
		retireEntryDir(filepath.Join(dir, entryName), entryName, name, false, now, childBudget, childSweep)
	}
}

func retireEntryDir(entryDir, key, name string, isCurrent bool, now time.Time, childBudget, pass int) {
	dirInfo, err := os.Lstat(entryDir)
	if err != nil || !dirInfo.IsDir() {
		return
	}
	children, err := os.ReadDir(entryDir)
	if err != nil || len(children) == 0 {
		return
	}
	limit := min(childBudget, len(children))
	start := windowStart(pass, childBudget, len(children))
	removedAny := false
	keptAny := len(children) > childBudget
	for i := range limit {
		childName := children[(start+i)%len(children)].Name()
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
	if !isCurrent && !keptAny && removedAny {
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
