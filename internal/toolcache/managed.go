package toolcache

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
)

type Managed struct {
	root           string
	maintenance    string
	program        string
	pinsMu         sync.Mutex
	pinScratch     []*trackedPinScratch
	nextPinScratch int
}

type managedContextKey struct{}
type consumerContextKey struct{}
type waitObserverContextKey struct{}

type cacheConsumer struct {
	root string
	lock *os.File
}

func (m *Managed) WithContext(ctx context.Context) context.Context {
	if m == nil {
		return ctx
	}
	return context.WithValue(ctx, managedContextKey{}, m)
}

func WithWaitObserver(ctx context.Context, observe func(string, bool)) context.Context {
	return context.WithValue(ctx, waitObserverContextKey{}, observe)
}

func UseFromContext(ctx context.Context) (context.Context, func() error, error) {
	cache, ok := ctx.Value(managedContextKey{}).(*Managed)
	if !ok {
		return ctx, func() error { return nil }, nil
	}
	return cache.Use(ctx)
}

func NewManaged(ctx context.Context, root, owner string) (cache *Managed, err error) {
	if !filepath.IsAbs(root) || !filepath.IsAbs(owner) {
		return nil, errors.New("managed Go build cache requires absolute cache and owner paths")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create managed Go build cache: %w", err)
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.Join(errors.New("managed Go build cache must be an owned directory"), err)
	}
	root = filepath.Clean(root)
	maintenance := root + ".maintenance"
	if err := os.Mkdir(maintenance, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create cache maintenance directory: %w", err)
	}
	info, err = os.Lstat(maintenance)
	if err != nil || !info.IsDir() {
		return nil, errors.Join(errors.New("cache maintenance path must be a directory"), err)
	}
	cache = &Managed{root: root, maintenance: maintenance}
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve cache program: %w", err)
	}
	if strings.Contains(executable, `"`) {
		return nil, errors.New("cache program path contains a quote")
	}
	cache.program = `"` + executable + `" ` + ProgramArgument
	lock, err := cache.lock(ctx, "admission", false)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, releaseCacheLock(lock)) }()
	marker := filepath.Join(maintenance, ".detent-owner")
	file, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	switch {
	case err == nil:
		_, writeErr := file.WriteString(filepath.Clean(owner) + "\n")
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return nil, fmt.Errorf("write cache owner marker: %w", err)
		}
	case errors.Is(err, os.ErrExist):
		info, err := os.Lstat(marker)
		if err != nil {
			return nil, fmt.Errorf("inspect cache owner marker: %w", err)
		}
		if !info.Mode().IsRegular() {
			return nil, errors.New("cache owner marker must be a regular file")
		}
	default:
		return nil, fmt.Errorf("create cache owner marker: %w", err)
	}
	return cache, nil
}

func ManagedBuildFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	cache, ok := ctx.Value(managedContextKey{}).(*Managed)
	if !ok || cache == nil {
		return ""
	}
	return cache.root
}

func (m *Managed) Use(ctx context.Context) (context.Context, func() error, error) {
	if m == nil {
		return ctx, func() error { return nil }, nil
	}
	if consumer, ok := ctx.Value(consumerContextKey{}).(cacheConsumer); ok && consumer.root == m.root {
		return ctx, func() error { return nil }, nil
	}
	lock, err := m.lock(ctx, "consumers", true)
	if err != nil {
		return ctx, nil, err
	}
	if info, err := os.Stat(m.root); err != nil || !info.IsDir() {
		return ctx, nil, errors.Join(errors.New("managed cache unavailable"), err, releaseCacheLock(lock))
	}
	if runtime.GOOS == "darwin" {
		var epoch [16]byte
		_, _ = rand.Read(epoch[:])
		if _, err := lock.WriteAt(epoch[:], 0); err != nil {
			return ctx, nil, errors.Join(fmt.Errorf("mark cache consumer change: %w", err), releaseCacheLock(lock))
		}
	}
	return context.WithValue(m.WithContext(ctx), consumerContextKey{}, cacheConsumer{root: m.root, lock: lock}), sync.OnceValue(lock.Close), nil
}

const consumerLockEnvironment = "DETENT_GO_CACHE_CONSUMER_FD"

func InheritConsumerLock(ctx context.Context, cmd *exec.Cmd) {
	if consumer, ok := ctx.Value(consumerContextKey{}).(cacheConsumer); ok {
		fd := 3 + len(cmd.ExtraFiles)
		cmd.ExtraFiles = append(cmd.ExtraFiles, consumer.lock)
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{consumerLockEnvironment: strconv.Itoa(fd)}})
	}
}

func RetainInheritedConsumerLock() error {
	value := os.Getenv(consumerLockEnvironment)
	if value == "" {
		return nil
	}
	if fd, err := strconv.Atoi(value); err == nil && fd >= 3 {
		closeCacheLockOnExec(fd)
	}
	return os.Unsetenv(consumerLockEnvironment)
}

