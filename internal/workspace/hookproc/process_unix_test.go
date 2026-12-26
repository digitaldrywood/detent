//go:build unix

package hookproc

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/procstart"
	"github.com/digitaldrywood/detent/internal/workspace/internal/workpath"
)

func TestReapProcesses(t *testing.T) {
	const processID = 2081001

	scanErr := errors.New("scan failed")
	waitErr := errors.New("wait failed")
	tests := []struct {
		name          string
		initial       []int
		scanErr       error
		waits         [][]int
		waitErr       error
		signalErr     error
		wantSignals   []syscall.Signal
		wantReaped    int
		wantErr       error
		wantSubstring string
	}{
		{name: "empty workspace"},
		{
			name:        "term clears workspace",
			initial:     []int{processID},
			waits:       [][]int{nil},
			wantSignals: []syscall.Signal{syscall.SIGTERM},
			wantReaped:  1,
		},
		{
			name:        "kill clears term survivor",
			initial:     []int{processID},
			waits:       [][]int{{processID}, nil},
			wantSignals: []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL},
			wantReaped:  1,
		},
		{
			name:       "initial scan fails",
			scanErr:    scanErr,
			wantErr:    scanErr,
			wantReaped: 0,
		},
		{
			name:        "initial scan signals known owners before failing",
			initial:     []int{processID},
			scanErr:     scanErr,
			wantSignals: []syscall.Signal{syscall.SIGTERM},
			wantErr:     scanErr,
			wantReaped:  1,
		},
		{
			name:        "wait fails",
			initial:     []int{processID},
			waitErr:     waitErr,
			wantSignals: []syscall.Signal{syscall.SIGTERM},
			wantReaped:  1,
			wantErr:     waitErr,
		},
		{
			name:          "kill leaves survivor",
			initial:       []int{processID},
			waits:         [][]int{{processID}, {processID}},
			wantSignals:   []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL},
			wantReaped:    1,
			wantSubstring: "remained after SIGKILL",
		},
		{
			name:          "final inventory discovers another survivor",
			initial:       []int{processID},
			waits:         [][]int{{processID}, {processID + 1}},
			wantSignals:   []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL},
			wantReaped:    1,
			wantSubstring: "remained after SIGKILL",
		},
		{
			name:        "signal failure is preserved",
			initial:     []int{processID},
			waits:       [][]int{nil},
			signalErr:   syscall.EPERM,
			wantSignals: []syscall.Signal{syscall.SIGTERM},
			wantErr:     syscall.EPERM,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var signals []syscall.Signal
			scan := func(context.Context, string) ([]int, error) {
				return append([]int(nil), tt.initial...), tt.scanErr
			}
			signal := func(pid int, sig syscall.Signal) error {
				if pid != processID {
					t.Fatalf("signal pid = %d, want %d", pid, processID)
				}
				signals = append(signals, sig)
				return tt.signalErr
			}
			waitCall := 0
			wait := func(context.Context, string, time.Duration, Scanner) ([]int, error) {
				if tt.waitErr != nil {
					return nil, tt.waitErr
				}
				if waitCall >= len(tt.waits) {
					t.Fatalf("wait call %d exceeds configured results", waitCall+1)
				}
				result := append([]int(nil), tt.waits[waitCall]...)
				waitCall++
				return result, nil
			}

			reaped, err := reapProcessesWithWait(t.Context(), "/workspace", time.Second, scan, signal, wait)
			if reaped != tt.wantReaped {
				t.Fatalf("reaped = %d, want %d", reaped, tt.wantReaped)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil && tt.wantSubstring == "" && err != nil {
				t.Fatalf("error = %v, want nil", err)
			}
			if tt.wantSubstring != "" && (err == nil || !strings.Contains(err.Error(), tt.wantSubstring)) {
				t.Fatalf("error = %v, want substring %q", err, tt.wantSubstring)
			}
			if len(signals) != len(tt.wantSignals) {
				t.Fatalf("signals = %v, want %v", signals, tt.wantSignals)
			}
			for index := range signals {
				if signals[index] != tt.wantSignals[index] {
					t.Fatalf("signals = %v, want %v", signals, tt.wantSignals)
				}
			}
		})
	}
}

