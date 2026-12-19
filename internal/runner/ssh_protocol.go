package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/connector"
	githubconnector "github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/forgeavailability"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

const SSHProtocolVersion = 8

// SSHPeer multiplexes worker callbacks and their replies over the authenticated
// SSH channel. Neither endpoint needs a listening socket or an on-disk request.
type writeDeadliner interface {
	SetWriteDeadline(time.Time) error
}

type SSHPeer struct {
	ctx            context.Context //nolint:containedctx // The peer owns the SSH channel lifetime across concurrent calls and callbacks.
	cancel         context.CancelFunc
	closeOnce      sync.Once
	output         io.Writer
	outputCloser   io.Closer
	outputDeadline writeDeadliner
	decoder        *json.Decoder
	writer         chan struct{}
	mu             sync.Mutex
	pending        map[uint64]chan sshMessage
	sequence       atomic.Uint64
	handle         func(context.Context, string, []json.RawMessage) (any, error)
}

type sshMessage struct {
	ID        uint64
	Method    string            `json:",omitempty"`
	Arguments []json.RawMessage `json:",omitempty"`
	Result    json.RawMessage   `json:",omitempty"`
	Error     *sshError         `json:",omitempty"`
	Deadline  time.Time         `json:",omitzero"`
}

func NewSSHPeer(ctx context.Context, input io.Reader, output io.Writer, handle func(context.Context, string, []json.RawMessage) (any, error)) *SSHPeer {
	ctx, cancel := context.WithCancel(ctx)
	var outputCloser io.Closer
	if closer, ok := output.(io.Closer); ok && output != os.Stdout && output != os.Stderr {
		outputCloser = closer
	}
	var outputDeadline writeDeadliner
	if deadliner, ok := output.(writeDeadliner); ok {
		outputDeadline = deadliner
	}
	p := &SSHPeer{
		ctx: ctx, cancel: cancel, output: output, outputCloser: outputCloser, outputDeadline: outputDeadline,
		decoder: json.NewDecoder(input),
		writer:  make(chan struct{}, 1), pending: make(map[uint64]chan sshMessage), handle: handle,
	}
	go p.read(ctx)
	return p
}

func (p *SSHPeer) Context() context.Context { return p.ctx }

func (p *SSHPeer) Close() {
	p.closeOnce.Do(func() {
		p.cancel()
		if p.outputDeadline != nil {
			if err := p.outputDeadline.SetWriteDeadline(time.Now()); err != nil {
				p.cancel()
			}
		}
		if p.outputCloser != nil {
			if err := p.outputCloser.Close(); err != nil {
				return
			}
		}
	})
}

func (p *SSHPeer) interruptWrite() bool {
	if p.outputDeadline != nil {
		if err := p.outputDeadline.SetWriteDeadline(time.Now()); err == nil {
			return true
		}
	}
	if p.outputCloser != nil {
		interrupted := false
		p.closeOnce.Do(func() {
			p.cancel()
			if err := p.outputCloser.Close(); err == nil {
				interrupted = true
			}
		})
		return interrupted
	}
	return false
}

func (p *SSHPeer) writeIdle(done <-chan error) bool {
	select {
	case <-done:
		return true
	case p.writer <- struct{}{}:
		<-p.writer
		<-done
		return true
	default:
		return false
	}
}

