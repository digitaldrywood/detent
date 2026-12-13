package antigravity

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
)

const (
	defaultEmptyConversationIDAttempts = 4
	defaultEmptyConversationIDBaseWait = time.Second
	defaultEmptyConversationIDMaxWait  = 4 * time.Second
)

func (b *AgentBackend) emptyConversationIDMaxAttempts() int {
	if b == nil || b.emptyConversationIDAttempts <= 0 {
		return defaultEmptyConversationIDAttempts
	}
	return b.emptyConversationIDAttempts
}

func isRetryableEmptyConversationID(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, runner.ErrAgentTurnCleanup) {
		return false
	}
	var failure *infrastructureError
	return errors.As(err, &failure) && failure.startup && failure.emptyConversationID
}

func emptyConversationIDBackoff(retryIndex int) time.Duration {
	delay := defaultEmptyConversationIDBaseWait << min(max(retryIndex, 0), 4)
	if delay > defaultEmptyConversationIDMaxWait {
		delay = defaultEmptyConversationIDMaxWait
	}
	half := delay / 2
	if half <= 0 {
		return delay
	}
	jitter, err := rand.Int(rand.Reader, big.NewInt(int64(half)+1))
	if err != nil {
		return delay
	}
	return half + time.Duration(jitter.Int64())
}

