package remotecheck

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const defaultMaxLockfileBytes int64 = 16 << 20

var defaultLockfiles = []string{
	"go.sum",
	"package-lock.json",
	"pnpm-lock.yaml",
	"yarn.lock",
}

type WarmCheckout struct {
	mu                  sync.Mutex
	Dir                 string
	Remote              string
	RemoteURL           string
	Lockfiles           []string
	MaxLockfileBytes    int64
	CacheBaseDir        string
	WorkspaceRoot       string
	SharedCacheDir      string
	GoMemLimit          string
	GoGC                string
	GoFlags             string
	MinFreeBytes        uint64
	MaxGoCacheBytes     uint64
	MaxCacheBytes       uint64
	MaxSharedCacheBytes uint64
	StaleAge            time.Duration
	Now                 func() time.Time
	Active              *ActiveTracker
	FreeBytes           func(path string) (uint64, error)
	OnLockfilesChanged  func(ctx context.Context, dir string, env []string) error
	lastLockDigest      string
}

type PrepareResult struct {
	HeadSHA          string
	LockfilesChanged bool
	Env              []string
}

func validFetchTarget(target string) bool {
	if target == "" || len(target) > 256 || strings.HasPrefix(target, "-") || strings.Contains(target, "..") ||
		strings.Contains(target, "@{") || strings.ContainsAny(target, " ~^:?*[\\") ||
		strings.ContainsFunc(target, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return false
	}
	return true
}

func (w *WarmCheckout) ensureInitialized(ctx context.Context, remote string) error {
	remoteURL := strings.TrimSpace(w.RemoteURL)
	if remoteURL == "" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(w.Dir, ".git")); err == nil {
		return nil
	}
	if err := os.MkdirAll(w.Dir, 0o700); err != nil {
		return fmt.Errorf("create warm checkout dir: %w", err)
	}
	if _, err := runGit(ctx, w.Dir, nil, "init", "-q"); err != nil {
		return fmt.Errorf("init warm checkout: %w", err)
	}
	if _, err := runGit(ctx, w.Dir, nil, "remote", "add", remote, remoteURL); err != nil {
		return fmt.Errorf("add remote %s: %w", remote, err)
	}
	return nil
}

func (w *WarmCheckout) resolveDefaultBranch(ctx context.Context, remote string) string {
	out, err := runGit(ctx, w.Dir, nil, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "ls-remote", "--symref", "--", remote, "HEAD")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "ref: refs/heads/") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[2] == "HEAD" {
			branch := strings.TrimPrefix(fields[1], "refs/heads/")
			if validFetchTarget(branch) {
				return branch
			}
		}
	}
	return ""
}

