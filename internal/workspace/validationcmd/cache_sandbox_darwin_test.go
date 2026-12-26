package validationcmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"

	"github.com/digitaldrywood/detent/internal/gobudget"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/procgroup"
)

func TestBuildCacheSandboxRunsGoBudgetWrapper(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "fixture-wrapper")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\nprintf 'compiler fixture'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	budget := gobudget.New(4, filepath.Join(t.TempDir(), "budget"), executable)
	ctx := gobudget.WithContext(t.Context(), budget)
	scratch := t.TempDir()
	const check = `set -eu
test "$("$1")" = 'compiler fixture'
test -r "$DETENT_GO_BUDGET_DIR/slot-000"
if (printf changed > "$DETENT_GO_BUDGET_DIR/slot-000") 2>/dev/null; then exit 1; fi`
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", check, "budget-check", budget.WrapperPath())
	cmd.Dir = scratch
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	variables, err := GoBudget(ctx, cmd.Env)
	if err != nil {
		t.Fatal(err)
	}
	procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: variables})
	closeSandbox, err := IsolateBuildCache(ctx, cmd, "", "", "", "", scratch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := closeSandbox(); err != nil {
			t.Error(err)
		}
	})
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Go budget wrapper or read-only lock directory unavailable: %v\n%s", err, output)
	}
}

