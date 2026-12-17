package claudecode

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/toolcache"
)

type startupError struct {
	err error
}

func (e *startupError) Error() string {
	return e.err.Error()
}

func (e *startupError) Unwrap() error {
	return e.err
}

func wrapStartupError(err error) error {
	if err == nil {
		return nil
	}
	var existing *startupError
	if errors.As(err, &existing) {
		return err
	}
	return &startupError{err: err}
}

func (b *AgentBackend) SupportsReadOnlyInvestigation() bool { return b.options.IsolationPolicy != nil }

func (b *AgentBackend) RunTurn(
	ctx context.Context,
	req runner.AgentTurnRequest,
	onUpdate runner.AgentUpdateHandler,
) (turnResult runner.AgentTurnResult, turnErr error) {
	lifetime := b.startSession(ctx, req)
	defer lifetime.Close()
	result, err := b.runTurn(lifetime.Context(), lifetime, req, onUpdate, false)
	return result, lifetime.Result(err)
}

func (b *AgentBackend) startSession(ctx context.Context, req runner.AgentTurnRequest) *sessiontimeout.Session {
	turnTimeout := b.options.TurnTimeout
	if req.TurnTimeout > 0 {
		turnTimeout = req.TurnTimeout
	}
	stallTimeout := b.options.StallTimeout
	if stallTimeout <= 0 {
		stallTimeout = sessiontimeout.DefaultIdle
	}
	return sessiontimeout.Start(contextOrBackground(ctx), stallTimeout, turnTimeout, b.options.TimeoutContext)
}