func (b *AgentBackend) waitForRetry(ctx context.Context, delay time.Duration) error {
	if b != nil && b.retryWait != nil {
		return b.retryWait(ctx, delay)
	}
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (b *AgentBackend) RunTurn(ctx context.Context, req runner.AgentTurnRequest, onUpdate runner.AgentUpdateHandler) (result runner.AgentTurnResult, turnErr error) {
	defer func() {
		if details, ok := b.ClassifyCapacityError(turnErr, nil, b.now()); ok {
			turnErr = backendcapacity.NewError(backendcapacity.Scope{BackendID: b.options.BackendID, BackendKind: BackendKind, Provider: b.provider(req)}, details, turnErr)
		}
	}()
	var state *turnState
	defer func() {
		if state == nil {
			return
		}
		status := runner.FinalStateCompleted
		message := ""
		if turnErr != nil {
			status = runner.FinalStateFailed
			message = turnErr.Error()
			if errors.Is(turnErr, context.Canceled) {
				status = "cancelled"
			}
		}
		turnErr = errors.Join(turnErr, state.update(runner.AgentUpdate{Type: runner.AgentUpdateTurnCompleted, Status: status, BackendErrorMessage: message}))
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := b.options.TurnTimeout
	if req.TurnTimeout > 0 {
		timeout = req.TurnTimeout
	}
	if req.MaxDuration > 0 && (timeout <= 0 || req.MaxDuration < timeout) {
		timeout = req.MaxDuration
	}
	stallTimeout := b.options.StallTimeout
	if stallTimeout <= 0 {
		stallTimeout = sessiontimeout.DefaultIdle
	}
	lifetime := sessiontimeout.Start(ctx, stallTimeout, timeout, nil)
	defer lifetime.Close()
	defer func() { turnErr = lifetime.Result(turnErr) }()
	ctx = lifetime.Context()
	args, err := b.argv(ctx, req)
	if err != nil {
		return result, err
	}
	attachmentDir, imagePaths, err := writeAttachmentImages(req.TempDir, runner.AttachmentImages(req.Attachments))
	if err != nil {
		return result, &infrastructureError{err: err, startup: true}
	}
	if attachmentDir != "" {
		defer func() {
			turnErr = errors.Join(turnErr, os.RemoveAll(attachmentDir))
		}()
		args = append(args[:len(args)-1], "--add-dir", attachmentDir, args[len(args)-1])
	}
	emit := func(update runner.AgentUpdate) error {
		if onUpdate != nil {
			return onUpdate(update)
		}
		return nil
	}
	maxAttempts := b.emptyConversationIDMaxAttempts()
	for attempt := range maxAttempts {
		var attemptState *turnState
		attemptState, result, turnErr = b.runAttempt(ctx, req, args, imagePaths, lifetime, emit)
		if attemptState != nil {
			state = attemptState
		}
		if turnErr == nil || attempt+1 >= maxAttempts || ctx.Err() != nil || !isRetryableEmptyConversationID(turnErr) {
			return result, turnErr
		}
		if waitErr := b.waitForRetry(ctx, emptyConversationIDBackoff(attempt)); waitErr != nil {
			if errors.Is(waitErr, context.Canceled) {
				return result, waitErr
			}
			return result, &infrastructureError{err: waitErr, startup: true}
		}
	}
	return result, turnErr
}

func (b *AgentBackend) runAttempt(
	ctx context.Context,
	req runner.AgentTurnRequest,
	args []string,
	imagePaths []string,
	lifetime *sessiontimeout.Session,
	emit runner.AgentUpdateHandler,
) (state *turnState, result runner.AgentTurnResult, turnErr error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := b.options.CommandFactory(ctx, args)
	if cmd == nil {
		return nil, result, &infrastructureError{err: errors.New("antigravity command factory returned nil"), startup: true}
	}
	cmd.Dir = req.Workspace
	procgroup.SetEnvironment(cmd, req.Environment)
	if err := b.applyHomeEnvironment(cmd); err != nil {
		return nil, result, &infrastructureError{err: err, startup: true}
	}
	procgroup.SetTempDir(cmd, req.TempDir)

	inputReader, input, err := os.Pipe()
	if err != nil {
		return nil, result, &infrastructureError{err: err, startup: true}
	}
	defer closePipe(inputReader, &turnErr)
	defer closePipe(input, &turnErr)
	output, outputWriter, err := os.Pipe()
	if err != nil {
		return nil, result, &infrastructureError{err: err, startup: true}
	}
	defer closePipe(output, &turnErr)
	defer closePipe(outputWriter, &turnErr)
	stderrReader, stderrWriter, err := os.Pipe()
	if err != nil {
		return nil, result, &infrastructureError{err: err, startup: true}
	}
	defer closePipe(stderrReader, &turnErr)
	defer closePipe(stderrWriter, &turnErr)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inputReader, outputWriter, stderrWriter
	procgroup.Configure(ctx, cmd)
	if err := procgroup.StartAuthorized(ctx, cmd); err != nil {
		return nil, result, &infrastructureError{err: fmt.Errorf("start Antigravity: %w", err), startup: true}
	}
	groupID := procgroup.GroupID(cmd)
	waitDone := make(chan error, 1)
	go func() {
		waitErr := cmd.Wait()
		cleanupErr := procgroup.ReapedGroupSignalError(cmd.ProcessState, groupID, procgroup.Cleanup(groupID))
		waitDone <- errors.Join(waitErr, runner.NewAgentProcessCleanupError(cleanupErr))
	}()
	records := make(chan scanResult, 16)
	readerDone := make(chan struct{})
	go func() { defer close(readerDone); scan(ctx, output, records) }()
	stderr := &tailBuffer{}
	stderrDone := make(chan error, 1)
	go func() { _, err := io.Copy(stderr, stderrReader); stderrDone <- err }()
	writeDone := make(chan error, 1)
	writeStarted := false
	defer func() {
		var waitErr error
		waited := false
		if turnErr == nil {
			timer := time.NewTimer(procgroup.DefaultTerminationGrace)
			select {
			case waitErr = <-waitDone:
				waited = true
			case <-ctx.Done():
				turnErr = errors.Join(turnErr, ctx.Err())
			case <-timer.C:
			}
			timer.Stop()
		}
		if !waited {
			terminateErr := procgroup.TerminateTree(cmd, groupID)
			cancel()
			waitErr = <-waitDone
			terminateErr = procgroup.ReapedGroupSignalError(cmd.ProcessState, groupID, terminateErr)
			turnErr = errors.Join(turnErr, runner.NewAgentProcessCleanupError(terminateErr))
			if errors.Is(waitErr, runner.ErrAgentTurnCleanup) {
				turnErr = errors.Join(turnErr, waitErr)
			}
		} else if waitErr != nil {
			turnErr = errors.Join(turnErr, &infrastructureError{err: fmt.Errorf("antigravity process exit: %w", waitErr), provider: true})
		}
		cancel()
		closePipe(input, &turnErr)
		if writeStarted && !state.promptWritten {
			if err := <-writeDone; err != nil && turnErr == nil {
				turnErr = err
			}
		}
		if errors.Is(waitErr, runner.ErrAgentTurnCleanup) {
			closePipe(stderrReader, &turnErr)
			closePipe(output, &turnErr)
		}
		turnErr = errors.Join(turnErr, <-stderrDone)
		<-readerDone
		if turnErr != nil && stderr.String() != "" {
			turnErr = fmt.Errorf("%w; Antigravity stderr: %s", turnErr, stderr.String())
		}
	}()
	if err := errors.Join(inputReader.Close(), outputWriter.Close(), stderrWriter.Close()); err != nil {
		return nil, result, &infrastructureError{err: err, startup: true}
	}
	if err := procgroup.Deprioritize(cmd); err != nil {
		return nil, result, &infrastructureError{err: err, startup: true}
	}
	identity, err := procgroup.Inspect(cmd)
	if err != nil {
		return nil, result, &infrastructureError{err: err, startup: true}
	}
	if err := emit(runner.AgentUpdate{Type: runner.AgentUpdateProcessStarted, ProcessIdentity: "antigravity-" + strconv.Itoa(cmd.Process.Pid), WorkerProcess: identity}); err != nil {
		return nil, result, err
	}

	writeStarted = true
	go func() { writeDone <- writePrompt(input, req, imagePaths) }()
	state = &turnState{req: req, emit: emit, lifetime: lifetime, provider: b.provider(req), effort: b.effort(req)}
	err = b.exchange(ctx, records, writeDone, state)
	result = state.result()
	if err != nil {
		err = errors.Join(ctx.Err(), err)
	}
	return state, result, err
}

func writePrompt(input *os.File, req runner.AgentTurnRequest, imagePaths []string) error {
	prompt := req.Prompt
	if req.ToolInstructions != "" {
		prompt += "\n\n" + req.ToolInstructions
	}
	if len(imagePaths) > 0 {
		var b strings.Builder
		b.WriteString(prompt)
		b.WriteString("\n\nAttached image files (inspect directly with read_file):")
		for _, path := range imagePaths {
			b.WriteString("\n- ")
			b.WriteString(path)
		}
		prompt = b.String()
	}
	record := map[string]any{"event": "user", "message": map[string]string{"role": "user", "content": prompt}}
	if err := json.NewEncoder(input).Encode(record); err != nil {
		return &infrastructureError{err: fmt.Errorf("write Antigravity prompt: %w", err), startup: true}
	}
	if err := input.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		return &infrastructureError{err: fmt.Errorf("close Antigravity prompt: %w", err), startup: true}
	}
	return nil
}

func writeAttachmentImages(tempDir string, images []runner.AgentAttachment) (string, []string, error) {
	if len(images) == 0 {
		return "", nil, nil
	}
	if tempDir == "" {
		return "", nil, errors.New("antigravity image attachments require a worker scratch directory")
	}
	directory, err := os.MkdirTemp(tempDir, "antigravity-attachments-")
	if err != nil {
		return "", nil, fmt.Errorf("create Antigravity attachment directory: %w", err)
	}
	paths := make([]string, 0, len(images))
	for index, image := range images {
		name := sanitizeAttachmentFileName(image)
		path := filepath.Join(directory, fmt.Sprintf("%02d-%s", index+1, name))
		relative, relErr := filepath.Rel(directory, path)
		if relErr != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || strings.ContainsRune(relative, filepath.Separator) {
			return "", nil, errors.Join(fmt.Errorf("invalid attachment file name %q", image.Name), os.RemoveAll(directory))
		}
		if err := os.WriteFile(path, image.Content, 0o600); err != nil {
			return "", nil, errors.Join(fmt.Errorf("write Antigravity image attachment: %w", err), os.RemoveAll(directory))
		}
		paths = append(paths, path)
	}
	return directory, paths, nil
}

func sanitizeAttachmentFileName(attachment runner.AgentAttachment) string {
	base := filepath.Base(strings.TrimSpace(attachment.Name))
	var b strings.Builder
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	name := strings.Trim(b.String(), "._")
	if name == "" {
		name = "image"
	}
	ext := filepath.Ext(name)
	if ext == "" {
		switch attachment.MIME {
		case "image/jpeg":
			ext = ".jpg"
		case "image/webp":
			ext = ".webp"
		case "image/gif":
			ext = ".gif"
		default:
			ext = ".png"
		}
		name += ext
	}
	const maxNameBytes = 128
	if len(name) > maxNameBytes {
		stem := strings.TrimSuffix(name, ext)
		if len(ext) > 16 {
			ext = ""
		}
		keep := max(maxNameBytes-len(ext), 1)
		if len(stem) > keep {
			stem = stem[:keep]
		}
		name = stem + ext
	}
	return name
}

func closePipe(file *os.File, result *error) {
	if err := file.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		*result = errors.Join(*result, err)
	}
}

type tailBuffer struct{ buf []byte }

func (b *tailBuffer) Write(p []byte) (int, error) {
	const limit = 64 * 1024
	n := len(p)
	if len(p) >= limit {
		b.buf = append(b.buf[:0], p[len(p)-limit:]...)
		return n, nil
	}
	if len(b.buf)+len(p) > limit {
		b.buf = b.buf[len(b.buf)+len(p)-limit:]
	}
	b.buf = append(b.buf, p...)
	return n, nil
}
func (b *tailBuffer) String() string { return string(b.buf) }
