package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
)

const defaultStderrTailBytes = 64 * 1024

type Transport interface {
	Send(context.Context, Message) error
	Receive(context.Context) (Message, error)
	Close(context.Context) error
}

type TransportFactory interface {
	NewTransport(context.Context) (Transport, error)
}

type CommandFactory func(context.Context) *exec.Cmd

type LocalTransportFactory struct {
	newCommand CommandFactory
	prepare    func(context.Context) error
}

type LocalTransportOption func(*LocalTransportFactory)

func WithLaunchPreparation(prepare func(context.Context) error) LocalTransportOption {
	return func(factory *LocalTransportFactory) {
		factory.prepare = prepare
	}
}

type localTransport struct {
	cmd                  *exec.Cmd
	processGroupID       int
	workerProcess        procgroup.Identity
	startedAt            time.Time
	usageHandler         func(procgroup.Usage)
	readyAt              time.Time
	exitedAt             time.Time
	exitStatus           string
	stdin                io.WriteCloser
	stdout               io.ReadCloser
	stderr               io.ReadCloser
	stderrTail           *tailBuffer
	codec                *Codec
	received             chan transportResult
	readStop             chan struct{}
	readDone             chan struct{}
	stderrDone           chan error
	done                 chan struct{}
	sendLock             chan struct{}
	waitErr              error
	cleanupErr           error
	waitMu               sync.Mutex
	readStopOnce         sync.Once
	closeOnce            sync.Once
	closeErr             error
	readDrainErr         error
	sentMessages         uint64
	receivedMessages     uint64
	readFailed           bool
	terminationRequested bool
	cleanupComplete      bool
}

type transportResult struct {
	msg Message
	err error
}

type reapedTransportTimeoutError struct {
	Process backendcapacity.StartupProcessEvidence
}

func (*reapedTransportTimeoutError) Error() string {
	return context.DeadlineExceeded.Error()
}

func (*reapedTransportTimeoutError) Unwrap() error {
	return context.DeadlineExceeded
}

func (e *reapedTransportTimeoutError) cleanupEvidence() backendcapacity.StartupProcessEvidence {
	return e.Process
}

type tailBuffer struct {
	mu      sync.Mutex
	limit   int
	buf     []byte
	written int64
}

type workerTempDirContextKey struct{}
type workerEnvironmentContextKey struct{}
type workerWorkspaceContextKey struct{}

func NewLocalTransportFactory(newCommand CommandFactory, options ...LocalTransportOption) (*LocalTransportFactory, error) {
	if newCommand == nil {
		return nil, errors.New("command factory is nil")
	}

	factory := &LocalTransportFactory{newCommand: newCommand}
	for _, option := range options {
		option(factory)
	}
	return factory, nil
}

