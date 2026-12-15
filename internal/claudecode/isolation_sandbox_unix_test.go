//go:build !windows

package claudecode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/testenv"
)

func TestEffectiveIsolationRejectsWeakenedSettings(t *testing.T) {
	expected := sandboxSettings(t)
	for _, change := range []string{"none", "disabled", "unsandboxed", "domains", "sockets", "excluded commands"} {
		t.Run(change, func(t *testing.T) {
			encoded, _ := json.Marshal(expected)
			var effective map[string]any
			if err := json.Unmarshal(encoded, &effective); err != nil {
				t.Fatal(err)
			}
			sandbox := effective["sandbox"].(map[string]any)
			switch change {
			case "disabled":
				sandbox["enabled"] = false
			case "unsandboxed":
				sandbox["allowUnsandboxedCommands"] = true
			case "domains":
				sandbox["network"].(map[string]any)["allowedDomains"] = []any{"example.com"}
			case "sockets":
				sandbox["network"].(map[string]any)["allowAllUnixSockets"] = true
			case "excluded commands":
				sandbox["excludedCommands"] = []any{"curl"}
			}
			if err := VerifyEffectiveIsolation(expected, effective); (err == nil) != (change == "none") {
				t.Fatalf("verification = %v", err)
			}
		})
	}
}

func TestSandboxHandshakeVerifiesBeforePrompt(t *testing.T) {
	settings := sandboxSettings(t)
	for _, valid := range []bool{true, false} {
		expected := settings
		var effective any = settings
		if !valid {
			effective = map[string]any{"sandbox": map[string]any{"enabled": false}}
		}
		init := `{"type":"control_response","response":{"subtype":"success","request_id":"initialize","response":{}}}`
		reply, _ := json.Marshal(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": "get_settings", "response": map[string]any{"effective": effective}}})
		var input bytes.Buffer
		_, err := verifySandboxProcess(t.Context(), &input, strings.NewReader(init+"\n"+string(reply)+"\n"), expected)
		if (err == nil) != valid {
			t.Fatalf("handshake error = %v", err)
		}
		if strings.Contains(input.String(), `"type":"user"`) || !strings.Contains(input.String(), "get_settings") {
			t.Fatalf("unexpected handshake input: %s", input.String())
		}
	}
}

func sandboxSettings(t *testing.T) map[string]any {
	t.Helper()
	settings, err := IsolationSettings(isolation.Policy{Tier: isolation.Sandbox, WritableRoots: []string{t.TempDir()}})

	if err != nil {
		t.Fatal(err)
	}
	return settings
}

func TestAgentBackendToolConnectionSandbox(t *testing.T) {
	for _, test := range []toolConnectionCase{{"sandbox", false, false, isolation.Sandbox}, {"sandbox-read-only", true, false, isolation.Sandbox}, {"sandbox-text-only", true, true, isolation.Sandbox}} {
		t.Run(test.name, func(t *testing.T) { testAgentBackendToolConnection(t, test) })
	}
}

type triggerableDeadlineContext struct {
	context.Context
	done     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	err      error
	deadline time.Time
}

func newTriggerableDeadlineContext(parent context.Context) (*triggerableDeadlineContext, func()) {
	c := &triggerableDeadlineContext{
		Context:  parent,
		done:     make(chan struct{}),
		deadline: time.Now().Add(time.Hour),
	}
	stop := context.AfterFunc(parent, func() {
		c.once.Do(func() {
			c.mu.Lock()
			c.err = parent.Err()
			c.mu.Unlock()
			close(c.done)
		})
	})
	expire := func() {
		stop()
		c.once.Do(func() {
			c.mu.Lock()
			c.err = context.DeadlineExceeded
			c.deadline = time.Now()
			c.mu.Unlock()
			close(c.done)
		})
	}
	return c, expire
}

func (c *triggerableDeadlineContext) Deadline() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deadline, true
}

func (c *triggerableDeadlineContext) Done() <-chan struct{} {
	return c.done
}

