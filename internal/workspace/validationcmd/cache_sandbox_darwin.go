package validationcmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/digitaldrywood/detent/internal/isolation"
)

func buildCacheSandbox(ctx context.Context, cmd *exec.Cmd, boundaries []buildCacheBoundary, writable, readOnly []string, _ string) (func() error, error) {
	const path = "/usr/bin/sandbox-exec"
	processLimit, err := validationProcessLimit()
	if err != nil {
		return nil, err
	}
	var profile strings.Builder
	profile.WriteString("(version 1)(allow default)(deny ipc-sysv-msg ipc-sysv-sem ipc-sysv-shm ipc-posix-sem* ipc-posix-shm*)(deny process-info*)(allow process-info* (target same-sandbox))(deny signal)(allow signal (target same-sandbox))(deny file-read* file-write* file-map-executable)(allow file-read* (literal \"/\"))")
	profile.WriteString(`(allow syscall-unix)(deny syscall-unix
		(syscall-number SYS_msgsys SYS_msgctl SYS_msgget SYS_msgsnd SYS_msgrcv SYS_msgsnd_nocancel SYS_msgrcv_nocancel
		 SYS_semsys SYS_semctl SYS_semget SYS_semop SYS_shmsys SYS_shmat SYS_shmctl SYS_shmdt SYS_shmget SYS_sem_open
		 SYS_link SYS_linkat))
		(deny sysctl-read)
		(allow sysctl-read (sysctl-name-prefix "hw.") (sysctl-name "kern.ostype" "kern.osrelease" "kern.osversion" "kern.version" "kern.hostname" "kern.argmax"))
		(deny mach-lookup mach-register)
		(allow mach-lookup (global-name
		 "com.apple.system.opendirectoryd.libinfo"
		 "com.apple.trustd" "com.apple.trustd.agent" "com.apple.TrustEvaluationAgent"))
		(deny network-outbound network-bind network-inbound)`)
	profile.WriteString("(allow network-outbound network-bind network-inbound (subpath " + strconv.Quote(writable[0]) + "))")
	if policy, ok := isolation.FromContext(ctx); ok && policy.Tier == isolation.Sandbox && policy.AllowLocalBinding {
		profile.WriteString(`(allow network-bind (local ip "localhost:*"))(allow network-inbound (local ip "localhost:*"))(allow network-outbound (remote ip "localhost:*"))`)
	}
	metadata := make(map[string]struct{})
	allowTraversal := func(path string) {
		for parent := filepath.Dir(path); ; parent = filepath.Dir(parent) {
			if _, seen := metadata[parent]; seen {
				break
			}
			metadata[parent] = struct{}{}
			profile.WriteString("(allow file-read-metadata (literal " + strconv.Quote(parent) + "))")
			if filepath.Dir(parent) == parent {
				break
			}
		}
	}
	readOnlyDirs := []string{
		"/System/Library", "/private/var/select", "/usr/bin", "/usr/sbin", "/usr/lib", "/usr/libexec", "/usr/include", "/usr/share", "/bin", "/sbin",
		"/usr/local/bin", "/usr/local/go", "/usr/local/lib", "/usr/local/include", "/usr/local/share",
		"/Library/Developer/CommandLineTools",
		"/Applications/Xcode.app/Contents/Developer",
		"/opt/homebrew/bin", "/opt/homebrew/sbin", "/opt/homebrew/lib", "/opt/homebrew/Cellar", "/opt/homebrew/opt", "/opt/homebrew/share",
	}
	readOnlyDirs = append(readOnlyDirs, darwinDeveloperDirs("/private/var/select/developer_dir", "/private/var/db/xcode_select_link")...)
	seenDirs := make(map[string]struct{}, len(readOnlyDirs))
	allowedExecDirs := make([]string, 0, len(readOnlyDirs)+len(readOnly)+len(writable)+4)
	for _, dir := range readOnlyDirs {
		if _, seen := seenDirs[dir]; seen {
			continue
		}
		seenDirs[dir] = struct{}{}
		allowedExecDirs = append(allowedExecDirs, dir)
		allowTraversal(dir)
		profile.WriteString("(allow file-read* file-map-executable (subpath " + strconv.Quote(dir) + "))")
	}
	for _, file := range []string{
		"/var", "/private/var/db/xcode_select_link", "/Library/Preferences/com.apple.dt.Xcode.plist",
		"/private/etc/hosts", "/private/etc/resolv.conf", "/private/etc/localtime",
		"/private/etc/ssl/cert.pem", "/private/etc/ssl/openssl.cnf",
		"/opt/homebrew/etc/ca-certificates/cert.pem",
		"/opt/homebrew/etc/openssl@3/openssl.cnf", "/opt/homebrew/etc/openssl@4/openssl.cnf",
		"/usr/local/etc/openssl@3/openssl.cnf", "/usr/local/etc/openssl@4/openssl.cnf",
	} {
		allowTraversal(file)
		profile.WriteString("(allow file-read* (literal " + strconv.Quote(file) + "))")
	}
	for _, file := range []string{"/dev/null", "/dev/zero", "/dev/urandom", "/dev/random"} {
		allowTraversal(file)
		profile.WriteString("(allow file-read* file-write* (literal " + strconv.Quote(file) + "))")
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, root := range []string{".local/share/detent/toolchains", ".local/share/detent-toolchains", "go/bin"} {
			dir := filepath.Join(home, root)
			allowedExecDirs = append(allowedExecDirs, dir)
			allowTraversal(dir)
			profile.WriteString("(allow file-read* file-map-executable (subpath " + strconv.Quote(dir) + "))")
		}
	}
	for _, dir := range readOnly {
		dir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, err
		}
		allowedExecDirs = append(allowedExecDirs, dir)
		allowTraversal(dir)
		profile.WriteString("(allow file-read* file-map-executable (subpath " + strconv.Quote(dir) + "))")
	}
	for _, dir := range writable {
		allowedExecDirs = append(allowedExecDirs, dir)
		allowTraversal(dir)
		profile.WriteString("(allow file-read* file-write* file-map-executable (subpath " + strconv.Quote(dir) + "))")
	}
	if protectsReviewSource(ctx) {
		checkout, err := filepath.EvalSymlinks(cmd.Dir)
		if err != nil {
			return nil, fmt.Errorf("resolve reviewed checkout: %w", err)
		}
		profile.WriteString("(deny file-write* (subpath " + strconv.Quote(filepath.Join(checkout, ".git")) + "))")
		for _, dir := range []string{checkout, writable[0]} {
			profile.WriteString("(deny file-write-unlink (literal " + strconv.Quote(dir) + "))")
		}
	}
	profile.WriteString("(deny file-write-flags file-write-acl)")
	ancestors := make(map[string]struct{})
	for _, boundary := range boundaries {
		scope := "(subpath " + strconv.Quote(boundary.namespace) + ")"
		if boundary.scratch != "" {
			scope = "(require-all " + scope + " (require-not (subpath " + strconv.Quote(boundary.scratch) + ")))"
		}
		profile.WriteString("(deny file-read* file-write* file-map-executable " + scope + ")")
		for parent := filepath.Dir(boundary.namespace); filepath.Dir(parent) != parent; parent = filepath.Dir(parent) {
			if _, ok := ancestors[parent]; !ok {
				ancestors[parent] = struct{}{}
				profile.WriteString("(deny file-write* (literal " + strconv.Quote(parent) + "))")
			}
		}
	}
	goroot := darwinCommandGOROOT(cmd.Environ())
	if goroot != "" {
		allowedExecDirs = append(allowedExecDirs, goroot)
		for parent := filepath.Dir(goroot); ; parent = filepath.Dir(parent) {
			profile.WriteString("(allow file-read-metadata (literal " + strconv.Quote(parent) + "))")
			if filepath.Dir(parent) == parent {
				break
			}
		}
		profile.WriteString("(allow file-read* file-map-executable (subpath " + strconv.Quote(goroot) + "))")
	}
	filterDarwinSandboxPATH(cmd, allowedExecDirs, boundaries, goroot)
	profile.WriteString("(deny syscall-unix (syscall-number SYS_setrlimit))")
	const commandLineToolsDir = "/Library/Developer/CommandLineTools"
	if info, err := os.Stat(commandLineToolsDir); err == nil && info.IsDir() {
		setDefaultEnv(cmd, "DEVELOPER_DIR", commandLineToolsDir)
	}
	const launch = `set -eu; ulimit -u "$1"; shift; exec "$@"`
	wrapCacheSandbox(cmd, "/bin/sh", []string{"/bin/sh", "-c", launch, "validation-process-limit",
		strconv.FormatUint(processLimit, 10), path, "-p", profile.String()})
	return func() error { return nil }, nil
}