func TestBuildCacheSandboxListsGoPackagesWithBudget(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "compiler-wrapper")
	const wrapper = `#!/bin/sh
set -eu
test -r "$DETENT_GO_BUDGET_DIR/slot-000"
if (printf changed > "$DETENT_GO_BUDGET_DIR/slot-000") 2>/dev/null; then exit 1; fi
exec "$@"
`
	if err := os.WriteFile(executable, []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	budget := gobudget.New(4, filepath.Join(t.TempDir(), "budget"), executable)
	ctx := gobudget.WithContext(t.Context(), budget)
	scratch := t.TempDir()
	checkout := filepath.Join(scratch, "checkout")
	if err := os.Mkdir(checkout, 0o700); err != nil {
		t.Fatal(err)
	}
	telemetry := filepath.Join(scratch, "telemetry")
	if err := os.Mkdir(telemetry, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(telemetry, "mode"), []byte("off\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"go.mod":  "module example.test/validation\n",
		"main.go": "package validation\n",
	} {
		if err := os.WriteFile(filepath.Join(checkout, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(ctx, "go", "list", "-export", "-json", "./...")
	cmd.Dir = checkout
	cmd.Env = append(RestrictedEnvironment(os.Environ(), scratch),
		"GOFLAGS=", "GOTOOLCHAIN=local", "GOWORK=off", "CGO_ENABLED=0", "TEST_TELEMETRY_DIR="+telemetry)
	variables, err := GoBudget(ctx, cmd.Environ())
	if err != nil {
		t.Fatal(err)
	}
	procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: variables})
	procgroup.SetTempDir(cmd, scratch)
	PrepareBuildCacheEnvironment(cmd, scratch, false)
	closeSandbox, err := IsolateBuildCache(ctx, cmd, "", "", "", "", scratch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := closeSandbox(); err != nil {
			t.Error(err)
		}
	})
	if output, err := cmd.CombinedOutput(); err != nil || !bytes.Contains(output, []byte(`"ImportPath": "example.test/validation"`)) {
		t.Fatalf("list packages with managed Go budget: %v\n%s", err, output)
	}

	t.Run("downloaded GOROOT inside denied module cache stays read-only", func(t *testing.T) {
		modCache := t.TempDir()
		goroot := filepath.Join(modCache, "golang.org", "toolchain@v0.0.1-go1.27.3.darwin-arm64")
		if err := os.MkdirAll(filepath.Join(goroot, "bin"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(goroot, "VERSION"), []byte("go1.27.3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(goroot, "bin", "go"), []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		secret := filepath.Join(modCache, "secret.txt")
		if err := os.WriteFile(secret, []byte("denied\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		subScratch := t.TempDir()
		const script = `set -eu
cat "$GOROOT/VERSION"
if touch "$GOROOT/write-attempt" 2>/dev/null; then
  echo "unexpected write to GOROOT" >&2
  exit 2
fi
if cat "$SECRET_PATH" 2>/dev/null; then
  echo "unexpected read of sibling module cache file" >&2
  exit 3
fi
`
		subCmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
		subCmd.Dir = checkout
		subCmd.Env = append(RestrictedEnvironment(os.Environ(), subScratch), "GOROOT="+goroot, "SECRET_PATH="+secret)
		closeSub, err := IsolateBuildCache(t.Context(), subCmd, "", "", "", modCache, subScratch)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := closeSub(); err != nil {
				t.Error(err)
			}
		})
		out, err := subCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("GOROOT boundary check failed: %v\n%s", err, out)
		}
		if strings.TrimSpace(string(out)) != "go1.27.3" {
			t.Fatalf("GOROOT VERSION output = %q, want %q", strings.TrimSpace(string(out)), "go1.27.3")
		}
	})
}

func TestBuildCacheSandboxRestrictsSignalTargets(t *testing.T) {
	peer := exec.CommandContext(context.WithoutCancel(t.Context()), "/bin/cat")
	input, err := peer.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := input.Close(); err != nil {
			t.Error(err)
		}
		if err := peer.Wait(); err != nil {
			t.Error(err)
		}
	})

	for _, test := range []struct {
		name, script string
	}{
		{name: "outside", script: `if kill -0 "$1" 2>/dev/null; then exit 1; fi`},
		{name: "child", script: `cat <&3 3<&- >/dev/null 2>&1 & child=$!; kill -0 "$child"; status=$?; kill "$child" || exit 2; wait "$child" || :; exit "$status"`},
		{name: "process headroom", script: `test "$(ulimit -Hu)" -eq "$2"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			hold, release, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer hold.Close()
			defer release.Close()
			contextScript := `exec 3<&0; ` + test.script
			limit, err := validationProcessLimit()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", contextScript, "signal-check", strconv.Itoa(peer.Process.Pid), strconv.FormatUint(limit, 10))
			cmd.Dir = t.TempDir()
			cmd.Stdin = hold
			closeSandbox, err := IsolateBuildCache(t.Context(), cmd, "", "", "", "", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = closeSandbox() })
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("signal permission check failed: %v\n%s", err, output)
			}
		})
	}
}

func TestBuildCacheSandboxPreservesReviewGitMetadata(t *testing.T) {
	scratch := t.TempDir()
	checkout := filepath.Join(scratch, "source")
	if err := os.MkdirAll(filepath.Join(checkout, ".git", "info"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".git/config", ".git/info/attributes"} {
		if err := os.WriteFile(filepath.Join(checkout, name), []byte("original"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const check = `set -eu
printf generated > generated.txt
for file in .git/config .git/info/attributes; do
    if (printf changed > "$file"); then exit 1; fi
done
if /bin/mv .git metadata; then exit 1; fi
if /bin/mv ../source ../moved; then exit 1; fi`
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", check)
	cmd.Dir = checkout
	closeSandbox, err := IsolateBuildCache(WithReviewSource(t.Context()), cmd, "", "", "", "", scratch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeSandbox() })
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("review checkout boundary: %v\n%s", err, output)
	}
}

func TestBuildCacheSandboxProtectsHostIPCAndProcessData(t *testing.T) {
	const probe = "DETENT_VALIDATION_DARWIN_TEST_PROBE"
	const sentinel = "example-validation-peer-fixture"
	if mode := os.Getenv(probe); mode != "" {
		switch mode {
		case "host file":
			path := os.Getenv(probe + "_NAME")
			if _, err := os.ReadFile(path); !errors.Is(err, os.ErrPermission) {
				t.Errorf("read host-only file: want permission denial, got %v", err)
			}
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrPermission) {
				t.Errorf("stat host-only file: want permission denial, got %v", err)
			}
		case "ipc":
			msgget, err := purego.Dlsym(purego.RTLD_DEFAULT, "msgget")
			if err != nil {
				t.Fatal(err)
			}
			id, _, _ := purego.SyscallN(msgget, 0, 0o600)
			if int32(id) >= 0 {
				if _, err := fmt.Fprintln(os.Stdout, int32(id)); err != nil {
					t.Fatal(err)
				}
				os.Exit(3)
			}
		case "semaphore":
			name := os.Getenv(probe + "_NAME")
			if semaphore := openFixtureSemaphore(t, name+"-new"); semaphore != ^uintptr(0) {
				closeFixtureSemaphore(t, semaphore)
				t.Fatal("validation created a host named semaphore")
			}
			if unlinkFixtureSemaphore(name) == 0 {
				t.Fatal("validation unlinked a host named semaphore")
			}
		case "shared memory":
			open, unlink := fixtureSharedMemory()
			name := os.Getenv(probe + "_NAME")
			if fd := open(name+"-new", unix.O_CREAT|unix.O_EXCL|unix.O_RDWR, 0o600); fd >= 0 {
				_ = unix.Close(int(fd))
				_ = unlink(name + "-new")
				t.Fatal("validation created a host shared memory object")
			}
			if fd := open(name, unix.O_RDONLY, 0); fd >= 0 {
				_ = unix.Close(int(fd))
				t.Fatal("validation opened a host shared memory object")
			}
			if unlink(name) == 0 {
				t.Fatal("validation unlinked a host shared memory object")
			}
		case "service access":
			checkSandboxServiceAccess(t)
		default:
			pid, err := strconv.Atoi(mode)
			if err != nil {
				t.Fatal(err)
			}
			data, err := unix.SysctlRaw("kern.procargs2", pid)
			if err == nil || bytes.Contains(data, []byte(sentinel)) {
				t.Fatal("validation read process arguments or environment outside its sandbox")
			}
			if info, err := unix.SysctlKinfoProc("kern.proc.pid", os.Getpid()); err != nil || int(info.Proc.P_pid) != os.Getpid() {
				t.Fatalf("validation cannot inspect its own process identity: %v", err)
			}
		}
		return
	}
	peer := exec.CommandContext(context.WithoutCancel(t.Context()), "/bin/cat")
	peer.Env = append(os.Environ(), "DETENT_SENTINEL="+sentinel)
	input, err := peer.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(input.Close(), peer.Wait()); err != nil {
			t.Error(err)
		}
	})

	for _, test := range []struct{ name, mode string }{
		{name: "host file metadata", mode: "host file"},
		{name: "IPC queue", mode: "ipc"},
		{name: "named semaphore", mode: "semaphore"},
		{name: "named shared memory", mode: "shared memory"},
		{name: "host services", mode: "service access"},
		{name: "peer environment", mode: strconv.Itoa(peer.Process.Pid)},
	} {
		t.Run(test.name, func(t *testing.T) {
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestBuildCacheSandboxProtectsHostIPCAndProcessData$")
			cmd.Dir = t.TempDir()
			scratch := t.TempDir()
			cmd.Env = append(os.Environ(), probe+"="+test.mode, "TMPDIR="+scratch, "GOCOVERDIR="+scratch)
			if test.mode == "host file" {
				path := filepath.Join(t.TempDir(), "host-only")
				if err := os.WriteFile(path, []byte("host fixture"), 0o600); err != nil {
					t.Fatal(err)
				}
				cmd.Env = append(cmd.Env, probe+"_NAME="+path)
			}
			if test.mode == "semaphore" {
				name := "/d-" + rand.Text()[:20]
				sem := openFixtureSemaphore(t, name)
				if sem == ^uintptr(0) {
					t.Fatal("could not open the disposable semaphore control")
				}
				t.Cleanup(func() {
					_ = unlinkFixtureSemaphore(name)
					_ = unlinkFixtureSemaphore(name + "-new")
				})
				closeFixtureSemaphore(t, sem)
				cmd.Env = append(cmd.Env, probe+"_NAME="+name)
			}
			if test.mode == "shared memory" {
				name := "/d-" + rand.Text()[:20]
				open, unlink := fixtureSharedMemory()
				fd := open(name, unix.O_CREAT|unix.O_EXCL|unix.O_RDWR, 0o600)
				if fd < 0 {
					t.Fatal("could not open the disposable shared memory control")
				}
				t.Cleanup(func() {
					_ = unlink(name)
					_ = unlink(name + "-new")
				})
				if err := unix.Close(int(fd)); err != nil {
					t.Fatal(err)
				}
				cmd.Env = append(cmd.Env, probe+"_NAME="+name)
			}
			closeSandbox, err := IsolateBuildCache(t.Context(), cmd, "", "", "", "", scratch, executable)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = closeSandbox() })
			if output, err := cmd.CombinedOutput(); err != nil {
				var exit *exec.ExitError
				if test.mode == "ipc" && errors.As(err, &exit) && exit.ExitCode() == 3 {
					id, parseErr := strconv.ParseUint(strings.TrimSpace(string(output)), 10, 31)
					if parseErr != nil {
						t.Fatalf("invalid disposable queue ID: %v", parseErr)
					}
					if output, err := exec.CommandContext(t.Context(), "/usr/bin/ipcrm", "-q", strconv.FormatUint(id, 10)).CombinedOutput(); err != nil {
						t.Fatalf("remove disposable queue: %v\n%s", err, output)
					}
					t.Fatal("validation allocated a host IPC queue")
				}
				t.Fatalf("validation boundary check failed: %v\n%s", err, output)
			}
		})
	}
}

func checkSandboxServiceAccess(t *testing.T) {
	t.Helper()
	check, err := purego.Dlsym(purego.RTLD_DEFAULT, "sandbox_check")
	if err != nil {
		t.Fatal(err)
	}
	const globalName = 2
	const pathName = 1
	for _, service := range []struct {
		operation, name string
		filter          uintptr
		want            int32
	}{
		{"mach-lookup", "com.apple.pasteboard.1", globalName, 1},
		{"mach-lookup", "com.apple.coreservices.launchservicesd", globalName, 1},
		{"mach-lookup", "example.validation.fixture", globalName, 1},
		{"mach-lookup", "com.apple.system.opendirectoryd.libinfo", globalName, 0},
		{"mach-lookup", "com.apple.trustd", globalName, 0},
		{"mach-lookup", "com.apple.trustd.agent", globalName, 0},
		{"mach-lookup", "com.apple.TrustEvaluationAgent", globalName, 0},
		{"mach-register", "example.validation.fixture", globalName, 1},
		{"network-outbound", "/private/var/run/mDNSResponder", pathName, 1},
	} {
		op, err := unix.BytePtrFromString(service.operation)
		if err != nil {
			t.Fatal(err)
		}
		name, err := unix.BytePtrFromString(service.name)
		if err != nil {
			t.Fatal(err)
		}
		args := []uintptr{uintptr(os.Getpid()), uintptr(unsafe.Pointer(op)), service.filter}
		if runtime.GOARCH == "arm64" {
			args = append(args, 0, 0, 0, 0, 0)
		}
		result, _, _ := purego.SyscallN(check, append(args, uintptr(unsafe.Pointer(name)))...)
		runtime.KeepAlive(op)
		runtime.KeepAlive(name)
		if int32(result) != service.want {
			t.Errorf("sandbox %s for %s: policy result %d, want %d", service.operation, service.name, int32(result), service.want)
		}
	}
}

func TestBuildCacheSandboxPreservesRemovableFiles(t *testing.T) {
	const probe = "DETENT_VALIDATION_DARWIN_METADATA_PROBE"
	if value := os.Getenv(probe); value != "" {
		alias := filepath.Join("..", "scratch", "alias")
		if err := os.Link("output", filepath.Join("..", "scratch", "new-link")); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("link checkout output into scratch: want permission denial, got %v", err)
		}
		if value == "acl" {
			cmd := exec.CommandContext(t.Context(), "/bin/chmod", "+a", "everyone deny delete", alias)
			cmd.Env = append(os.Environ(), "LC_ALL=C")
			output, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(strings.ToLower(string(output)), unix.EPERM.Error()) {
				t.Fatalf("change ACL: want permission denial, got %v\n%s", err, output)
			}
		} else {
			flag, err := strconv.Atoi(value)
			if err != nil {
				t.Fatal(err)
			}
			file, err := os.Open(alias)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = file.Close() }()
			if err := unix.Chflags(alias, flag); !errors.Is(err, os.ErrPermission) {
				t.Fatalf("change flags by path: want permission denial, got %v", err)
			}
			if err := unix.Fchflags(int(file.Fd()), flag); !errors.Is(err, os.ErrPermission) {
				t.Fatalf("change flags by descriptor: want permission denial, got %v", err)
			}
		}
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, test := range []struct {
		name, value string
	}{
		{name: "immutable", value: strconv.Itoa(unix.UF_IMMUTABLE)},
		{name: "append-only", value: strconv.Itoa(unix.UF_APPEND)},
		{name: "deny-delete ACL", value: "acl"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			checkout, scratch := filepath.Join(root, "checkout"), filepath.Join(root, "scratch")
			coverage := filepath.Join(scratch, "coverage")
			for _, dir := range []string{checkout, scratch, coverage} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			const body = "export fixture"
			output := filepath.Join(checkout, "output")
			if err := os.WriteFile(output, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(output, filepath.Join(scratch, "alias")); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if test.value == "acl" {
					ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
					defer cancel()
					if diagnostic, err := exec.CommandContext(ctx, "/bin/chmod", "-N", output).CombinedOutput(); err != nil {
						t.Errorf("clear fixture ACL: %v\n%s", err, diagnostic)
					}
				} else if err := unix.Chflags(output, 0); err != nil {
					t.Error(err)
				}
			})
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestBuildCacheSandboxPreservesRemovableFiles$")
			cmd.Dir = checkout
			cmd.Env = append(os.Environ(), probe+"="+test.value, "TMPDIR="+scratch, "GOCOVERDIR="+coverage)
			closeSandbox, err := IsolateBuildCache(t.Context(), cmd, "", "", "", "", scratch, executable)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = closeSandbox() })
			if diagnostic, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("sandbox did not preserve removable hard links: %v\n%s", err, diagnostic)
			}
			if _, err := os.Lstat(filepath.Join(scratch, "alias")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("scratch alias remains: %v", err)
			}
			if data, err := os.ReadFile(output); err != nil || string(data) != body {
				t.Fatalf("checkout output changed: %q, %v", data, err)
			}
		})
	}
}

func TestBuildCacheSandboxRestrictsHostSockets(t *testing.T) {
	const probe = "DETENT_VALIDATION_DARWIN_SOCKET_PROBE"
	const allowLocalEnv = "DETENT_VALIDATION_DARWIN_SOCKET_ALLOW_LOCAL"
	if addresses := os.Getenv(probe); addresses != "" {
		allowLocal := os.Getenv(allowLocalEnv) == "1"
		dialer := net.Dialer{}
		if allowLocal {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "sandbox-ok")
			}))
			defer srv.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("GET ephemeral localhost test server: %v", err)
			}
			body, readErr := io.ReadAll(resp.Body)
			closeErr := resp.Body.Close()
			if err := errors.Join(readErr, closeErr); err != nil {
				t.Fatalf("read ephemeral localhost test server response: %v", err)
			}
			if resp.StatusCode != http.StatusOK || string(body) != "sandbox-ok" {
				t.Fatalf("ephemeral localhost response = %d %q, want 200 %q", resp.StatusCode, body, "sandbox-ok")
			}

			tcp6, err := net.Listen("tcp6", "[::1]:0")
			if err != nil {
				t.Fatalf("listen on tcp6 loopback with AllowLocalBinding=true: %v", err)
			}
			defer func() { _ = tcp6.Close() }()
			conn6, err := dialer.DialContext(t.Context(), "tcp6", tcp6.Addr().String())
			if err != nil {
				t.Fatalf("dial tcp6 loopback with AllowLocalBinding=true: %v", err)
			}
			accepted6, err := tcp6.Accept()
			if err != nil {
				_ = conn6.Close()
				t.Fatalf("accept tcp6 loopback with AllowLocalBinding=true: %v", err)
			}
			_ = errors.Join(conn6.Close(), accepted6.Close())
		} else {
			for _, endpoint := range []struct{ network, address string }{
				{"tcp4", "127.0.0.1:0"},
				{"tcp6", "[::1]:0"},
			} {
				listener, err := net.Listen(endpoint.network, endpoint.address)
				if err == nil {
					_ = listener.Close()
					t.Errorf("%s listener unexpectedly bound a host port", endpoint.network)
				} else if !errors.Is(err, os.ErrPermission) {
					t.Errorf("%s listen: expected permission denial, got %v", endpoint.network, err)
				}
			}
			peers := strings.Split(addresses, ",")
			for _, address := range peers {
				conn, err := dialer.DialContext(t.Context(), "tcp", address)
				if err == nil {
					_ = conn.Close()
					t.Errorf("connected to sibling TCP listener at %s", address)
				} else if !errors.Is(err, os.ErrPermission) {
					t.Errorf("connect to %s: expected permission denial, got %v", address, err)
				}
			}
			ipv4, err := net.ResolveTCPAddr("tcp4", peers[0])
			if err != nil {
				t.Fatal(err)
			}
			fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_STREAM, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = unix.Close(fd) }()
			mapped := unix.SockaddrInet6{Port: ipv4.Port, Addr: [16]byte(ipv4.IP.To16())}
			if err := unix.Connect(fd, &mapped); !errors.Is(err, os.ErrPermission) {
				t.Errorf("connect to IPv4-mapped loopback: expected permission denial, got %v", err)
			}
		}
		for _, external := range []struct{ network, address string }{
			{"tcp4", "192.0.2.1:80"},
			{"tcp6", "[2001:db8::1]:80"},
		} {
			conn, err := dialer.DialContext(t.Context(), external.network, external.address)
			if err == nil {
				_ = conn.Close()
				t.Errorf("connected to external %s endpoint %s", external.network, external.address)
			} else if !errors.Is(err, os.ErrPermission) {
				t.Errorf("connect to external %s endpoint %s: expected permission denial, got %v", external.network, external.address, err)
			}
		}
		local, err := net.Listen("unix", "sandbox.sock")
		if err != nil {
			t.Fatalf("listen on scratch socket: %v", err)
		}
		defer func() { _ = local.Close() }()
		self, err := dialer.DialContext(t.Context(), "unix", "sandbox.sock")
		if err != nil {
			t.Fatalf("dial sandbox-created scratch socket: %v", err)
		}
		defer func() { _ = self.Close() }()
		accepted, err := local.Accept()
		if err != nil {
			t.Fatalf("accept on scratch socket: %v", err)
		}
		_ = accepted.Close()
		conn, err := dialer.DialContext(t.Context(), "unix", "local.sock")
		if err != nil {
			t.Fatalf("connect to scratch socket: %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"../peer.sock", "peer-symlink.sock"} {
			conn, err := dialer.DialContext(t.Context(), "unix", path)
			if err == nil {
				_ = conn.Close()
				t.Errorf("connected to a socket outside scratch via %s", path)
			} else if !errors.Is(err, os.ErrPermission) {
				t.Errorf("connect via %s: expected permission denial, got %v", path, err)
			}
		}
		if err := os.Link("../peer.sock", "peer-hardlink.sock"); err == nil {
			t.Fatal("linked an outside socket into scratch")
		} else if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("link outside socket: expected permission denial, got %v", err)
		}
		return
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name       string
		policy     *isolation.Policy
		allowLocal bool
	}{
		{name: "default without policy"},
		{name: "sandbox allow local binding disabled", policy: &isolation.Policy{Tier: isolation.Sandbox, AllowLocalBinding: false}},
		{name: "sandbox allow local binding enabled", policy: &isolation.Policy{Tier: isolation.Sandbox, AllowLocalBinding: true}, allowLocal: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			if err := os.Mkdir("scratch", 0o700); err != nil {
				t.Fatal(err)
			}
			scratch := filepath.Join(root, "scratch")
			for _, name := range []string{"peer.sock", "scratch/local.sock"} {
				listener, err := net.Listen("unix", name)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = listener.Close() })
			}
			tcp4, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tcp4.Close() })
			tcp6, err := net.Listen("tcp6", "[::1]:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tcp6.Close() })
			if err := os.Symlink("../peer.sock", "scratch/peer-symlink.sock"); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			if test.policy != nil {
				ctx = isolation.WithPolicy(ctx, *test.policy)
			}
			cmd := exec.CommandContext(ctx, executable, "-test.run=^TestBuildCacheSandboxRestrictsHostSockets$")
			cmd.Dir = scratch
			addresses := strings.Join([]string{tcp4.Addr().String(), tcp6.Addr().String()}, ",")
			allowLocalValue := "0"
			if test.allowLocal {
				allowLocalValue = "1"
			}
			cmd.Env = append(os.Environ(), probe+"="+addresses, allowLocalEnv+"="+allowLocalValue, "TMPDIR="+scratch, "GOCOVERDIR="+scratch)
			closeSandbox, err := IsolateBuildCache(ctx, cmd, "", "", "", "", scratch, executable)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = closeSandbox() })
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("host socket boundary check failed: %v\n%s", err, output)
			}
		})
	}
}

func fixtureSharedMemory() (open func(string, int32, int32) int32, unlink func(string) int32) {
	if runtime.GOARCH == "arm64" {
		var variadic func(string, int32, int64, int64, int64, int64, int64, int64, int64) int32
		purego.RegisterLibFunc(&variadic, purego.RTLD_DEFAULT, "shm_open")
		open = func(name string, flags, mode int32) int32 {
			return variadic(name, flags, 0, 0, 0, 0, 0, 0, int64(mode))
		}
	} else {
		purego.RegisterLibFunc(&open, purego.RTLD_DEFAULT, "shm_open")
	}
	purego.RegisterLibFunc(&unlink, purego.RTLD_DEFAULT, "shm_unlink")
	return open, unlink
}

func openFixtureSemaphore(t *testing.T, name string) uintptr {
	t.Helper()
	openSemaphore, err := purego.Dlsym(purego.RTLD_DEFAULT, "sem_open")
	if err != nil {
		t.Fatal(err)
	}
	path, err := unix.BytePtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	varargs := []uintptr{0o600, 1}
	if runtime.GOARCH == "arm64" {
		varargs = append(make([]uintptr, 6), varargs...)
	}
	args := append([]uintptr{uintptr(unsafe.Pointer(path)), unix.O_CREAT | unix.O_EXCL}, varargs...)
	sem, _, _ := purego.SyscallN(openSemaphore, args...)
	runtime.KeepAlive(path)
	return sem
}

func closeFixtureSemaphore(t *testing.T, semaphore uintptr) {
	t.Helper()
	var closeSemaphore func(uintptr) int32
	purego.RegisterLibFunc(&closeSemaphore, purego.RTLD_DEFAULT, "sem_close")
	if closeSemaphore(semaphore) != 0 {
		t.Fatal("could not close the disposable semaphore")
	}
}

func unlinkFixtureSemaphore(name string) int32 {
	var unlink func(string) int32
	purego.RegisterLibFunc(&unlink, purego.RTLD_DEFAULT, "sem_unlink")
	return unlink(name)
}

func TestBuildCacheSandboxAllowsActiveXcodeSelect(t *testing.T) {
	if _, err := exec.LookPath("/usr/bin/xcode-select"); err != nil {
		t.Skip("xcode-select unavailable")
	}
	if _, err := exec.CommandContext(t.Context(), "/usr/bin/xcode-select", "-p").Output(); err != nil {
		t.Skipf("host xcode-select -p unavailable: %v", err)
	}

	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `/usr/bin/xcode-select -p && /usr/bin/git --version >/dev/null && /usr/bin/clang --version >/dev/null`)
	cmd.Dir = t.TempDir()
	closeSandbox, err := IsolateBuildCache(t.Context(), cmd, "", "", "", "", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeSandbox() })
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("sandboxed developer tools failed: %v\nstdout:\n%s\nstderr:\n%s", err, out, stderr.String())
	}
	gotDir := strings.TrimSpace(string(out))
	if gotDir == "" {
		t.Fatal("sandboxed xcode-select -p returned empty path")
	}
	if info, err := os.Stat(gotDir); err != nil || !info.IsDir() {
		t.Fatalf("sandboxed xcode-select -p = %q is not an accessible directory: %v", gotDir, err)
	}
}

func TestBuildCacheSandboxAllowsNodeOSAndCrypto(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node unavailable: %v", err)
	}

	cmd := exec.CommandContext(t.Context(), nodePath, "-e", `const os = require("node:os"); const crypto = require("node:crypto"); console.log(os.type(), os.release(), crypto.createHash("sha256").update("ok").digest("hex"));`)
	cmd.Dir = t.TempDir()
	closeSandbox, err := IsolateBuildCache(t.Context(), cmd, "", "", "", "", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeSandbox() })
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sandboxed node failed: %v\n%s", err, out)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(out)), "Darwin ") {
		t.Fatalf("unexpected sandboxed node output: %q", out)
	}

	const loopbackScript = `
const http = require("node:http");
const net = require("node:net");
const srv = http.createServer((req, res) => res.end("node-sandbox-ok"));
srv.listen(0, "127.0.0.1", () => {
  http.get("http://127.0.0.1:" + srv.address().port, (res) => {
    let body = "";
    res.on("data", (d) => body += d);
    res.on("end", () => {
      srv.close();
      if (res.statusCode !== 200 || body !== "node-sandbox-ok") {
        console.error("unexpected response", res.statusCode, body);
        process.exit(2);
      }
      const ext = net.connect({host: "192.0.2.1", port: 80});
      ext.on("connect", () => { ext.destroy(); console.error("external connected"); process.exit(3); });
      ext.on("error", (err) => {
        if (err.code !== "EPERM") { console.error("unexpected external error", err.code); process.exit(4); }
        console.log("node-localhost-ok");
      });
    });
  }).on("error", (err) => { console.error(err); process.exit(1); });
});
`

	t.Run("local HTTP server with AllowLocalBinding", func(t *testing.T) {
		ctx := isolation.WithPolicy(t.Context(), isolation.Policy{Tier: isolation.Sandbox, AllowLocalBinding: true})
		cmd := exec.CommandContext(ctx, nodePath, "-e", loopbackScript)
		cmd.Dir = t.TempDir()
		closeSandbox, err := IsolateBuildCache(ctx, cmd, "", "", "", "", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = closeSandbox() })
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("sandboxed node HTTP server failed: %v\n%s", err, out)
		}
		if strings.TrimSpace(string(out)) != "node-localhost-ok" {
			t.Fatalf("unexpected sandboxed node HTTP output: %q", out)
		}
	})

	t.Run("npm test with AllowLocalBinding", func(t *testing.T) {
		npmPath, err := exec.LookPath("npm")
		if err != nil {
			t.Fatalf("npm unavailable: %v", err)
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "server.js"), []byte(loopbackScript), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"sandbox-loopback-test","version":"1.0.0","scripts":{"test":"node server.js"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		scratch := t.TempDir()
		blockedBin := t.TempDir()
		ctx := isolation.WithPolicy(t.Context(), isolation.Policy{Tier: isolation.Sandbox, AllowLocalBinding: true})
		cmd := exec.CommandContext(ctx, npmPath, "test")
		cmd.Dir = dir
		cmd.Env = append(RestrictedEnvironment(os.Environ(), scratch), "PATH="+blockedBin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+scratch)
		PrepareBuildCacheEnvironment(cmd, scratch, false)
		closeSandbox, err := IsolateBuildCache(ctx, cmd, "", "", "", "", scratch)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = closeSandbox() })
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("sandboxed npm test failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "node-localhost-ok") {
			t.Fatalf("unexpected sandboxed npm test output: %q", out)
		}
	})
}

func TestValidationcmdCompilesForLinux(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Linux cross-compile check in -short mode")
	}
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("go unavailable: %v", err)
	}
	outBin := filepath.Join(t.TempDir(), "validationcmd.linux.test")
	cmd := exec.CommandContext(t.Context(), goPath, "test", "-c", "-o", outBin, "./...")
	cmd.Env = append(os.Environ(), "GOOS=linux")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("GOOS=linux go test -c ./internal/workspace/validationcmd/... failed: %v\n%s", err, out)
	}
	info, err := os.Stat(outBin)
	if err != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty compiled Linux test binary at %s: err=%v", outBin, err)
	}
}
