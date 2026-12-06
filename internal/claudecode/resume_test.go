package claudecode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/workspace"
)

const resumeVerifyHelperEnv = "CLAUDECODE_RESUME_VERIFY_HELPER"

func TestAgentBackendVerifyResume(t *testing.T) {
	t.Parallel()

	const syntheticSessionID = "11111111-1111-4111-8111-111111111111"

	tests := []struct {
		name         string
		sessionID    string
		mode         string
		wantErr      error
		wantContains string
		wantCalled   bool
	}{
		{
			name:       "empty session id",
			sessionID:  "   ",
			wantErr:    runner.ErrAgentResumeUnsupported,
			wantCalled: false,
		},
		{
			name:       "usable synthetic session",
			sessionID:  syntheticSessionID,
			mode:       "usable",
			wantCalled: true,
		},
		{
			name:         "unavailable transcript",
			sessionID:    syntheticSessionID,
			mode:         "missing",
			wantErr:      ErrResumeUnavailable,
			wantContains: "resume_target_not_found",
			wantCalled:   true,
		},
		{
			name:       "premature eof",
			sessionID:  syntheticSessionID,
			mode:       "eof",
			wantErr:    ErrResumeUnavailable,
			wantCalled: true,
		},
		{
			name:       "invalid json response",
			sessionID:  syntheticSessionID,
			mode:       "invalid_json",
			wantErr:    ErrResumeUnavailable,
			wantCalled: true,
		},
		{
			name:       "control response error",
			sessionID:  syntheticSessionID,
			mode:       "control_error",
			wantErr:    ErrResumeUnavailable,
			wantCalled: true,
		},
		{
			name:       "oversized control response",
			sessionID:  syntheticSessionID,
			mode:       "oversized",
			wantErr:    bufio.ErrBufferFull,
			wantCalled: true,
		},
		{
			name:         "post-handshake rejection with zero exit",
			sessionID:    syntheticSessionID,
			mode:         "post_init_reject_zero",
			wantErr:      ErrResumeUnavailable,
			wantContains: "resume_target_not_found",
			wantCalled:   true,
		},
		{
			name:         "post-handshake rejection with nonzero exit",
			sessionID:    syntheticSessionID,
			mode:         "post_init_reject_nonzero",
			wantErr:      ErrResumeUnavailable,
			wantContains: "resume_target_not_found",
			wantCalled:   true,
		},
		{
			name:       "post-handshake oversized terminal output",
			sessionID:  syntheticSessionID,
			mode:       "post_init_oversized",
			wantErr:    bufio.ErrBufferFull,
			wantCalled: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ws := t.TempDir()
			tempDir := t.TempDir()
			coverDir := t.TempDir()
			recordPath := filepath.Join(t.TempDir(), "record.json")
			var gotArgs []string
			called := false

			backend := newTestBackend(t, Options{
				CommandFactoryWithArgs: func(ctx context.Context, args []string) *exec.Cmd {
					called = true
					gotArgs = append([]string(nil), args...)
					cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestClaudeResumeVerifyHelper$", "--")
					cmd.Args = append(cmd.Args, args...)
					cmd.Env = append(os.Environ(),
						resumeVerifyHelperEnv+"="+test.mode,
						"CLAUDECODE_RESUME_RECORD="+recordPath,
						"GOCOVERDIR="+coverDir,
					)
					return cmd
				},
			})

			err := backend.VerifyResume(t.Context(), runner.AgentProcessRequest{
				Workspace: ws,
				TempDir:   tempDir,
				Environment: procgroup.Environment{
					Variables: map[string]string{"CLAUDE_CONFIG_DIR": filepath.Join(tempDir, "claude-config")},
				},
			}, runner.AgentResume{SessionID: test.sessionID})

			if called != test.wantCalled {
				t.Fatalf("command called = %t, want %t (err=%v)", called, test.wantCalled, err)
			}
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("VerifyResume() error = %v, want %v", err, test.wantErr)
				}
				if test.wantContains != "" && !strings.Contains(err.Error(), test.wantContains) {
					t.Fatalf("VerifyResume() error = %q, want substring %q", err.Error(), test.wantContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("VerifyResume() unexpected error = %v", err)
			}
			for _, wantFlag := range []string{"-p", "--output-format", "stream-json", "--verbose", "--input-format", "stream-json", "--resume", syntheticSessionID, "--permission-mode", "plan", "--safe-mode", "--strict-mcp-config", "--disable-slash-commands", "--no-chrome"} {
				if !slices.Contains(gotArgs, wantFlag) {
					t.Fatalf("argv %v missing %q", gotArgs, wantFlag)
				}
			}
			raw, err := os.ReadFile(recordPath)
			if err != nil {
				t.Fatalf("read helper record: %v", err)
			}
			var recorded struct {
				CWD             string   `json:"cwd"`
				ClaudeConfigDir string   `json:"claude_config_dir"`
				Subtypes        []string `json:"subtypes"`
				SawUserMessage  bool     `json:"saw_user_message"`
			}
			if err := json.Unmarshal(raw, &recorded); err != nil {
				t.Fatalf("decode helper record: %v", err)
			}
			if canonicalPath(t, recorded.CWD) != canonicalPath(t, ws) {
				t.Fatalf("helper cwd = %q, want %q", recorded.CWD, ws)
			}
			if recorded.ClaudeConfigDir != filepath.Join(tempDir, "claude-config") {
				t.Fatalf("CLAUDE_CONFIG_DIR = %q, want %q", recorded.ClaudeConfigDir, filepath.Join(tempDir, "claude-config"))
			}
			if !slices.Equal(recorded.Subtypes, []string{"initialize"}) || recorded.SawUserMessage {
				t.Fatalf("unexpected handshake record: %+v", recorded)
			}
		})
	}
}

