//go:build darwin || linux

package toolcache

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
	"syscall"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/testenv"
)

func TestGoListPinsFollowConsumerGroup(t *testing.T) {
	const fixture = "DETENT_TEST_GO_LIST_GROUP"
	dir := os.Getenv(fixture)
	for _, test := range []struct {
		name               string
		shell, interrupted bool
	}{
		{name: "direct exit"},
		{name: "direct interruption", interrupted: true},
		{name: "shell exit", shell: true},
		{name: "shell interruption", shell: true, interrupted: true},
	} {
		if dir == "" {
			t.Run(test.name, func(t *testing.T) {
				runGoListValidation(t, filepath.Join(t.TempDir(), test.name), test.interrupted)
			})
			continue
		}
		if filepath.Base(dir) != test.name {
			continue
		}
		group := os.Getpid()
		t.Run(test.name, func(t *testing.T) {
			root, scratch, module := filepath.Join(dir, "cache"), filepath.Join(dir, "pins"), t.TempDir()
			if err := os.MkdirAll(scratch, 0o700); err != nil {
				t.Fatal(err)
			}
			cache, err := NewManaged(t.Context(), root, filepath.Join(root, "owner"))
			if err != nil {
				t.Fatal(err)
			}
			untrack, err := cache.TrackPinScratch(scratch)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := untrack(); err != nil {
					t.Error(err)
				}
			})
			if err := os.WriteFile(filepath.Join(module, "go.mod"), []byte("module example.test/exports\ngo 1.26\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(module, "value.go"), []byte("package exports\nconst Value = 1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			environment := ManagedEnvironment(cache.WithContext(t.Context()))
			environment["GOENV"], environment["GOWORK"], environment["GOFLAGS"], environment["GOTOOLCHAIN"] = "off", "off", "", "local"
			environment[PinScratchEnvironment] = scratch
			released, _, stopReleased, readReleased, _ := startGoListCaller(t, module, t.TempDir(), group, environment, test.shell)
			repeated, _, stopRepeated, _, _ := startGoListCaller(t, module, t.TempDir(), group, environment, false)
			if repeated != released {
				t.Fatalf("repeated export in one validation command accumulated separate pins: %q and %q", released, repeated)
			}
			stopRepeated(false)
			if err := os.WriteFile(filepath.Join(module, "value.go"), []byte("package exports\nconst Value = 2\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			live, livePID, stopLive, readLive, receiveExport := startGoListCaller(t, module, t.TempDir(), group, environment, test.shell)
			if live == released {
				t.Fatal("different archives shared one pin path")
			}
			readReleased()
			readLive()
			receiveExport(released)
			stopReleased(test.interrupted)
			testenv.WaitUntil(t, t.Context(), func() error {
				members, err := procgroup.LiveGroupMembers(group)
				if err != nil {
					return err
				}
				for _, member := range members {
					if member.PID != group && member.PID != livePID && member.ParentPID != livePID {
						return fmt.Errorf("export helper still running in the fixture group: pid=%d", member.PID)
					}
				}
				return nil
			})

			if _, err := cache.Maintain(t.Context(), Policy{MaxBytes: 1}, time.Now()); err != nil {
				t.Fatal(err)
			}
			readLive()
			stopLive(test.interrupted)
			testenv.WaitUntil(t, t.Context(), func() error {
				members, err := procgroup.LiveGroupMembers(group)
				if err != nil {
					return err
				}
				for _, member := range members {
					if member.PID != group {
						return fmt.Errorf("consumer group still has a reader: pid=%d", member.PID)
					}
				}
				return nil
			})
			if _, err := cache.Maintain(t.Context(), Policy{MaxBytes: 1}, time.Now()); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(module, "value.go"), []byte("package exports\nconst Value = 3\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			handoff, helperPID, stopHelper, _, _ := startGoListCaller(t, module, t.TempDir(), 0, environment, false)
			helper, err := procgroup.InspectPID(helperPID)
			if err != nil || helper.GroupID != helperPID || helper.GroupID == group {
				t.Fatalf("helper did not start in a separate process group: %#v %v", helper, err)
			}
			stopHelper(false)
			if _, err := cache.Maintain(t.Context(), Policy{MaxBytes: 1}, time.Now()); err != nil {
				t.Fatal(err)
			}
			for _, pin := range []string{released, handoff} {
				if archive, err := os.ReadFile(pin); err != nil || !bytes.HasPrefix(archive, []byte("!<arch>\n")) {
					t.Fatalf("enclosing validation could not read export after helper exit: %v", err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "exports"), []byte(strings.Join([]string{released, live, handoff}, "\n")), 0o600); err != nil {
				t.Fatal(err)
			}
		})
		if !t.Failed() && test.interrupted {
			if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			select {}
		}
		return
	}
}

func runGoListValidation(t *testing.T, dir string, interrupted bool) {
	t.Helper()
	scratch := filepath.Join(dir, "pins")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.v", "-test.run=^TestGoListPinsFollowConsumerGroup$")
	procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{
		"DETENT_TEST_GO_LIST_GROUP": dir, "GOCOVERDIR": t.TempDir(),
	}})
	procgroup.SetTempDir(cmd, dir)
	procgroup.Configure(t.Context(), cmd)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	launch := procgroup.WithStartAcknowledgement(t.Context(), func(identity procgroup.Identity) error {
		return BindValidationPinOwner(scratch, identity)
	})
	if err := procgroup.StartAuthorized(launch, cmd); err != nil {
		t.Fatal(err)
	}
	group := procgroup.GroupID(cmd)
	t.Cleanup(func() {
		if err := procgroup.Cleanup(group); err != nil {
			t.Error(err)
		}
	})
	err := cmd.Wait()
	if interrupted {
		var exited *exec.ExitError
		if !errors.As(err, &exited) || exited.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("expected interrupted validation command: %v\n%s", err, &output)
		}
	} else if err != nil {
		t.Fatalf("validation command: %v\n%s", err, &output)
	}
	checkGoListPinsReclaimed(t, filepath.Join(dir, "cache"), scratch)
}

func checkGoListPinsReclaimed(t *testing.T, root, scratch string) {
	t.Helper()
	cache, err := NewManaged(t.Context(), root, filepath.Join(root, "owner"))
	if err != nil {
		t.Fatal(err)
	}
	untrack, err := cache.TrackPinScratch(scratch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := untrack(); err != nil {
			t.Error(err)
		}
	})
	exports, err := os.ReadFile(filepath.Join(filepath.Dir(scratch), "exports"))
	if err != nil {
		t.Fatal(err)
	}
	pins := strings.Split(string(exports), "\n")
	at := time.Now().Add(-4 * time.Hour)
	var bytes int64
	for _, pin := range pins {
		if _, err := os.Stat(pin); err != nil {
			t.Fatalf("export pin missing before final trim: %v", err)
		}
		archive := exportCachePath(root, pin)
		info, err := os.Stat(archive)
		if err != nil {
			t.Fatal(err)
		}
		bytes += info.Size()
		if err := os.Chtimes(archive, at, at); err != nil {
			t.Fatal(err)
		}
	}
	report, err := cache.Maintain(t.Context(), Policy{MaxBytes: 1}.WithReclaimBytes(bytes), time.Now())
	if err != nil || report.SizeEvictedBytes != bytes {
		t.Fatalf("pressure trim after consumer group exit: %#v %v", report, err)
	}
	for _, pin := range pins {
		for _, path := range []string{pin, exportCachePath(root, pin)} {
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("pressure trim retained %s: %v", path, err)
			}
		}
	}
	entries, err := os.ReadDir(filepath.Join(scratch, buildPinDirectory))
	if err != nil || len(entries) != 0 {
		t.Fatalf("retired consumer group left %d pin directories: %v", len(entries), err)
	}
}