func (c *triggerableDeadlineContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func TestSandboxHandshakeSlowProcessDerivesFromCallerContext(t *testing.T) {
	settings := sandboxSettings(t)

	t.Run("slow handshake beyond 15s succeeds under caller context", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			inReader, inWriter := io.Pipe()
			outReader, outWriter := io.Pipe()
			defer inReader.Close()
			defer inWriter.Close()
			defer outReader.Close()
			defer outWriter.Close()

			reply, err := json.Marshal(map[string]any{
				"type": "control_response",
				"response": map[string]any{
					"subtype":    "success",
					"request_id": "get_settings",
					"response":   map[string]any{"effective": settings},
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()

			go func() {
				defer outWriter.Close()
				scanner := bufio.NewScanner(inReader)
				for _, line := range []string{
					`{"type":"control_response","response":{"subtype":"success","request_id":"initialize","response":{}}}`,
					string(reply),
				} {
					if !scanner.Scan() {
						return
					}
					timer := time.NewTimer(20 * time.Second)
					select {
					case <-ctx.Done():
						timer.Stop()
						return
					case <-timer.C:
					}
					if _, err := io.WriteString(outWriter, line+"\n"); err != nil {
						return
					}
				}
			}()

			if _, err := verifySandboxProcess(ctx, inWriter, outReader, settings); err != nil {
				t.Fatalf("verifySandboxProcess() error = %v, want slow handshake to succeed under caller context", err)
			}
		})
	})

	t.Run("caller deadline expiry classifies as startup timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			inReader, inWriter := io.Pipe()
			outReader, outWriter := io.Pipe()
			defer inReader.Close()
			defer inWriter.Close()
			defer outReader.Close()
			defer outWriter.Close()

			go func() {
				_, _ = io.Copy(io.Discard, inReader)
			}()

			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			_, err := verifySandboxProcess(ctx, inWriter, outReader, settings)
			_ = outWriter.Close()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("verifySandboxProcess() error = %v, want context.DeadlineExceeded", err)
			}
			details, ok := ClassifyCapacityError(err, nil, time.Now())
			if !ok || details.Type != backendcapacity.ErrorTypeTransientOverload || details.Kind != backendcapacity.StartupTimeoutKind {
				t.Fatalf("ClassifyCapacityError() = %+v, %v, want transient startup timeout", details, ok)
			}
		})
	})

	t.Run("genuine misisolation is not classified as startup timeout", func(t *testing.T) {
		init := `{"type":"control_response","response":{"subtype":"success","request_id":"initialize","response":{}}}`
		reply, err := json.Marshal(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype":    "success",
				"request_id": "get_settings",
				"response":   map[string]any{"effective": map[string]any{"sandbox": map[string]any{"enabled": false}}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		var input bytes.Buffer
		_, err = verifySandboxProcess(t.Context(), &input, strings.NewReader(init+"\n"+string(reply)+"\n"), settings)
		if err == nil {
			t.Fatal("verifySandboxProcess() = nil, want misisolation error")
		}
		if details, ok := ClassifyCapacityError(err, nil, time.Now()); ok {
			t.Fatalf("ClassifyCapacityError() = %+v, want false for genuine misisolation", details)
		}
	})

	t.Run("VerifySandboxCommand cleans up process group on caller deadline", func(t *testing.T) {
		dir := t.TempDir()
		pidTmp := filepath.Join(dir, "child.pid.tmp")
		pidFile := filepath.Join(dir, "child.pid")
		ctx, expire := newTriggerableDeadlineContext(t.Context())
		defer expire()

		script := fmt.Sprintf("sleep 60 </dev/null >/dev/null 2>&1 & child=$!; printf '%%d\\n' \"$child\" > %q && mv %q %q; wait", pidTmp, pidTmp, pidFile)
		cmd := exec.CommandContext(ctx, "sh", "-c", script)

		done := make(chan error, 1)
		go func() {
			done <- VerifySandboxCommand(ctx, cmd, settings)
		}()

		var childPID int
		testenv.WaitUntil(t, t.Context(), func() error {
			raw, err := os.ReadFile(pidFile)
			if err != nil {
				return err
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil || pid <= 0 {
				return fmt.Errorf("invalid child pid %q: %w", string(raw), err)
			}
			if err := syscall.Kill(pid, 0); err != nil {
				return fmt.Errorf("child pid %d not alive yet: %w", pid, err)
			}
			childPID = pid
			return nil
		})
		t.Cleanup(func() {
			if childPID > 0 {
				_ = syscall.Kill(childPID, syscall.SIGKILL)
			}
		})

		expire()
		err := <-done
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("VerifySandboxCommand() error = %v, want context.DeadlineExceeded", err)
		}
		testenv.WaitUntil(t, t.Context(), func() error {
			killErr := syscall.Kill(childPID, 0)
			if errors.Is(killErr, syscall.ESRCH) {
				return nil
			}
			return fmt.Errorf("descendant pid %d still alive after cancellation (kill err=%v)", childPID, killErr)
		})
	})

	t.Run("pipe closure interrupted by deadline preserves startup timeout classification", func(t *testing.T) {
		for range 32 {
			synctest.Test(t, func(t *testing.T) {
				inReader, inWriter := io.Pipe()
				outReader, outWriter := io.Pipe()
				defer inReader.Close()
				defer inWriter.Close()
				defer outReader.Close()
				defer outWriter.Close()

				go func() {
					_, _ = io.Copy(io.Discard, inReader)
				}()

				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				go func() {
					<-ctx.Done()
					_ = outWriter.Close()
				}()

				_, err := verifySandboxProcess(ctx, inWriter, outReader, settings)
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("verifySandboxProcess() error = %v, want context.DeadlineExceeded", err)
				}
				details, ok := ClassifyCapacityError(err, nil, time.Now())
				if !ok || details.Type != backendcapacity.ErrorTypeTransientOverload || details.Kind != backendcapacity.StartupTimeoutKind {
					t.Fatalf("ClassifyCapacityError() = %+v, %v, want transient startup timeout", details, ok)
				}
			})
		}
	})

	t.Run("custom timeout cause preserves DeadlineExceeded identity", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			inReader, inWriter := io.Pipe()
			outReader, outWriter := io.Pipe()
			defer inReader.Close()
			defer inWriter.Close()
			defer outReader.Close()
			defer outWriter.Close()

			go func() {
				_, _ = io.Copy(io.Discard, inReader)
			}()

			cause := errors.New("provider turn limit elapsed")
			ctx, cancel := context.WithTimeoutCause(t.Context(), time.Second, cause)
			defer cancel()
			go func() {
				<-ctx.Done()
				_ = outWriter.Close()
			}()

			_, err := verifySandboxProcess(ctx, inWriter, outReader, settings)
			if !errors.Is(err, cause) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("verifySandboxProcess() error = %v, want both cause and context.DeadlineExceeded", err)
			}
			details, ok := ClassifyCapacityError(err, nil, time.Now())
			if !ok || details.Type != backendcapacity.ErrorTypeTransientOverload || details.Kind != backendcapacity.StartupTimeoutKind {
				t.Fatalf("ClassifyCapacityError() = %+v, %v, want transient startup timeout", details, ok)
			}
		})
	})

	t.Run("turn caller attributes stalled sandbox handshake expiry to instance", func(t *testing.T) {
		workspace := t.TempDir()
		readyFile := filepath.Join(t.TempDir(), "handshake.ready")
		backend := newTestBackend(t, Options{
			IsolationPolicy: func() (isolation.Policy, error) {
				return isolation.Policy{Tier: isolation.Sandbox, WritableRoots: []string{workspace}}, nil
			},
			CommandFactoryWithArgs: func(ctx context.Context, _ []string) *exec.Cmd {
				return exec.CommandContext(ctx, "sh", "-c", fmt.Sprintf("IFS= read -r _ && : > %q && sleep 60", readyFile))
			},
		})
		ctx, expire := newTriggerableDeadlineContext(t.Context())
		defer expire()
		done := make(chan error, 1)
		go func() {
			_, err := backend.RunTurn(ctx, runner.AgentTurnRequest{
				Workspace: workspace,
				TempDir:   t.TempDir(),
				Prompt:    "test prompt",
			}, nil)
			done <- err
		}()
		testenv.WaitUntil(t, t.Context(), func() error {
			_, err := os.Stat(readyFile)
			return err
		})
		expire()
		err := <-done
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("RunTurn() error = %v, want context.DeadlineExceeded", err)
		}
		details, ok := backend.ClassifyCapacityError(err, nil, time.Now())
		if !ok || details.Type != backendcapacity.ErrorTypeTransientOverload || details.Kind != backendcapacity.StartupTimeoutKind {
			t.Fatalf("ClassifyCapacityError() = %+v, %v, want transient startup timeout", details, ok)
		}
		capErr := backendcapacity.NewError(backendcapacity.Scope{Provider: "claude"}, details, err)
		decision, hasDecision := runner.FailureDecision(capErr)
		if !hasDecision || decision.Outcome != "instance" {
			t.Fatalf("FailureDecision() = (%+v, %v), want instance outcome", decision, hasDecision)
		}
	})

	t.Run("definitive settings mismatch delivered at deadline is not masked as timeout", func(t *testing.T) {
		inReader, inWriter := io.Pipe()
		outReader, outWriter := io.Pipe()
		defer inReader.Close()
		defer inWriter.Close()
		defer outReader.Close()
		defer outWriter.Close()

		go func() {
			scanner := bufio.NewScanner(inReader)
			for scanner.Scan() {
				var req struct {
					RequestID string `json:"request_id"`
				}
				if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
					return
				}
				switch req.RequestID {
				case "initialize":
					_, _ = io.WriteString(outWriter, `{"type":"control_response","response":{"subtype":"success","request_id":"initialize","response":{}}}`+"\n")
				case "get_settings":
					_, _ = io.WriteString(outWriter, `{"type":"control_response","response":{"subtype":"success","request_id":"get_settings","response":{"effective":{"sandbox":{"enabled":false}}}}}`+"\n")
					return
				}
			}
		}()

		ctx := deadlineErrContext{Context: t.Context()}
		_, err := verifySandboxProcess(ctx, inWriter, outReader, settings)
		if err == nil {
			t.Fatal("verifySandboxProcess() error = nil, want definitive settings mismatch")
		}
		if !strings.Contains(err.Error(), "claude effective settings do not enforce runner isolation") {
			t.Fatalf("verifySandboxProcess() error = %v, want settings mismatch", err)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("verifySandboxProcess() masked definitive mismatch as context.DeadlineExceeded: %v", err)
		}
		if details, ok := ClassifyCapacityError(err, nil, time.Now()); ok {
			t.Fatalf("ClassifyCapacityError() = (%+v, true), want false for definitive mismatch", details)
		}
	})
}

type deadlineErrContext struct {
	context.Context
}

func (deadlineErrContext) Err() error { return context.DeadlineExceeded }
