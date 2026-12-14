package validationcmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

func TestBuildCacheSandboxUsesSyntheticAccounts(t *testing.T) {
	const probe = "DETENT_VALIDATION_TEST_ACCOUNTS"
	if os.Getenv(probe) == "1" {
		account, err := user.Current()
		if err != nil {
			t.Fatal(err)
		}
		group, err := user.LookupGroupId(strconv.Itoa(os.Getegid()))
		if err != nil {
			t.Fatal(err)
		}
		if account.Uid != strconv.Itoa(os.Geteuid()) || account.Gid != group.Gid || account.HomeDir != "/" ||
			account.Username != "detent" || group.Name != "detent" {
			t.Fatal("validation did not resolve the synthetic account and group")
		}
		for _, path := range []string{"/etc/passwd", "/etc/group"} {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Count(data, []byte{'\n'}) != 1 {
				t.Fatalf("%s includes accounts beyond the sandbox identity", path)
			}
		}
		var scratch unix.Statfs_t
		if err := unix.Statfs("/tmp", &scratch); err != nil {
			t.Fatal(err)
		}
		if scratch.Type != unix.TMPFS_MAGIC || scratch.Files == 0 || scratch.Files > 262144 {
			t.Fatalf("validation scratch filesystem type=%#x inode capacity=%d", scratch.Type, scratch.Files)
		}
		status, err := os.ReadFile("/proc/self/status")
		if err != nil || !bytes.Contains(status, []byte("CapEff:\t0000000000000000")) || !bytes.Contains(status, []byte("CapBnd:\t0000000000000000")) {
			t.Fatalf("validation retained scratch mount capabilities: %v", err)
		}
		membership, err := os.ReadFile("/proc/self/cgroup")
		if err != nil || !bytes.Contains(membership, []byte("/detent-validation-")) {
			t.Fatalf("validation process missed its memory cgroup: %q, %v", membership, err)
		}
		return
	}
	if testing.Short() {
		t.Skip("requires Bubblewrap and Linux namespaces")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestBuildCacheSandboxUsesSyntheticAccounts$")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), probe+"=1", "GOCOVERDIR="+t.TempDir())
	closeSandbox, err := IsolateBuildCache(t.Context(), cmd, "", "", "", "", t.TempDir(), executable)
	if err != nil {
		t.Fatal(err)
	}
	groupPath, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(cmd.SysProcAttr.CgroupFD))
	if err != nil {
		_ = closeSandbox()
		t.Fatal(err)
	}
	maximum, err := os.ReadFile(filepath.Join(groupPath, "memory.max"))
	bytesLimit, parseErr := strconv.ParseUint(strings.TrimSpace(string(maximum)), 10, 64)
	if err != nil || parseErr != nil || bytesLimit == 0 || bytesLimit > 4<<30 {
		_ = closeSandbox()
		t.Fatalf("validation maximum memory = %q, %v", maximum, errors.Join(err, parseErr))
	}
	taskLimit, err := os.ReadFile(filepath.Join(groupPath, "pids.max"))
	tasks, parseErr := strconv.ParseUint(strings.TrimSpace(string(taskLimit)), 10, 64)
	if err != nil || parseErr != nil || tasks < 8 || tasks > 1024 {
		_ = closeSandbox()
		t.Fatalf("validation maximum tasks = %q, %v", taskLimit, errors.Join(err, parseErr))
	}
	output, err := cmd.CombinedOutput()
	if err := errors.Join(err, closeSandbox()); err != nil {
		t.Fatalf("sandbox account isolation: %v\n%s", err, output)
	}
	if _, err := os.Stat(groupPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("validation memory cgroup not reclaimed: %v", err)
	}
}