type closedPipeWriter struct{}

func (closedPipeWriter) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func TestVerifyControlHandshakeClosedStdinPreservesRejection(t *testing.T) {
	t.Parallel()

	rejection := `{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["No conversation found with session ID: 11111111-1111-4111-8111-111111111111"],"startup_failure_reason":"resume_target_not_found"}` + "\n"

	tests := []struct {
		name         string
		stdout       string
		settings     map[string]any
		subtypes     []string
		wantErr      error
		wantContains string
	}{
		{
			name:         "native resume preserves rejection when stdin closes first",
			stdout:       rejection,
			subtypes:     []string{"initialize"},
			wantErr:      ErrResumeUnavailable,
			wantContains: "resume_target_not_found",
		},
		{
			name:         "sandbox resume preserves rejection when stdin closes first",
			stdout:       rejection,
			settings:     map[string]any{"sandbox": map[string]any{"enabled": true}},
			subtypes:     []string{"initialize", "get_settings"},
			wantErr:      ErrResumeUnavailable,
			wantContains: "resume_target_not_found",
		},
		{
			name:     "closed stdin without rejection returns write error",
			stdout:   "",
			subtypes: []string{"initialize"},
			wantErr:  io.ErrClosedPipe,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			reader := bufio.NewReaderSize(strings.NewReader(test.stdout), maxControlHandshakeLineBytes)
			err := verifyControlHandshake(closedPipeWriter{}, reader, test.subtypes, test.settings)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("verifyControlHandshake() error = %v, want %v", err, test.wantErr)
			}
			if test.wantContains != "" && !strings.Contains(err.Error(), test.wantContains) {
				t.Fatalf("verifyControlHandshake() error = %q, want substring %q", err.Error(), test.wantContains)
			}
		})
	}
}

func TestAgentBackendVerifyResumeSandboxIsolation(t *testing.T) {
	t.Parallel()

	const syntheticSessionID = "22222222-2222-4222-8222-222222222222"

	for _, test := range []struct {
		name    string
		mode    string
		wantErr error
	}{
		{name: "effective sandbox matches", mode: "sandbox_ok"},
		{name: "weakened sandbox rejected", mode: "sandbox_weak", wantErr: errors.New("rejected")},
		{name: "missing transcript under sandbox", mode: "missing", wantErr: ErrResumeUnavailable},
		{name: "oversized response under sandbox", mode: "oversized", wantErr: bufio.ErrBufferFull},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ws := t.TempDir()
			tempDir := t.TempDir()
			coverDir := t.TempDir()
			var gotArgs []string
			backend := newTestBackend(t, Options{
				IsolationPolicy: func() (isolation.Policy, error) {
					return isolation.Policy{Tier: isolation.Sandbox}, nil
				},
				CommandFactoryWithArgs: func(ctx context.Context, args []string) *exec.Cmd {
					gotArgs = append([]string(nil), args...)
					cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestClaudeResumeVerifyHelper$", "--")
					cmd.Args = append(cmd.Args, args...)
					cmd.Env = append(os.Environ(),
						resumeVerifyHelperEnv+"="+test.mode,
						"GOCOVERDIR="+coverDir,
					)
					return cmd
				},
			})

			err := backend.VerifyResume(t.Context(), runner.AgentProcessRequest{
				Workspace: ws,
				TempDir:   tempDir,
			}, runner.AgentResume{SessionID: syntheticSessionID})
			if (err != nil) != (test.wantErr != nil) {
				t.Fatalf("VerifyResume() error = %v, wantErr = %v", err, test.wantErr)
			}
			if (errors.Is(test.wantErr, bufio.ErrBufferFull) || errors.Is(test.wantErr, ErrResumeUnavailable)) && !errors.Is(err, test.wantErr) {
				t.Fatalf("VerifyResume() error = %v, want %v", err, test.wantErr)
			}
			inputFormatCount := 0
			for _, arg := range gotArgs {
				if arg == "--input-format" {
					inputFormatCount++
				}
			}
			if inputFormatCount != 1 {
				t.Fatalf("--input-format occurrences = %d in %v, want 1", inputFormatCount, gotArgs)
			}
			if !slices.Contains(gotArgs, "--setting-sources") || !slices.Contains(gotArgs, "--settings") {
				t.Fatalf("sandbox args missing settings flags: %v", gotArgs)
			}
		})
	}
}