func (w *WarmCheckout) Prepare(ctx context.Context, headSHA, gitRef string) (PrepareResult, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.pruneDisk(ctx)

	remote := strings.TrimSpace(w.Remote)
	if remote == "" {
		remote = "origin"
	}
	if err := w.ensureInitialized(ctx, remote); err != nil {
		return PrepareResult{}, err
	}
	fetchTarget := strings.TrimSpace(gitRef)
	if fetchTarget == "" {
		fetchTarget = strings.TrimSpace(headSHA)
	}
	if !validFetchTarget(fetchTarget) || !validFetchTarget(strings.TrimSpace(headSHA)) {
		return PrepareResult{}, fmt.Errorf("invalid fetch target %q or head %q", fetchTarget, headSHA)
	}
	if err := os.RemoveAll(filepath.Join(w.Dir, ".git", "hooks")); err != nil && !os.IsNotExist(err) {
		return PrepareResult{}, fmt.Errorf("clear warm checkout hooks: %w", err)
	}
	fetchArgs := []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "fetch", "--no-tags", "--", remote, fetchTarget}
	if defaultBranch := w.resolveDefaultBranch(ctx, remote); defaultBranch != "" {
		fetchArgs = append(fetchArgs, "+refs/heads/"+defaultBranch+":refs/remotes/"+remote+"/"+defaultBranch)
	}
	if _, err := runGit(ctx, w.Dir, nil, fetchArgs...); err != nil {
		return PrepareResult{}, fmt.Errorf("fetch %s: %w", fetchTarget, err)
	}
	if _, err := runGit(ctx, w.Dir, nil, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "checkout", "--force", "--detach", headSHA); err != nil {
		return PrepareResult{}, fmt.Errorf("checkout %s: %w", headSHA, err)
	}
	actualHead, err := runGit(ctx, w.Dir, nil, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "rev-parse", "HEAD")
	if err != nil {
		return PrepareResult{}, fmt.Errorf("verify HEAD: %w", err)
	}
	if actualHead != headSHA {
		return PrepareResult{}, fmt.Errorf("warm checkout HEAD %s does not match requested %s", actualHead, headSHA)
	}
	digest, err := w.computeLockfileDigest(ctx)
	if err != nil {
		return PrepareResult{}, err
	}
	changed := w.lastLockDigest == "" || digest != w.lastLockDigest

	cleanArgs := []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "clean", "-fdx", "-e", ".cache"}
	if !changed || w.OnLockfilesChanged != nil {
		cleanArgs = append(cleanArgs, "-e", "node_modules")
	}
	if _, err := runGit(ctx, w.Dir, nil, cleanArgs...); err != nil {
		return PrepareResult{}, fmt.Errorf("clean warm checkout: %w", err)
	}

	env, err := w.buildEnv()
	if err != nil {
		return PrepareResult{}, err
	}
	if changed && w.OnLockfilesChanged != nil {
		if err := w.OnLockfilesChanged(ctx, w.Dir, env); err != nil {
			return PrepareResult{}, fmt.Errorf("refresh dependencies: %w", err)
		}
	}
	w.lastLockDigest = digest
	w.touchActiveDirs()
	return PrepareResult{
		HeadSHA:          actualHead,
		LockfilesChanged: changed,
		Env:              env,
	}, nil
}

func (w *WarmCheckout) CleanScratch(ctx context.Context) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.touchActiveDirs()
	w.pruneDisk(ctx)
}

func (w *WarmCheckout) pruneCachesIfNeeded() {
	w.pruneDisk(context.Background())
}

func existingAncestor(path string) string {
	path = strings.TrimSpace(path)
	for path != "" {
		if _, err := os.Stat(path); err == nil {
			return path
		}
		parent := filepath.Dir(path)
		if parent == path {
			return ""
		}
		path = parent
	}
	return ""
}

func dirSizeBytes(root string, limit uint64) (uint64, bool) {
	if _, err := os.Stat(root); err != nil {
		return 0, false
	}
	var total uint64
	if err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil || info.Size() <= 0 {
			return nil
		}
		total += uint64(info.Size())
		if limit > 0 && total > limit {
			return fs.SkipAll
		}
		return nil
	}); err != nil {
		return total, true
	}
	return total, true
}

func (w *WarmCheckout) maxLockfileBytes() int64 {
	if w.MaxLockfileBytes > 0 {
		return w.MaxLockfileBytes
	}
	return defaultMaxLockfileBytes
}