func (b *AgentBackend) runTurn(ctx context.Context, lifetime *sessiontimeout.Session, req runner.AgentTurnRequest, onUpdate runner.AgentUpdateHandler, finalizing bool) (turnResult runner.AgentTurnResult, turnErr error) {
	if req.ToolBudget != nil {
		previous := onUpdate
		onUpdate = func(update runner.AgentUpdate) error {
			observation := update
			if observation.Type == runner.AgentUpdateToolOutput && (observation.Status == "completed" || observation.Status == "failed") {
				observation.Type = runner.AgentUpdateToolCompleted
			}
			if err := req.ToolBudget.Observe(observation); err != nil && !errors.Is(err, runner.ErrInvestigationBudget) {
				return err
			}
			if previous != nil {
				return previous(update)
			}
			return nil
		}
	}
	cmd, sandboxSettings, err := b.commandWithIsolation(ctx, req)
	if err != nil {
		return runner.AgentTurnResult{}, wrapStartupError(err)
	}
	procgroup.SetEnvironment(cmd, req.Environment)
	procgroup.SetTempDir(cmd, req.TempDir)

	stderr := newTailBuffer(b.options.StderrTailBytes)
	var sandboxInput io.WriteCloser
	managedSandbox := sandboxSettings != nil
	if managedSandbox {
		sandboxInput, err = cmd.StdinPipe()
		if err != nil {
			return runner.AgentTurnResult{}, wrapStartupError(err)
		}
		defer func() {
			if sandboxInput != nil {
				if err := sandboxInput.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
					turnErr = errors.Join(turnErr, err)
				}
			}
		}()
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{"CLAUDE_CODE_TMPDIR": req.TempDir}})
	} else if len(runner.AttachmentImages(req.Attachments)) > 0 {
		encoded, err := json.Marshal(userMessagePayload(req.Prompt, req.Attachments))
		if err != nil {
			return runner.AgentTurnResult{}, wrapStartupError(fmt.Errorf("encode claude multimodal prompt: %w", err))
		}
		cmd.Stdin = bytes.NewReader(append(encoded, '\n'))
	} else {
		cmd.Stdin = strings.NewReader(req.Prompt)
	}

	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		return runner.AgentTurnResult{}, wrapStartupError(fmt.Errorf("create stdout pipe: %w", err))
	}
	stderrReader, stderrWriter, err := os.Pipe()
	if err != nil {
		return runner.AgentTurnResult{}, wrapStartupError(errors.Join(
			fmt.Errorf("create stderr pipe: %w", err),
			stdout.Close(),
			stdoutWriter.Close(),
		))
	}
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter

	procgroup.Configure(ctx, cmd)
	startedAt := time.Now()
	if err := procgroup.StartAuthorized(ctx, cmd); err != nil {
		return runner.AgentTurnResult{}, wrapStartupError(errors.Join(
			fmt.Errorf("start claude command: %w", err),
			stdout.Close(),
			stdoutWriter.Close(),
			stderrReader.Close(),
			stderrWriter.Close(),
		))
	}
	if err := procgroup.Deprioritize(cmd); err != nil {
		processGroupID := procgroup.GroupID(cmd)
		err = terminateWithCause(cmd, processGroupID, fmt.Errorf("deprioritize claude worker process: %w", err))
		return runner.AgentTurnResult{}, wrapStartupError(errors.Join(err, waitAndCleanup(ctx, cmd, processGroupID, startedAt), stdout.Close(), stdoutWriter.Close(), stderrReader.Close(), stderrWriter.Close()))
	}
	if err := errors.Join(stdoutWriter.Close(), stderrWriter.Close()); err != nil {
		processGroupID := procgroup.GroupID(cmd)
		err = terminateWithCause(cmd, processGroupID, fmt.Errorf("close parent output writers: %w", err))
		return runner.AgentTurnResult{}, wrapStartupError(errors.Join(err, waitAndCleanup(ctx, cmd, processGroupID, startedAt), stdout.Close(), stderrReader.Close()))
	}
	stderrDone := make(chan error)
	go func() {
		_, err := io.Copy(stderr, stderrReader)
		stderrDone <- err
	}()
	processGroupID := procgroup.GroupID(cmd)
	workerProcess, err := procgroup.Inspect(cmd)
	if err != nil {
		err = terminateWithCause(cmd, processGroupID, fmt.Errorf("inspect claude worker process: %w", err))
		if waitErr := waitAndCleanup(ctx, cmd, processGroupID, startedAt); waitErr != nil {
			err = errors.Join(err, waitErr)
		}
		if stderrErr := <-stderrDone; stderrErr != nil {
			err = errors.Join(err, fmt.Errorf("read claude stderr: %w", stderrErr))
		}
		return runner.AgentTurnResult{}, wrapStartupError(errors.Join(err, stdout.Close(), stderrReader.Close()))
	}

	processIdentity := "claude-" + strconv.Itoa(cmd.Process.Pid)
	if err := emitUpdate(onUpdate, runner.AgentUpdate{
		Type:            runner.AgentUpdateProcessStarted,
		ProcessIdentity: processIdentity,
		WorkerProcess:   workerProcess,
	}); err != nil {
		err = terminateWithCause(cmd, processGroupID, err)
		if waitErr := waitAndCleanup(ctx, cmd, processGroupID, startedAt); waitErr != nil {
			err = errors.Join(err, fmt.Errorf("wait after terminating claude command: %w", waitErr))
		}
		if stderrErr := <-stderrDone; stderrErr != nil {
			err = errors.Join(err, fmt.Errorf("read claude stderr: %w", stderrErr))
		}
		return runner.AgentTurnResult{}, wrapStartupError(errors.Join(err, stdout.Close(), stderrReader.Close()))
	}

	waitDone := make(chan error)
	go func() {
		waitDone <- waitAndCleanup(ctx, cmd, processGroupID, startedAt)
	}()
	var streamOutput io.Reader = stdout
	if sandboxInput != nil {
		reader, verifyErr := verifySandboxProcess(ctx, sandboxInput, stdout, sandboxSettings)
		if verifyErr == nil {
			verifyErr = json.NewEncoder(sandboxInput).Encode(userMessagePayload(req.Prompt, req.Attachments))
		}
		if err := sandboxInput.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			verifyErr = errors.Join(verifyErr, err)
		}
		sandboxInput = nil
		if verifyErr != nil {
			definitive := isDefinitiveHandshakeError(verifyErr)
			terminateErr := procgroup.TerminateTree(cmd, processGroupID)
			waitErr := <-waitDone
			if terminateErr = procgroup.ReapedGroupSignalError(cmd.ProcessState, processGroupID, terminateErr); terminateErr != nil {
				verifyErr = errors.Join(verifyErr, runner.ErrWorkerProcessReap, fmt.Errorf("terminate claude process tree: %w", terminateErr))
			}
			joined := errors.Join(verifyErr, waitErr, <-stderrDone, stdout.Close(), stderrReader.Close())
			if !definitive {
				joined = wrapStartupError(joined)
			}
			return runner.AgentTurnResult{}, joined
		}
		streamOutput = reader
	}
	state, streamErr := b.consumeStream(ctx, lifetime, cmd, processGroupID, streamOutput, req.Resume.SessionID, onUpdate)
	waitErr := <-waitDone
	if stderrErr := <-stderrDone; stderrErr != nil {
		waitErr = errors.Join(waitErr, fmt.Errorf("read claude stderr: %w", stderrErr))
	}
	closeErr := errors.Join(stdout.Close(), stderrReader.Close())

	result := runner.AgentTurnResult{
		ReportedCostMicros: state.reportedCostMicros,
		ThreadID:           state.sessionID,
		TurnID:             state.sessionID,
		SessionID:          state.sessionID,
	}

	if result.ReportedCostMicros != nil {
		result.CostSource = "backend_result"
	}
	if streamErr != nil {
		return result, errors.Join(streamErr, waitErr, closeErr)
	}

	finalErr := finalTurnError(ctx, state, waitErr, stderr.String())
	if finalErr != nil && strings.EqualFold(strings.TrimSpace(state.resultSubtype), "error_max_turns") {
		finalErr = errors.Join(runner.ErrSessionTurnLimitExceeded, finalErr)
	}
	if !finalizing && req.ToolBudget.Exhausted() && !json.Valid([]byte(state.resultText)) && state.sessionID != "" && ctx.Err() == nil && (finalErr == nil || errors.Is(finalErr, runner.ErrSessionTurnLimitExceeded)) {
		req.Resume = runner.AgentResume{SessionID: state.sessionID}
		req.Prompt = req.ToolBudget.FinalPrompt(ctx)
		req.Attachments = nil
		req.TextOnly = true
		req.MaxTurns = 1
		lifetime.Activity()
		finalBackend := *b
		finalBackend.toolConfig = ""
		finalBackend.toolAddress = ""
		finalBackend.toolNames = nil
		return finalBackend.runTurn(ctx, lifetime, req, onUpdate, true)
	}
	status := runner.FinalStateCompleted
	if finalErr != nil {
		status = runner.FinalStateFailed
	}

	if err := emitUpdate(onUpdate, runner.AgentUpdate{
		Type:                runner.AgentUpdateTurnCompleted,
		ThreadID:            state.sessionID,
		TurnID:              state.sessionID,
		Status:              status,
		Model:               state.model,
		RuntimeIdentity:     agentidentity.RuntimeUpdate(state.model, "", "", "", time.Time{}),
		BackendErrorMessage: state.resultText,
	}); err != nil {
		return result, errors.Join(err, closeErr)
	}

	return result, errors.Join(finalErr, closeErr)
}