func TestAgentBackendVerifyResumeAttemptFencing(t *testing.T) {
	t.Parallel()

	const syntheticSessionID = "33333333-3333-4333-8333-333333333333"

	for _, test := range []struct {
		name            string
		mode            string
		reapFail        bool
		holdStdout      bool
		holdStderr      bool
		wantErr         error
		wantNotErr      error
		wantFinishedErr error
	}{
		{
			name: "tracks authorized launch",
			mode: "usable",
		},
		{
			name:    "missing transcript reports clean reap",
			mode:    "missing",
			wantErr: ErrResumeUnavailable,
		},
		{
			name:            "usable session preserves reap failure with held stderr",
			mode:            "usable",
			reapFail:        true,
			holdStderr:      true,
			wantErr:         runner.ErrWorkerProcessReap,
			wantNotErr:      ErrResumeUnavailable,
			wantFinishedErr: runner.ErrWorkerProcessReap,
		},
		{
			name:            "usable session preserves reap failure with held stdout",
			mode:            "usable",
			reapFail:        true,
			holdStdout:      true,
			holdStderr:      true,
			wantErr:         runner.ErrWorkerProcessReap,
			wantNotErr:      ErrResumeUnavailable,
			wantFinishedErr: runner.ErrWorkerProcessReap,
		},
		{
			name:            "missing transcript preserves reap failure with held stderr",
			mode:            "missing",
			reapFail:        true,
			holdStderr:      true,
			wantErr:         runner.ErrWorkerProcessReap,
			wantFinishedErr: runner.ErrWorkerProcessReap,
		},
		{
			name:            "post-handshake rejection preserves reap failure with held stdout",
			mode:            "post_init_reject_zero",
			reapFail:        true,
			holdStdout:      true,
			holdStderr:      true,
			wantErr:         runner.ErrWorkerProcessReap,
			wantFinishedErr: runner.ErrWorkerProcessReap,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ws := t.TempDir()
			coverDir := t.TempDir()
			var started, finished int
			var finishedErr error
			var launchedCmd *exec.Cmd
			ctx := workspace.WithAttemptWorkspace(t.Context(), workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"})
			ctx = workspace.WithValidationProcessOwner(ctx, func(context.Context, workspace.Info, workspace.Issue, string) (workspace.ValidationProcess, error) {
				return &fakeValidationProcess{
					onStarted: func(procgroup.Identity) error {
						started++
						if launchedCmd != nil {
							if test.holdStdout {
								holdPipeWriter(t, launchedCmd.Stdout)
							}
							if test.holdStderr {
								holdPipeWriter(t, launchedCmd.Stderr)
							}
						}
						return nil
					},
					onFinished: func(err error) error {
						finished++
						finishedErr = err
						return nil
					},
				}, nil
			})
			backend := newTestBackend(t, Options{
				CommandFactoryWithArgs: func(ctx context.Context, args []string) *exec.Cmd {
					cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestClaudeResumeVerifyHelper$", "--")
					cmd.Args = append(cmd.Args, args...)
					cmd.Env = append(os.Environ(), resumeVerifyHelperEnv+"="+test.mode, "GOCOVERDIR="+coverDir)
					launchedCmd = cmd
					return cmd
				},
			})
			if test.reapFail {
				backend.waitAndCleanup = func(waitCtx context.Context, cmd *exec.Cmd, groupID int, startedAt time.Time) error {
					return errors.Join(waitAndCleanup(waitCtx, cmd, groupID, startedAt), runner.ErrWorkerProcessReap)
				}
			}
			err := backend.VerifyResume(ctx, runner.AgentProcessRequest{Workspace: ws, TempDir: t.TempDir()}, runner.AgentResume{SessionID: syntheticSessionID})
			if test.wantErr == nil {
				if err != nil {
					t.Fatalf("VerifyResume() error = %v", err)
				}
			} else if !errors.Is(err, test.wantErr) {
				t.Fatalf("VerifyResume() error = %v, want %v", err, test.wantErr)
			}
			if test.wantNotErr != nil && errors.Is(err, test.wantNotErr) {
				t.Fatalf("VerifyResume() error = %v, must not wrap %v", err, test.wantNotErr)
			}
			if started != 1 || finished != 1 {
				t.Fatalf("fenced process owner calls started=%d finished=%d, want 1/1", started, finished)
			}
			if test.wantFinishedErr == nil {
				if finishedErr != nil {
					t.Fatalf("Finished cleanupErr = %v, want nil", finishedErr)
				}
			} else if !errors.Is(finishedErr, test.wantFinishedErr) {
				t.Fatalf("Finished cleanupErr = %v, want %v", finishedErr, test.wantFinishedErr)
			}
		})
	}

	t.Run("fails closed without owner", func(t *testing.T) {
		t.Parallel()
		ws := t.TempDir()
		coverDir := t.TempDir()
		ctx := workspace.WithAttemptWorkspace(t.Context(), workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"})
		backend := newTestBackend(t, Options{
			CommandFactoryWithArgs: func(ctx context.Context, args []string) *exec.Cmd {
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestClaudeResumeVerifyHelper$", "--")
				cmd.Args = append(cmd.Args, args...)
				cmd.Env = append(os.Environ(), resumeVerifyHelperEnv+"=usable", "GOCOVERDIR="+coverDir)
				return cmd
			},
		})
		err := backend.VerifyResume(ctx, runner.AgentProcessRequest{Workspace: ws, TempDir: t.TempDir()}, runner.AgentResume{SessionID: syntheticSessionID})
		if !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
			t.Fatalf("VerifyResume() error = %v, want ErrExecutionAuthorityUnavailable", err)
		}
	})
}

