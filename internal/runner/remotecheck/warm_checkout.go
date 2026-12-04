package remotecheck

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var defaultLockfiles = []string{
	"go.sum",
	"package-lock.json",
	"pnpm-lock.yaml",
	"yarn.lock",
}

type WarmCheckout struct {
	mu                 sync.Mutex
	Dir                string
	Remote             string
	RemoteURL          string
	Lockfiles          []string
	CacheBaseDir       string
	GoMemLimit         string
	GoGC               string
	GoFlags            string
	OnLockfilesChanged func(ctx context.Context, dir string, env []string) error
	lastLockDigest     string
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

func (w *WarmCheckout) Prepare(ctx context.Context, headSHA, gitRef string) (PrepareResult, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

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
	if _, err := runGit(ctx, w.Dir, nil, "fetch", "--no-tags", "--", remote, fetchTarget); err != nil {
		return PrepareResult{}, fmt.Errorf("fetch %s: %w", fetchTarget, err)
	}
	if _, err := runGit(ctx, w.Dir, nil, "checkout", "--force", "--detach", headSHA); err != nil {
		return PrepareResult{}, fmt.Errorf("checkout %s: %w", headSHA, err)
	}
	actualHead, err := runGit(ctx, w.Dir, nil, "rev-parse", "HEAD")
	if err != nil {
		return PrepareResult{}, fmt.Errorf("verify HEAD: %w", err)
	}
	if actualHead != headSHA {
		return PrepareResult{}, fmt.Errorf("warm checkout HEAD %s does not match requested %s", actualHead, headSHA)
	}
	digest, err := w.computeLockfileDigest()
	if err != nil {
		return PrepareResult{}, err
	}
	changed := w.lastLockDigest == "" || digest != w.lastLockDigest

	cleanArgs := []string{"clean", "-fdx", "-e", ".cache"}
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
	return PrepareResult{
		HeadSHA:          actualHead,
		LockfilesChanged: changed,
		Env:              env,
	}, nil
}

func (w *WarmCheckout) computeLockfileDigest() (string, error) {
	files := w.Lockfiles
	if len(files) == 0 {
		files = defaultLockfiles
	}
	h := sha256.New()
	for _, rel := range files {
		full := filepath.Join(w.Dir, rel)
		data, err := os.ReadFile(full)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", fmt.Errorf("hash lockfile %s: %w", rel, err)
		}
		_, _ = h.Write([]byte(rel))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (w *WarmCheckout) buildEnv() ([]string, error) {
	env := scrubbedEnv(os.Environ())
	if base := strings.TrimSpace(w.CacheBaseDir); base != "" {
		goTmp := filepath.Join(base, "gotmp")
		goCache := filepath.Join(base, "gocache")
		lintCache := filepath.Join(base, "golangci-lint-cache")
		for _, dir := range []string{goTmp, goCache, lintCache} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, fmt.Errorf("create cache dir %s: %w", dir, err)
			}
		}
		env = append(env,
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

func scrubbedEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || isSensitiveEnvKey(key) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func isSensitiveEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return true
	}
	switch upper {
	case "GITHUB_TOKEN", "GH_TOKEN", "GH_ENTERPRISE_TOKEN", "GIT_ASKPASS":
		return true
	}
	for _, prefix := range []string{
		"GIT_CONFIG_",
		"OPENAI_",
		"ANTHROPIC_",
		"GEMINI_",
		"FLY_",
		"SPRITES_",
		"AWS_",
		"STRIPE_",
		"WORKOS_",
		"SSH_",
	} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	if strings.HasPrefix(upper, "DETENT_") && !strings.HasPrefix(upper, "DETENT_GO_") {
		return true
	}
	for _, marker := range []string{"SECRET", "PASSWORD", "PRIVATE_KEY", "CREDENTIAL"} {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	for _, suffix := range []string{"_TOKEN", "_API_KEY", "_AUTH"} {
		if strings.HasSuffix(upper, suffix) {
			return true
		}
	}
	return false
}
