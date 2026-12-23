//go:build unix

package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/testenv"
)

func TestVerifyBinaryVersionTimeoutAndProcessGroupTermination(t *testing.T) {
	defer goleak.VerifyNone(t)

	tests := []struct {
		name          string
		script        func(pidFile, childPIDFile string) string
		cancelParent  bool
		wantErr       error
		wantTarget    string
		wantPIDDead   bool
		wantChildDead bool
		wantReplaced  bool
	}{
		{
			name: "valid version output replaces binary",
			script: func(_, _ string) string {
				return fmt.Sprintf("#!/bin/sh\nprintf 'version: v1.2.4\\ncommit: %s\\n'\n", testUpdatedCommit)
			},
			wantReplaced: true,
		},
		{
			name: "hung binary terminated by SIGTERM leaves running binary untouched",
			script: func(pidFile, _ string) string {
				pidTmp := pidFile + ".tmp"
				return fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$$\" > %q && mv %q %q\nexec sleep 60\n", pidTmp, pidTmp, pidFile)
			},
			wantErr:     context.DeadlineExceeded,
			wantTarget:  "old",
			wantPIDDead: true,
		},
		{
			name: "hung binary ignoring SIGTERM with child terminated by SIGKILL leaves running binary untouched",
			script: func(pidFile, childPIDFile string) string {
				pidTmp := pidFile + ".tmp"
				childTmp := childPIDFile + ".tmp"
				return fmt.Sprintf("#!/bin/sh\ntrap '' TERM\n(trap '' TERM; exec sleep 60) &\nchild=$!\nprintf '%%s\\n' \"$child\" > %q && mv %q %q\nprintf '%%s\\n' \"$$\" > %q && mv %q %q\nwhile :; do sleep 1; done\n", childTmp, childTmp, childPIDFile, pidTmp, pidTmp, pidFile)
			},
			wantErr:       context.DeadlineExceeded,
			wantTarget:    "old",
			wantPIDDead:   true,
			wantChildDead: true,
		},
		{
			name: "canceled parent context aborts without replacing binary",
			script: func(_, _ string) string {
				return fmt.Sprintf("#!/bin/sh\nprintf 'version: v1.2.4\\ncommit: %s\\n'\n", testUpdatedCommit)
			},
			cancelParent: true,
			wantErr:      context.Canceled,
			wantTarget:   "old",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			target := filepath.Join(dir, "detent")
			if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
				t.Fatalf("WriteFile(target) error = %v", err)
			}
			pidFile := filepath.Join(dir, "leader.pid")
			childPIDFile := filepath.Join(dir, "child.pid")
			candidate := []byte(tt.script(pidFile, childPIDFile))

			t.Cleanup(func() {
				if !t.Failed() {
					return
				}
				for _, path := range []string{pidFile, childPIDFile} {
					if pid, err := readRecordedPID(path); err == nil && pid > 0 {
						_ = syscall.Kill(-pid, syscall.SIGKILL)
						_ = syscall.Kill(pid, syscall.SIGKILL)
					}
				}
			})

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.cancelParent {
				cancel()
			}

			timeout := 4 * time.Second
			if tt.wantErr == nil {
				timeout = 5 * time.Second
			}
			verifier := binaryIdentityVerifier(func(ctx context.Context, path string) (string, error) {
				return verifyBinaryVersionWithTimeout(ctx, path, timeout, runBinaryVersionCommand)
			}, "1.2.4", testUpdatedCommit)

			err := ReplaceBinary(ctx, Replacement{
				Target:    target,
				Binary:    candidate,
				Mode:      0o755,
				GOOS:      "linux",
				Verify:    verifier,
				Preflight: candidateIdentityPreflight(verifier, nil),
			})
			if tt.wantErr == nil && err != nil {
				t.Fatalf("ReplaceBinary() error = %v", err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("ReplaceBinary() error = %v, want %v", err, tt.wantErr)
			}

			gotTarget, err := os.ReadFile(target)
			if err != nil {
				t.Fatalf("ReadFile(target) error = %v", err)
			}
			if tt.wantReplaced {
				if string(gotTarget) != string(candidate) {
					t.Fatalf("target binary was not replaced")
				}
			} else if string(gotTarget) != tt.wantTarget {
				t.Fatalf("target = %q, want %q", gotTarget, tt.wantTarget)
			}

			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("ReadDir(dir) error = %v", err)
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".detent.update-") {
					t.Fatalf("staged temp binary left behind: %s", entry.Name())
				}
			}

			var leaderPID int
			if tt.wantPIDDead {
				pid, err := readRecordedPID(pidFile)
				if err != nil {
					t.Fatalf("readRecordedPID(leader) error = %v", err)
				}
				leaderPID = pid
				assertProcessExited(t, "leader", pid)
			}
			if tt.wantChildDead {
				childPID, err := readRecordedPID(childPIDFile)
				if err != nil {
					t.Fatalf("readRecordedPID(child) error = %v", err)
				}
				if childPID == leaderPID {
					t.Fatalf("child pid %d equals leader pid %d, want distinct child process", childPID, leaderPID)
				}
				assertProcessExited(t, "child", childPID)
			}
		})
	}
}

func TestVerifyBinaryVersionConfiguresProcgroupAndTimeout(t *testing.T) {
	defer goleak.VerifyNone(t)

	var gotSetpgid bool
	var gotCancel bool
	var gotWaitDelay time.Duration
	var gotStdinNil bool

	_, err := verifyBinaryVersionWith(t.Context(), "/bin/true", func(cmd *exec.Cmd) ([]byte, error) {
		gotSetpgid = cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid
		gotCancel = cmd.Cancel != nil
		gotWaitDelay = cmd.WaitDelay
		gotStdinNil = cmd.Stdin == nil
		return []byte("version: v1.2.4\n"), nil
	})
	if err != nil {
		t.Fatalf("verifyBinaryVersionWith() error = %v", err)
	}
	if !gotSetpgid {
		t.Fatal("cmd.SysProcAttr.Setpgid = false, want true")
	}
	if !gotCancel {
		t.Fatal("cmd.Cancel = nil, want procgroup termination hook")
	}
	if gotWaitDelay != binaryVersionWaitDelay {
		t.Fatalf("cmd.WaitDelay = %v, want %v", gotWaitDelay, binaryVersionWaitDelay)
	}
	if !gotStdinNil {
		t.Fatal("cmd.Stdin != nil, want nil")
	}
	if defaultBinaryVersionVerifyTimeout <= 0 || defaultBinaryVersionVerifyTimeout > 30*time.Second {
		t.Fatalf("defaultBinaryVersionVerifyTimeout = %v, want positive short timeout <= 30s", defaultBinaryVersionVerifyTimeout)
	}
}

func readRecordedPID(path string) (int, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(raw)))
}

func assertProcessExited(t *testing.T, label string, pid int) {
	t.Helper()
	testenv.WaitUntil(t, t.Context(), func() error {
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			identity, inspectErr := procgroup.InspectPID(pid)
			return fmt.Errorf("%s pid %d still alive after timeout: kill(0)=%v inspect=(%+v, %v)", label, pid, err, identity, inspectErr)
		}
		return nil
	})
}