func TestAgentBackendVerifyResumeCancelsHangingProcess(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	coverDir := t.TempDir()
	readyPath := filepath.Join(t.TempDir(), "ready")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var launchedCmd *exec.Cmd
	var finished int
	ctx = workspace.WithAttemptWorkspace(ctx, workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"})
	ctx = workspace.WithValidationProcessOwner(ctx, func(context.Context, workspace.Info, workspace.Issue, string) (workspace.ValidationProcess, error) {
		return &fakeValidationProcess{
			onStarted: func(procgroup.Identity) error {
				if launchedCmd != nil {
					holdPipeWriter(t, launchedCmd.Stdout)
					holdPipeWriter(t, launchedCmd.Stderr)
				}
				return nil
			},
			onFinished: func(error) error {
				finished++
				return nil
			},
		}, nil
	})

	backend := newTestBackend(t, Options{
		CommandFactoryWithArgs: func(cmdCtx context.Context, args []string) *exec.Cmd {
			cmd := exec.CommandContext(cmdCtx, os.Args[0], "-test.run=^TestClaudeResumeVerifyHelper$", "--")
			cmd.Args = append(cmd.Args, args...)
			cmd.Env = append(os.Environ(),
				resumeVerifyHelperEnv+"=hang",
				"CLAUDECODE_RESUME_READY="+readyPath,
				"GOCOVERDIR="+coverDir,
			)
			launchedCmd = cmd
			return cmd
		},
	})

	done := make(chan error, 1)
	go func() {
		done <- backend.VerifyResume(ctx, runner.AgentProcessRequest{Workspace: ws, TempDir: t.TempDir()}, runner.AgentResume{SessionID: "44444444-4444-4444-8444-444444444444"})
	}()

	for {
		if _, err := os.Stat(readyPath); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("VerifyResume() returned early before cancel: %v", err)
		case <-t.Context().Done():
			t.Fatal("timed out waiting for helper readiness")
		default:
		}
	}
	cancel()
	err := <-done
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("VerifyResume() error = %v, want context.Canceled", err)
	}
	if finished != 1 {
		t.Fatalf("fenced process Finished calls = %d, want 1", finished)
	}
}

type fakeValidationProcess struct {
	onStarted  func(procgroup.Identity) error
	onFinished func(error) error
}