func ManagedEnvironment(ctx context.Context) map[string]string {
	cache, ok := ctx.Value(managedContextKey{}).(*Managed)
	if !ok || cache == nil {
		return nil
	}
	variables := map[string]string{"GOCACHE": cache.root, "GOCACHEPROG": cache.program}
	if modules := managedModuleCache(cache.root); modules != "" {
		variables["GOMODCACHE"] = modules
	}
	return variables
}

func managedModuleCache(root string) string {
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		return filepath.Join(root, "modules")
	}
	return ""
}

func WorkerBuildCache(ctx context.Context) string {
	if root := ManagedBuildFromContext(ctx); root != "" {
		return root
	}
	if os.Getenv(PinScratchEnvironment) != "" && os.Getenv("GOCACHEPROG") != "" {
		return os.Getenv("GOCACHE")
	}
	return ""
}

func ManagedProgramExecutable(program string) (string, bool) {
	path, ok := strings.CutPrefix(program, `"`)
	if !ok {
		return "", false
	}
	path, tail, ok := strings.Cut(path, `" `)
	return path, ok && tail == ProgramArgument && filepath.IsAbs(path)
}

func ValidationEnvironment(ctx context.Context, scratch string) (map[string]string, error) {
	if WorkerBuildCache(ctx) == "" {
		return map[string]string{}, nil
	}
	variables := ManagedEnvironment(ctx)
	if variables == nil {
		variables = map[string]string{"GOCACHEPROG": os.Getenv("GOCACHEPROG")}
	}
	root, err := os.MkdirTemp(scratch, "go-validation-")
	if err != nil {
		return nil, fmt.Errorf("create isolated validation Go cache: %w", err)
	}
	variables["GOCACHE"] = root
	variables[PinScratchEnvironment] = scratch
	return variables, nil
}

func (m *Managed) Maintain(ctx context.Context, policy Policy, now time.Time) (report Report, err error) {
	reapErr := m.retireScratchPins(ctx)
	defer func() {
		err = errors.Join(err, reapErr)
		if err != nil {
			report.Error = err.Error()
		}
	}()
	report.BuildPath = m.root
	busy := func() (Report, error) {
		report.Deferred = true
		report.BuildBytes, err = size(ctx, m.root)
		report.RetainedBytes = report.BuildBytes
		return report, err
	}
	queue, err := m.tryLock(ctx, "admission", false)
	if err != nil {
		return report, err
	}
	if queue == nil {
		return busy()
	}
	defer func() { err = errors.Join(err, releaseCacheLock(queue)) }()

	_, err = trim(ctx, m.root, policy, now, &report, true)
	return report, err
}

func (s *InactiveReclaimer) Reclaim(ctx context.Context, root string, bytes int64) (reclaimed int64, done bool, err error) {
	m := &Managed{root: root, maintenance: root + ".maintenance"}
	info, err := os.Lstat(filepath.Join(m.maintenance, ".detent-owner"))
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		return 0, true, nil
	}
	if err != nil {
		return 0, true, err
	}
	queue, err := m.tryLock(ctx, "admission", false)
	if err != nil || queue == nil {
		return 0, true, err
	}
	defer func() { err = errors.Join(err, releaseCacheLock(queue)) }()
	consumers, err := m.tryLock(ctx, "consumers", false)
	if err != nil || consumers == nil {
		return 0, true, err
	}
	defer func() { err = errors.Join(err, releaseCacheLock(consumers)) }()
	if runtime.GOOS == "darwin" {
		epoch, err := readCacheConsumerEpoch(consumers)
		if err != nil {
			return 0, true, err
		}
		if s.root != root || s.consumerEpoch != epoch {
			if err := s.Close(); err != nil {
				return 0, true, err
			}
			s.consumerEpoch = epoch
		}
	}
	return s.reclaim(ctx, root, bytes)
}

func readCacheConsumerEpoch(lock *os.File) (epoch [16]byte, err error) {
	if n, err := lock.ReadAt(epoch[:], 0); err != nil && (n != 0 || !errors.Is(err, io.EOF)) {
		return epoch, fmt.Errorf("read cache consumer change: %w", err)
	}
	return epoch, nil
}

func (m *Managed) lock(ctx context.Context, name string, shared bool) (*os.File, error) {
	waiting := false
	observe, observing := ctx.Value(waitObserverContextKey{}).(func(string, bool))
	defer func() {
		if waiting && observing && observe != nil {
			observe(name, false)
		}
	}()
	for {
		file, err := m.tryLock(ctx, name, shared)
		if err != nil || file != nil {
			return file, err
		}
		if !waiting && observing && observe != nil {
			waiting = true
			observe(name, true)
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (m *Managed) tryLock(ctx context.Context, name string, shared bool) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := openCacheFile(filepath.Join(m.maintenance, ".detent-"+name+".lock"), os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.Join(errors.New("cache maintenance lock must be a regular file"), err, file.Close())
	}
	if err := tryCacheLock(file, shared); errors.Is(err, errCacheInUse) {
		return nil, file.Close()
	} else if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

var errCacheInUse = errors.New("managed Go build cache is in use")
