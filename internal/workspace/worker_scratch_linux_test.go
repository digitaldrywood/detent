package workspace

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/workspace/scratchbudget"
)

func TestIsolatedWorkerScratchQuotas(t *testing.T) {
	const probe = "DETENT_TEST_WORKER_SCRATCH_QUOTA"
	const artifact = "test-output"
	if scratch := os.Getenv(probe); scratch != "" {
		var info unix.Statfs_t
		if err := unix.Statfs(scratch, &info); err != nil || info.Type != unix.TMPFS_MAGIC ||
			info.Blocks == 0 || info.Files == 0 || info.Files > 262144 || info.Blocks*uint64(info.Bsize)+info.Files*4096 > 4<<30 {
			t.Fatalf("worker scratch does not have its byte and inode quotas: %+v, %v", info, err)
		}
		status, err := os.ReadFile("/proc/self/status")
		if err != nil || !strings.Contains(string(status), "CapEff:\t0000000000000000") ||
			!strings.Contains(string(status), "CapBnd:\t0000000000000000") {
			t.Fatalf("worker retained mount capabilities: %v", err)
		}
		if err := os.WriteFile(filepath.Join(scratch, artifact), []byte("worker data"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintln(os.Stdout, "ready"); err != nil {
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
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestIsolatedWorkerScratchQuotas$")
	cmd.Env = append(os.Environ(), probe+"="+scratch, "GOCOVERDIR="+t.TempDir())
	procgroup.SetTempDir(cmd, scratch)
	root := t.TempDir()
	release, err := ConfigureIsolatedWorkerScratch(cmd, root, scratch)
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = release()
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = release()
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	startErr := cmd.Start()
	if err := errors.Join(startErr, release()); err != nil {
		if startErr == nil {
			_ = stdin.Close()
			_ = cmd.Wait()
		}
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = stdin.Close()
			_ = cmd.Wait()
		}
	})
	reader := bufio.NewReader(stdout)
	if line, err := reader.ReadString('\n'); err != nil || strings.TrimSpace(line) != "ready" {
		_ = stdin.Close()
		remaining, _ := io.ReadAll(reader)
		waitErr := cmd.Wait()
		waited = true
		t.Fatalf("bounded worker did not start: %v\n%s%s\n%s", errors.Join(err, waitErr), line, remaining, &stderr)
	}
	for range 3 {
		slot, _, err := scratchbudget.Reserve(root, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = slot.Close() })
	}
	if slot, _, err := scratchbudget.Reserve(root, false); !errors.Is(err, scratchbudget.ErrCapacity) {
		if slot != nil {
			_ = slot.Close()
		}
		t.Fatalf("live mount no longer holds its parent reservation: %v", err)
	}
	closeErr := stdin.Close()
	output, readErr := io.ReadAll(reader)
	waitErr := cmd.Wait()
	waited = true
	if err := errors.Join(closeErr, readErr, waitErr); err != nil {
		t.Fatalf("bounded worker scratch: %v\n%s\n%s", err, output, &stderr)
	}
	reassigned, _, err := scratchbudget.Reserve(root, false)
	if err != nil {
		t.Fatalf("worker exit retained its reservation: %v", err)
	}
	t.Cleanup(func() { _ = reassigned.Close() })
	if _, err := os.Stat(filepath.Join(scratch, artifact)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worker scratch output persisted outside the mount namespace: %v", err)
	}
}