func TestReapProcessesRejectsUnsafePaths(t *testing.T) {
	tests := []struct {
		name string
		path string
	}{
		{name: "empty", path: ""},
		{name: "whitespace", path: "  "},
		{name: "relative", path: "workspace"},
		{name: "filesystem root", path: string(filepath.Separator)},
		{name: "cleaned filesystem root", path: filepath.Join(string(filepath.Separator), "tmp", "..")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ReapProcesses(t.Context(), tt.path, time.Second)
			if err == nil {
				t.Fatal("ReapProcesses() error = nil, want non-nil")
			}
		})
	}
}

func TestWorkspaceScanOutput(t *testing.T) {
	tests := []struct {
		name         string
		command      string
		missing      bool
		cancelBefore bool
		expired      bool
		cancelReady  bool
		wantStage    string
		wantContext  string
		wantOutput   string
		wantExit     bool
	}{
		{name: "success", command: "printf 123", wantOutput: "123"},
		{name: "missing executable", missing: true, wantStage: "start", wantContext: "<nil>"},
		{name: "canceled before start", cancelBefore: true, wantStage: "start", wantContext: "context canceled"},
		{name: "deadline before start", expired: true, wantStage: "start", wantContext: "context deadline exceeded"},
		{name: "no matches exit", command: "exit 1", wantStage: "wait", wantContext: "<nil>", wantExit: true},
		{name: "partial output failure", command: "printf 123; exit 2", wantOutput: "123", wantStage: "wait", wantContext: "<nil>", wantExit: true},
		{name: "exit failure", command: "exit 2", wantStage: "wait", wantContext: "<nil>", wantExit: true},
		{name: "signal without cancellation", command: "kill -KILL $$", wantStage: "wait", wantContext: "<nil>", wantExit: true},
		{name: "canceled after readiness", command: "printf ready >&3; read value", cancelReady: true, wantStage: "wait", wantContext: "context canceled", wantExit: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if tt.expired {
				var expire context.CancelFunc
				ctx, expire = context.WithDeadline(ctx, time.Time{})
				defer expire()
			}
			cmd := exec.CommandContext(ctx, "sh", "-c", tt.command)
			if tt.missing {
				cmd = exec.CommandContext(ctx, filepath.Join(t.TempDir(), "missing"))
			}
			if tt.cancelBefore {
				cancel()
			}
			if tt.cancelReady {
				readyReader, readyWriter, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer readyReader.Close()
				defer readyWriter.Close()
				inputReader, inputWriter, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer inputReader.Close()
				defer inputWriter.Close()
				cmd.Stdin = inputReader
				cmd.ExtraFiles = []*os.File{readyWriter}
				if err := readyReader.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Fatal(err)
				}
				ready := make(chan error, 1)
				go func() {
					_, err := io.ReadFull(readyReader, make([]byte, 5))
					cancel()
					ready <- err
				}()
				defer func() {
					if err := <-ready; err != nil {
						t.Errorf("readiness: %v", err)
					}
				}()
			}
			output, err := workspaceScanOutput(ctx, cmd)
			if string(output) != tt.wantOutput {
				t.Errorf("output = %q, want %q", output, tt.wantOutput)
			}
			if tt.wantStage == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected command error")
			}
			for _, field := range []string{"stage=" + tt.wantStage, "start_elapsed=", "deadline_set=true", "deadline_remaining=", "context_error=" + tt.wantContext} {
				if !strings.Contains(err.Error(), field) {
					t.Errorf("error %q missing %q", err, field)
				}
			}
			if tt.wantStage == "wait" {
				for _, field := range []string{"wait_elapsed=", "pid=", "context_at_start=<nil>"} {
					if !strings.Contains(err.Error(), field) {
						t.Errorf("error %q missing %q", err, field)
					}
				}
			}
			if tt.wantStage == "wait" {
				wantBytes := "output_bytes=" + strconv.Itoa(len(tt.wantOutput))
				if !strings.Contains(err.Error(), wantBytes) && (!tt.cancelReady || !strings.Contains(err.Error(), "output_bytes=unknown")) {
					t.Errorf("error %q missing output count %q", err, wantBytes)
				}
			}
			var exitErr *exec.ExitError
			if !tt.cancelReady && errors.As(err, &exitErr) != tt.wantExit {
				t.Errorf("exit error = %v, want %t", err, tt.wantExit)
			}
			if (tt.cancelBefore || tt.cancelReady) && !errors.Is(err, context.Canceled) {
				t.Errorf("cancellation identity lost: %v", err)
			}
			if tt.expired && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("deadline identity lost: %v", err)
			}
			t.Log(err)
		})
	}
}