func (b *AgentBackend) command(ctx context.Context, req runner.AgentTurnRequest) (*exec.Cmd, error) {
	cmd, _, err := b.commandWithIsolation(ctx, req)
	return cmd, err
}

func (b *AgentBackend) commandWithIsolation(ctx context.Context, req runner.AgentTurnRequest) (*exec.Cmd, map[string]any, error) {
	return b.commandWithStreamInput(ctx, req, len(runner.AttachmentImages(req.Attachments)) > 0)
}

func (b *AgentBackend) commandWithStreamInput(ctx context.Context, req runner.AgentTurnRequest, streamInput bool) (*exec.Cmd, map[string]any, error) {
	if req.IsolatedTools && (!req.ReadOnly || b.options.IsolationPolicy == nil) {
		return nil, nil, errors.New("read-only investigation requires enforced read-only isolation")
	}
	if req.TextOnly {
		req.ReadOnly = true
	}
	var verificationSettings map[string]any
	argv := b.argv(req)
	if b.options.IsolationPolicy != nil {
		policy, pinned := isolation.FromContext(ctx)
		var err error
		if !pinned {
			policy, err = b.options.IsolationPolicy()
		}
		if err != nil {
			return nil, nil, err
		}
		policy.AllowLocalBinding = req.AllowLocalBinding && !req.ReadOnly
		if !req.ReadOnly {
			policy.ExtraNetworkDomains = req.ExtraNetworkDomains
		}
		policy.WritableRoots = nil
		if req.Workspace != "" {
			policy.WritableRoots = append(policy.WritableRoots, req.Workspace)
		}
		if req.TempDir != "" {
			policy.WritableRoots = append(policy.WritableRoots, req.TempDir)
		}
		policy.WritableRoots = append(policy.WritableRoots, req.ExtraWritableRoots...)
		policy.BuildCache = toolcache.WorkerBuildCache(ctx)
		policy.BuildCacheNamespace = os.Getenv(toolcache.BuildCacheNamespaceEnvironment)
		policy.PinScratchRoot = os.Getenv(toolcache.PinScratchRootEnvironment)
		policy.PinScratch = os.Getenv(toolcache.PinScratchEnvironment)
		if policy.PinScratchRoot != "" && policy.PinScratch != "" && !req.ReadOnly {
			policy.WritableRoots = append(policy.WritableRoots, policy.PinScratch)
		}
		if policy.Tier == isolation.Sandbox && !req.ReadOnly {
			paths, err := toolcache.Resolve(ctx)
			if err == nil {
				for _, path := range []string{paths.Build, paths.Modules} {
					if path != "" && path != "off" && policy.AllowsGoCacheRoot(path) {
						policy.WritableRoots = append(policy.WritableRoots, path)
					}
				}
			}
		}
		settings, err := isolationSettings(policy, b.toolAddress)
		if err != nil {
			return nil, nil, err
		}
		if req.IsolatedTools {
			if policy.Tier != isolation.Sandbox {
				return nil, nil, errors.New("read-only investigation requires sandbox enforcement")
			}
			sandbox, ok := settings["sandbox"].(map[string]any)
			if !ok || sandbox == nil {
				return nil, nil, errors.New("investigation sandbox settings are missing")
			}
			filesystem, ok := sandbox["filesystem"].(map[string]any)
			if !ok || filesystem == nil {
				return nil, nil, errors.New("investigation filesystem settings are missing")
			}
			sandbox["autoAllowBashIfSandboxed"] = false
			filesystem["allowWrite"] = []string{}
			sandbox["network"] = map[string]any{"allowedDomains": []string{}, "allowUnixSockets": []string{}, "allowAllUnixSockets": false, "allowLocalBinding": false, "strictAllowlist": true}
			permissions, ok := settings["permissions"].(map[string]any)
			if !ok || permissions == nil {
				return nil, nil, errors.New("investigation permission settings are missing")
			}
			denied, ok := permissions["deny"].([]string)
			if !ok {
				return nil, nil, errors.New("investigation tool restrictions are missing")
			}
			denied = append(denied, "Bash", "Edit", "Write", "NotebookEdit", "WebFetch", "WebSearch")
			if req.ToolBudget != nil || req.Workspace == "" {
				denied = append(denied, "Read", "Glob", "Grep")
			}
			permissions["deny"] = denied
		}
		if policy.Tier == isolation.Sandbox && len(b.options.ExtraArgs) > 0 {
			if _, _, allSafe := filterSafeReadOnlyExtraArgs(b.options.ExtraArgs); !allSafe {
				return nil, nil, errors.New("runner isolation cannot apply Claude extra arguments")
			}
		}
		if policy.Tier == "sandbox" {
			verificationSettings = settings
			bounded := *b
			bounded.options.PermissionMode = "acceptEdits"
			argv = bounded.argv(req)
			streamInput = true
			if !req.TextOnly && !req.IsolatedTools {
				tools := "Bash,Read,Glob,Grep"
				if policy.CacheNamespace() != "" || policy.PinScratchRoot != "" {
					tools = "Bash"
				}
				argv = append(argv, "--tools", tools, "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`)
			}
		}
		if streamInput {
			argv = append(argv, "--input-format", "stream-json")
			streamInput = false
		}
		encoded, err := json.Marshal(settings)
		if err != nil {
			return nil, nil, err
		}
		argv = append(argv, "--setting-sources", "", "--settings", string(encoded))
	}
	if streamInput {
		argv = append(argv, "--input-format", "stream-json")
	}
	if b.toolConfig != "" {
		var filtered []string
		var allowed []string
		hasSettingSources := false
		for i := 0; i < len(argv); i++ {
			if argv[i] == "--setting-sources" || strings.HasPrefix(argv[i], "--setting-sources=") {
				hasSettingSources = true
			}
			if argv[i] == "--mcp-config" {
				i++
				continue
			}
			if argv[i] == "--strict-mcp-config" {
				continue
			}
			if argv[i] == "--allowedTools" {
				for i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "--") {
					i++
					allowed = append(allowed, argv[i])
				}
				continue
			}
			filtered = append(filtered, argv[i])
		}
		if req.ReadOnly && !hasSettingSources {
			filtered = append(filtered, "--setting-sources", "")
		}
		argv = append(filtered, "--strict-mcp-config", "--mcp-config", b.toolConfig, "--allowedTools")
		argv = append(argv, allowed...)
		argv = append(argv, b.toolNames...)
	}
	var cmd *exec.Cmd
	if b.options.CommandFactoryWithArgs != nil {
		cmd = b.options.CommandFactoryWithArgs(ctx, argv)
	} else {
		cmd = b.options.CommandFactory(ctx)
	}
	if cmd == nil {
		return nil, nil, ErrNilCommand
	}
	cmd.Dir = req.Workspace
	if cmd.Dir == "" && req.IsolatedTools {
		cmd.Dir = req.TempDir
	}
	if len(cmd.Args) == 0 {
		cmd.Args = []string{cmd.Path}
	}
	if b.options.CommandFactoryWithArgs == nil {
		cmd.Args = append(cmd.Args, argv...)
	}
	return cmd, verificationSettings, nil
}