func (p *SSHPeer) send(ctx context.Context, message sshMessage) error {
	select {
	case <-p.ctx.Done():
		return io.ErrUnexpectedEOF
	case <-ctx.Done():
		return context.Cause(ctx)
	case p.writer <- struct{}{}:
	}
	defer func() { <-p.writer }()
	if p.ctx.Err() != nil {
		return io.ErrUnexpectedEOF
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if !message.Deadline.IsZero() && !time.Now().Before(message.Deadline) {
		return context.DeadlineExceeded
	}
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if p.outputDeadline != nil {
		if deadline, ok := ctx.Deadline(); ok {
			if err := p.outputDeadline.SetWriteDeadline(deadline); err == nil {
				defer func() {
					if clearErr := p.outputDeadline.SetWriteDeadline(time.Time{}); clearErr != nil {
						p.cancel()
					}
				}()
			}
		}
	}
	n, err := p.output.Write(data)
	if err != nil && n > 0 {
		p.Close()
	}
	return err
}

func (p *SSHPeer) Call(ctx context.Context, method string, result any, args ...any) error {
	message := sshMessage{ID: p.sequence.Add(1), Method: method}
	for _, arg := range args {
		data, err := json.Marshal(arg)
		if err != nil {
			return err
		}
		message.Arguments = append(message.Arguments, data)
	}
	reply := make(chan sshMessage, 1)
	p.mu.Lock()
	p.pending[message.ID] = reply
	p.mu.Unlock()
	defer func() { p.mu.Lock(); delete(p.pending, message.ID); p.mu.Unlock() }()
	switch method {
	case "execution.Validate", "execution.Checkpoint", "execution.ObserveRuntime", "source.diff", "source.change":
		message.Deadline, _ = ctx.Deadline()
	}
	if err := p.send(ctx, message); err != nil {
		return err
	}
	select {
	case message = <-reply:
		if message.Error != nil {
			return message.Error.err()
		}
		if result != nil {
			return json.Unmarshal(message.Result, result)
		}
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-p.ctx.Done():
		return io.ErrUnexpectedEOF
	}
}

func (p *SSHPeer) read(ctx context.Context) {
	defer p.cancel()
	for {
		var message sshMessage
		if err := p.decoder.Decode(&message); err != nil {
			return
		}
		if message.Method == "" {
			p.mu.Lock()
			reply := p.pending[message.ID]
			p.mu.Unlock()
			if reply != nil {
				reply <- message
			}
			continue
		}
		// Callbacks may issue another call in the opposite direction. A separate
		// handler keeps the read loop available for that nested response.
		go func(peerCtx context.Context) {
			ctx := peerCtx
			if !message.Deadline.IsZero() {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, message.Deadline)
				defer cancel()
			}
			var result any
			err := context.Cause(ctx)
			if err == nil {
				if p.handle == nil {
					err = fmt.Errorf("unsupported SSH method %q", message.Method)
				} else {
					result, err = p.handle(ctx, message.Method, message.Arguments)
				}
			}
			response := sshMessage{ID: message.ID, Error: encodeSSHError(err)}
			if err == nil {
				response.Result, err = json.Marshal(result)
				response.Error = encodeSSHError(err)
			}
			if p.send(peerCtx, response) != nil {
				p.cancel()
			}
		}(ctx)
	}
}

// invokeSSHMethod is restricted to the caller's explicit method allowlist. It
// preserves each store/callback signature without a second persistence model.
func invokeSSHMethod(ctx context.Context, target any, method string, args []json.RawMessage) (any, error) {
	value := reflect.ValueOf(target)
	if !value.IsValid() {
		return nil, errors.New("SSH callback is unavailable")
	}
	if method != "" {
		value = value.MethodByName(method)
	}
	if !value.IsValid() || value.Kind() != reflect.Func {
		return nil, fmt.Errorf("SSH callback %q is unavailable", method)
	}
	if value.IsNil() {
		return nil, errors.New("SSH callback is unavailable")
	}
	typ := value.Type()
	inputs := make([]reflect.Value, 0, typ.NumIn())
	i := 0
	if typ.NumIn() > 0 && typ.In(0) == reflect.TypeFor[context.Context]() {
		inputs = append(inputs, reflect.ValueOf(ctx))
		i++
	}
	if len(args) != typ.NumIn()-i {
		return nil, errors.New("invalid SSH callback arguments")
	}
	for _, arg := range args {
		input := reflect.New(typ.In(i))
		if err := json.Unmarshal(arg, input.Interface()); err != nil {
			return nil, err
		}
		inputs = append(inputs, input.Elem())
		i++
	}
	outputs := value.Call(inputs)
	if len(outputs) > 0 && typ.Out(len(outputs)-1) == reflect.TypeFor[error]() {
		last := outputs[len(outputs)-1]
		if !last.IsNil() {
			callbackErr, ok := last.Interface().(error)
			if !ok {
				return nil, errors.New("invalid SSH callback error")
			}
			return nil, callbackErr
		}
		outputs = outputs[:len(outputs)-1]
	}
	if len(outputs) == 0 {
		return nil, nil //nolint:nilnil // A successful callback with no result is encoded as JSON null.
	}
	if len(outputs) != 1 {
		return nil, errors.New("invalid SSH callback result")
	}
	return outputs[0].Interface(), nil
}