func TestWorkspaceScanOutputStderr(t *testing.T) {
	tests := []struct {
		name   string
		stderr string
		custom bool
	}{
		{name: "exit diagnostic", stderr: "lsof: resource unavailable\n"},
		{name: "bounded head and tail", stderr: "begin\n" + strings.Repeat("x", 96<<10) + "\nend"},
		{name: "caller supplied writer", stderr: "caller diagnostic\n", custom: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "sh", "-c", "cat >&2; exit 2")
			cmd.Stdin = strings.NewReader(tt.stderr)
			var custom bytes.Buffer
			if tt.custom {
				cmd.Stderr = &custom
			}
			output, err := workspaceScanOutput(ctx, cmd)
			if len(output) != 0 {
				t.Fatalf("stdout = %q, want empty", output)
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("error = %v, want wrapped exit error", err)
			}
			if tt.custom {
				if custom.String() != tt.stderr || len(exitErr.Stderr) != 0 {
					t.Fatalf("custom stderr = %q, exit stderr = %q", custom.String(), exitErr.Stderr)
				}
				return
			}
			if len(tt.stderr) <= 64<<10 {
				if string(exitErr.Stderr) != tt.stderr {
					t.Fatalf("stderr = %q, want %q", exitErr.Stderr, tt.stderr)
				}
				return
			}
			if len(exitErr.Stderr) > 64<<10 || !bytes.HasPrefix(exitErr.Stderr, []byte("begin\n")) || !bytes.HasSuffix(exitErr.Stderr, []byte("\nend")) {
				t.Fatalf("stderr does not retain bounded head and tail: bytes=%d", len(exitErr.Stderr))
			}
		})
	}
}

func TestLsofWorkspaceProcessIDs(t *testing.T) {
	if _, err := exec.LookPath("lsof"); err != nil {
		t.Fatal("lsof is required for process inspection integration")
	}
	root := t.TempDir()
	tests := []struct {
		name string
		cwd  string
		want bool
	}{
		{name: "workspace root", cwd: root, want: true},
		{name: "nested directory with spaces", cwd: filepath.Join(root, "nested directory"), want: true},
		{name: "sibling prefix", cwd: root + "-outside"},
	}
	type processExpectation struct {
		pid  int
		want bool
	}
	expectations := make(map[string]processExpectation, len(tests))
	for _, tt := range tests {
		if err := os.MkdirAll(tt.cwd, 0o700); err != nil {
			t.Fatal(err)
		}
		if !tt.want {
			t.Cleanup(func() { _ = os.Remove(tt.cwd) })
		}
		cmd := exec.CommandContext(t.Context(), "sleep", "60")
		cmd.Dir = tt.cwd
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		expectations[tt.name] = processExpectation{pid: cmd.Process.Pid, want: tt.want}
	}
	canonical, err := workpath.CanonicalExistingPath(root)
	if err != nil {
		t.Fatal(err)
	}
	// This protects the package from a genuinely stuck external command; scan
	// duration is not behavior under test and must tolerate aggregate host load.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pids, err := lsofWorkspaceProcessIDs(ctx, canonical)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expectation := expectations[tt.name]
			found := false
			for _, pid := range pids {
				found = found || pid == expectation.pid
			}
			if found != expectation.want {
				t.Fatalf("scanner includes process %d = %t, want %t (pids=%v)", expectation.pid, found, expectation.want, pids)
			}
		})
	}
}