func (b *AgentBackend) argv(req runner.AgentTurnRequest) []string {
	if req.TextOnly {
		req.ReadOnly = true
	}
	var safeExtra []string
	var writableExtra []string
	var extraMaxTurns int
	if req.ReadOnly {
		safeExtra, extraMaxTurns, _ = filterSafeReadOnlyExtraArgs(b.options.ExtraArgs)
	} else {
		writableExtra, extraMaxTurns = splitMaxTurnsExtraArgs(b.options.ExtraArgs)
	}
	effectiveMaxTurns := req.MaxTurns
	if !req.TextOnly && extraMaxTurns > 0 {
		effectiveMaxTurns = extraMaxTurns
	}
	args := []string{"-p", "--output-format", "stream-json", "--verbose"}
	if model := strings.TrimSpace(req.Model); model != "" {
		args = append(args, "--model", model)
	}
	if effectiveMaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(effectiveMaxTurns))
	}
	effort := strings.TrimSpace(req.ReasoningEffort)
	if effort == "" {
		effort = strings.TrimSpace(b.options.Effort)
	}
	if effort != "" {
		args = append(args, "--effort", effort)
	}
	if sessionID := strings.TrimSpace(req.Resume.SessionID); sessionID != "" {
		args = append(args, "--resume", sessionID)
	}
	if req.ReadOnly {
		args = append(args, "--permission-mode", "plan")
	} else {
		if mode := strings.TrimSpace(b.options.PermissionMode); mode != "" {
			args = append(args, "--permission-mode", mode)
		}
		if tools := nonEmptyStrings(b.options.AllowedTools); len(tools) > 0 {
			args = append(args, "--allowedTools")
			args = append(args, tools...)
		}
		if tools := nonEmptyStrings(b.options.DisallowedTools); len(tools) > 0 {
			args = append(args, "--disallowedTools")
			args = append(args, tools...)
		}
	}
	if b.options.IncludePartialMessages {
		args = append(args, "--include-partial-messages")
	}
	if !req.ReadOnly {
		for _, root := range req.ExtraWritableRoots {
			root = strings.TrimSpace(root)
			if root == "" {
				continue
			}
			args = append(args, "--add-dir", root)
		}
		args = append(args, writableExtra...)
		if req.DisableMCP {
			args = append(args, "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`)
		}
	} else {
		if b.toolConfig == "" {
			args = append(args, "--safe-mode")
		}
		args = append(args,
			"--strict-mcp-config",
			"--disable-slash-commands",
			"--no-chrome",
		)
		if req.TextOnly {
			args = append(args, "--tools", "", "--mcp-config", `{"mcpServers":{}}`)
		} else if req.IsolatedTools && (req.ToolBudget != nil || req.Workspace == "") {
			args = append(args, "--tools", "")
		} else {
			args = append(args, "--tools", "Read", "Glob", "Grep")
		}
		args = append(args, safeExtra...)
	}
	return args
}