func (f *LocalTransportFactory) NewTransport(ctx context.Context) (Transport, error) {
	ctx = contextOrBackground(ctx)
	if f.prepare != nil {
		if err := f.prepare(ctx); err != nil {
			return nil, fmt.Errorf("prepare launch: %w", err)
		}
	}

	cmd := f.newCommand(ctx)
	if cmd == nil {
		return nil, errors.New("command factory returned nil command")
	}
	if runtime.GOOS == "darwin" {
		path, err := filepath.EvalSymlinks(cmd.Path)
		if err != nil {
			return nil, fmt.Errorf("resolve codex executable: %w", err)
		}
		cmd.Path = path
	}
	workspace := workerWorkspace(ctx)
	if workspace != "" {
		cmd.Dir = workspace
	}
	procgroup.SetEnvironment(cmd, workerEnvironment(ctx))
	if workspace != "" {
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{"PWD": workspace}})
	}
	procgroup.SetTempDir(cmd, workerTempDir(ctx))

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}

	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		closeErr := stdin.Close()
		if closeErr != nil {
			return nil, errors.Join(
				fmt.Errorf("create stdout pipe: %w", err),
				fmt.Errorf("close stdin pipe: %w", closeErr),
			)
		}
		return nil, fmt.Errorf("create stdout pipe: %w", err)
	}
	stderr, stderrWriter, err := os.Pipe()
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("create stderr pipe: %w", err),
			stdin.Close(),
			stdout.Close(),
			stdoutWriter.Close(),
		)
	}
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter

	procgroup.Configure(ctx, cmd)
	if err := procgroup.StartAuthorized(ctx, cmd); err != nil {
		return nil, errors.Join(
			fmt.Errorf("start command: %w", err),
			closeIgnoringClosed(stdin),
			closeIgnoringClosed(stdout),
			closeIgnoringClosed(stdoutWriter),
			closeIgnoringClosed(stderr),
			closeIgnoringClosed(stderrWriter),
		)
	}
	processStartedAt := time.Now().UTC()
	groupID := procgroup.GroupID(cmd)
	if err := errors.Join(stdoutWriter.Close(), stderrWriter.Close()); err != nil {
		terminateErr := procgroup.TerminateTree(cmd, groupID)
		waitErr := cmd.Wait()
		procgroup.RecordUsage(procgroup.UsageHandler(ctx), cmd.ProcessState, processStartedAt)
		terminateErr = procgroup.ReapedGroupSignalError(cmd.ProcessState, groupID, terminateErr)
		cleanupErr := procgroup.ReapedGroupSignalError(cmd.ProcessState, groupID, procgroup.Cleanup(groupID))
		return nil, errors.Join(
			fmt.Errorf("close parent output writers: %w", err),
			terminateErr,
			waitErr,
			cleanupErr,
			stdin.Close(),
			stdout.Close(),
			stderr.Close(),
		)
	}

	transport := &localTransport{
		cmd:            cmd,
		processGroupID: groupID,
		startedAt:      processStartedAt,
		usageHandler:   procgroup.UsageHandler(ctx),
		stdin:          stdin,
		stdout:         stdout,
		stderr:         stderr,
		stderrTail:     newTailBuffer(defaultStderrTailBytes),
		codec:          NewCodec(stdout, stdin),
		received:       make(chan transportResult, 64),
		readStop:       make(chan struct{}),
		readDone:       make(chan struct{}),
		stderrDone:     make(chan error, 1),
		done:           make(chan struct{}),
		sendLock:       make(chan struct{}, 1),
	}
	transport.sendLock <- struct{}{}
	go transport.readLoop()
	go transport.readStderr()

	if err := procgroup.Deprioritize(cmd); err != nil {
		return nil, transport.abortStart(fmt.Errorf("deprioritize worker process: %w", err))
	}
	workerProcess, err := procgroup.Inspect(cmd)
	if err != nil {
		return nil, transport.abortStart(fmt.Errorf("inspect worker process: %w", err))
	}
	transport.workerProcess = workerProcess
	go transport.wait()

	return transport, nil
}

func withWorkerTempDir(ctx context.Context, path string) context.Context {
	ctx = contextOrBackground(ctx)
	path = strings.TrimSpace(path)
	if path == "" {
		return ctx
	}
	return context.WithValue(ctx, workerTempDirContextKey{}, path)
}

