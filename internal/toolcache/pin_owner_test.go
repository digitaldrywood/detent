//go:build darwin || linux

package toolcache

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
)

func TestInterruptedBuildPinsReleaseWithLastConsumer(t *testing.T) {
	for _, copyMode := range []bool{false, true} {
		t.Run(fmt.Sprintf("copy=%t", copyMode), func(t *testing.T) {
			root, scratch := t.TempDir(), t.TempDir()
			cache, err := NewManaged(t.Context(), root, filepath.Join(root, "owner"))
			if err != nil {
				t.Fatal(err)
			}
			current, err := procgroup.InspectPID(os.Getpid())
			if err != nil {
				t.Fatal(err)
			}
			held := buildPinOwner{Identity: current, caller: os.Getppid()}
			heldProgram, err := openCacheProgram(root, scratch, held)
			if err != nil {
				t.Fatal(err)
			}
			heldBody := []byte("retained concurrent export")
			heldPin, heldCachePath := putBuildPin(t, heldProgram, heldBody)
			if err := heldProgram.close(); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-4 * time.Hour)
			if err := os.Chtimes(heldCachePath, old, old); err != nil {
				t.Fatal(err)
			}
			builds := filepath.Join(scratch, buildPinDirectory)
			const retainedCount = 128
			for range retainedCount - 1 {
				if err := os.Mkdir(filepath.Join(builds, held.directory()), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			reconnect := func() {
				t.Helper()
				program, err := openCacheProgram(root, scratch, held)
				if err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(program.scratch.RemoveAll(program.pinDir), program.close()); err != nil {
					t.Fatal(err)
				}
			}
			for iteration := range 3 {
				build, stopBuild, readBuild := startPinReader(t, 0)
				_, stopReader, read := startPinReader(t, build.GroupID)
				owner := buildPinOwner{Identity: build, caller: os.Getpid()}
				program, err := openCacheProgram(root, scratch, owner)
				if err != nil {
					t.Fatal(err)
				}
				if copyMode {
					program.link = func(string, string) error { return syscall.EXDEV }
				}
				body := []byte("interrupted build export")
				pin, cachePath := putBuildPin(t, program, body)
				cached, err := os.Stat(cachePath)
				if err != nil {
					t.Fatal(err)
				}
				pinned, err := os.Stat(pin.DiskPath)
				if err != nil || os.SameFile(cached, pinned) == copyMode {
					t.Fatalf("incorrect cache pin storage: %v", err)
				}
				at := time.Now().Add(-4 * time.Hour)
				if err := os.Chtimes(cachePath, at, at); err != nil {
					t.Fatal(err)
				}
				if err := program.close(); err != nil {
					t.Fatal(err)
				}
				for range retainedCount {
					if err := os.Mkdir(filepath.Join(builds, owner.directory()), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				if got := readBuild(pin.DiskPath); got != string(body) {
					t.Fatalf("build consumer read %q after producer exit", got)
				}
				stopBuild(iteration != 0)
				reconnect()
				if got := read(pin.DiskPath); got != string(body) {
					t.Fatalf("surviving consumer read %q", got)
				}
				stopReader(false)
				reconnect()
				if _, err := os.Stat(filepath.Dir(pin.DiskPath)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("interrupted build pins remained after release: %v", err)
				}
				entries, err := os.ReadDir(builds)
				if err != nil {
					t.Fatal(err)
				}
				var retained int
				for _, entry := range entries {
					if !entry.IsDir() || entry.Name() == ".scan-state" {
						continue
					}
					owner, ok := parseBuildPinOwner(entry.Name())
					if !ok || owner.PID != held.PID || !owner.StartedAt.Equal(held.StartedAt) {
						t.Fatalf("reconnect retained %q among %d pin entries", entry.Name(), len(entries))
					}
					retained++
				}
				if retained != retainedCount {
					t.Fatalf("reconnect left %d pin directories, want %d live-owned directories", retained, retainedCount)
				}
				policy := Policy{MaxBytes: 1}.WithReclaimBytes(int64(len(body)))
				report, err := cache.Maintain(t.Context(), policy, time.Now())
				if err != nil || report.SizeEvictedBytes != int64(len(body)) {
					t.Fatalf("pressure trim after interruption: %#v %v", report, err)
				}
				if _, err := os.Stat(cachePath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("released cache output retained: %v", err)
				}
				for _, path := range []string{heldPin.DiskPath, heldCachePath} {
					if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, heldBody) {
						t.Fatalf("pressure trim disturbed a live export: %q %v", data, err)
					}
				}
			}
		})
	}
}

func putBuildPin(t *testing.T, program *cacheProgram, body []byte) (cacheResponse, string) {
	t.Helper()
	output := sha256.Sum256(body)
	request := cacheRequest{ActionID: output[:], OutputID: output[:], BodySize: int64(len(body))}
	var encoded bytes.Buffer
	if err := json.NewEncoder(&encoded).Encode(body); err != nil {
		t.Fatal(err)
	}
	pin, err := program.put(request, bufio.NewReader(&encoded))
	if err != nil {
		t.Fatal(err)
	}
	return pin, filepath.Join(program.cache.Name(), cacheName(output[:], "d"))
}

func TestReleasedExportKeepsUnattributedReaders(t *testing.T) {
	start := time.Unix(100, 0)
	pid := os.Getpid() + 100
	member := func(id, parent int, after time.Duration) procgroup.GroupMember {
		return procgroup.GroupMember{Identity: procgroup.Identity{PID: id, StartedAt: start.Add(after)}, ParentPID: parent}
	}
	owner := buildPinOwner{Identity: member(pid+1, pid, time.Second).Identity, caller: pid, callerStarted: start, exports: true}
	caller := member(pid, 1, 0)
	sibling := member(pid+2, pid, 2*time.Second)
	for _, test := range []struct {
		name    string
		parent  int
		anchor  time.Duration
		release bool
	}{
		{name: "unrelated sibling descendant", parent: sibling.PID, release: true},
		{name: "reader reparented outside the caller", parent: 1},
		{name: "incomplete ancestry", parent: pid + 10},
		{name: "reused caller PID", parent: sibling.PID, anchor: time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			snapshot := []procgroup.GroupMember{caller, sibling, member(pid+3, test.parent, 3*time.Second)}
			snapshot[0].StartedAt = start.Add(test.anchor)
			if got := owner.released(snapshot, buildPinOwner{}); got != test.release {
				t.Fatalf("released=%t, want %t", got, test.release)
			}
		})
	}
}

func startPinReader(t *testing.T, group int) (procgroup.Identity, func(bool), func(string) string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBuildPinReaderHelper$")
	procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{
		"DETENT_TEST_BUILD_PIN_READER": "yes", "GOCOVERDIR": t.TempDir(),
	}})
	procgroup.Configure(t.Context(), cmd)
	cmd.SysProcAttr.Pgid = group
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	ready := bufio.NewReader(output)
	if line, err := ready.ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("pin reader did not start: %q %v", line, err)
	}
	identity, err := procgroup.Inspect(cmd)
	if err != nil {
		t.Fatal(err)
	}
	stop := func(interrupt bool) {
		t.Helper()
		if interrupt {
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
		} else if err := input.Close(); err != nil {
			t.Fatal(err)
		}
		err := cmd.Wait()
		waited = true
		if (err != nil) != interrupt {
			t.Fatalf("pin reader exit: %v", err)
		}
	}
	read := func(path string) string {
		t.Helper()
		if _, err := fmt.Fprintln(input, path); err != nil {
			t.Fatal(err)
		}
		line, err := ready.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSuffix(line, "\n")
	}
	return identity, stop, read
}

func TestBuildPinReaderHelper(t *testing.T) {
	if os.Getenv("DETENT_TEST_BUILD_PIN_READER") != "yes" {
		return
	}
	if _, err := io.WriteString(os.Stdout, "ready\n"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewScanner(os.Stdin)
	for reader.Scan() {
		data, err := os.ReadFile(reader.Text())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintln(os.Stdout, string(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := reader.Err(); err != nil {
		t.Fatal(err)
	}
}