func TestReviewVerificationChecksExecutedCopy(t *testing.T) {
	ctx := t.Context()
	source := t.TempDir()
	gitRun := func(args ...string) string {
		t.Helper()
		out, err := gitexec.ReadPublicationSource(ctx, source, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	gitRun("init", "--template=")
	if err := os.WriteFile(filepath.Join(source, "tracked"), []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun("add", "tracked")
	gitRun("-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-m", "source")
	staged, err := PreparePrivateSource(ctx, source, t.TempDir(), gitRun("rev-parse", "HEAD"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, script string
		wantError    bool
	}{
		{name: "generated output", script: "printf generated > generated"},
		{name: "tracked modification", script: "printf after > tracked", wantError: true},
		{name: "head modification", script: "printf changed > .git/HEAD", wantError: true},
		{name: "index modification", script: "printf changed > .git/index", wantError: true},
		{name: "configuration is ignored", script: "printf invalid > .git/config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executed := filepath.Join(t.TempDir(), "actual")
			if output, err := exec.CommandContext(t.Context(), "/usr/bin/cp", "-a", staged, executed).CombinedOutput(); err != nil {
				t.Fatalf("copy executed checkout: %v\n%s", err, output)
			}
			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `cd "$1" && `+tc.script, "validation", executed)
			cmd.Dir = staged
			wrapReviewVerification(cmd, git, staged, executed)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if tc.wantError {
				if !errors.As(err, &exit) || exit.ExitCode() != 1 || !bytes.Contains(output, []byte("modified the reviewed source")) {
					t.Fatalf("verification accepted changed source: %v\n%s", err, output)
				}
			} else if err != nil {
				t.Fatalf("verification rejected unchanged source: %v\n%s", err, output)
			}
		})
	}
}

func TestBuildCacheSandboxLimitsWritableMounts(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	checkout := t.TempDir()
	cacheParent := t.TempDir()
	cache := filepath.Join(cacheParent, "current")
	pinRoot := t.TempDir()
	scratch := filepath.Join(pinRoot, "own-validation")
	for _, path := range []string{cache, scratch} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "bwrap"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, build := range []string{cache, ""} {
		name := "managed cache"
		if build == "" {
			name = "no managed cache"
		}
		t.Run(name, func(t *testing.T) {
			cmd := &exec.Cmd{Path: "/bin/sh", Args: []string{"/bin/sh", "-c", "true"}, Dir: checkout}
			closeSandbox, err := IsolateBuildCache(t.Context(), cmd, build, cacheParent, pinRoot, "", scratch)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = closeSandbox() })
			if !slices.Contains(cmd.Args, "--unshare-ipc") {
				t.Fatal("sandbox inherits host IPC")
			}
			temporary := make(map[string]string)
			volume := filepath.Join(scratch, ".detent-tmpfs")
			outerEnd := slices.Index(cmd.Args, "--") + 1
			inner := outerEnd + slices.Index(cmd.Args[outerEnd:], filepath.Join(bin, "bwrap"))
			if inner <= outerEnd+2 || cmd.Args[inner-3] != volume {
				t.Fatalf("validation has no reserved scratch mount: %q", cmd.Args)
			}
			var dataBytes, inodes uint64
			for _, option := range strings.Split(cmd.Args[inner-2], ",") {
				if value, ok := strings.CutPrefix(option, "size="); ok {
					dataBytes, _ = strconv.ParseUint(value, 10, 64)
				}
				if value, ok := strings.CutPrefix(option, "nr_inodes="); ok {
					inodes, _ = strconv.ParseUint(value, 10, 64)
				}
			}
			if dataBytes == 0 || inodes == 0 || inodes > 262144 || dataBytes+inodes*4096 > 4<<30 {
				t.Fatalf("invalid temp filesystem budget: %d data bytes and %d inodes", dataBytes, inodes)
			}
			args := cmd.Args[inner:]
			var readOnlyRoot, readOnlyDev, boundedScratch bool
			for i, arg := range args[:slices.Index(args, "--")] {
				switch arg {
				case "--symlink":
					temporary[args[i+2]] = args[i+1]
				case "--remount-ro":
					readOnlyRoot = readOnlyRoot || args[i+1] == "/"
					readOnlyDev = readOnlyDev || args[i+1] == "/dev"
				case "--bind", "--bind-fd":
					if arg != "--bind" || args[i+1] != volume || args[i+2] != "/tmp" {
						t.Fatalf("validation mounts writable host storage: %q", args[i:i+3])
					}
					boundedScratch = true
				case "--ro-bind", "--ro-bind-try":
					if containsPath(args[i+1], "/usr/local/etc/example-service.conf") {
						t.Fatalf("validation exposes the host configuration directory through %q", args[i+1])
					}
					switch args[i+1] {
					case "/", "/run", "/var/run", "/home", "/etc/ssl", "/etc/pki":
						t.Fatalf("sandbox exposes host filesystem at %s", args[i+1])
					}
				}
			}
			if !readOnlyRoot || !readOnlyDev || !boundedScratch {
				t.Fatalf("sandbox storage limits: read-only root = %t, read-only devices = %t, bounded scratch = %t", readOnlyRoot, readOnlyDev, boundedScratch)
			}
			if temporary["/run"] != "/tmp/.detent-validation-runtime" || temporary["/var/run"] != "/run" {
				t.Fatalf("sandbox temporary aliases do not share the scratch mount: %v", temporary)
			}
		})
	}
	cmd := &exec.Cmd{Path: "/bin/sh", Args: []string{"/bin/sh", "-c", "true"}, Dir: checkout}
	cmd.Dir = cacheParent
	if _, err := IsolateBuildCache(t.Context(), cmd, cache, cacheParent, pinRoot, "", scratch); err == nil {
		t.Fatal("allowed a writable ancestor of the protected cache")
	}
	alias := filepath.Join(pinRoot, "alias")
	if err := os.Symlink(checkout, alias); err != nil {
		t.Fatal(err)
	}
	cmd.Dir = checkout
	if _, err := IsolateBuildCache(t.Context(), cmd, cache, cacheParent, pinRoot, "", alias); err == nil || !strings.Contains(err.Error(), "validation scratch") {
		t.Fatalf("accepted replacement scratch path: %v", err)
	}
}