func workerTempDir(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	path, ok := ctx.Value(workerTempDirContextKey{}).(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(path)
}

func withWorkerEnvironment(ctx context.Context, environment procgroup.Environment) context.Context {
	ctx = contextOrBackground(ctx)
	if len(environment.Variables) == 0 && len(environment.PathPrefixes) == 0 {
		return ctx
	}
	return context.WithValue(ctx, workerEnvironmentContextKey{}, environment)
}

func workerEnvironment(ctx context.Context) procgroup.Environment {
	if ctx == nil {
		return procgroup.Environment{}
	}
	environment, ok := ctx.Value(workerEnvironmentContextKey{}).(procgroup.Environment)
	if !ok {
		return procgroup.Environment{}
	}
	return environment
}

func withWorkerWorkspace(ctx context.Context, path string) context.Context {
	ctx = contextOrBackground(ctx)
	path = strings.TrimSpace(path)
	if path == "" {
		return ctx
	}
	return context.WithValue(ctx, workerWorkspaceContextKey{}, path)
}

func workerWorkspace(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	path, ok := ctx.Value(workerWorkspaceContextKey{}).(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(path)
}

func (t *localTransport) Send(ctx context.Context, msg Message) error {
	ctx = contextOrBackground(ctx)

	if err := t.acquireSend(ctx); err != nil {
		return err
	}
	defer t.releaseSend()

	writeDone := make(chan error, 1)
	go func() {
		err := t.codec.WriteMessage(msg)
		if err == nil {
			t.waitMu.Lock()
			t.sentMessages++
			t.waitMu.Unlock()
		}
		writeDone <- err
	}()

	select {
	case err := <-writeDone:
		return err
	case <-ctx.Done():
		select {
		case err := <-writeDone:
			return err
		default:
		}

		closeErr := t.closeStdin()
		writeErr := <-writeDone
		if closeErr != nil {
			return transportContextError(ctx.Err(), "close stdin", closeErr)
		}
		if writeErr != nil {
			return transportContextError(ctx.Err(), "write stdin", writeErr)
		}
		return ctx.Err()
	}
}

func (t *localTransport) Receive(ctx context.Context) (Message, error) {
	ctx = contextOrBackground(ctx)

	select {
	case <-ctx.Done():
		return Message{}, ctx.Err()
	case result, ok := <-t.received:
		if !ok {
			return Message{}, t.receiveError(ctx, io.EOF)
		}
		if result.err != nil {
			return Message{}, t.receiveError(ctx, result.err)
		}
		return result.msg, nil
	}
}

func (t *localTransport) Close(ctx context.Context) error {
	ctx = contextOrBackground(ctx)

	t.stopReading()
	closeErr := t.closeStdin()

	select {
	case <-t.done:
		waitErr := t.waitError()
		if waitErr != nil {
			waitErr = withStderrTail(waitErr, t.stderrText())
		}
		if closeErr != nil {
			closeErr = fmt.Errorf("close stdin: %w", closeErr)
		}
		return errors.Join(closeErr, waitErr)
	case <-ctx.Done():
		var killErr error
		t.waitMu.Lock()
		t.terminationRequested = true
		t.waitMu.Unlock()
		killErr = procgroup.TerminateTree(t.cmd, t.processGroupID)

		select {
		case <-t.done:
			return t.closeAfterTermination(ctx.Err(), killErr, closeErr)
		case <-time.After(time.Second):
		}

		if killErr != nil {
			return errors.Join(runner.ErrWorkerProcessReap, transportContextError(ctx.Err(), "kill process", killErr), closeErr)
		}
		return errors.Join(runner.ErrWorkerProcessReap, ctx.Err(), closeErr)
	}
}

func (t *localTransport) closeAfterTermination(cause, killErr, closeErr error) error {
	killErr = procgroup.ReapedGroupSignalError(t.cmd.ProcessState, t.processGroupID, killErr)
	waitErr := t.waitError()
	process := t.StartupProcessEvidence()
	var exitErr *exec.ExitError
	processExited := waitErr == nil || errors.As(waitErr, &exitErr)
	if errors.Is(cause, context.DeadlineExceeded) && killErr == nil && closeErr == nil && t.cleanupErr == nil && process.TerminationRequested && process.ExitObserved && process.CleanupComplete && processExited {
		return &reapedTransportTimeoutError{Process: process}
	}
	return errors.Join(cause, killErr, closeErr, waitErr)
}

func (t *localTransport) ProcessIdentity() string {
	if t.cmd == nil || t.cmd.Process == nil {
		return ""
	}
	return strconv.Itoa(t.cmd.Process.Pid)
}

func (t *localTransport) WorkerProcess() procgroup.Identity {
	return t.workerProcess
}

func (t *localTransport) MarkStartupReady(readyAt time.Time) {
	t.waitMu.Lock()
	defer t.waitMu.Unlock()
	if t.readyAt.IsZero() {
		t.readyAt = readyAt.UTC()
	}
}

func (t *localTransport) StartupProcessEvidence() backendcapacity.StartupProcessEvidence {
	t.waitMu.Lock()
	defer t.waitMu.Unlock()
	startedAt := t.startedAt
	if !t.workerProcess.StartedAt.IsZero() {
		startedAt = t.workerProcess.StartedAt.UTC()
	}
	evidence := backendcapacity.StartupProcessEvidence{
		StartedAt:            timePointer(startedAt),
		Ready:                !t.readyAt.IsZero(),
		ReadyAt:              timePointer(t.readyAt),
		ExitObserved:         !t.exitedAt.IsZero(),
		ExitedAt:             timePointer(t.exitedAt),
		ExitStatus:           strings.TrimSpace(t.exitStatus),
		SentMessages:         t.sentMessages,
		ReceivedMessages:     t.receivedMessages,
		ReceiveQueueDepth:    len(t.received),
		ReadFailed:           t.readFailed,
		TerminationRequested: t.terminationRequested,
		CleanupComplete:      t.cleanupComplete,
	}
	if t.stderrTail != nil {
		t.stderrTail.mu.Lock()
		evidence.StderrBytes = t.stderrTail.written
		t.stderrTail.mu.Unlock()
	}
	if !startedAt.IsZero() && !t.readyAt.IsZero() {
		evidence.ReadyAfterMS = max(t.readyAt.Sub(startedAt).Milliseconds(), 0)
	}
	if !startedAt.IsZero() && !t.exitedAt.IsZero() {
		evidence.ExitAfterMS = max(t.exitedAt.Sub(startedAt).Milliseconds(), 0)
	}
	return evidence
}

func transportContextError(ctxErr error, operation string, err error) error {
	return fmt.Errorf("%w: %s: %w", ctxErr, operation, err)
}

func (t *localTransport) acquireSend(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.done:
		return t.closedError()
	case <-t.sendLock:
		select {
		case <-t.done:
			t.releaseSend()
			return t.closedError()
		default:
			return nil
		}
	}
}

func (t *localTransport) releaseSend() {
	t.sendLock <- struct{}{}
}

func (t *localTransport) closeStdin() error {
	t.closeOnce.Do(func() {
		t.closeErr = t.stdin.Close()
		if errors.Is(t.closeErr, os.ErrClosed) {
			t.closeErr = nil
		}
	})
	return t.closeErr
}

func (t *localTransport) closedError() error {
	select {
	case <-t.done:
		return t.processExitError(errors.New("transport closed"))
	default:
	}
	if err := t.waitError(); err != nil {
		return fmt.Errorf("transport closed: %w", err)
	}
	return errors.New("transport closed")
}

func (t *localTransport) readLoop() {
	defer close(t.readDone)
	defer close(t.received)

	for {
		msg, err := t.codec.ReadMessage()
		if err != nil {
			t.waitMu.Lock()
			t.readFailed = !errors.Is(err, io.EOF)
			t.waitMu.Unlock()
			if !t.readingStopped() {
				t.publishReceived(transportResult{err: err})
			}
			if !errors.Is(err, io.EOF) {
				t.readDrainErr = t.codec.drain()
			}
			return
		}
		t.waitMu.Lock()
		t.receivedMessages++
		t.waitMu.Unlock()

		if t.readingStopped() {
			continue
		}
		t.publishReceived(transportResult{msg: msg})
	}
}

func (t *localTransport) readStderr() {
	_, err := io.Copy(t.stderrTail, t.stderr)
	t.stderrDone <- err
}

func (t *localTransport) wait() {
	err := t.cmd.Wait()
	procgroup.RecordUsage(t.usageHandler, t.cmd.ProcessState, t.startedAt)
	t.waitMu.Lock()
	t.exitedAt = time.Now().UTC()
	if t.cmd != nil && t.cmd.ProcessState != nil {
		t.exitStatus = t.cmd.ProcessState.String()
	}
	t.waitMu.Unlock()
	cleanupErr := procgroup.ReapedGroupSignalError(t.cmd.ProcessState, t.processGroupID, procgroup.Cleanup(t.processGroupID))
	if cleanupErr != nil {
		cleanupErr = errors.Join(runner.ErrWorkerProcessReap, cleanupErr)
	}
	<-t.readDone
	cleanupErr = errors.Join(cleanupErr, t.readDrainErr)
	if stderrErr := <-t.stderrDone; stderrErr != nil {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("read codex stderr: %w", stderrErr))
	}
	if closeErr := errors.Join(t.stdout.Close(), t.stderr.Close()); closeErr != nil {
		cleanupErr = errors.Join(cleanupErr, closeErr)
	}
	t.waitMu.Lock()
	t.cleanupErr = cleanupErr
	t.waitErr = errors.Join(err, cleanupErr)
	t.cleanupComplete = true
	t.waitMu.Unlock()
	close(t.done)
}