// Errors keep their sentinel and structured identity across the transport so
// infrastructure and provider capacity remain attributed to the instance.
type sshError struct {
	Message  string
	Kind     string
	Data     json.RawMessage
	Children []*sshError
	Decision *tracker.FailureAttribution    `json:",omitempty"`
	Failure  *tracker.NativeTerminalFailure `json:",omitempty"`
}

func sshErrorTypes() []error {
	return []error{&CancellationCause{}, &PendingUsageError{}, &sessiontimeout.Error{}, &backendcapacity.Error{}, &WorkerGitHubTokenResolutionError{}, &WorkerGitHubBudgetMonitorError{}, &DeliverableCommandError{}, &DeliverableRecoveryError{}, &WorkspaceBranchHeldError{}, &IssueConfigurationError{}, &SessionTokenCeilingError{}, &SessionBudgetProjectionError{}, &SessionMemoryCeilingError{}, &AgentTurnCleanupError{}, &NativeImplementationReviewError{}, &forgeavailability.Error{}, &connector.TrackerAvailabilityError{}, &githubconnector.StatusError{}, &githubconnector.RESTFanoutDeferralError{}, &workspace.LandRefusal{}, &workspace.ValidationError{}, &workspace.HookError{}, &shell.UnavailableError{}, &workspace.CommandError{}, &os.PathError{}, &os.LinkError{}, &os.SyscallError{}}
}

func sshSentinels() []error {
	return []error{githubconnector.ErrRateLimited, githubconnector.ErrAuthenticationFailed, githubconnector.ErrUnexpectedStatus, context.Canceled, context.DeadlineExceeded, store.ErrNotFound, syscall.ENOSPC, os.ErrNotExist, os.ErrPermission,
		artifact.ErrInvalid, artifact.ErrIntegrity, artifact.ErrMissing, artifact.ErrStorage, artifact.ErrUnsupported,
		artifact.ErrConflict, artifact.ErrQuota, artifact.ErrExpired, artifact.ErrDenied, artifact.ErrAuthorization,
		ErrWorkspacePreparation, ErrWorkspaceBranchHeld, ErrAgentResumeUnsupported, ErrAgentResumeUnavailable, ErrReadOnlyUnsupported,
		ErrWorkerGitHubTokenResolution, ErrWorkerGitHubBudgetMonitor, ErrWorkerGitHubRESTReserved,
		ErrSessionTokenCeilingExceeded, ErrSessionBudgetProjectionExceeded, ErrSessionMemoryCeilingExceeded,
		ErrSessionDurationExceeded, ErrTurnDurationExceeded, ErrSessionTurnLimitExceeded,
		ErrOperatorStopped, ErrMergeRevoked, ErrLaneRevoked, ErrCIUnavailable, ErrModelPermitUnavailable,
		ErrMergeWorkerStartupTimeout, ErrMergeWorkerDurationExceeded, ErrAgentTurnCleanup, ErrWorkerProcessReap, ErrProviderSessionUnretired, ErrLandingNotReviewed, ErrValidatorInfrastructure,
		ErrDeliverableRecoveryExhausted, ErrSubscriptionAuthRequired, ErrHubUnavailable, ErrExecutionAuthorityUnavailable, ErrNativeRecoveryRequired, ErrWorkerSessionStartUncertain,
		ErrChangeSourceVersionSuperseded, ErrPhaseReceiptsUnsupported, ErrUsageReconciliationPending, progresscheck.ErrRoundVerdictRejected}
}