func TestWorkspaceProcessIDsScanBudget(t *testing.T) {
	t.Parallel()
	const (
		scratchPID = 2081001
		cwdPID     = 2081002
	)
	tests := []struct {
		name             string
		aggregateBudget  bool
		cancelParent     bool
		returnScratchErr bool
		wantErr          error
		wantPIDs         []int
		wantFactoryCalls int
	}{
		{
			name:            "aggregate deadline reproduces lost later scan",
			aggregateBudget: true,
			wantErr:         context.DeadlineExceeded,
			wantPIDs:        []int{scratchPID},
		},
		{
			name:             "completed stage renews expired budget",
			wantPIDs:         []int{scratchPID, cwdPID},
			wantFactoryCalls: 2,
		},
		{
			name:             "timed out scratch stage retains independent cwd evidence",
			returnScratchErr: true,
			wantErr:          context.DeadlineExceeded,
			wantPIDs:         []int{scratchPID, cwdPID},
			wantFactoryCalls: 2,
		},
		{
			name:             "caller cancellation stops renewal",
			cancelParent:     true,
			wantErr:          context.Canceled,
			wantPIDs:         []int{scratchPID},
			wantFactoryCalls: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parent, cancelParent := context.WithCancel(t.Context())
			defer cancelParent()
			if tt.aggregateBudget {
				var cancelDeadline context.CancelFunc
				parent, cancelDeadline = context.WithDeadline(parent, time.Time{})
				defer cancelDeadline()
			} else if tt.cancelParent {
				cancelParent()
			}
			factoryCalls := 0
			ctx := parent
			if !tt.aggregateBudget {
				ctx = withWorkspaceProcessScanBudget(parent, time.Second,
					func(parent context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
						factoryCalls++
						if factoryCalls == 1 && !tt.cancelParent {
							return context.WithDeadline(parent, time.Time{})
						}
						return context.WithCancel(parent)
					})
			}
			scratchScan := func(ctx context.Context, _ string) ([]int, error) {
				wantContextErr := context.DeadlineExceeded
				if tt.cancelParent {
					wantContextErr = context.Canceled
				}
				if !errors.Is(ctx.Err(), wantContextErr) {
					t.Fatalf("scratch scan context error = %v, want %v", ctx.Err(), wantContextErr)
				}
				if tt.returnScratchErr {
					return []int{scratchPID}, ctx.Err()
				}
				// Model a completed scan winning the same boundary at which its
				// budget expires. Its result is concrete progress.
				return []int{scratchPID}, nil
			}
			cwdScan := func(ctx context.Context, _ string) ([]int, error) {
				if tt.aggregateBudget {
					return nil, ctx.Err()
				}
				if tt.cancelParent {
					return []int{cwdPID}, ctx.Err()
				}
				if err := ctx.Err(); err != nil {
					t.Fatalf("cwd scan inherited prior stage deadline: %v", err)
				}
				return []int{cwdPID}, nil
			}

			pids, err := workspaceProcessIDsWithScanners(ctx, "/workspace", scratchScan, cwdScan)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if !reflect.DeepEqual(pids, tt.wantPIDs) {
				t.Fatalf("partial process IDs = %v, want %v", pids, tt.wantPIDs)
			}
			if factoryCalls != tt.wantFactoryCalls {
				t.Fatalf("scan context factory calls = %d, want %d", factoryCalls, tt.wantFactoryCalls)
			}
		})
	}
}

func TestWorkspaceScanInheritedPipeHelper(t *testing.T) {
	mode := os.Getenv("DETENT_TEST_INHERITED_PIPE_HELPER")
	if mode == "" {
		return
	}
	if _, err := os.Stdout.WriteString("observed"); err != nil {
		os.Exit(2)
	}
	holder := exec.Command("sleep", "60")
	holder.Stdout = os.Stdout
	holder.Stderr = os.Stderr
	holder.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := holder.Start(); err != nil {
		os.Exit(3)
	}
	pipe := os.NewFile(3, "pidpipe")
	if _, err := fmt.Fprintf(pipe, "%d\n", holder.Process.Pid); err != nil {
		_ = syscall.Kill(holder.Process.Pid, syscall.SIGKILL)
		os.Exit(4)
	}
	_ = pipe.Close()
	if mode == "wait" {
		_ = holder.Wait()
	}
	os.Exit(0)
}