func (t *localTransport) abortStart(cause error) error {
	t.stopReading()
	closeErr := t.closeStdin()
	terminateErr := procgroup.TerminateTree(t.cmd, t.processGroupID)
	waitErr := t.cmd.Wait()
	procgroup.RecordUsage(t.usageHandler, t.cmd.ProcessState, t.startedAt)
	terminateErr = procgroup.ReapedGroupSignalError(t.cmd.ProcessState, t.processGroupID, terminateErr)
	cleanupErr := procgroup.ReapedGroupSignalError(t.cmd.ProcessState, t.processGroupID, procgroup.Cleanup(t.processGroupID))
	<-t.readDone
	stderrErr := <-t.stderrDone
	pipeCloseErr := errors.Join(t.stdout.Close(), t.stderr.Close())
	err := errors.Join(cause, closeErr, terminateErr, waitErr, cleanupErr, stderrErr, pipeCloseErr)
	return withStderrTail(err, t.stderrText())
}

func (t *localTransport) receiveError(ctx context.Context, cause error) error {
	if !errors.Is(cause, io.EOF) {
		return cause
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.done:
		return t.processExitError(cause)
	}
}

func (t *localTransport) processExitError(cause error) error {
	status := "unknown status"
	if t.cmd != nil && t.cmd.ProcessState != nil {
		status = t.cmd.ProcessState.String()
	}
	err := fmt.Errorf("%w: codex app-server process exited (%s)", cause, status)
	if waitErr := t.waitError(); waitErr != nil {
		err = fmt.Errorf("%w: wait error: %w", err, waitErr)
	}
	return withStderrTail(err, t.stderrText())
}