func parseFlagValue(extra []string, index int, flag string) (value string, consumed int, matched bool) {
	arg := strings.TrimSpace(extra[index])
	if arg == flag {
		if index+1 < len(extra) {
			return strings.TrimSpace(extra[index+1]), 2, true
		}
		return "", 1, true
	}
	if val, ok := strings.CutPrefix(arg, flag+"="); ok {
		return strings.TrimSpace(val), 1, true
	}
	return "", 0, false
}

func filterSafeReadOnlyExtraArgs(extra []string) (safe []string, maxTurns int, allSafe bool) {
	allSafe = true
	for i := 0; i < len(extra); {
		if val, consumed, ok := parseFlagValue(extra, i, "--max-turns"); ok {
			if n, err := strconv.Atoi(val); err == nil && n > 0 {
				maxTurns = n
				i += consumed
				continue
			}
			allSafe = false
			i++
			continue
		}
		if val, consumed, ok := parseFlagValue(extra, i, "--max-budget-usd"); ok {
			if v, err := strconv.ParseFloat(val, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
				safe = append(safe, "--max-budget-usd", val)
				i += consumed
				continue
			}
			allSafe = false
			i++
			continue
		}
		if val, consumed, ok := parseFlagValue(extra, i, "--fallback-model"); ok {
			if val != "" && !strings.HasPrefix(val, "-") {
				safe = append(safe, "--fallback-model", val)
				i += consumed
				continue
			}
			allSafe = false
			i++
			continue
		}
		allSafe = false
		i++
	}
	return safe, maxTurns, allSafe
}

