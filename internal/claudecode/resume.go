package claudecode

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
)

func (b *AgentBackend) verifyResume(ctx context.Context, process runner.AgentProcessRequest, resume runner.AgentResume) error {
	if b == nil {
		return runner.ErrAgentResumeUnsupported
	}
	sessionID := strings.TrimSpace(resume.SessionID)
	if sessionID == "" {
		return runner.ErrAgentResumeUnsupported
	}
	ctx = contextOrBackground(ctx)
	launch, finish := process.OwnProviderLaunch(ctx)
	verifyErr, cleanupErr := b.verifyResumeSession(launch, process, sessionID)
	return errors.Join(verifyErr, finish(cleanupErr))
}

func (b *AgentBackend) verifyResumeSession(ctx context.Context, process runner.AgentProcessRequest, sessionID string) (error, error) {
	req := runner.AgentTurnRequest{
		Workspace:   process.Workspace,
		TempDir:     process.TempDir,
		Environment: process.Environment,
		Resume:      runner.AgentResume{SessionID: sessionID},
		ReadOnly:    true,
		TextOnly:    true,
	}
	cmd, sandboxSettings, err := b.commandWithStreamInput(ctx, req, true)
	if err != nil {
		return err, nil
	}
	procgroup.SetEnvironment(cmd, req.Environment)
	procgroup.SetTempDir(cmd, req.TempDir)
	if sandboxSettings != nil {
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{"CLAUDE_CODE_TMPDIR": req.TempDir}})
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("create claude resume stdin pipe: %w", err), nil
	}
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		return errors.Join(fmt.Errorf("create claude resume stdout pipe: %w", err), stdin.Close()), nil
	}
	stderrReader, stderrWriter, err := os.Pipe()
	if err != nil {
		return errors.Join(
			fmt.Errorf("create claude resume stderr pipe: %w", err),
			stdin.Close(),
			stdout.Close(),
			stdoutWriter.Close(),
		), nil
	}
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter
	stderr := newTailBuffer(b.options.StderrTailBytes)

	procgroup.Configure(ctx, cmd)
	startedAt := time.Now()
	if err := procgroup.StartAuthorized(ctx, cmd); err != nil {
		return nil, errors.Join(
			fmt.Errorf("start claude resume verification: %w", err),
			stdin.Close(),
			stdout.Close(),
			stdoutWriter.Close(),
			stderrReader.Close(),
			stderrWriter.Close(),
		)
	}
	processGroupID := procgroup.GroupID(cmd)
	waitCleanup := b.waitAndCleanup
	if waitCleanup == nil {
		waitCleanup = waitAndCleanup
	}
	var cleanupErr error
	var terminateErr error
	terminate := func() {
		if err := procgroup.TerminateTree(cmd, processGroupID); err != nil {
			terminateErr = errors.Join(terminateErr, err)
		}
	}
	if err := errors.Join(stdoutWriter.Close(), stderrWriter.Close()); err != nil {
		terminate()
		waitErr := waitCleanup(ctx, cmd, processGroupID, startedAt)
		if err := procgroup.ReapedGroupSignalError(cmd.ProcessState, processGroupID, terminateErr); err != nil {
			cleanupErr = errors.Join(cleanupErr, runner.ErrWorkerProcessReap, fmt.Errorf("terminate claude process tree: %w", err))
		}
		if errors.Is(waitErr, runner.ErrWorkerProcessReap) {
			cleanupErr = errors.Join(cleanupErr, waitErr)
			waitErr = nil
		}
		return errors.Join(fmt.Errorf("close claude resume output writers: %w", err), stdin.Close(), waitErr, stdout.Close(), stderrReader.Close()), cleanupErr
	}

	stderrDone := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(stderr, stderrReader)
		stderrDone <- copyErr
	}()
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- waitCleanup(ctx, cmd, processGroupID, startedAt)
	}()

	stdoutReader := bufio.NewReaderSize(stdout, maxControlHandshakeLineBytes)
	subtypes := []string{"initialize"}
	if sandboxSettings != nil {
		subtypes = []string{"initialize", "get_settings"}
	}
	handshakeDone := make(chan error, 1)
	go func() {
		handshakeDone <- verifyControlHandshake(stdin, stdoutReader, subtypes, sandboxSettings)
	}()

	var verifyErr error
	var waitErr error
	var closeErr error
	var terminalDone chan error
	stdoutClosed := false
	closeStdout := func() {
		if stdoutClosed {
			return
		}
		stdoutClosed = true
		if err := stdout.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			closeErr = errors.Join(closeErr, err)
		}
	}
	stderrClosed := false
	closeStderr := func() {
		if stderrClosed {
			return
		}
		stderrClosed = true
		if err := stderrReader.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			closeErr = errors.Join(closeErr, err)
		}
	}
	select {
	case verifyErr = <-handshakeDone:
		if err := stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			verifyErr = errors.Join(verifyErr, err)
		}
		if verifyErr != nil {
			terminate()
			select {
			case waitErr = <-waitDone:
			case <-ctx.Done():
				verifyErr = errors.Join(verifyErr, context.Cause(ctx))
				terminate()
				waitErr = <-waitDone
			}
		} else {
			terminalDone = make(chan error, 1)
			go func() {
				terminalDone <- readTerminalControlOutput(stdoutReader, sandboxSettings)
			}()
			waitFinished := false
			for !waitFinished {
				select {
				case waitErr = <-waitDone:
					waitFinished = true
				case terminalErr := <-terminalDone:
					terminalDone = nil
					if terminalErr != nil {
						verifyErr = errors.Join(verifyErr, terminalErr)
						terminate()
					}
				case <-ctx.Done():
					verifyErr = errors.Join(verifyErr, context.Cause(ctx))
					terminate()
					waitErr = <-waitDone
					waitFinished = true
				}
			}
		}
	case <-ctx.Done():
		verifyErr = context.Cause(ctx)
		if err := stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			verifyErr = errors.Join(verifyErr, err)
		}
		terminate()
		waitErr = <-waitDone
		closeStdout()
		<-handshakeDone
	}

	if err := procgroup.ReapedGroupSignalError(cmd.ProcessState, processGroupID, terminateErr); err != nil {
		cleanupErr = errors.Join(cleanupErr, runner.ErrWorkerProcessReap, fmt.Errorf("terminate claude process tree: %w", err))
	}
	if errors.Is(waitErr, runner.ErrWorkerProcessReap) {
		cleanupErr = errors.Join(cleanupErr, waitErr)
	}
	if terminalDone != nil {
		var terminalErr error
		interruptedStdout := false
		if ctx.Err() != nil || cleanupErr != nil {
			interruptedStdout = true
			closeStdout()
			terminalErr = <-terminalDone
		} else {
			select {
			case terminalErr = <-terminalDone:
			case <-ctx.Done():
				interruptedStdout = true
				verifyErr = errors.Join(verifyErr, context.Cause(ctx))
				closeStdout()
				terminalErr = <-terminalDone
			}
		}
		if terminalErr != nil && (!interruptedStdout || !errors.Is(terminalErr, os.ErrClosed)) {
			verifyErr = errors.Join(verifyErr, terminalErr)
		}
	}
	var stderrErr error
	interruptedStderr := false
	if ctx.Err() != nil || cleanupErr != nil {
		interruptedStderr = true
		closeStderr()
		stderrErr = <-stderrDone
	} else {
		select {
		case stderrErr = <-stderrDone:
		case <-ctx.Done():
			interruptedStderr = true
			verifyErr = errors.Join(verifyErr, context.Cause(ctx))
			closeStderr()
			stderrErr = <-stderrDone
		}
	}
	closeStdout()
	closeStderr()
	if stderrErr != nil && (!interruptedStderr || !errors.Is(stderrErr, os.ErrClosed)) {
		waitErr = errors.Join(waitErr, fmt.Errorf("read claude resume stderr: %w", stderrErr))
	}
	if verifyErr != nil {
		if ctxErr := sandboxHandshakeContextErr(ctx); ctxErr != nil && !isDefinitiveHandshakeError(verifyErr) {
			return &sandboxHandshakeError{err: errors.Join(ctxErr, verifyErr, closeErr)}, cleanupErr
		}
		if ctx.Err() != nil {
			return errors.Join(verifyErr, closeErr), cleanupErr
		}
		return errors.Join(withStderrTail(verifyErr, stderr.String()), closeErr), cleanupErr
	}
	if cleanupErr != nil {
		return closeErr, withStderrTail(cleanupErr, stderr.String())
	}
	if waitErr != nil {
		return errors.Join(withStderrTail(fmt.Errorf("%w: %w", ErrResumeUnavailable, waitErr), stderr.String()), closeErr), nil
	}
	return closeErr, nil
}