func TestWorkspaceScanOutputCancellationWithInheritedPipes(t *testing.T) {
	for _, mode := range []string{"wait", "exit"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()
			if err := reader.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorkspaceScanInheritedPipeHelper$")
			cmd.Env = append(os.Environ(), "DETENT_TEST_INHERITED_PIPE_HELPER="+mode, "GOCOVERDIR="+t.TempDir())
			cmd.ExtraFiles = []*os.File{writer}
			done := make(chan error, 1)
			go func() {
				_, err := workspaceScanOutput(ctx, cmd)
				done <- err
			}()
			line, err := bufio.NewReader(reader).ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(line))
			if err != nil {
				t.Fatal(err)
			}
			received := false
			defer func() {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				if !received {
					<-done
				}
			}()
			cancel()
			select {
			case err := <-done:
				received = true
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("scan error = %v, want context cancellation", err)
				}
				if !strings.Contains(err.Error(), "output_bytes=unknown") {
					t.Fatalf("pending pipe drain must not report zero output: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("scan cancellation waited for inherited pipes to close")
			}
			if err := syscall.Kill(pid, 0); err != nil {
				t.Fatalf("pipe holder exited before test released it: %v", err)
			}
		})
	}
}

func TestHookDiscoveryDoesNotExhaustRetirementBudget(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial=%t", partial), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithTimeout(t.Context(), 6*time.Second)
				defer cancel()
				ctx := (&Lifetime{}).withOwner(parent, "fixture")
				const pid = 999
				discovered := false
				wantSignals := []syscall.Signal{syscall.SIGTERM}
				if partial {
					wantSignals = append(wantSignals, syscall.SIGKILL)
				}
				scan := func(ctx context.Context, _ string) ([]int, error) {
					if !discovered {
						discovered = true
						<-ctx.Done()
						if partial {
							return []int{pid}, ctx.Err()
						}
					}
					return []int{pid}, nil
				}
				var signals []syscall.Signal
				signal := func(target int, signal syscall.Signal) error {
					if target != pid {
						t.Fatalf("signaled unexpected PID %d", target)
					}
					signals = append(signals, signal)
					return nil
				}
				wait := func(ctx context.Context, _ string, _ time.Duration, _ Scanner) ([]int, error) {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					if partial && len(signals) == 1 {
						return []int{pid}, nil
					}
					return nil, nil
				}
				n, err := reapProcessesWithWait(ctx, t.TempDir(), defaultProcessTerminationGrace, scan, signal, wait)
				if n != 1 || !reflect.DeepEqual(signals, wantSignals) || partial && !errors.Is(err, context.DeadlineExceeded) || !partial && err != nil {
					t.Fatalf("retirement after discovery expiry: signals=%v count=%d error=%v", signals, n, err)
				}
			})
		})
	}
}

func TestHookRetirementEscalatesKnownPIDWhenRefreshTimesOut(t *testing.T) {
	ctx := (&Lifetime{}).withOwner(t.Context(), "fixture")
	const pid = 999
	scan := func(ctx context.Context, _ string) ([]int, error) {
		if ctx.Value(refreshHookProcessesKey{}) != nil {
			return []int{pid}, context.DeadlineExceeded
		}
		return []int{pid}, nil
	}
	var signals []syscall.Signal
	n, err := reapProcessesWithWait(ctx, t.TempDir(), defaultProcessTerminationGrace, scan, func(target int, sig syscall.Signal) error {
		if target != pid {
			t.Fatalf("signaled unexpected PID %d", target)
		}
		signals = append(signals, sig)
		return nil
	}, func(context.Context, string, time.Duration, Scanner) ([]int, error) {
		return []int{pid}, nil
	})
	if n != 1 || !reflect.DeepEqual(signals, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("retirement after incomplete refresh: signals=%v count=%d error=%v", signals, n, err)
	}
}

func TestHookQuarantineDeadlineBoundsOwnerLockWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := &Owner{lock: make(chan struct{}, 1)}
		owner.lock <- struct{}{}
		registry := &Registry{hooks: map[string]map[*Owner]struct{}{"/workspace": {owner: {}}}}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := registry.StopBounded(ctx, "/workspace"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("quarantine did not respect the owner deadline: %v", err)
		}
	})
}

func TestParseLsofCwdProcessIDs(t *testing.T) {
	t.Parallel()
	root := filepath.Join(string(filepath.Separator), "ws", "detent-issue-1")
	output := strings.Join([]string{
		"p101", "n" + root,
		"p102", "n" + filepath.Join(root, "nested directory"),
		"p103", "n" + root + "-other",
		"p104", "n" + filepath.Join(root, "sub") + " (deleted)",
		"p105", "n/tmp/elsewhere",
		"p101", "n" + root,
		"p0", "n" + root,
	}, "\n")
	got := parseLsofCwdProcessIDs(output, root)
	want := []int{101, 102, 104}
	if len(got) != len(want) {
		t.Fatalf("pids = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("pids = %v, want %v", got, want)
		}
	}
}