func splitMaxTurnsExtraArgs(extra []string) (remaining []string, maxTurns int) {
	for i := 0; i < len(extra); {
		if val, consumed, ok := parseFlagValue(extra, i, "--max-turns"); ok {
			if n, err := strconv.Atoi(val); err == nil && n > 0 {
				maxTurns = n
				i += consumed
				continue
			}
		}
		remaining = append(remaining, extra[i])
		i++
	}
	return remaining, maxTurns
}

func (b *AgentBackend) consumeStream(
	ctx context.Context,
	lifetime *sessiontimeout.Session,
	cmd *exec.Cmd,
	processGroupID int,
	stdout io.Reader,
	sessionID string,
	onUpdate runner.AgentUpdateHandler,
) (turnState, error) {
	scanCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	items := scanClaudeStream(scanCtx, stdout, b.options.MaxScanTokenSize)
	state := turnState{}
	for {
		select {
		case <-ctx.Done():
			err := terminateWithCause(cmd, processGroupID, context.Cause(ctx))
			cancel()
			for range items {
			}
			return state, err
		case item, ok := <-items:
			if !ok {
				return state, nil
			}
			if ctx.Err() != nil {
				continue
			}
			err := item.err
			if err == nil {
				event := item.event
				init := event.Type == "init" || event.Type == "system" && event.Subtype == "init"
				expected := state.sessionID
				if expected == "" && !init {
					expected = sessionID
				}
				if event.SessionID != "" && expected != "" && event.SessionID != expected {
					continue
				}
				active := state.observeActivity(lifetime, event)
				err = state.apply(event, b.options.IncludePartialMessages, func(update runner.AgentUpdate) error {
					update.NonActivity = !active
					return emitUpdate(onUpdate, update)
				})
			}
			if err != nil {
				err = terminateWithCause(cmd, processGroupID, err)
				cancel()
				for range items {
				}
				return state, err
			}
		}
	}
}