func validationProcessLimit() (uint64, error) {
	accountLimit, err := unix.SysctlUint32("kern.maxprocperuid")
	if err != nil {
		return 0, fmt.Errorf("read validation account process capacity: %w", err)
	}
	var inherited unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NPROC, &inherited); err != nil {
		return 0, fmt.Errorf("read validation process limit: %w", err)
	}
	limit := min(uint64(accountLimit), inherited.Cur)
	reserve := max(limit/8, 16)
	if limit <= reserve {
		return 0, errors.New("insufficient account process capacity for validation")
	}
	return limit - reserve, nil
}

func darwinDeveloperDirs(links ...string) []string {
	var dirs []string
	seen := make(map[string]struct{}, len(links))
	for _, link := range links {
		target, err := filepath.EvalSymlinks(link)
		if err != nil || target == "" {
			continue
		}
		info, err := os.Stat(target)
		if err != nil || !info.IsDir() {
			continue
		}
		if filepath.Base(target) == "Developer" && filepath.Base(filepath.Dir(target)) == "Contents" && strings.HasSuffix(filepath.Dir(filepath.Dir(target)), ".app") {
			target = filepath.Dir(target)
		}
		if _, dup := seen[target]; dup {
			continue
		}
		seen[target] = struct{}{}
		dirs = append(dirs, target)
	}
	return dirs
}