func (t *localTransport) stderrText() string {
	if t == nil || t.stderrTail == nil {
		return ""
	}
	return t.stderrTail.String()
}

func (t *localTransport) publishReceived(result transportResult) bool {
	if t.readStop == nil {
		t.received <- result
		return true
	}

	select {
	case <-t.readStop:
		return false
	default:
	}

	select {
	case t.received <- result:
		return true
	case <-t.readStop:
		return false
	}
}

func (t *localTransport) readingStopped() bool {
	if t.readStop == nil {
		return false
	}

	select {
	case <-t.readStop:
		return true
	default:
		return false
	}
}

func (t *localTransport) stopReading() {
	if t.readStop == nil {
		return
	}
	t.readStopOnce.Do(func() {
		close(t.readStop)
	})
}

func (t *localTransport) waitError() error {
	t.waitMu.Lock()
	defer t.waitMu.Unlock()
	return t.waitErr
}

func newTailBuffer(limit int) *tailBuffer {
	if limit <= 0 {
		limit = defaultStderrTailBytes
	}
	return &tailBuffer{limit: limit}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.written += int64(len(p))
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.limit {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-b.limit:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func withStderrTail(err error, stderr string) error {
	stderr = strings.TrimSpace(stderr)
	if stderr == "" {
		return err
	}
	return fmt.Errorf("%w: stderr: %s", err, stderr)
}

func closeIgnoringClosed(closer io.Closer) error {
	if closer == nil {
		return nil
	}
	err := closer.Close()
	if errors.Is(err, os.ErrClosed) {
		return nil
	}
	return err
}

func contextOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func timePointer(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	value = value.UTC()
	return &value
}