func exportCachePath(root, pin string) string {
	base := filepath.Base(pin)
	return filepath.Join(root, base[:2], base)
}

func startGoListCaller(t *testing.T, module, scratch string, group int, environment map[string]string, shell bool) (string, int, func(bool), func(), func(string)) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestGoListReaderHelper$")
	if shell {
		cmd = exec.CommandContext(t.Context(), "/bin/sh", "-ec", `
exported=$(go list -export -f '{{.Export}}' .; :)
/bin/sh -ec '
printf "%s\n" "$1"
path=$1
while IFS= read -r request; do
    case "$request" in
        read) head -c 8 "$path";;
        *) path=$request; printf "ready\n";;
    esac
done
' reader "$exported"
:
	`, "driver")
	}
	cmd.Dir = module
	procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: environment})
	procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{
		"GOCOVERDIR": t.TempDir(), "DETENT_TEST_GO_LIST_READER": "1",
	}})
	procgroup.SetTempDir(cmd, scratch)
	procgroup.Configure(t.Context(), cmd)
	cmd.SysProcAttr.Pgid = group
	cmd.Cancel = func() error { return cmd.Process.Kill() }
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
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
	reader := bufio.NewReader(output)
	line, err := reader.ReadString('\n')
	if err != nil || line == "\n" {
		t.Fatalf("go list caller did not export a path: %q %v", line, err)
	}
	stop := func(interrupted bool) {
		t.Helper()
		if interrupted {
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
		}
		if err := input.Close(); err != nil {
			t.Fatal(err)
		}
		err := cmd.Wait()
		waited = true
		if (err != nil) != interrupted {
			t.Fatalf("go list caller exit: %v", err)
		}
	}
	read := func() {
		t.Helper()
		if _, err := io.WriteString(input, "read\n"); err != nil {
			t.Fatal(err)
		}
		if magic, err := reader.ReadString('\n'); err != nil || magic != "!<arch>\n" {
			t.Fatalf("consumer could not read export after producer exit: %q %v", magic, err)
		}
	}
	receive := func(path string) {
		t.Helper()
		if _, err := fmt.Fprintln(input, path); err != nil {
			t.Fatal(err)
		}
		if ready, err := reader.ReadString('\n'); err != nil || ready != "ready\n" {
			t.Fatalf("sibling did not accept export path: %q %v", ready, err)
		}
	}
	return strings.TrimSpace(line), cmd.Process.Pid, stop, read, receive
}

func TestGoListReaderHelper(t *testing.T) {
	if os.Getenv("DETENT_TEST_GO_LIST_READER") != "1" {
		return
	}
	cmd := exec.CommandContext(t.Context(), "go", "list", "-export", "-f", "{{.Export}}", ".")
	path, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stdout.Write(path); err != nil {
		t.Fatal(err)
	}
	export := strings.TrimSpace(string(path))
	input := bufio.NewScanner(os.Stdin)
	for input.Scan() {
		if input.Text() != "read" {
			export = input.Text()
			if _, err := fmt.Fprintln(os.Stdout, "ready"); err != nil {
				t.Fatal(err)
			}
			continue
		}
		file, err := os.Open(export)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.CopyN(os.Stdout, file, int64(len("!<arch>\n")))
		if err := errors.Join(err, file.Close()); err != nil {
			t.Fatal(err)
		}
	}
	if err := input.Err(); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}