func TestHookSignalsRequireIdentityAndWorkspace(t *testing.T) {
	const root = "/workspaces/example"
	for _, tt := range []struct {
		name, owner, workspace, marker              string
		reuseBeforeTerm, reuseAfterTerm, loseMarker bool
		want                                        []syscall.Signal
	}{
		{name: "term then kill", owner: "first", workspace: root, marker: "first", want: []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}},
		{name: "marker lost after TERM", owner: "first", workspace: root, marker: "first", loseMarker: true, want: []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}},
		{name: "different attempt same directory", owner: "first", workspace: root, marker: "second"},
		{name: "marker outside workspace", owner: "first", workspace: "/workspaces/another", marker: "first"},
		{name: "out of process manager", owner: "first", workspace: root},
		{name: "cwd alone never authorizes signal"},
		{name: "ordinary reaper protects hook", workspace: root, marker: "active"},
		{name: "PID reused before TERM", owner: "first", workspace: root, marker: "first", reuseBeforeTerm: true},
		{name: "PID reused after TERM", owner: "first", workspace: root, marker: "first", reuseAfterTerm: true, want: []syscall.Signal{syscall.SIGTERM}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tt.owner != "" {
					ctx = context.WithValue(ctx, hookOwnerKey{}, tt.owner)
				}
				start := "start-1"
				active := true
				termSent := false
				scan := func(context.Context, string) ([]int, error) {
					if active && (!tt.loseMarker || !termSent) {
						return []int{12345}, nil
					}
					return nil, nil
				}
				var signals []syscall.Signal
				identityReads := 0
				environment := func(int) ([]string, error) {
					env := []string{"DETENT_WORKSPACE=" + tt.workspace}
					if tt.marker != "" && (!tt.loseMarker || !termSent) {
						env = append(env, HookOwnerKey+"="+tt.marker)
					}
					return env, nil
				}
				signal := func(_ int, sig syscall.Signal) error {
					signals = append(signals, sig)
					termSent = true
					if tt.reuseAfterTerm {
						start = "start-2"
					}
					if sig == syscall.SIGKILL {
						active = false
					}
					return nil
				}
				_, err := reapVerifiedProcesses(ctx, root, time.Second, scan, func(int) (string, error) {
					identityReads++
					if tt.reuseBeforeTerm && identityReads == 3 {
						start = "start-2"
					}
					if !active {
						return "", procstart.ErrNotRunning
					}
					return start, nil
				}, environment, signal)
				if err != nil || !reflect.DeepEqual(signals, tt.want) {
					t.Fatalf("signals = %v, error = %v, want %v", signals, err, tt.want)
				}
			})
		})
	}
}

func TestReapGivesNewHookChildTerminationGrace(t *testing.T) {
	const parent, child = 12001, 12002
	type sentSignal struct {
		pid    int
		signal syscall.Signal
	}
	var signals []sentSignal
	waits := [][]int{{parent, child}, {child}, nil}
	_, err := reapProcessesWithWait(t.Context(), "/workspace", time.Second, func(context.Context, string) ([]int, error) { return []int{parent}, nil }, func(pid int, sig syscall.Signal) error {
		signals = append(signals, sentSignal{pid, sig})
		return nil
	}, func(context.Context, string, time.Duration, Scanner) ([]int, error) {
		next := waits[0]
		waits = waits[1:]
		return next, nil
	})
	want := []sentSignal{{parent, syscall.SIGTERM}, {child, syscall.SIGTERM}, {parent, syscall.SIGKILL}, {child, syscall.SIGKILL}}
	if err != nil || !reflect.DeepEqual(signals, want) {
		t.Fatalf("signals %v, error %v, want %v", signals, err, want)
	}
}

