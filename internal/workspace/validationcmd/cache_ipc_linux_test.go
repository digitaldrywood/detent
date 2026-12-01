package validationcmd

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestBuildCacheSandboxOwnsIPCQueue(t *testing.T) {
	const keyEnv = "DETENT_VALIDATION_TEST_IPC_KEY"
	if value := os.Getenv(keyEnv); value != "" {
		key, err := strconv.ParseUint(value, 10, 31)
		if err != nil {
			t.Fatal(err)
		}
		const createExclusive = 0o3000
		id, _, errno := unix.Syscall(unix.SYS_MSGGET, uintptr(key), createExclusive|0o600, 0)
		if errno != 0 {
			t.Fatalf("create fixture IPC queue: %v", errno)
		}
		namespace, err := os.Readlink("/proc/self/ns/ipc")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintf(os.Stdout, "%d %s\n", id, namespace); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	}
	if testing.Short() {
		t.Skip("requires Bubblewrap and Linux namespaces")
	}

	randomKey, err := rand.Int(rand.Reader, big.NewInt(1<<31-2))
	if err != nil {
		t.Fatal(err)
	}
	key := uintptr(randomKey.Uint64()) + 1
	if _, _, errno := unix.Syscall(unix.SYS_MSGGET, key, 0, 0); errno != unix.ENOENT {
		t.Fatalf("fixture IPC key already in use or unavailable: %v", errno)
	}
	hostNamespace, err := os.Readlink("/proc/self/ns/ipc")
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestBuildCacheSandboxOwnsIPCQueue$")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), keyEnv+"="+strconv.FormatUint(uint64(key), 10), "GOCOVERDIR="+t.TempDir())
	closeSandbox, err := IsolateBuildCache(t.Context(), cmd, "", "", "", "", t.TempDir(), executable)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeSandbox() })
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var waited bool
	t.Cleanup(func() {
		if !waited {
			_ = input.Close()
			_ = cmd.Wait()
		}
	})
	reader := bufio.NewReader(output)
	line, err := reader.ReadString('\n')
	if err != nil {
		_ = input.Close()
		waitErr := cmd.Wait()
		waited = true
		t.Fatalf("IPC fixture did not become ready: %v\n%s", errors.Join(err, waitErr), &stderr)
	}
	idText, childNamespace, ok := strings.Cut(strings.TrimSpace(line), " ")
	id, err := strconv.ParseUint(idText, 10, 31)
	if err != nil || !ok {
		t.Fatalf("invalid IPC fixture readiness: %q", line)
	}
	t.Cleanup(func() {
		if hostID, _, errno := unix.Syscall(unix.SYS_MSGGET, key, 0, 0); errno == 0 && hostID == uintptr(id) {
			const removeQueue = 0
			if _, _, errno := unix.Syscall(unix.SYS_MSGCTL, hostID, removeQueue, 0); errno != 0 {
				t.Errorf("remove fixture IPC queue: %v", errno)
			}
		}
	})
	if childNamespace == hostNamespace {
		t.Fatal("validation inherited the host IPC namespace")
	}
	if _, _, errno := unix.Syscall(unix.SYS_MSGGET, key, 0, 0); errno != unix.ENOENT {
		t.Fatalf("validation IPC queue is visible from the host: %v", errno)
	}
	closeErr := input.Close()
	_, readErr := io.Copy(io.Discard, reader)
	waitErr := cmd.Wait()
	waited = true
	if err := errors.Join(closeErr, readErr, waitErr); err != nil {
		t.Fatalf("exit IPC fixture: %v\n%s", err, &stderr)
	}
	if _, _, errno := unix.Syscall(unix.SYS_MSGGET, key, 0, 0); errno != unix.ENOENT {
		t.Fatalf("validation IPC queue remained after exit: %v", errno)
	}
}
