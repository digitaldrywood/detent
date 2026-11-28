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
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/testenv"
)

func TestGoListPinsReleaseWithCaller(t *testing.T) {
	const fixture = "DETENT_TEST_GO_LIST_GROUP"
	if os.Getenv(fixture) == "" {
		args := []string{"-test.v", "-test.run=^TestGoListPinsReleaseWithCaller$"}
		if deadline, ok := t.Deadline(); ok {
			args = append(args, "-test.timeout="+time.Until(deadline).String())
		}
		cmd := exec.CommandContext(t.Context(), os.Args[0], args...)
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{
			fixture: "1", "GOCOVERDIR": t.TempDir(),
		}})
		procgroup.Configure(t.Context(), cmd)
		var output bytes.Buffer
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		group := procgroup.GroupID(cmd)
		t.Cleanup(func() {
			if err := procgroup.Cleanup(group); err != nil {
				t.Error(err)
			}
		})
		if err := cmd.Wait(); err != nil {
			t.Fatalf("shared group export fixture: %v\n%s", err, &output)
		}
		return
	}
	group := os.Getpid()
	for _, interrupted := range []bool{false, true} {
		t.Run(fmt.Sprintf("interrupted=%t", interrupted), func(t *testing.T) {
			root, scratch, module := t.TempDir(), t.TempDir(), t.TempDir()
			cache, err := NewManaged(t.Context(), root, filepath.Join(root, "owner"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(module, "go.mod"), []byte("module example.test/exports\ngo 1.26\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			writePackage := func(value int) {
				t.Helper()
				source := fmt.Sprintf("package exports\nconst Value = %d\n", value)
				if err := os.WriteFile(filepath.Join(module, "value.go"), []byte(source), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			writePackage(1)
			environment := ManagedEnvironment(cache.WithContext(t.Context()))
			environment["GOENV"], environment["GOWORK"], environment["GOFLAGS"], environment["GOTOOLCHAIN"] = "off", "off", "", "local"
			released, stopReleased, readReleased := startGoListCaller(t, module, scratch, group, environment)
			writePackage(2)
			live, stopLive, readLive := startGoListCaller(t, module, scratch, group, environment)
			readReleased()
			readLive()
			stopReleased(interrupted)
			testenv.WaitUntil(t, t.Context(), func() error {
				members, err := procgroup.LiveGroupMembers(group)
				if err != nil {
					return err
				}
				for _, member := range members {
					if member.PID != group && member.ParentPID != group {
						return fmt.Errorf("export helper still running in the fixture group: pid=%d", member.PID)
					}
				}
				return nil
			})

			current, err := procgroup.InspectPID(os.Getpid())
			if err != nil {
				t.Fatal(err)
			}
			program, err := openCacheProgram(root, scratch, buildPinOwner{Identity: current, caller: os.Getppid()})
			if err != nil {
				t.Fatal(err)
			}
			if err := program.close(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(released); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("released go list export is still pinned: %v", err)
			}
			basename := filepath.Base(released)
			cachePath := filepath.Join(root, basename[:2], basename)
			info, err := os.Stat(cachePath)
			if err != nil {
				t.Fatal(err)
			}
			earlier := time.Now().Add(-4 * time.Hour)
			if err := os.Chtimes(cachePath, earlier, earlier); err != nil {
				t.Fatal(err)
			}
			report, err := cache.Maintain(t.Context(), Policy{MaxBytes: 1}.WithReclaimBytes(info.Size()), time.Now())
			if err != nil || report.SizeEvictedBytes != info.Size() {
				t.Fatalf("pressure trim after export caller exit: %#v %v", report, err)
			}
			if _, err := os.Stat(cachePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("pressure trim retained the released cache archive: %v", err)
			}
			if live == released {
				t.Fatal("two callers shared one pin path")
			}
			readLive()
			stopLive(false)
		})
	}
}

func startGoListCaller(t *testing.T, module, scratch string, group int, environment map[string]string) (string, func(bool), func()) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-ec", `
exported=$(go list -export -f '{{.Export}}' .)
printf '%s\n' "$exported"
while IFS= read -r request; do
    head -c 8 "$exported"
done
`)
	cmd.Dir = module
	procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: environment})
	procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{"GOCOVERDIR": t.TempDir()}})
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
		} else if err := input.Close(); err != nil {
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
	return strings.TrimSpace(line), stop, read
}