func (f *fakeValidationProcess) Started(_ context.Context, identity procgroup.Identity) error {
	if f.onStarted != nil {
		return f.onStarted(identity)
	}
	return nil
}

func (f *fakeValidationProcess) Finished(_ context.Context, _ gate.CommandResult, err error) error {
	if f.onFinished != nil {
		return f.onFinished(err)
	}
	return nil
}

func TestClaudeResumeVerifyHelper(t *testing.T) {
	mode := os.Getenv(resumeVerifyHelperEnv)
	if mode == "" {
		return
	}
	if mode == "hang" {
		if ready := os.Getenv("CLAUDECODE_RESUME_READY"); ready != "" {
			_ = os.WriteFile(ready, []byte("ready"), 0o600)
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
		select {}
	}
	if mode == "missing" {
		fmt.Fprintln(os.Stdout, `{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["No conversation found with session ID: 11111111-1111-4111-8111-111111111111"],"startup_failure_reason":"resume_target_not_found"}`)
		fmt.Fprintln(os.Stderr, "No conversation found with session ID: 11111111-1111-4111-8111-111111111111")
		os.Exit(1)
	}
	if mode == "eof" {
		os.Exit(0)
	}
	if mode == "invalid_json" {
		fmt.Fprintln(os.Stdout, "not-json")
		os.Exit(1)
	}
	if mode == "oversized" {
		fmt.Fprintln(os.Stdout, strings.Repeat("x", maxControlHandshakeLineBytes+64))
		os.Exit(0)
	}

	args := argsAfterDashDash(os.Args)
	var settingsJSON string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--settings" {
			settingsJSON = args[i+1]
		}
	}

	var subtypes []string
	sawUser := false
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var msg struct {
			Type      string `json:"type"`
			RequestID string `json:"request_id"`
			Request   struct {
				Subtype string `json:"subtype"`
			} `json:"request"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			continue
		}
		if msg.Type == "user" {
			sawUser = true
			continue
		}
		if msg.Type != "control_request" {
			continue
		}
		subtypes = append(subtypes, msg.Request.Subtype)
		if mode == "control_error" {
			fmt.Fprintf(os.Stdout, `{"type":"control_response","response":{"subtype":"error","request_id":%q,"error":"failed"}}`+"\n", msg.RequestID)
			os.Exit(1)
		}
		switch msg.Request.Subtype {
		case "initialize":
			initResp := fmt.Sprintf(`{"type":"control_response","response":{"subtype":"success","request_id":%q,"response":{}}}`+"\n", msg.RequestID)
			switch mode {
			case "post_init_reject_zero":
				rejection := `{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["No conversation found with session ID: 11111111-1111-4111-8111-111111111111"],"startup_failure_reason":"resume_target_not_found"}` + "\n"
				_, _ = os.Stdout.Write([]byte(initResp + rejection))
				os.Exit(0)
			case "post_init_oversized":
				_, _ = os.Stdout.Write([]byte(initResp + strings.Repeat("x", maxControlHandshakeLineBytes+64) + "\n"))
				os.Exit(0)
			default:
				fmt.Fprint(os.Stdout, initResp)
			}
		case "get_settings":
			var effective any = map[string]any{"sandbox": map[string]any{"enabled": false}}
			if mode == "sandbox_ok" && settingsJSON != "" {
				var parsed map[string]any
				if err := json.Unmarshal([]byte(settingsJSON), &parsed); err == nil {
					effective = parsed
				}
			}
			payload, _ := json.Marshal(map[string]any{
				"type": "control_response",
				"response": map[string]any{
					"subtype":    "success",
					"request_id": msg.RequestID,
					"response":   map[string]any{"effective": effective},
				},
			})
			fmt.Fprintln(os.Stdout, string(payload))
		}
	}

	if mode == "post_init_reject_nonzero" {
		fmt.Fprintln(os.Stdout, `{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["No conversation found with session ID: 11111111-1111-4111-8111-111111111111"],"startup_failure_reason":"resume_target_not_found"}`)
		os.Exit(1)
	}

	if recordPath := os.Getenv("CLAUDECODE_RESUME_RECORD"); recordPath != "" {
		cwd, _ := os.Getwd()
		payload, _ := json.Marshal(map[string]any{
			"cwd":               cwd,
			"claude_config_dir": os.Getenv("CLAUDE_CONFIG_DIR"),
			"subtypes":          subtypes,
			"saw_user_message":  sawUser,
		})
		_ = os.WriteFile(recordPath, payload, 0o600)
	}
	os.Exit(0)
}
