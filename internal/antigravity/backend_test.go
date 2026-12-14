package antigravity

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestProviderKeepalivesDoNotExtendIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lifetime := sessiontimeout.Start(t.Context(), 5*time.Minute, time.Hour, nil)
		defer lifetime.Close()
		records := make(chan scanResult, 4)
		go func() {
			records <- scanResult{record: streamRecord{Event: "init", ConversationID: "session"}}
			for range 2 {
				select {
				case <-lifetime.Context().Done():
					return
				case <-time.After(4 * time.Minute):
				}
				records <- scanResult{record: streamRecord{Event: "keepalive", ConversationID: "session"}}
			}
			records <- scanResult{record: streamRecord{Event: "result", Result: &result{ConversationID: "session", Status: "SUCCESS"}}}
		}()
		backend := &AgentBackend{options: Options{StallTimeout: 5 * time.Minute}}
		state := &turnState{lifetime: lifetime, emit: func(runner.AgentUpdate) error { return nil }}
		err := backend.exchange(lifetime.Context(), records, nil, state)
		if err := lifetime.Result(err); !errors.Is(err, sessiontimeout.ErrIdle) {
			t.Fatalf("idle session result = %v", err)
		}
	})
}

func TestRunTurnStream(t *testing.T) {
	for _, test := range []struct {
		mode      string
		wantError string
		cancel    bool
		reject    bool
		capacity  bool
	}{
		{mode: "success"},
		{mode: "read_only"},
		{mode: "text_only"},
		{mode: "result_response_fallback"},
		{mode: "denied_actions_empty", wantError: "antigravity turn produced no output after denied actions: command", capacity: true},
		{mode: "image_attachment"},
		{mode: "tools"},
		{mode: "tools_image"},
		{mode: "tools_image_invalid"},
		{mode: "error_result", wantError: "antigravity turn ERROR: invalid model selection", capacity: true},
		{mode: "quota_result", wantError: "antigravity turn ERROR: Individual quota reached."},
		{mode: "no_result", wantError: "exited before a result", capacity: true},
		{mode: "no_init", wantError: "outside a conversation", capacity: true},
		{mode: "foreign_step", wantError: "different conversation", capacity: true},
		{mode: "foreign_result", wantError: "result belongs to a different conversation", capacity: true},
		{mode: "malformed", wantError: "invalid Antigravity stream record", capacity: true},
		{mode: "truncated", wantError: "unexpected EOF", capacity: true},
		{mode: "turn_limit", wantError: "session turn limit exceeded"},
		{mode: "max_duration", wantError: "context deadline exceeded"},
		{mode: "unread_prompt", wantError: "context deadline exceeded", capacity: true},
		{mode: "success", wantError: "callback rejected", reject: true},
		{mode: "hang", wantError: "context canceled", cancel: true},
	} {
		t.Run(fmt.Sprintf("%s/%v/%v", test.mode, test.cancel, test.reject), func(t *testing.T) {
			dir := t.TempDir()
			home := t.TempDir()
			fixedNow := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
			var command *exec.Cmd
			backend, err := NewAgentBackend(Options{Home: home, Provider: "google", Effort: "high", Now: func() time.Time { return fixedNow }, CommandFactory: func(ctx context.Context, args []string) *exec.Cmd {
				command = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAntigravityProcess$", "--")
				command.Args = append(command.Args, args...)
				command.Env = append(os.Environ(), "DETENT_ANTIGRAVITY_FIXTURE="+test.mode, "DETENT_ANTIGRAVITY_EXPECTED_HOME="+home, "GOCOVERDIR="+t.TempDir())
				return command
			}})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			req := runner.AgentTurnRequest{Workspace: dir, TempDir: dir, Model: "fixture-model", Prompt: "hello\u2028world", ToolInstructions: "use tools", MaxTurns: 3, Environment: procgroup.Environment{Variables: map[string]string{"DETENT_ANTIGRAVITY_MARKER": "propagated"}}}
			switch test.mode {
			case "read_only":
				req.ReadOnly = true
			case "text_only":
				req.TextOnly = true
			case "image_attachment":
				req.Attachments = []runner.AgentAttachment{
					{Name: "screen.png", MIME: "image/png", Content: []byte("png-bytes")},
					{Name: "../photo.jpg", MIME: "image/jpeg", Content: []byte("jpg-bytes")},
				}
			case "turn_limit":
				req.MaxTurns = 1
			case "max_duration":
				req.MaxDuration = 500 * time.Millisecond
			case "unread_prompt":
				req.Prompt = strings.Repeat("x", 1024*1024)
				req.TurnTimeout = 500 * time.Millisecond
			}
			var updates []runner.AgentUpdate
			var calls []runner.AgentToolCall
			var largePNG []byte
			tools := []runner.AgentTool{{Name: "attach_evidence", Description: "Attach evidence", InputSchema: json.RawMessage(`{"type":"object","properties":{"note":{"type":"string"}}}`)}}
			handle := func(_ context.Context, call runner.AgentToolCall) (runner.AgentToolResult, error) {
				calls = append(calls, call)
				return runner.AgentToolResult{Success: true, Content: `{"status":"evidence-ok"}`}, nil
			}
			switch test.mode {
			case "tools":
			case "tools_image":
				img := image.NewNRGBA(image.Rect(0, 0, 128, 128))
				for y := range 128 {
					for x := range 128 {
						img.SetNRGBA(x, y, color.NRGBA{R: uint8((x*7 + y) % 256), G: uint8((y*13 + x) % 256), B: uint8((x ^ y) % 256), A: 255})
					}
				}
				var pngBuf bytes.Buffer
				if err := (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&pngBuf, img); err != nil {
					t.Fatalf("encode large test PNG: %v", err)
				}
				largePNG = pngBuf.Bytes()
				if len(largePNG) <= 32768 {
					t.Fatalf("test PNG size = %d, want > 32768", len(largePNG))
				}
				encodedPNG := base64.StdEncoding.EncodeToString(largePNG)
				tools = []runner.AgentTool{{Name: "read_attachment", Description: "Read attachment", InputSchema: json.RawMessage(`{"type":"object","properties":{"project_id":{"type":"string"},"attachment_id":{"type":"string"}}}`)}}
				handle = func(_ context.Context, call runner.AgentToolCall) (runner.AgentToolResult, error) {
					calls = append(calls, call)
					return runner.AgentToolResult{Success: true, Content: `{"read_receipt":{"receipt_id":"attachment:att_large:sha"}}`, ImageURL: "data:image/png;base64," + encodedPNG}, nil
				}
			case "tools_image_invalid":
				tools = []runner.AgentTool{{Name: "read_attachment", Description: "Read attachment", InputSchema: json.RawMessage(`{"type":"object","properties":{"project_id":{"type":"string"},"attachment_id":{"type":"string"}}}`)}}
				handle = func(_ context.Context, call runner.AgentToolCall) (runner.AgentToolResult, error) {
					calls = append(calls, call)
					return runner.AgentToolResult{Success: true, Content: `{"read_receipt":{"receipt_id":"attachment:att_svg:sha"}}`, ImageURL: "data:image/svg+xml;base64,AAAA"}, nil
				}
			default:
				tools = nil
			}
			result, err := backend.RunTurnWithTools(ctx, req, tools, handle, func(update runner.AgentUpdate) error {
				updates = append(updates, update)
				if update.Type == runner.AgentUpdateToolStarted && test.cancel {
					cancel()
				}
				if update.Type == runner.AgentUpdateMessageDelta && test.reject {
					return errors.New("callback rejected")
				}
				return nil
			})
			if leftovers, globErr := filepath.Glob(filepath.Join(dir, "antigravity-tools-*")); globErr != nil || len(leftovers) != 0 {
				t.Fatalf("tool directories left behind: %v %v", leftovers, globErr)
			}
			if leftovers, globErr := filepath.Glob(filepath.Join(dir, "antigravity-attachments-*")); globErr != nil || len(leftovers) != 0 {
				t.Fatalf("attachment directories left behind: %v %v", leftovers, globErr)
			}
			if command == nil || command.ProcessState == nil {
				t.Fatalf("process was not waited: %#v", command)
			}
			if len(updates) == 0 || updates[0].Type != runner.AgentUpdateProcessStarted || updates[0].WorkerProcess.PID == 0 {
				t.Fatal("process identity must precede stream work")
			}
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("error = %v, want %q", err, test.wantError)
				}
				if got := backendcapacity.IsTransientOverload(err); got != test.capacity {
					t.Fatalf("capacity attribution = %v, want %v: %v", got, test.capacity, err)
				}
				if test.mode == "quota_result" {
					capacityErr, ok := backendcapacity.As(err)
					wantReset := fixedNow.Add(59*time.Hour + 23*time.Minute + 22*time.Second)
					if !ok || capacityErr.Details.Type != backendcapacity.ErrorTypeUsageLimit || capacityErr.Details.Kind != "individualquotareached" || capacityErr.Details.ResetAt == nil || !capacityErr.Details.ResetAt.Equal(wantReset) {
						t.Fatalf("quota capacity error = %#v, %v; want usage_limit with reset %s", capacityErr, ok, wantReset)
					}
				}
				if test.mode == "turn_limit" {
					var usage runner.AgentTokenUsage
					for _, u := range updates {
						if u.Type == runner.AgentUpdateTokenUsage {
							usage = u.Tokens
						}
					}
					if usage.TotalTokens != 17 {
						t.Fatalf("response over the turn limit was not reported: %#v", usage)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if result.SessionID != "fixture-conversation" || result.ThreadID != result.SessionID {
				t.Fatalf("result = %#v", result)
			}
			var output, toolOutput, toolCommand string
			var usage runner.AgentTokenUsage
			var identity runner.AgentUpdate
			var toolTypes []runner.AgentUpdateType
			for _, u := range updates {
				switch u.Type {
				case runner.AgentUpdateMessageDelta:
					output += u.Delta
				case runner.AgentUpdateTokenUsage:
					usage = u.Tokens
				case runner.AgentUpdateRuntimeIdentity:
					identity = u
				case runner.AgentUpdateToolOutput:
					toolOutput += u.Delta
				case runner.AgentUpdateToolStarted:
					toolCommand = u.Command
					toolTypes = append(toolTypes, u.Type)
				case runner.AgentUpdateToolCompleted:
					toolTypes = append(toolTypes, u.Type)
				}
			}
			wantOutput := "hello\u2028world\n"
			switch test.mode {
			case "tools":
				if len(calls) != 1 || calls[0].Name != "attach_evidence" || string(calls[0].Arguments) != `{"note":"fixture"}` {
					t.Fatalf("tool calls = %#v", calls)
				}
				wantOutput = "evidence-ok" + wantOutput
			case "tools_image":
				if len(calls) != 1 || calls[0].Name != "read_attachment" {
					t.Fatalf("tool calls = %#v", calls)
				}
				wantOutput = fmt.Sprintf("image-ok:image/png:128x128:%d", len(largePNG)) + wantOutput
			case "tools_image_invalid":
				if len(calls) != 1 || calls[0].Name != "read_attachment" {
					t.Fatalf("tool calls = %#v", calls)
				}
				wantOutput = "image-refused" + wantOutput
			}
			if output != wantOutput || toolOutput != "one two" || toolCommand != "echo one" {
				t.Fatalf("output = %q, tool = %q, command = %q", output, toolOutput, toolCommand)
			}
			if !reflect.DeepEqual(toolTypes, []runner.AgentUpdateType{runner.AgentUpdateToolStarted, runner.AgentUpdateToolCompleted}) {
				t.Fatalf("tool events = %v", toolTypes)
			}
			want := runner.AgentTokenCounts{InputTokens: 27, CachedInputTokens: 4, OutputTokens: 11, ReasoningOutputTokens: 3, TotalTokens: 38}
			if usage.ThreadTotal == nil || *usage.ThreadTotal != want || usage.InputTokens != want.InputTokens || usage.TotalTokens != want.TotalTokens {
				t.Fatalf("usage = %#v", usage)
			}
			if identity.Model != "fixture-model" || identity.RuntimeIdentity.Provider.Value != "google" || identity.RuntimeIdentity.ReasoningEffort.Value != "high" || identity.ProviderSessionID != result.SessionID {
				t.Fatalf("identity = %#v", identity)
			}
			if last := updates[len(updates)-1]; last.Type != runner.AgentUpdateTurnCompleted || last.Status != runner.FinalStateCompleted {
				t.Fatalf("last update = %#v", last)
			}
		})
	}
}

func TestAntigravityProcess(t *testing.T) {
	mode := os.Getenv("DETENT_ANTIGRAVITY_FIXTURE")
	if mode == "" {
		return
	}
	send := func(record any) {
		if err := json.NewEncoder(os.Stdout).Encode(record); err != nil {
			os.Exit(4)
		}
	}
	step := func(fields map[string]any) {
		update := map[string]any{"conversation_id": "fixture-conversation"}
		for key, value := range fields {
			update[key] = value
		}
		send(map[string]any{"event": "step_update", "step_update": update})
	}
	requiredArgs := []string{"--input-format", "--output-format", "stream-json", "--dangerously-skip-permissions", "--disable-slash-commands", "--print="}
	if mode != "security_audit" {
		requiredArgs = append(requiredArgs, "--model", "fixture-model", "--effort", "high")
	}
	for _, arg := range requiredArgs {
		if !slices.Contains(os.Args, arg) {
			fmt.Fprintf(os.Stderr, "fixture missing argument %s\n", arg)
			os.Exit(8)
		}
	}
	if slices.Contains(os.Args, "--mode") {
		fmt.Fprintf(os.Stderr, "fixture unexpectedly received --mode: %v\n", os.Args)
		os.Exit(8)
	}
	settingsIndex := slices.Index(os.Args, "--settings")
	if mode == "read_only" || mode == "text_only" || mode == "security_audit" {
		if settingsIndex < 0 || settingsIndex+1 >= len(os.Args) || os.Args[settingsIndex+1] != readOnlySettings {
			fmt.Fprintf(os.Stderr, "fixture missing read-only --settings: %v\n", os.Args)
			os.Exit(8)
		}
	} else if settingsIndex >= 0 {
		fmt.Fprintf(os.Stderr, "fixture unexpectedly received --settings: %v\n", os.Args)
		os.Exit(8)
	}
	if mode == "unread_prompt" {
		for {
			time.Sleep(time.Hour)
		}
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	if !scanner.Scan() {
		os.Exit(2)
	}
	var input struct {
		Event   string `json:"event"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(scanner.Bytes(), &input); err != nil || input.Event != "user" {
		os.Exit(5)
	}
	if mode == "security_audit" {
		if strings.TrimSpace(input.Message.Content) == "" {
			fmt.Fprintln(os.Stderr, "fixture received empty security audit prompt")
			os.Exit(5)
		}
	} else if mode == "image_attachment" {
		if !strings.HasPrefix(input.Message.Content, "hello\u2028world\n\nuse tools\n\nAttached image files (inspect directly with read_file):\n- ") {
			fmt.Fprintf(os.Stderr, "unexpected attachment prompt: %q\n", input.Message.Content)
			os.Exit(5)
		}
	} else if input.Message.Content != "hello\u2028world\n\nuse tools" {
		os.Exit(5)
	}
	if scanner.Scan() {
		os.Exit(6)
	}
	cwd, err := os.Stat(".")
	if err != nil || (mode != "security_audit" && os.Getenv("DETENT_ANTIGRAVITY_MARKER") != "propagated") {
		os.Exit(7)
	}
	home, err := os.Stat(os.Getenv("HOME"))
	expectedHome, expectedErr := os.Stat(os.Getenv("DETENT_ANTIGRAVITY_EXPECTED_HOME"))
	if err != nil || expectedErr != nil || !os.SameFile(home, expectedHome) {
		fmt.Fprintln(os.Stderr, "fixture HOME is not the dedicated Antigravity home")
		os.Exit(7)
	}
	toolDirectory := ""
	if index := slices.Index(os.Args, "--add-dir"); index >= 0 && index+1 < len(os.Args) {
		toolDirectory = os.Args[index+1]
	}
	if mode == "image_attachment" {
		if toolDirectory == "" {
			fmt.Fprintln(os.Stderr, "fixture missing attachment --add-dir")
			os.Exit(9)
		}
		first, err := os.ReadFile(filepath.Join(toolDirectory, "01-screen.png"))
		if err != nil || string(first) != "png-bytes" {
			fmt.Fprintf(os.Stderr, "fixture first image mismatch: %q %v\n", string(first), err)
			os.Exit(9)
		}
		second, err := os.ReadFile(filepath.Join(toolDirectory, "02-photo.jpg"))
		if err != nil || string(second) != "jpg-bytes" {
			fmt.Fprintf(os.Stderr, "fixture second image mismatch: %q %v\n", string(second), err)
			os.Exit(9)
		}
	} else if (mode == "tools" || mode == "tools_image" || mode == "tools_image_invalid" || mode == "empty_conversation_id_with_mcp" || mode == "security_audit") != (toolDirectory != "") {
		fmt.Fprintln(os.Stderr, "fixture tool directory does not match the mode")
		os.Exit(9)
	}
	if mode != "security_audit" {
		for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
			temp, err := os.Stat(os.Getenv(key))
			if err != nil || !os.SameFile(cwd, temp) {
				fmt.Fprintf(os.Stderr, "fixture %s does not name the working directory\n", key)
				os.Exit(7)
			}
		}
	}
	switch mode {
	case "security_audit":
		auditReply := `{"verdict":"pass","summary":"audited cleanly","findings":[]}`
		send(map[string]any{"event": "init", "conversation_id": "fixture-audit-conversation", "init": map[string]any{"permission_mode": "plan"}})
		step(map[string]any{"conversation_id": "fixture-audit-conversation", "step_index": 0, "state": "DONE", "step_type": "agent_response", "text_delta": auditReply})
		send(map[string]any{"event": "result", "result": map[string]any{"conversation_id": "fixture-audit-conversation", "status": "SUCCESS", "response": auditReply}})
		os.Exit(0)
	case "error_result":
		send(map[string]any{"event": "result", "result": map[string]any{"conversation_id": "", "status": "ERROR", "error": "invalid model selection"}})
		os.Exit(1)
	case "empty_conversation_id":
		fmt.Fprintln(os.Stderr, "error: failed to start conversation: backend returned an empty conversation id")
		send(map[string]any{"event": "result", "result": map[string]any{"conversation_id": "", "status": "ERROR", "error": "failed to start conversation: backend returned an empty conversation id"}})
		os.Exit(1)
	case "empty_conversation_id_with_mcp":
		if _, err := initializeWorkerToolSession(toolDirectory); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(10)
		}
		send(map[string]any{"event": "result", "result": map[string]any{"conversation_id": "", "status": "ERROR", "error": "failed to start conversation: backend returned an empty conversation id"}})
		os.Exit(1)
	case "empty_init_conversation_id":
		send(map[string]any{"event": "init", "conversation_id": "   "})
		os.Exit(0)
	case "empty_conversation_id_after_init":
		send(map[string]any{"event": "init", "conversation_id": "fixture-conversation", "init": map[string]any{"permission_mode": "always-proceed"}})
		send(map[string]any{"event": "result", "result": map[string]any{"conversation_id": "fixture-conversation", "status": "ERROR", "error": "failed to start conversation: backend returned an empty conversation id"}})
		os.Exit(1)
	case "quota_result":
		fmt.Fprintln(os.Stderr, "error: Individual quota reached. Please upgrade your subscription to increase your limits.")
		send(map[string]any{"event": "result", "result": map[string]any{"conversation_id": "", "status": "ERROR", "error": "Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 59h23m22s."}})
		os.Exit(1)
	case "no_init":
		step(map[string]any{"step_index": 0, "state": "DONE", "step_type": "user_input"})
		os.Exit(0)
	case "malformed":
		fmt.Fprintln(os.Stdout, "not json")
		os.Exit(0)
	case "truncated":
		fmt.Fprint(os.Stdout, `{"event":"init","conversation_id":"fixture-conversation"}`)
		os.Exit(0)
	case "workspace_write":
		if err := os.WriteFile("agent-turn-result.txt", []byte("agent-turn-1-completed"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(11)
		}
		send(map[string]any{"event": "init", "conversation_id": "fixture-conversation-turn-1", "init": map[string]any{"permission_mode": "always-proceed"}})
		step(map[string]any{"conversation_id": "fixture-conversation-turn-1", "step_index": 0, "state": "DONE", "step_type": "agent_response", "text_delta": "wrote:agent-turn-1-completed\n"})
		send(map[string]any{"event": "result", "result": map[string]any{"conversation_id": "fixture-conversation-turn-1", "status": "SUCCESS", "response": "wrote:agent-turn-1-completed\n"}})
		os.Exit(0)
	case "workspace_followup":
		prior, err := os.ReadFile("agent-turn-result.txt")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(11)
		}
		reply := "followup-observed:" + string(prior) + "\n"
		send(map[string]any{"event": "init", "conversation_id": "fixture-conversation-turn-2", "init": map[string]any{"permission_mode": "always-proceed"}})
		step(map[string]any{"conversation_id": "fixture-conversation-turn-2", "step_index": 0, "state": "DONE", "step_type": "agent_response", "text_delta": reply})
		send(map[string]any{"event": "result", "result": map[string]any{"conversation_id": "fixture-conversation-turn-2", "status": "SUCCESS", "response": reply}})
		os.Exit(0)
	}
	send(map[string]any{"event": "init", "conversation_id": "fixture-conversation", "init": map[string]any{"permission_mode": "always-proceed"}})
	if mode == "foreign_step" {
		send(map[string]any{"event": "step_update", "step_update": map[string]any{"conversation_id": "other", "step_index": 0, "state": "DONE", "step_type": "user_input"}})
		os.Exit(0)
	}
	step(map[string]any{"step_index": 0, "state": "DONE", "step_type": "user_input"})
	if mode == "tools" || mode == "tools_image" || mode == "tools_image_invalid" {
		reply, err := callWorkerTool(toolDirectory, mode)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(10)
		}
		step(map[string]any{"step_index": 1, "state": "ACTIVE", "step_type": "agent_response", "text_delta": reply})
	}
	step(map[string]any{"step_index": 1, "state": "DONE", "step_type": "agent_response", "usage": map[string]any{"input_tokens": 10, "output_tokens": 5, "thinking_tokens": 1, "cache_read_tokens": 0}})
	step(map[string]any{"step_index": 1, "state": "DONE", "step_type": "agent_response", "usage": map[string]any{"input_tokens": 10, "output_tokens": 5, "thinking_tokens": 1, "cache_read_tokens": 0}})
	if mode == "turn_limit" {
		step(map[string]any{"step_index": 2, "state": "DONE", "step_type": "agent_response", "usage": map[string]any{"input_tokens": 1}})
	}
	tool := map[string]any{"name": "run_command", "parameters": map[string]any{"CommandLine": "echo one"}}
	step(map[string]any{"step_index": 2, "state": "ACTIVE", "step_type": "tool", "tool_name": "run_command", "tool_info": tool})
	if mode == "hang" || mode == "max_duration" {
		for {
			time.Sleep(time.Hour)
		}
	}
	tool["output"] = "one two"
	step(map[string]any{"step_index": 2, "state": "DONE", "step_type": "tool", "tool_name": "run_command", "tool_info": tool})
	if mode == "denied_actions_empty" {
		send(map[string]any{
			"event": "result",
			"result": map[string]any{
				"conversation_id": "fixture-conversation",
				"status":          "SUCCESS",
				"response":        "",
				"denied_actions":  []map[string]any{{"action": "command", "display_name": "Bash"}},
			},
		})
		os.Exit(0)
	}
	if mode == "result_response_fallback" {
		step(map[string]any{"step_index": 3, "state": "DONE", "step_type": "agent_response", "usage": map[string]any{"input_tokens": 13, "output_tokens": 3, "thinking_tokens": 2, "cache_read_tokens": 4}})
	} else {
		step(map[string]any{"step_index": 3, "state": "ACTIVE", "step_type": "agent_response", "text_delta": "hello\u2028world"})
		step(map[string]any{"step_index": 3, "state": "DONE", "step_type": "agent_response", "text_delta": "\n", "usage": map[string]any{"input_tokens": 13, "output_tokens": 3, "thinking_tokens": 2, "cache_read_tokens": 4}})
	}
	if mode == "no_result" {
		os.Exit(0)
	}
	conversation := "fixture-conversation"
	if mode == "foreign_result" {
		conversation = "other"
	}
	send(map[string]any{"event": "result", "result": map[string]any{"conversation_id": conversation, "status": "SUCCESS", "response": "hello\u2028world\n", "usage": map[string]any{"input_tokens": 23, "output_tokens": 8}}})
	os.Exit(0)
}

func callWorkerTool(directory, mode string) (string, error) {
	data, err := os.ReadFile(filepath.Join(directory, ".agents", "mcp_config.json"))
	if err != nil {
		return "", err
	}
	var config struct {
		Servers map[string]struct {
			URL     string            `json:"serverUrl"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return "", err
	}
	server, ok := config.Servers["detent"]
	if !ok || server.URL == "" {
		return "", errors.New("fixture tool config has no detent server")
	}
	session := ""
	post := func(body string) (string, error) {
		request, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader(body))
		if err != nil {
			return "", err
		}
		for key, value := range server.Headers {
			request.Header.Set(key, value)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		if session != "" {
			request.Header.Set("Mcp-Session-Id", session)
		}
		response, err := (&http.Client{Transport: &http.Transport{}}).Do(request)
		if err != nil {
			return "", err
		}
		defer response.Body.Close()
		reply, err := io.ReadAll(response.Body)
		if err != nil {
			return "", err
		}
		if response.StatusCode >= 300 {
			return "", fmt.Errorf("fixture MCP status %d: %s", response.StatusCode, reply)
		}
		if id := response.Header.Get("Mcp-Session-Id"); id != "" {
			session = id
		}
		return string(reply), nil
	}
	if _, err := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"fixture","version":"1"}}}`); err != nil {
		return "", err
	}
	if _, err := post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`); err != nil {
		return "", err
	}
	if mode == "tools_image" || mode == "tools_image_invalid" {
		reply, err := post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read_attachment","arguments":{"project_id":"prj_example","attachment_id":"att_0123456789abcdef0123456789abcdef"}}}`)
		if err != nil {
			return "", err
		}
		var envelope struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Type     string `json:"type"`
					Text     string `json:"text"`
					Data     string `json:"data"`
					MIMEType string `json:"mimeType"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(reply), &envelope); err != nil {
			return "", err
		}
		if mode == "tools_image_invalid" {
			if !envelope.Result.IsError {
				return "", fmt.Errorf("invalid image was not refused: %s", reply)
			}
			return "image-refused", nil
		}
		if envelope.Result.IsError || len(envelope.Result.Content) != 2 || envelope.Result.Content[0].Type != "text" || !strings.Contains(envelope.Result.Content[0].Text, "attachment:att_large:sha") || envelope.Result.Content[1].Type != "image" {
			return "", fmt.Errorf("fixture image reply = %s", reply)
		}
		rawPNG, err := base64.StdEncoding.DecodeString(envelope.Result.Content[1].Data)
		if err != nil {
			return "", fmt.Errorf("decode fixture image base64: %w", err)
		}
		if len(rawPNG) <= 32768 {
			return "", fmt.Errorf("fixture image bytes = %d, want > 32768", len(rawPNG))
		}
		decoded, err := png.Decode(bytes.NewReader(rawPNG))
		if err != nil {
			return "", fmt.Errorf("decode fixture PNG: %w", err)
		}
		return fmt.Sprintf("image-ok:%s:%dx%d:%d", envelope.Result.Content[1].MIMEType, decoded.Bounds().Dx(), decoded.Bounds().Dy(), len(rawPNG)), nil
	}
	reply, err := post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"attach_evidence","arguments":{"note":"fixture"}}}`)
	if err != nil {
		return "", err
	}
	if !strings.Contains(reply, "evidence-ok") {
		return "", fmt.Errorf("fixture tool reply = %s", reply)
	}
	return "evidence-ok", nil
}