func TestReapProcessesExpiredParentContextCompletesBoundedCleanup(t *testing.T) {
	const processID = 2081099
	for _, tc := range []struct {
		name     string
		canceled bool
		hook     bool
	}{
		{name: "expired deadline non-hook"},
		{name: "canceled parent non-hook", canceled: true},
		{name: "expired deadline hook", hook: true},
		{name: "canceled parent hook", canceled: true, hook: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var parent context.Context
			var cancel context.CancelFunc
			if tc.canceled {
				parent, cancel = context.WithCancel(t.Context())
				cancel()
			} else {
				parent, cancel = context.WithDeadline(t.Context(), time.Time{})
				defer cancel()
			}
			ctx := parent
			if tc.hook {
				ctx = (&Lifetime{}).withOwner(parent, "fixture")
			}
			var signals []syscall.Signal
			var scanDeadline, waitDeadline time.Time
			started := time.Now()
			minNonHookBudget := 4 * max(2*time.Second, MinimumProcessScanTimeout)
			checkBudget := func(label string, targetCtx context.Context) (time.Time, error) {
				deadline, hasDeadline := targetCtx.Deadline()
				if !hasDeadline {
					return time.Time{}, fmt.Errorf("%s context missing bounded deadline", label)
				}
				budget := deadline.Sub(started)
				if tc.hook {
					if budget > hookCleanupTimeout+time.Second {
						return time.Time{}, fmt.Errorf("%s hook budget = %v, want <= %v", label, budget, hookCleanupTimeout)
					}
					return deadline, nil
				}
				if MinimumProcessScanTimeout < 2*time.Minute {
					return time.Time{}, fmt.Errorf("MinimumProcessScanTimeout = %v, want >= 2m", MinimumProcessScanTimeout)
				}
				if budget < minNonHookBudget-time.Second || budget > minNonHookBudget+time.Second {
					return time.Time{}, fmt.Errorf("%s non-hook budget = %v, want ~%v", label, budget, minNonHookBudget)
				}
				return deadline, nil
			}
			scan := func(scanCtx context.Context, _ string) ([]int, error) {
				if err := scanCtx.Err(); err != nil {
					return nil, err
				}
				var err error
				scanDeadline, err = checkBudget("scan", scanCtx)
				if err != nil {
					return nil, err
				}
				return []int{processID}, nil
			}
			signal := func(pid int, sig syscall.Signal) error {
				if pid != processID {
					t.Fatalf("signal pid = %d, want %d", pid, processID)
				}
				signals = append(signals, sig)
				return nil
			}
			wait := func(waitCtx context.Context, _ string, _ time.Duration, _ Scanner) ([]int, error) {
				if err := waitCtx.Err(); err != nil {
					return nil, err
				}
				var err error
				waitDeadline, err = checkBudget("wait", waitCtx)
				if err != nil {
					return nil, err
				}
				return nil, nil
			}
			reaped, err := reapProcessesWithWait(ctx, "/workspace", time.Second, scan, signal, wait)
			if err != nil || reaped != 1 || !reflect.DeepEqual(signals, []syscall.Signal{syscall.SIGTERM}) {
				t.Fatalf("reaped=%d signals=%v err=%v, want 1 [SIGTERM] nil", reaped, signals, err)
			}
			if !tc.hook && !scanDeadline.Equal(waitDeadline) {
				t.Fatalf("non-hook discovery deadline %v != wait deadline %v, want one shared deadline", scanDeadline, waitDeadline)
			}
		})
	}
}

func TestReapVerifiedProcessesSkipsUnreadableEnvironmentPermissionErrors(t *testing.T) {
	root := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		envErr  error
		wantErr error
	}{
		{name: "permission denied", envErr: os.ErrPermission},
		{name: "eacces", envErr: syscall.EACCES},
		{name: "eperm", envErr: syscall.EPERM},
		{name: "not exist", envErr: os.ErrNotExist},
		{name: "esrch", envErr: syscall.ESRCH},
		{name: "io error still fails", envErr: syscall.EIO, wantErr: syscall.EIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), hookOwnerKey{}, "hook-owner-1")
			scan := func(context.Context, string) ([]int, error) {
				return []int{42424}, nil
			}
			identity := func(int) (string, error) {
				return "start-1", nil
			}
			environment := func(int) ([]string, error) {
				return nil, tc.envErr
			}
			var signaled bool
			signal := func(int, syscall.Signal) error {
				signaled = true
				return nil
			}
			reaped, err := reapVerifiedProcesses(ctx, root, time.Second, scan, identity, environment, signal)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || reaped != 0 || signaled {
				t.Fatalf("reaped=%d signaled=%v err=%v, want 0 false nil", reaped, signaled, err)
			}
		})
	}
}