func (w *WarmCheckout) computeLockfileDigest(ctx context.Context) (digest string, retErr error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("hash lockfiles: %w", err)
	}
	files := w.Lockfiles
	if len(files) == 0 {
		files = defaultLockfiles
	}
	root, err := os.OpenRoot(w.Dir)
	if err != nil {
		return "", fmt.Errorf("open checkout root for lockfiles: %w", err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil && retErr == nil {
			retErr = fmt.Errorf("close checkout root: %w", closeErr)
		}
	}()

	maxBytes := w.maxLockfileBytes()
	h := sha256.New()
	buf := make([]byte, 32*1024)
	for _, rel := range files {
		if err := hashLockfile(ctx, root, rel, maxBytes, h, buf); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashLockfile(ctx context.Context, root *os.Root, rel string, maxBytes int64, h hash.Hash, buf []byte) (retErr error) {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("hash lockfile %s: %w", rel, err)
	}
	if rel == "" || filepath.IsAbs(rel) || !filepath.IsLocal(rel) {
		return fmt.Errorf("hash lockfile %s: path must be relative to checkout", rel)
	}
	lstatInfo, err := root.Lstat(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("hash lockfile %s: %w", rel, err)
	}
	if !lstatInfo.Mode().IsRegular() {
		return fmt.Errorf("hash lockfile %s: non-regular file (%s)", rel, lstatInfo.Mode().Type())
	}
	if lstatInfo.Size() > maxBytes {
		return fmt.Errorf("hash lockfile %s: size %d exceeds max %d bytes", rel, lstatInfo.Size(), maxBytes)
	}

	f, err := root.Open(rel)
	if err != nil {
		return fmt.Errorf("hash lockfile %s: %w", rel, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil && retErr == nil {
			retErr = fmt.Errorf("close lockfile %s: %w", rel, closeErr)
		}
	}()

	fstatInfo, err := f.Stat()
	if err != nil {
		return fmt.Errorf("hash lockfile %s: %w", rel, err)
	}
	if !fstatInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fstatInfo) {
		return fmt.Errorf("hash lockfile %s: non-regular or replaced file", rel)
	}
	if fstatInfo.Size() > maxBytes {
		return fmt.Errorf("hash lockfile %s: size %d exceeds max %d bytes", rel, fstatInfo.Size(), maxBytes)
	}

	_, _ = h.Write([]byte(rel))
	_, _ = h.Write([]byte{0})

	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("hash lockfile %s: %w", rel, err)
		}
		remaining := maxBytes - written + 1
		chunk := buf
		if remaining < int64(len(chunk)) {
			chunk = buf[:remaining]
		}
		n, readErr := f.Read(chunk)
		if n > 0 {
			written += int64(n)
			if written > maxBytes {
				return fmt.Errorf("hash lockfile %s: exceeds max %d bytes", rel, maxBytes)
			}
			_, _ = h.Write(chunk[:n])
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return fmt.Errorf("hash lockfile %s: %w", rel, readErr)
		}
	}

	_, _ = h.Write([]byte{0})
	return nil
}

func (w *WarmCheckout) buildEnv() ([]string, error) {
	env := allowlistedEnv(os.Environ())
	if base := strings.TrimSpace(w.CacheBaseDir); base != "" {
		goTmp := filepath.Join(base, "gotmp")
		goCache := filepath.Join(base, "gocache")
		lintCache := filepath.Join(base, "golangci-lint-cache")
		isolatedHome := filepath.Join(base, "home")
		xdgConfig := filepath.Join(isolatedHome, ".config")
		xdgCache := filepath.Join(isolatedHome, ".cache")
		xdgData := filepath.Join(isolatedHome, ".local", "share")
		for _, dir := range []string{goTmp, goCache, lintCache, isolatedHome, xdgConfig, xdgCache, xdgData} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, fmt.Errorf("create cache dir %s: %w", dir, err)
			}
		}
		env = append(env,
			"HOME="+isolatedHome,
			"XDG_CONFIG_HOME="+xdgConfig,
			"XDG_CACHE_HOME="+xdgCache,
			"XDG_DATA_HOME="+xdgData,
			"TMPDIR="+goTmp,
			"TMP="+goTmp,
			"TEMP="+goTmp,
			"GOTMPDIR="+goTmp,
			"GOCACHE="+goCache,
			"GOLANGCI_LINT_CACHE="+lintCache,
		)
	}
	if v := strings.TrimSpace(w.GoMemLimit); v != "" {
		env = append(env, "GOMEMLIMIT="+v)
	}
	if v := strings.TrimSpace(w.GoGC); v != "" {
		env = append(env, "GOGC="+v)
	}
	if v := strings.TrimSpace(w.GoFlags); v != "" {
		env = append(env, "GOFLAGS="+v)
	}
	return env, nil
}

func allowlistedEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || !isAllowedCheckEnvKey(key) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func isAllowedCheckEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	switch upper {
	case "PATH", "USER", "LOGNAME", "LANG", "TERM", "TZ",
		"GOPATH", "GOROOT", "GOMODCACHE", "GOCACHE", "GOTMPDIR",
		"GOMEMLIMIT", "GOGC", "GOFLAGS", "GOMAXPROCS", "GOLANGCI_LINT_CACHE",
		"TMPDIR", "TMP", "TEMP", "CI", "NO_COLOR":
		return true
	}
	for _, prefix := range []string{"LC_", "DETENT_GO_"} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}
