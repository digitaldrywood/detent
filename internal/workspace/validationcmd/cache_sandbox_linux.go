package validationcmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"

	"golang.org/x/sys/unix"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/workspace/scratchbudget"
)

type validationScratchReservation struct {
	file  *os.File
	bytes uint64
}

type validationScratchKey struct{}

func ReserveValidationScratch(ctx context.Context, root string) (context.Context, func() error, error) {
	file, bytes, err := scratchbudget.Reserve(root, true)
	if err != nil {
		return ctx, nil, fmt.Errorf("reserve Linux validation scratch memory: %w", err)
	}
	return context.WithValue(ctx, validationScratchKey{}, validationScratchReservation{file: file, bytes: bytes}), file.Close, nil
}

func buildCacheSandbox(ctx context.Context, cmd *exec.Cmd, boundaries []buildCacheBoundary, writable, readOnly []string, pinRoot, moduleProxy string) (_ func() error, err error) {
	path, err := exec.LookPath("bwrap")
	if err != nil {
		return nil, fmt.Errorf("locate validation cache sandbox: %w", err)
	}
	scratch := writable[0]
	budgetRoot := pinRoot
	if budgetRoot == "" {
		budgetRoot = scratch
	}
	reservation, reserved := ctx.Value(validationScratchKey{}).(validationScratchReservation)
	release := func() error { return nil }
	if !reserved {
		ctx, release, err = ReserveValidationScratch(ctx, budgetRoot)
		if err != nil {
			return nil, err
		}
		reservation, _ = ctx.Value(validationScratchKey{}).(validationScratchReservation)
	}
	firstFile := len(cmd.ExtraFiles)
	const volumeName = ".detent-tmpfs"
	volume := filepath.Join(scratch, volumeName)
	if err := os.Mkdir(volume, 0o700); err != nil {
		return nil, errors.Join(fmt.Errorf("prepare validation scratch mountpoint: %w", err), release())
	}
	closeMemory := func() error { return nil }
	closeSandbox := func() error {
		files := cmd.ExtraFiles[firstFile+1:]
		cmd.ExtraFiles = cmd.ExtraFiles[:firstFile]
		var err error
		for _, file := range files {
			err = errors.Join(err, file.Close())
		}
		return errors.Join(err, closeMemory(), os.Remove(volume), release())
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, closeSandbox())
		}
	}()
	fd := 3 + len(cmd.ExtraFiles)
	cmd.ExtraFiles = append(cmd.ExtraFiles, reservation.file)
	args := []string{path, "--die-with-parent",
		"--unshare-user", "--disable-userns", "--unshare-pid", "--unshare-ipc", "--proc", "/proc",
		"--dev", "/dev", "--remount-ro", "/dev", "--cap-drop", "ALL"}
	const inputs = "/.detent-validation-input"
	const temporary = "/tmp"
	const runtimeFiles = temporary + "/.detent-validation-runtime"
	args = append(args, "--bind", volume, temporary,
		"--perms", "0700", "--dir", runtimeFiles, "--symlink", runtimeFiles, "/run", "--symlink", "/run", "/var/run")
	systemMounts := []string{
		"/bin", "/sbin", "/lib", "/lib32", "/lib64",
		"/usr/bin", "/usr/sbin", "/usr/lib", "/usr/lib32", "/usr/lib64", "/usr/libexec", "/usr/include", "/usr/share",
		"/usr/local/bin", "/usr/local/sbin", "/usr/local/lib", "/usr/local/lib64", "/usr/local/include", "/usr/local/go", "/usr/local/share",
	}
	for _, dir := range systemMounts {
		args = append(args, "--ro-bind-try", dir, dir)
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, root := range []string{".local/share/detent/toolchains", ".local/share/detent-toolchains", "go/bin"} {
			dir := filepath.Join(home, root)
			args = append(args, "--ro-bind-try", dir, dir)
		}
	}
	for _, file := range []string{"/etc/hosts", "/etc/nsswitch.conf", "/etc/resolv.conf",
		"/etc/ld.so.cache", "/etc/localtime", "/etc/os-release",
		"/etc/ssl/certs/ca-certificates.crt", "/etc/ssl/cert.pem", "/etc/pki/tls/certs/ca-bundle.crt",
		"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem"} {
		args = append(args, "--ro-bind-try", file, file)
	}
	for _, mount := range readOnly {
		if slices.ContainsFunc(systemMounts, func(root string) bool { return containsPath(root, mount) }) {
			resolved, err := filepath.EvalSymlinks(mount)
			if err != nil {
				return nil, fmt.Errorf("resolve validation system input: %w", err)
			}
			if slices.ContainsFunc(systemMounts, func(root string) bool { return containsPath(root, resolved) }) {
				continue
			}
			mount = resolved
		}
		args = append(args, "--ro-bind", mount, mount)
	}
	if moduleProxy != "" {
		args = append(args, "--ro-bind", moduleProxy, moduleProxy)
		setDefaultEnv(cmd, "GOPROXY", "file://"+moduleProxy)
	}
	for _, account := range []struct{ path, content string }{
		{"/etc/passwd", fmt.Sprintf("detent:x:%d:%d::/:/bin/sh\n", os.Geteuid(), os.Getegid())},
		{"/etc/group", fmt.Sprintf("detent:x:%d:\n", os.Getegid())},
	} {
		file, err := sandboxAccountFile(filepath.Base(account.path), account.content)
		if err != nil {
			return nil, fmt.Errorf("prepare sandbox account data: %w", err)
		}
		args = append(args, "--ro-bind-data", strconv.Itoa(3+len(cmd.ExtraFiles)), account.path)
		cmd.ExtraFiles = append(cmd.ExtraFiles, file)
	}
	args = append(args, "--ro-bind", scratch, inputs+"/scratch")
	checkout, err := filepath.EvalSymlinks(cmd.Dir)
	if err != nil {
		return nil, err
	}
	checkoutInput := ""
	if len(writable) > 1 {
		checkoutInput = inputs + "/checkout"
		args = append(args, "--ro-bind", checkout, checkoutInput)
	}
	scratchDir := scratch
	if !containsPath(temporary, scratch) {
		scratchDir = temporary + "/.detent-validation-scratch"
	}
	args = append(args, "--perms", "0700", "--dir", scratchDir)
	for _, boundary := range boundaries {
		args = append(args, "--tmpfs", boundary.namespace)
		if boundary.scratch != "" && scratchDir != scratch {
			args = append(args, "--symlink", scratchDir, scratch)
		}
		args = append(args, "--remount-ro", boundary.namespace)
	}
	if scratchDir != scratch && !slices.ContainsFunc(boundaries, func(boundary buildCacheBoundary) bool { return boundary.scratch != "" }) {
		args = append(args, "--symlink", scratchDir, scratch)
	}
	target := checkout
	if checkoutInput != "" {
		target = filepath.Join(scratch, ".sandbox-checkout")
	}
	const bootstrap = `set -eu
scratch=$1
input=$2
checkout=$3
target=$4
volume=$5
shift 5
copy_inputs() {
    set --
    for entry in "$input"/.[!.]* "$input"/..?* "$input"/*; do
        [ -e "$entry" ] || [ -L "$entry" ] || continue
        [ "${entry##*/}" != "$volume" ] || continue
        set -- "$@" "$entry"
    done
    if [ "$#" -gt 0 ]; then
        /usr/bin/cp -a -- "$@" "$scratch/"
    fi
}
copy_inputs
if [ -n "$checkout" ]; then
	/usr/bin/mkdir -m 700 -- "$target"
	/usr/bin/cp -a -- "$checkout/." "$target/"
fi
cd -- "$target"
exec "$@"`
	args = append(args, "--remount-ro", "/", "--chdir", "/", "--", "/bin/sh", "-c", bootstrap,
		"detent-validation", scratch, inputs+"/scratch", checkoutInput, target, volumeName)
	procgroup.SetTempDir(cmd, scratch)
	wrapCacheSandbox(cmd, path, args)
	if protectsReviewSource(ctx) {
		if checkout != filepath.Join(scratch, "source") {
			return nil, errors.New("reviewed checkout is outside validation scratch")
		}
		git, err := exec.LookPath("git")
		if err != nil {
			return nil, fmt.Errorf("locate reviewed checkout verifier: %w", err)
		}
		executed := filepath.Join(volume, scratchDir[len(temporary):], "source")
		wrapReviewVerification(cmd, git, checkout, executed)
	}
	scratchbudget.MountCommand(cmd, path, volume, fd, reservation.bytes, true)
	closeGroup, err := scratchbudget.BindValidationMemory(cmd, reservation.bytes)
	if err != nil {
		return nil, err
	}
	closeMemory = closeGroup
	return closeSandbox, nil
}