func TestBuildCacheSandboxDetachesControllingTerminal(t *testing.T) {
	const stage = "DETENT_VALIDATION_TEST_TERMINAL_STAGE"
	switch os.Getenv(stage) {
	case "validation":
		tty, err := os.Open("/dev/tty")
		if err == nil {
			_ = tty.Close()
			t.Fatal("validation retained the runner's controlling terminal")
		}
		if !errors.Is(err, unix.ENXIO) {
			t.Fatalf("open controlling terminal: %v", err)
		}
		return
	case "runner":
		tty, err := os.Open("/dev/tty")
		if err != nil {
			t.Fatalf("runner fixture has no controlling terminal: %v", err)
		}
		if err := tty.Close(); err != nil {
			t.Fatal(err)
		}
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestBuildCacheSandboxDetachesControllingTerminal$")
		cmd.Dir = t.TempDir()
		cmd.Env = append(os.Environ(), stage+"=validation", "GOCOVERDIR="+t.TempDir())
		closeSandbox, err := IsolateBuildCache(t.Context(), cmd, "", "", "", "", t.TempDir(), executable)
		if err != nil {
			t.Fatal(err)
		}
		output, err := cmd.CombinedOutput()
		if err := errors.Join(err, closeSandbox()); err != nil {
			t.Fatalf("sandbox terminal isolation: %v\n%s", err, output)
		}
		return
	}
	if testing.Short() {
		t.Skip("requires Bubblewrap and Linux namespaces")
	}
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close() })
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	terminal, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = terminal.Close() })
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBuildCacheSandboxDetachesControllingTerminal$")
	cmd.Env = append(os.Environ(), stage+"=runner", "GOCOVERDIR="+t.TempDir())
	cmd.Stdin = terminal
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("runner terminal fixture: %v\n%s", err, output)
	}
}