func terminateWithCause(cmd *exec.Cmd, processGroupID int, cause error) error {
	if err := procgroup.TerminateTree(cmd, processGroupID); err != nil {
		return errors.Join(cause, runner.ErrWorkerProcessReap, fmt.Errorf("terminate claude process tree: %w", err))
	}
	return cause
}

func waitAndCleanup(ctx context.Context, cmd *exec.Cmd, processGroupID int, startedAt time.Time) error {
	return waitAndCleanupWith(cmd, processGroupID, func(groupID int) error {
		procgroup.RecordUsage(procgroup.UsageHandler(ctx), cmd.ProcessState, startedAt)
		return procgroup.ReapedGroupSignalError(cmd.ProcessState, groupID, procgroup.Cleanup(groupID))
	})
}

func waitAndCleanupWith(cmd *exec.Cmd, processGroupID int, cleanup func(int) error) error {
	err := cmd.Wait()
	if cleanupErr := cleanup(processGroupID); cleanupErr != nil {
		err = errors.Join(err, runner.ErrWorkerProcessReap, fmt.Errorf("clean up claude process group %d after %s: %w", processGroupID, cmd.ProcessState, cleanupErr))
	}
	return err
}

func finalTurnError(ctx context.Context, state turnState, waitErr error, stderr string) error {
	if !state.sawResult {
		if err := ctx.Err(); err != nil {
			return err
		}
		if waitErr == nil {
			return withStderrTail(ErrMissingResult, stderr)
		}
		return withStderrTail(fmt.Errorf("%w: process exited: %w", ErrMissingResult, waitErr), stderr)
	}

	switch {
	case state.resultIsError || !strings.EqualFold(strings.TrimSpace(state.resultSubtype), "success"):
		subtype := strings.TrimSpace(state.resultSubtype)
		if subtype == "" {
			subtype = "unknown"
		}
		err := fmt.Errorf("%w: result subtype %q", ErrTurnFailed, subtype)
		if strings.TrimSpace(state.resultText) != "" {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(state.resultText))
		}
		return withStderrTail(err, stderr)
	case waitErr != nil:
		return withStderrTail(fmt.Errorf("%w: process exited: %w", ErrTurnFailed, waitErr), stderr)
	default:
		return nil
	}
}

func withStderrTail(err error, stderr string) error {
	stderr = strings.TrimSpace(stderr)
	if stderr == "" {
		return err
	}
	return fmt.Errorf("%w: stderr: %s", err, stderr)
}

func emitUpdate(onUpdate runner.AgentUpdateHandler, update runner.AgentUpdate) error {
	if onUpdate == nil {
		return nil
	}
	if err := onUpdate(update); err != nil {
		return fmt.Errorf("%w: %w", ErrUpdateRejected, err)
	}
	return nil
}

func userMessagePayload(prompt string, attachments []runner.AgentAttachment) map[string]any {
	images := runner.AttachmentImages(attachments)
	if len(images) == 0 {
		return map[string]any{"type": "user", "session_id": "", "parent_tool_use_id": nil, "message": map[string]any{"role": "user", "content": prompt}}
	}
	content := make([]map[string]any, 0, 1+len(images))
	content = append(content, map[string]any{"type": "text", "text": prompt})
	for _, image := range images {
		content = append(content, map[string]any{
			"type": "image",
			"source": map[string]any{
				"type":       "base64",
				"media_type": image.MIME,
				"data":       base64.StdEncoding.EncodeToString(image.Content),
			},
		})
	}
	return map[string]any{"type": "user", "session_id": "", "parent_tool_use_id": nil, "message": map[string]any{"role": "user", "content": content}}
}

func nonEmptyStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}