func wrapReviewVerification(cmd *exec.Cmd, git, checkout, executed string) {
	const verify = `set -eu
git=$1
original=$2
executed=$3
shift 3
"$@" || exit "$?"
unchanged() {
    resolved=$(/usr/bin/realpath -e -- "$executed") &&
        [ "$resolved" = "$executed" ] && [ -d "$executed" ] || return 1
    [ ! -L "$executed/.git" ] && [ -d "$executed/.git" ] || return 1
    for name in HEAD index; do
        file=$executed/.git/$name
        [ ! -L "$file" ] && [ -f "$file" ] &&
        /usr/bin/cmp -s -- "$original/.git/$name" "$file" || return 1
    done
}
if unchanged; then
    changes=$(/usr/bin/env -i PATH=/usr/bin:/bin GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null \
        GIT_OPTIONAL_LOCKS=0 GIT_ALLOW_PROTOCOL= "$git" --git-dir="$original/.git" --work-tree="$executed" \
        -c core.fsmonitor=false -c core.hooksPath=/dev/null -c core.filemode=true \
        status --porcelain --untracked-files=no --ignore-submodules=all)
    [ -z "$changes" ] && exit 0
fi
echo 'Validation command modified the reviewed source.' >&2
exit 1`
	wrapCacheSandbox(cmd, "/bin/sh", []string{"/bin/sh", "-c", verify,
		"verify-reviewed-checkout", git, checkout, executed})
}

func sandboxAccountFile(name, content string) (*os.File, error) {
	fd, err := unix.MemfdCreate(name, unix.MFD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	if _, err := file.WriteString(content); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	if _, err := file.Seek(0, 0); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}