func encodeSSHError(err error) *sshError {
	if err == nil {
		return nil
	}
	wire := &sshError{Message: err.Error()}
	if carrier, ok := err.(interface {
		FailureAttribution() tracker.FailureAttribution
	}); ok {
		decision := carrier.FailureAttribution()
		wire.Decision = &decision
	}
	if provider, ok := err.(interface {
		NativeTerminalFailure() tracker.NativeTerminalFailure
	}); ok {
		failure := provider.NativeTerminalFailure().Public()
		wire.Failure = &failure
	}
	for _, sentinel := range sshSentinels() {
		if err == sentinel { //nolint:errorlint // Only exact sentinels use this encoding; wrappers retain their message and children below.
			wire.Kind = "sentinel"
			return wire
		}
	}
	for _, prototype := range sshErrorTypes() {
		if reflect.TypeOf(err) != reflect.TypeOf(prototype) {
			continue
		}
		wire.Kind = reflect.TypeOf(prototype).String()
		copy := reflect.New(reflect.TypeOf(err).Elem())
		copy.Elem().Set(reflect.ValueOf(err).Elem())
		if field := copy.Elem().FieldByName("Err"); field.IsValid() && field.CanSet() {
			field.SetZero()
		}
		data, marshalErr := json.Marshal(copy.Interface())
		if marshalErr != nil {
			// Retain the message and error chain when structured fields cannot
			// be encoded, rather than publishing an undecodable typed error.
			wire.Kind = ""
		} else {
			wire.Data = data
		}
		break
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range multi.Unwrap() {
			wire.Children = append(wire.Children, encodeSSHError(child))
		}
	} else if child := errors.Unwrap(err); child != nil {
		wire.Children = append(wire.Children, encodeSSHError(child))
	}
	return wire
}

func (wire *sshError) err() error {
	if wire == nil {
		return nil
	}
	if wire.Kind == "sentinel" {
		for _, sentinel := range sshSentinels() {
			if sentinel.Error() == wire.Message {
				return sentinel
			}
		}
	}
	var children []error
	for _, child := range wire.Children {
		children = append(children, child.err())
	}
	for _, prototype := range sshErrorTypes() {
		if reflect.TypeOf(prototype).String() != wire.Kind {
			continue
		}
		copy := reflect.New(reflect.TypeOf(prototype).Elem())
		if json.Unmarshal(wire.Data, copy.Interface()) != nil {
			break
		}
		if field := copy.Elem().FieldByName("Err"); field.IsValid() && field.CanSet() && len(children) > 0 {
			field.Set(reflect.ValueOf(errors.Join(children...)))
		}
		if decoded, ok := copy.Interface().(error); ok {
			return decoded
		}
	}
	wrapped := &sshWrappedError{message: wire.Message, children: children}
	if wire.Decision != nil {
		return &attributedFailure{err: wrapped, decision: *wire.Decision}
	}
	if wire.Failure != nil {
		return &sshTerminalError{sshWrappedError: wrapped, failure: wire.Failure.Public()}
	}
	return wrapped
}

type sshTerminalError struct {
	*sshWrappedError
	failure tracker.NativeTerminalFailure
}

func (e *sshTerminalError) NativeTerminalFailure() tracker.NativeTerminalFailure {
	return e.failure
}

type sshWrappedError struct {
	message  string
	children []error
}

func (e *sshWrappedError) Error() string   { return e.message }
func (e *sshWrappedError) Unwrap() []error { return e.children }