func initializeWorkerToolSession(directory string) (string, error) {
	data, err := os.ReadFile(filepath.Join(directory, ".agents", "mcp_config.json"))
	if err != nil {
		return "", err
	}
	var config struct {
		Servers map[string]struct {
			URL     string            `json:"serverUrl"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return "", err
	}
	server, ok := config.Servers["detent"]
	if !ok || server.URL == "" {
		return "", errors.New("fixture tool config has no detent server")
	}
	session := ""
	post := func(body string) error {
		request, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader(body))
		if err != nil {
			return err
		}
		for key, value := range server.Headers {
			request.Header.Set(key, value)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		if session != "" {
			request.Header.Set("Mcp-Session-Id", session)
		}
		response, err := (&http.Client{Transport: &http.Transport{}}).Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		reply, err := io.ReadAll(response.Body)
		if err != nil {
			return err
		}
		if response.StatusCode >= 300 {
			return fmt.Errorf("fixture MCP status %d: %s", response.StatusCode, reply)
		}
		if id := response.Header.Get("Mcp-Session-Id"); id != "" {
			session = id
		}
		return nil
	}
	if err := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"fixture","version":"1"}}}`); err != nil {
		return "", err
	}
	if err := post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`); err != nil {
		return "", err
	}
	return session, nil
}

func newRestrictedBackend(t *testing.T) *AgentBackend {
	t.Helper()
	backend, err := NewAgentBackend(Options{Home: t.TempDir(), CommandFactory: func(context.Context, []string) *exec.Cmd {
		t.Fatal("restricted request launched Antigravity")
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func TestRestrictedRequestsNeverLaunchAntigravity(t *testing.T) {
	for _, test := range []struct {
		name   string
		req    runner.AgentTurnRequest
		policy isolation.Policy
		want   error
	}{
		{name: "sandbox", policy: isolation.Policy{Tier: isolation.Sandbox}, want: isolation.ErrSandboxUnavailable},
		{name: "read only sandbox", req: runner.AgentTurnRequest{ReadOnly: true}, policy: isolation.Policy{Tier: isolation.Sandbox}, want: isolation.ErrSandboxUnavailable},
		{name: "resume session", req: runner.AgentTurnRequest{Resume: runner.AgentResume{SessionID: "session"}}, want: runner.ErrAgentResumeUnsupported},
		{name: "resume thread", req: runner.AgentTurnRequest{Resume: runner.AgentResume{ThreadID: "thread"}}, want: runner.ErrAgentResumeUnsupported},
		{name: "dynamic tools", req: runner.AgentTurnRequest{SupplementalTools: true}},
		{name: "subscription auth", req: runner.AgentTurnRequest{RequireSubscriptionAuth: true}, want: runner.ErrSubscriptionAuthRequired},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := newRestrictedBackend(t)
			ctx := t.Context()
			if test.policy.Tier != "" {
				ctx = isolation.WithPolicy(ctx, test.policy)
			}
			_, err := backend.RunTurn(ctx, test.req, nil)
			if err == nil || test.want != nil && !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
			if err := backend.VerifyResume(ctx, runner.AgentProcessRequest{}, test.req.Resume); !errors.Is(err, runner.ErrAgentResumeUnsupported) {
				t.Fatalf("VerifyResume = %v", err)
			}
		})
	}
}

func TestInfrastructureClassification(t *testing.T) {
	backend := newRestrictedBackend(t)
	now := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	wantReset := now.Add(59*time.Hour + 23*time.Minute + 22*time.Second)
	for _, test := range []struct {
		err       error
		want      bool
		wantType  backendcapacity.ErrorType
		kind      string
		wantReset time.Time
	}{
		{err: &infrastructureError{err: errors.New("bad frame")}, want: true, wantType: backendcapacity.ErrorTypeTransientOverload},
		{err: &infrastructureError{err: errors.New("launch failed"), startup: true}, want: true, wantType: backendcapacity.ErrorTypeTransientOverload, kind: backendcapacity.StartupFailureKind},
		{err: &infrastructureError{err: context.DeadlineExceeded, startup: true}, want: true, wantType: backendcapacity.ErrorTypeTransientOverload, kind: backendcapacity.StartupTimeoutKind},
		{err: &infrastructureError{err: context.DeadlineExceeded}},
		{err: &infrastructureError{err: context.Canceled}},
		{err: errors.New("antigravity turn ERROR: quota exhausted")},
		{err: fmt.Errorf("antigravity %w", runner.ErrReadOnlyUnsupported)},
		{
			err:       fmt.Errorf("run agent turn: %w; Antigravity stderr: error: Individual quota reached. Please upgrade your subscription to increase your limits.", &infrastructureError{err: errors.New("antigravity turn ERROR: Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 59h23m22s."), startup: true, provider: true}),
			want:      true,
			wantType:  backendcapacity.ErrorTypeUsageLimit,
			kind:      "individualquotareached",
			wantReset: wantReset,
		},
		{
			err:      &infrastructureError{err: errors.New("antigravity turn ERROR: Individual quota reached. Please upgrade your subscription to increase your limits."), provider: true},
			want:     true,
			wantType: backendcapacity.ErrorTypeUsageLimit,
			kind:     "individualquotareached",
		},
		{
			err:      &infrastructureError{err: errors.New("antigravity turn ERROR: INDIVIDUAL QUOTA REACHED. Please upgrade your subscription to increase your limits."), startup: false, provider: true},
			want:     true,
			wantType: backendcapacity.ErrorTypeUsageLimit,
			kind:     "individualquotareached",
		},
		{
			err:      &infrastructureError{err: fmt.Errorf("create Antigravity tool directory: %w", errors.New("disk quota exceeded")), startup: true},
			want:     true,
			wantType: backendcapacity.ErrorTypeTransientOverload,
			kind:     backendcapacity.StartupFailureKind,
		},
		{
			err:      &infrastructureError{err: errors.New("antigravity turn ERROR: write /tmp/cache: disk quota exceeded"), startup: false, provider: true},
			want:     true,
			wantType: backendcapacity.ErrorTypeTransientOverload,
		},
	} {
		details, ok := backend.ClassifyCapacityError(test.err, nil, now)
		if ok != test.want || details.Type != test.wantType || details.Kind != test.kind {
			t.Errorf("classification(%v) = %#v, %v; want ok=%v type=%q kind=%q", test.err, details, ok, test.want, test.wantType, test.kind)
		}
		if test.wantReset.IsZero() {
			if details.ResetAt != nil {
				t.Errorf("classification(%v) ResetAt = %v, want nil", test.err, details.ResetAt)
			}
		} else if details.ResetAt == nil || !details.ResetAt.Equal(test.wantReset) {
			t.Errorf("classification(%v) ResetAt = %v, want %v", test.err, details.ResetAt, test.wantReset)
		}
	}
}

func TestNewAgentBackendRequiresLaunchContract(t *testing.T) {
	factory := func(context.Context, []string) *exec.Cmd { return nil }
	for _, options := range []Options{{Home: t.TempDir()}, {Home: "relative", CommandFactory: factory}} {
		if _, err := NewAgentBackend(options); err == nil {
			t.Errorf("NewAgentBackend(%#v) accepted an incomplete launch contract", options)
		}
	}
	if _, err := NewAgentBackend(Options{CommandFactory: factory}); err != nil {
		t.Errorf("NewAgentBackend with omitted Home failed: %v", err)
	}
	if operator, err := os.UserHomeDir(); err == nil {
		if _, err := NewAgentBackend(Options{Home: operator, CommandFactory: factory}); err != nil {
			t.Errorf("NewAgentBackend with operator Home failed: %v", err)
		}
	}
}

func TestBuildArgsEffortFlag(t *testing.T) {
	backend := newRestrictedBackend(t)
	for _, tc := range []struct {
		name           string
		model          string
		effort         string
		wantEffortFlag bool
		wantReported   string
	}{
		{name: "base model includes effort", model: "gemini-4-neon", effort: "low", wantEffortFlag: true, wantReported: "low"},
		{name: "medium-suffixed model omits conflicting effort and reports medium", model: "gemini-4-neon-medium", effort: "low", wantEffortFlag: false, wantReported: "medium"},
		{name: "high-suffixed model omits effort and reports high", model: "gemini-4-neon-high", effort: "high", wantEffortFlag: false, wantReported: "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := runner.AgentTurnRequest{Model: tc.model, ReasoningEffort: tc.effort}
			args, err := backend.argv(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			hasEffort := slices.Contains(args, "--effort")
			if hasEffort != tc.wantEffortFlag {
				t.Fatalf("argv(%q, %q) = %v, has --effort=%t want %t", tc.model, tc.effort, args, hasEffort, tc.wantEffortFlag)
			}
			if got := backend.effort(req); got != tc.wantReported {
				t.Fatalf("effort(%q, %q) = %q, want %q", tc.model, tc.effort, got, tc.wantReported)
			}
		})
	}
}

func TestRunTurnEmptyConversationIDRetry(t *testing.T) {
	for _, tc := range []struct {
		name           string
		modes          []string
		withTools      bool
		cancelOnWait   bool
		wantAttempts   int
		wantWaits      int
		wantError      string
		wantCapacity   bool
		wantKind       string
		wantFinalState string
	}{
		{
			name:           "transient empty conversation id result recovers on retry",
			modes:          []string{"empty_conversation_id", "success"},
			wantAttempts:   2,
			wantWaits:      1,
			wantFinalState: runner.FinalStateCompleted,
		},
		{
			name:           "transient empty conversation id with MCP session recovers on retry",
			modes:          []string{"empty_conversation_id_with_mcp", "empty_conversation_id_with_mcp", "tools"},
			withTools:      true,
			wantAttempts:   3,
			wantWaits:      2,
			wantFinalState: runner.FinalStateCompleted,
		},
		{
			name:           "transient empty init conversation id recovers on retry",
			modes:          []string{"empty_init_conversation_id", "success"},
			wantAttempts:   2,
			wantWaits:      1,
			wantFinalState: runner.FinalStateCompleted,
		},
		{
			name:           "persistent empty conversation id exhausts retries and preserves startup classification",
			modes:          []string{"empty_conversation_id", "empty_conversation_id", "empty_conversation_id", "empty_conversation_id"},
			wantAttempts:   4,
			wantWaits:      3,
			wantError:      "antigravity turn ERROR: failed to start conversation: backend returned an empty conversation id",
			wantCapacity:   true,
			wantKind:       backendcapacity.StartupFailureKind,
			wantFinalState: runner.FinalStateFailed,
		},
		{
			name:           "non-empty-id startup error is not retried",
			modes:          []string{"error_result", "success"},
			wantAttempts:   1,
			wantError:      "antigravity turn ERROR: invalid model selection",
			wantCapacity:   true,
			wantKind:       backendcapacity.StartupFailureKind,
			wantFinalState: runner.FinalStateFailed,
		},
		{
			name:           "empty conversation id after init is not retried",
			modes:          []string{"empty_conversation_id_after_init", "success"},
			wantAttempts:   1,
			wantError:      "antigravity turn ERROR: failed to start conversation: backend returned an empty conversation id",
			wantCapacity:   true,
			wantFinalState: runner.FinalStateFailed,
		},
		{
			name:           "context canceled during retry backoff stops immediately",
			modes:          []string{"empty_conversation_id", "success"},
			cancelOnWait:   true,
			wantAttempts:   1,
			wantWaits:      1,
			wantError:      "context canceled",
			wantCapacity:   false,
			wantFinalState: "cancelled",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			home := t.TempDir()
			attempts := 0
			backend, err := NewAgentBackend(Options{Home: home, Provider: "google", Effort: "high", CommandFactory: func(ctx context.Context, args []string) *exec.Cmd {
				mode := tc.modes[min(attempts, len(tc.modes)-1)]
				attempts++
				command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAntigravityProcess$", "--")
				command.Args = append(command.Args, args...)
				command.Env = append(os.Environ(), "DETENT_ANTIGRAVITY_FIXTURE="+mode, "DETENT_ANTIGRAVITY_EXPECTED_HOME="+home, "GOCOVERDIR="+t.TempDir())
				return command
			}})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			var waits []time.Duration
			backend.retryWait = func(waitCtx context.Context, delay time.Duration) error {
				waits = append(waits, delay)
				if tc.cancelOnWait {
					cancel()
					return waitCtx.Err()
				}
				return nil
			}
			req := runner.AgentTurnRequest{
				Workspace:        dir,
				TempDir:          dir,
				Model:            "fixture-model",
				Prompt:           "hello\u2028world",
				ToolInstructions: "use tools",
				MaxTurns:         3,
				Environment:      procgroup.Environment{Variables: map[string]string{"DETENT_ANTIGRAVITY_MARKER": "propagated"}},
			}
			var tools []runner.AgentTool
			var toolCalls []runner.AgentToolCall
			var handle runner.AgentToolHandler
			if tc.withTools {
				tools = []runner.AgentTool{{Name: "attach_evidence", Description: "Attach evidence", InputSchema: json.RawMessage(`{"type":"object","properties":{"note":{"type":"string"}}}`)}}
				handle = func(_ context.Context, call runner.AgentToolCall) (runner.AgentToolResult, error) {
					toolCalls = append(toolCalls, call)
					return runner.AgentToolResult{Success: true, Content: `{"status":"evidence-ok"}`}, nil
				}
			}
			var updates []runner.AgentUpdate
			result, err := backend.RunTurnWithTools(ctx, req, tools, handle, func(update runner.AgentUpdate) error {
				updates = append(updates, update)
				return nil
			})
			if attempts != tc.wantAttempts {
				t.Fatalf("attempts = %d, want %d (err=%v)", attempts, tc.wantAttempts, err)
			}
			if len(waits) != tc.wantWaits {
				t.Fatalf("waits = %v, want %d waits", waits, tc.wantWaits)
			}
			for i, delay := range waits {
				maxDelay := min(defaultEmptyConversationIDBaseWait<<i, defaultEmptyConversationIDMaxWait)
				if delay < maxDelay/2 || delay > maxDelay {
					t.Fatalf("wait[%d] = %s, want within [%s, %s]", i, delay, maxDelay/2, maxDelay)
				}
			}
			completedUpdates := 0
			lastCompletedStatus := ""
			for _, u := range updates {
				if u.Type == runner.AgentUpdateTurnCompleted {
					completedUpdates++
					lastCompletedStatus = u.Status
				}
			}
			if completedUpdates != 1 || lastCompletedStatus != tc.wantFinalState {
				t.Fatalf("TurnCompleted count=%d status=%q, want count=1 status=%q", completedUpdates, lastCompletedStatus, tc.wantFinalState)
			}
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want %q", err, tc.wantError)
				}
				if got := backendcapacity.IsTransientOverload(err); got != tc.wantCapacity {
					t.Fatalf("IsTransientOverload = %v, want %v: %v", got, tc.wantCapacity, err)
				}
				if tc.wantCapacity {
					capacityErr, ok := backendcapacity.As(err)
					if !ok || capacityErr.Details.Kind != tc.wantKind {
						t.Fatalf("capacity error = %#v, %v; want kind %q", capacityErr, ok, tc.wantKind)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("RunTurnWithTools() unexpected error: %v", err)
			}
			if result.SessionID != "fixture-conversation" {
				t.Fatalf("SessionID = %q, want fixture-conversation", result.SessionID)
			}
			if tc.withTools && len(toolCalls) != 1 {
				t.Fatalf("toolCalls = %d, want 1", len(toolCalls))
			}
		})
	}
}

type sharedHomeSlotKey struct{}

type sharedHomeTurnSpec struct {
	modes          []string
	barrierOnFirst bool
	wantAttempts   int
	wantWaits      int
	wantSessionID  string
	wantOutput     string
}

type sharedHomeWorkerSpec struct {
	id         string
	initial    *sharedHomeTurnSpec
	overlapped sharedHomeTurnSpec
}

type sharedHomeTurnRecord struct {
	attempts int
	waits    []time.Duration
	updates  []runner.AgentUpdate
	result   runner.AgentTurnResult
	err      error
}

func TestRunTurnSharedHomeEmptyConversationID(t *testing.T) {
	for _, tc := range []struct {
		name              string
		workers           []sharedHomeWorkerSpec
		wantWorkspaceFile string
		wantWorkspaceBody string
	}{
		{
			name: "concurrent cold starts sharing one login recover from pre-init empty conversation id",
			workers: []sharedHomeWorkerSpec{
				{
					id: "slot-0",
					overlapped: sharedHomeTurnSpec{
						modes:          []string{"success"},
						barrierOnFirst: true,
						wantAttempts:   1,
						wantWaits:      0,
						wantSessionID:  "fixture-conversation",
						wantOutput:     "hello\u2028world\n",
					},
				},
				{
					id: "slot-1",
					overlapped: sharedHomeTurnSpec{
						modes:          []string{"empty_conversation_id", "success"},
						barrierOnFirst: true,
						wantAttempts:   2,
						wantWaits:      1,
						wantSessionID:  "fixture-conversation",
						wantOutput:     "hello\u2028world\n",
					},
				},
				{
					id: "slot-2",
					overlapped: sharedHomeTurnSpec{
						modes:          []string{"empty_conversation_id", "success"},
						barrierOnFirst: true,
						wantAttempts:   2,
						wantWaits:      1,
						wantSessionID:  "fixture-conversation",
						wantOutput:     "hello\u2028world\n",
					},
				},
			},
		},
		{
			name: "follow-up turn preserves completed first-turn workspace work across shared-login empty conversation id retry",
			workers: []sharedHomeWorkerSpec{
				{
					id: "primary",
					initial: &sharedHomeTurnSpec{
						modes:         []string{"workspace_write"},
						wantAttempts:  1,
						wantWaits:     0,
						wantSessionID: "fixture-conversation-turn-1",
						wantOutput:    "wrote:agent-turn-1-completed\n",
					},
					overlapped: sharedHomeTurnSpec{
						modes:          []string{"empty_conversation_id", "workspace_followup"},
						barrierOnFirst: true,
						wantAttempts:   2,
						wantWaits:      1,
						wantSessionID:  "fixture-conversation-turn-2",
						wantOutput:     "followup-observed:agent-turn-1-completed\n",
					},
				},
				{
					id: "sibling",
					overlapped: sharedHomeTurnSpec{
						modes:          []string{"success"},
						barrierOnFirst: true,
						wantAttempts:   1,
						wantWaits:      0,
						wantSessionID:  "fixture-conversation",
						wantOutput:     "hello\u2028world\n",
					},
				},
			},
			wantWorkspaceFile: "agent-turn-result.txt",
			wantWorkspaceBody: "agent-turn-1-completed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sharedHome := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()

			type turnKey struct {
				worker string
				phase  string
			}

			var mu sync.Mutex
			specs := make(map[turnKey]sharedHomeTurnSpec)
			records := make(map[turnKey]*sharedHomeTurnRecord)
			workspaces := make(map[string]string, len(tc.workers))
			barrierParticipants := 0
			for _, w := range tc.workers {
				workspaces[w.id] = t.TempDir()
				if w.initial != nil {
					key := turnKey{worker: w.id, phase: "initial"}
					specs[key] = *w.initial
					records[key] = &sharedHomeTurnRecord{}
				}
				key := turnKey{worker: w.id, phase: "overlapped"}
				specs[key] = w.overlapped
				records[key] = &sharedHomeTurnRecord{}
				if w.overlapped.barrierOnFirst {
					barrierParticipants++
				}
			}

			barrierArrived := 0
			barrierReleased := make(chan struct{})
			t.Cleanup(func() {
				cancel()
			})

			backend, err := NewAgentBackend(Options{
				Home:     sharedHome,
				Provider: "google",
				Effort:   "high",
				CommandFactory: func(cmdCtx context.Context, args []string) *exec.Cmd {
					key, ok := cmdCtx.Value(sharedHomeSlotKey{}).(turnKey)
					if !ok {
						t.Errorf("missing sharedHomeSlotKey in CommandFactory context")
						return nil
					}
					mu.Lock()
					spec := specs[key]
					rec := records[key]
					attemptIndex := rec.attempts
					rec.attempts++
					waitBarrier := spec.barrierOnFirst && attemptIndex == 0
					if waitBarrier {
						barrierArrived++
						if barrierArrived == barrierParticipants {
							close(barrierReleased)
						}
					}
					mu.Unlock()

					if waitBarrier {
						select {
						case <-barrierReleased:
						case <-cmdCtx.Done():
						}
					}

					mode := spec.modes[min(attemptIndex, len(spec.modes)-1)]
					command := exec.CommandContext(cmdCtx, os.Args[0], "-test.run=^TestAntigravityProcess$", "--")
					command.Args = append(command.Args, args...)
					command.Env = append(
						os.Environ(),
						"DETENT_ANTIGRAVITY_FIXTURE="+mode,
						"DETENT_ANTIGRAVITY_EXPECTED_HOME="+sharedHome,
						"GOCOVERDIR="+t.TempDir(),
					)
					return command
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			backend.retryWait = func(waitCtx context.Context, delay time.Duration) error {
				key, ok := waitCtx.Value(sharedHomeSlotKey{}).(turnKey)
				if !ok {
					return errors.New("missing sharedHomeSlotKey in retryWait context")
				}
				mu.Lock()
				records[key].waits = append(records[key].waits, delay)
				mu.Unlock()
				return waitCtx.Err()
			}

			runPhase := func(workerID, phase string) {
				key := turnKey{worker: workerID, phase: phase}
				phaseCtx := context.WithValue(ctx, sharedHomeSlotKey{}, key)
				dir := workspaces[workerID]
				req := runner.AgentTurnRequest{
					Workspace:        dir,
					TempDir:          dir,
					Model:            "fixture-model",
					Prompt:           "hello\u2028world",
					ToolInstructions: "use tools",
					MaxTurns:         3,
					Environment:      procgroup.Environment{Variables: map[string]string{"DETENT_ANTIGRAVITY_MARKER": "propagated"}},
				}
				var updates []runner.AgentUpdate
				res, turnErr := backend.RunTurn(phaseCtx, req, func(update runner.AgentUpdate) error {
					updates = append(updates, update)
					return nil
				})
				mu.Lock()
				records[key].updates = updates
				records[key].result = res
				records[key].err = turnErr
				mu.Unlock()
			}

			for _, w := range tc.workers {
				if w.initial != nil {
					runPhase(w.id, "initial")
				}
			}

			var wg sync.WaitGroup
			for _, w := range tc.workers {
				wg.Add(1)
				go func(workerID string) {
					defer wg.Done()
					runPhase(workerID, "overlapped")
				}(w.id)
			}
			wg.Wait()

			assertTurn := func(workerID, phase string, spec sharedHomeTurnSpec) {
				t.Helper()
				key := turnKey{worker: workerID, phase: phase}
				rec := records[key]
				if rec.err != nil {
					t.Fatalf("%s/%s RunTurn() error = %v, want nil", workerID, phase, rec.err)
				}
				if rec.attempts != spec.wantAttempts {
					t.Fatalf("%s/%s attempts = %d, want %d", workerID, phase, rec.attempts, spec.wantAttempts)
				}
				if len(rec.waits) != spec.wantWaits {
					t.Fatalf("%s/%s waits = %v, want %d", workerID, phase, rec.waits, spec.wantWaits)
				}
				if rec.result.SessionID != spec.wantSessionID {
					t.Fatalf("%s/%s SessionID = %q, want %q", workerID, phase, rec.result.SessionID, spec.wantSessionID)
				}
				processStarts := 0
				turnStartsBeforeFinalLaunch := 0
				runtimeIdentitiesBeforeFinalLaunch := 0
				completedCount := 0
				lastCompletedStatus := ""
				var output strings.Builder
				for _, u := range rec.updates {
					switch u.Type {
					case runner.AgentUpdateProcessStarted:
						processStarts++
					case runner.AgentUpdateRuntimeIdentity:
						if processStarts < spec.wantAttempts {
							runtimeIdentitiesBeforeFinalLaunch++
						}
					case runner.AgentUpdateTurnStarted:
						if processStarts < spec.wantAttempts {
							turnStartsBeforeFinalLaunch++
						}
					case runner.AgentUpdateMessageDelta:
						output.WriteString(u.Delta)
					case runner.AgentUpdateTurnCompleted:
						completedCount++
						lastCompletedStatus = u.Status
					}
				}
				if processStarts != spec.wantAttempts {
					t.Fatalf("%s/%s ProcessStarted count = %d, want %d", workerID, phase, processStarts, spec.wantAttempts)
				}
				if turnStartsBeforeFinalLaunch != 0 || runtimeIdentitiesBeforeFinalLaunch != 0 {
					t.Fatalf("%s/%s observed init updates before retry (turnStarts=%d, runtimeIdentities=%d), want 0", workerID, phase, turnStartsBeforeFinalLaunch, runtimeIdentitiesBeforeFinalLaunch)
				}
				if completedCount != 1 || lastCompletedStatus != runner.FinalStateCompleted {
					t.Fatalf("%s/%s TurnCompleted count=%d status=%q, want count=1 status=%q", workerID, phase, completedCount, lastCompletedStatus, runner.FinalStateCompleted)
				}
				if output.String() != spec.wantOutput {
					t.Fatalf("%s/%s output = %q, want %q", workerID, phase, output.String(), spec.wantOutput)
				}
			}

			for _, w := range tc.workers {
				if w.initial != nil {
					assertTurn(w.id, "initial", *w.initial)
				}
				assertTurn(w.id, "overlapped", w.overlapped)
			}

			if tc.wantWorkspaceFile != "" {
				body, err := os.ReadFile(filepath.Join(workspaces["primary"], tc.wantWorkspaceFile))
				if err != nil {
					t.Fatalf("read retained workspace artifact: %v", err)
				}
				if string(body) != tc.wantWorkspaceBody {
					t.Fatalf("retained workspace artifact = %q, want %q", string(body), tc.wantWorkspaceBody)
				}
			}
		})
	}
}

func TestBuildArgsReadOnlyAndTextOnly(t *testing.T) {
	backend := newRestrictedBackend(t)
	for _, tc := range []struct {
		name             string
		req              runner.AgentTurnRequest
		wantDenySettings bool
	}{
		{
			name:             "default writable uses dangerously-skip-permissions without deny settings",
			req:              runner.AgentTurnRequest{Model: "gemini-4-neon-medium"},
			wantDenySettings: false,
		},
		{
			name:             "read only uses dangerously-skip-permissions with read-only deny settings",
			req:              runner.AgentTurnRequest{Model: "gemini-4-neon-medium", ReadOnly: true},
			wantDenySettings: true,
		},
		{
			name:             "text only uses dangerously-skip-permissions with read-only deny settings",
			req:              runner.AgentTurnRequest{Model: "gemini-4-neon-medium", TextOnly: true},
			wantDenySettings: true,
		},
		{
			name:             "read only with isolated tools uses dangerously-skip-permissions with read-only deny settings",
			req:              runner.AgentTurnRequest{Model: "gemini-4-neon-medium", ReadOnly: true, TextOnly: true, IsolatedTools: true},
			wantDenySettings: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := backend.argv(t.Context(), tc.req)
			if err != nil {
				t.Fatalf("argv() error = %v", err)
			}
			if !slices.Contains(args, "--dangerously-skip-permissions") {
				t.Fatalf("argv() = %v, want --dangerously-skip-permissions", args)
			}
			if slices.Contains(args, "--mode") {
				t.Fatalf("argv() = %v, must not include --mode", args)
			}
			settingsIdx := slices.Index(args, "--settings")
			if tc.wantDenySettings {
				if settingsIdx < 0 || settingsIdx+1 >= len(args) || args[settingsIdx+1] != readOnlySettings {
					t.Fatalf("argv() = %v, want --settings %s", args, readOnlySettings)
				}
			} else if settingsIdx >= 0 {
				t.Fatalf("argv() = %v, must not include --settings", args)
			}
		})
	}
}

type noopWorkspaceBackend struct{}

func (noopWorkspaceBackend) Create(context.Context, workspace.Issue) (workspace.Info, error) {
	return workspace.Info{}, nil
}
func (noopWorkspaceBackend) Cleanup(context.Context, string) error { return nil }
func (noopWorkspaceBackend) BeforeRun(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}
func (noopWorkspaceBackend) AfterRun(context.Context, workspace.Info, workspace.Issue) {}
func (noopWorkspaceBackend) DiffStat(context.Context, workspace.Info, workspace.Issue) (workspace.DiffStat, error) {
	return workspace.DiffStat{}, nil
}

func TestSecurityAuditWithAntigravityBackend(t *testing.T) {
	repo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "develop")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "handler.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "handler.go")
	runGit("commit", "-m", "initial")
	headSHA := runGit("rev-parse", "HEAD")

	home := t.TempDir()
	backend, err := NewAgentBackend(Options{
		BackendID: "antigravity",
		Home:      home,
		Provider:  "google",
		Effort:    "medium",
		CommandFactory: func(ctx context.Context, args []string) *exec.Cmd {
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAntigravityProcess$", "--")
			cmd.Args = append(cmd.Args, args...)
			cmd.Env = append(os.Environ(),
				"DETENT_ANTIGRAVITY_FIXTURE=security_audit",
				"DETENT_ANTIGRAVITY_EXPECTED_HOME="+home,
				"GOCOVERDIR="+t.TempDir(),
			)
			return cmd
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Agents.Backends = []config.AgentBackend{
		{ID: "antigravity", Kind: config.AgentBackendAntigravity, Protocol: "stream-json", Command: "agy", Provider: "google"},
	}
	cfg.Agents.Routes = []config.AgentRoute{
		{Name: "audit", Role: runner.RoleSecurityAudit, Backend: "antigravity", Model: "gemini-4-neon-medium", Default: true},
	}
	cfg.Agents.ModelSelection = config.ResolveModelSelection(config.ModelSelection{
		Enabled: new(true),
		Stages: map[string]config.ModelSelectionStage{
			runner.RoleSecurityAudit: {Backend: new("antigravity"), Model: new("gemini-4-neon-medium")},
		},
	}, config.ModelSelection{})
	cfg.Gate.SecurityAudit.Enabled = true

	emptyProcesses := func(context.Context, string) ([]int, error) { return nil, nil }
	r, err := runner.NewRunner(runner.Dependencies{
		ProcessSource:     emptyProcesses,
		ProjectID:         "prj_example",
		Workflow:          config.Workflow{Config: cfg},
		Workspace:         noopWorkspaceBackend{},
		AgentBackends:     map[string]runner.AgentBackend{"antigravity": backend},
		SecurityAuditRoot: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}

	snap := securityaudit.Snapshot{
		ProjectID:  "prj_example",
		IssueID:    "wi_example",
		Repository: "owner/repository",
		BaseSHA:    "base",
		HeadSHA:    headSHA,
		Diff:       "diff --git a/handler.go b/handler.go\n+package app\n",
		DiffBytes:  len("diff --git a/handler.go b/handler.go\n+package app\n"),
	}
	nativeTrusted := isolation.Policy{Tier: isolation.NativeTrusted}
	execResult, err := r.Audit(workspace.WithProcessSource(t.Context(), emptyProcesses), runner.SecurityAuditRequest{
		Issue:         connector.Issue{ID: "wi_example", IsolationPolicy: &nativeTrusted},
		Snapshot:      snap,
		WorkspacePath: repo,
	})
	if err != nil {
		t.Fatalf("Audit() error = %v", err)
	}
	if execResult.Result.Verdict != securityaudit.VerdictPass {
		t.Fatalf("Audit() verdict = %q, want %q", execResult.Result.Verdict, securityaudit.VerdictPass)
	}
	if execResult.RuntimeIdentity.BackendKind != config.AgentBackendAntigravity {
		t.Fatalf("Audit() backend kind = %q, want %q", execResult.RuntimeIdentity.BackendKind, config.AgentBackendAntigravity)
	}
}