func darwinCommandGOROOT(env []string) string {
	var raw string
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "GOROOT="); ok {
			raw = strings.TrimSpace(value)
		}
	}
	if raw == "" || !filepath.IsAbs(raw) {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(raw)
	if err != nil {
		return ""
	}
	for _, rel := range []string{"VERSION", filepath.Join("bin", "go")} {
		info, err := os.Stat(filepath.Join(resolved, rel))
		if err != nil || !info.Mode().IsRegular() {
			return ""
		}
	}
	return resolved
}

func filterDarwinSandboxPATH(cmd *exec.Cmd, allowedDirs []string, boundaries []buildCacheBoundary, goroot string) {
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	pathIdx := -1
	var rawPath string
	for i, entry := range env {
		if value, ok := strings.CutPrefix(entry, "PATH="); ok {
			pathIdx = i
			rawPath = value
		}
	}
	if pathIdx < 0 || rawPath == "" {
		return
	}
	parts := filepath.SplitList(rawPath)
	filtered := make([]string, 0, len(parts))
	for _, entry := range parts {
		if entry == "" || !filepath.IsAbs(entry) {
			continue
		}
		if darwinSandboxPathAllowed(entry, allowedDirs, boundaries, goroot) {
			filtered = append(filtered, entry)
		}
	}
	nextPath := strings.Join(filtered, string(os.PathListSeparator))
	if nextPath == rawPath {
		return
	}
	updated := make([]string, len(env))
	copy(updated, env)
	updated[pathIdx] = "PATH=" + nextPath
	cmd.Env = updated
}

func darwinSandboxPathAllowed(entry string, allowedDirs []string, boundaries []buildCacheBoundary, goroot string) bool {
	cleaned := filepath.Clean(entry)
	candidates := []string{cleaned}
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil && resolved != cleaned {
		candidates = append(candidates, resolved)
	}
	allowed := false
	for _, dir := range allowedDirs {
		for _, candidate := range candidates {
			if containsPath(dir, candidate) {
				allowed = true
				break
			}
		}
		if allowed {
			break
		}
	}
	if !allowed {
		return false
	}
	for _, boundary := range boundaries {
		for _, candidate := range candidates {
			if !containsPath(boundary.namespace, candidate) {
				continue
			}
			if boundary.scratch != "" && containsPath(boundary.scratch, candidate) {
				continue
			}
			if goroot != "" && containsPath(goroot, candidate) {
				continue
			}
			return false
		}
	}
	return true
}
