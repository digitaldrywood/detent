//go:build !windows

package claudecode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runner"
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
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 30 & wait")
		err := VerifySandboxCommand(ctx, cmd, settings)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("VerifySandboxCommand() error = %v, want context.DeadlineExceeded", err)
		}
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
		backend := newTestBackend(t, Options{
			IsolationPolicy: func() (isolation.Policy, error) {
				return isolation.Policy{Tier: isolation.Sandbox, WritableRoots: []string{workspace}}, nil
			},
			CommandFactoryWithArgs: func(ctx context.Context, _ []string) *exec.Cmd {
				return exec.CommandContext(ctx, "sh", "-c", "IFS= read -r _ && sleep 30")
			},
		})
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err := backend.RunTurn(ctx, runner.AgentTurnRequest{
			Workspace: workspace,
			TempDir:   t.TempDir(),
			Prompt:    "test prompt",
		}, nil)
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
