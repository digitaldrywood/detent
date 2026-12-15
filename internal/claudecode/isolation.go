package claudecode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"reflect"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/procgroup"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
)

func IsolationSettings(p isolation.Policy) (map[string]any, error) {
	return isolationSettings(p, "")
}

func isolationSettings(p isolation.Policy, toolAddress string) (map[string]any, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	sandbox := map[string]any{"enabled": false}
	settings := map[string]any{"sandbox": sandbox}
	if p.Tier == isolation.NativeTrusted {
		return settings, nil
	}
	sockets := []string{}
	for _, service := range p.HostServices {
		sockets = append(sockets, strings.TrimPrefix(service, "unix:"))
	}
	sandbox["enabled"] = true
	sandbox["failIfUnavailable"] = true
	sandbox["allowUnsandboxedCommands"] = false
	sandbox["autoAllowBashIfSandboxed"] = true
	sandbox["excludedCommands"] = []string{}
	sandbox["enableWeakerNestedSandbox"] = false
	sandbox["allowAppleEvents"] = false
	denyRead := []string{"~/.ssh", "~/.aws", "~/Library/Keychains", "/Library/Keychains"}
	denyTools := []string{"Read(~/.ssh/**)", "Read(~/.aws/**)", "Read(~/Library/Keychains/**)", "Read(//Library/Keychains/**)"}
	filesystem := map[string]any{"allowWrite": p.WritableRoots, "disabled": false}
	var allowRead []string
	if namespace := p.CacheNamespace(); namespace != "" {
		denyRead = append(denyRead, namespace)
	}
	if p.BuildCache != "" {
		allowRead = append(allowRead, p.BuildCache)
		filesystem["denyWrite"] = []string{p.BuildCache + ".maintenance"}
	}
	if p.PinScratchRoot != "" {
		denyRead = append(denyRead, p.PinScratchRoot)
		for _, root := range p.WritableRoots {
			if isolation.Within(p.PinScratchRoot, root) {
				allowRead = append(allowRead, root)
			}
		}
	}
	if p.CacheNamespace() != "" || p.PinScratchRoot != "" {
		denyTools = append(denyTools, "Read", "Glob", "Grep")
		filesystem["allowRead"] = allowRead
	}
	filesystem["denyRead"] = denyRead
	sandbox["filesystem"] = filesystem
	domains := isolation.Domains()
	domains = append(domains, p.ExtraNetworkDomains...)
	if toolAddress != "" {
		domains = append(domains, toolAddress)
	}
	if p.AllowLocalBinding {
		domains = append(domains, "localhost", "127.0.0.1", "::1")
	}
	sandbox["network"] = map[string]any{"allowedDomains": domains, "allowUnixSockets": sockets, "allowAllUnixSockets": false, "allowLocalBinding": p.AllowLocalBinding, "strictAllowlist": true}
	settings["permissions"] = map[string]any{"disableBypassPermissionsMode": "disable", "deny": denyTools}
	return settings, nil
}

func VerifySandboxCommand(ctx context.Context, cmd *exec.Cmd, settings map[string]any) error {
	procgroup.Configure(ctx, cmd)
	cmd.Cancel = func() error { return procgroup.TerminateTree(cmd, procgroup.GroupID(cmd)) }
	cmd.WaitDelay = time.Second
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		return errors.Join(err, input.Close())
	}
	cmd.Stderr = io.Discard
	wait, err := commandshell.StartCommand(ctx, cmd)
	if err != nil {
		return errors.Join(err, input.Close())
	}
	groupID := procgroup.GroupID(cmd)
	_, err = verifySandboxProcess(ctx, input, output, settings)
	closeErr := input.Close()
	definitive := isDefinitiveHandshakeError(err)
	if err != nil {
		terminateErr := procgroup.TerminateTree(cmd, groupID)
		if !definitive {
			err = errors.Join(err, closeErr, terminateErr)
		}
	} else {
		err = closeErr
	}
	waitErr := wait()
	cleanupErr := procgroup.Cleanup(groupID)
	if definitive {
		return errors.Join(err, cleanupErr)
	}
	return errors.Join(err, waitErr, cleanupErr)
}

const maxControlHandshakeLineBytes = 1 << 20

type sandboxHandshakeError struct {
	err error
}

func (e *sandboxHandshakeError) Error() string {
	return "claude isolation handshake: " + e.err.Error()
}

func (e *sandboxHandshakeError) Unwrap() error {
	return e.err
}

type sandboxVerificationError struct {
	err error
}

func (e *sandboxVerificationError) Error() string {
	return e.err.Error()
}

func (e *sandboxVerificationError) Unwrap() error {
	return e.err
}

func isDefinitiveHandshakeError(err error) bool {
	var verified *sandboxVerificationError
	return errors.As(err, &verified) || errors.Is(err, ErrResumeUnavailable)
}

func sandboxHandshakeContextErr(ctx context.Context) error {
	if ctx == nil || ctx.Err() == nil {
		return nil
	}
	ctxErr := ctx.Err()
	cause := context.Cause(ctx)
	if cause == nil {
		return ctxErr
	}
	if errors.Is(cause, ctxErr) {
		return cause
	}
	return errors.Join(cause, ctxErr)
}

func verifySandboxProcess(ctx context.Context, input io.Writer, output io.Reader, settings map[string]any) (*bufio.Reader, error) {
	ctx = contextOrBackground(ctx)
	reader := bufio.NewReaderSize(output, maxControlHandshakeLineBytes)
	done := make(chan error, 1)
	go func() {
		done <- verifyControlHandshake(input, reader, []string{"initialize", "get_settings"}, settings)
	}()
	select {
	case err := <-done:
		if err != nil && !isDefinitiveHandshakeError(err) {
			if ctxErr := sandboxHandshakeContextErr(ctx); ctxErr != nil {
				return nil, &sandboxHandshakeError{err: errors.Join(ctxErr, err)}
			}
		}
		return reader, err
	case <-ctx.Done():
		select {
		case err := <-done:
			if err == nil {
				return reader, nil
			}
			if isDefinitiveHandshakeError(err) {
				return nil, err
			}
			if ctxErr := sandboxHandshakeContextErr(ctx); ctxErr != nil {
				return nil, &sandboxHandshakeError{err: errors.Join(ctxErr, err)}
			}
			return nil, err
		default:
			return nil, &sandboxHandshakeError{err: sandboxHandshakeContextErr(ctx)}
		}
	}
}

type controlHandshakeMessage struct {
	Type                 string `json:"type"`
	Subtype              string `json:"subtype"`
	IsError              bool   `json:"is_error"`
	StartupFailureReason string `json:"startup_failure_reason"`
	Response             struct {
		Subtype   string `json:"subtype"`
		RequestID string `json:"request_id"`
		Response  struct {
			Effective map[string]any `json:"effective"`
		} `json:"response"`
	} `json:"response"`
}

func (m controlHandshakeMessage) rejectionError() error {
	if m.Type != "result" || (!m.IsError && m.StartupFailureReason == "" && !strings.HasPrefix(strings.TrimSpace(m.Subtype), "error")) {
		return nil
	}
	reason := strings.TrimSpace(m.StartupFailureReason)
	if reason == "" {
		reason = strings.TrimSpace(m.Subtype)
	}
	if reason == "" {
		return ErrResumeUnavailable
	}
	return fmt.Errorf("%w: %s", ErrResumeUnavailable, reason)
}

func readControlRejection(reader *bufio.Reader) error {
	for {
		line, readErr := reader.ReadSlice('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil
		}
		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			var response controlHandshakeMessage
			if err := json.Unmarshal([]byte(trimmed), &response); err == nil {
				if rejection := response.rejectionError(); rejection != nil {
					return rejection
				}
			}
		}
		if readErr != nil {
			return nil
		}
	}
}

func readTerminalControlOutput(reader *bufio.Reader, settings map[string]any) error {
	for {
		line, readErr := reader.ReadSlice('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			if settings == nil && errors.Is(readErr, bufio.ErrBufferFull) {
				return fmt.Errorf("%w: %w", ErrResumeUnavailable, readErr)
			}
			return readErr
		}
		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			var response controlHandshakeMessage
			if err := json.Unmarshal([]byte(trimmed), &response); err == nil {
				if rejection := response.rejectionError(); rejection != nil {
					return rejection
				}
			}
		}
		if readErr != nil {
			return nil
		}
	}
}

func verifyControlHandshake(input io.Writer, reader *bufio.Reader, subtypes []string, settings map[string]any) error {
	encoder := json.NewEncoder(input)
	for _, subtype := range subtypes {
		if err := encoder.Encode(map[string]any{"type": "control_request", "request_id": subtype, "request": map[string]any{"subtype": subtype}}); err != nil {
			if rejection := readControlRejection(reader); rejection != nil {
				return rejection
			}
			return err
		}
		for {
			line, readErr := reader.ReadSlice('\n')
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				if settings == nil && errors.Is(readErr, bufio.ErrBufferFull) {
					return fmt.Errorf("%w: %w", ErrResumeUnavailable, readErr)
				}
				return readErr
			}
			trimmed := strings.TrimSpace(string(line))
			if trimmed == "" {
				if readErr != nil {
					if errors.Is(readErr, io.EOF) && settings == nil {
						return ErrResumeUnavailable
					}
					return readErr
				}
				continue
			}
			var response controlHandshakeMessage
			if err := json.Unmarshal([]byte(trimmed), &response); err != nil {
				if settings != nil {
					return &sandboxVerificationError{err: errors.New("invalid Claude isolation response")}
				}
				return fmt.Errorf("%w: invalid claude resume response", ErrResumeUnavailable)
			}
			if rejection := response.rejectionError(); rejection != nil {
				return rejection
			}
			if response.Type != "control_response" || response.Response.RequestID != subtype {
				if readErr != nil {
					if errors.Is(readErr, io.EOF) && settings == nil {
						return ErrResumeUnavailable
					}
					return readErr
				}
				continue
			}
			if response.Response.Subtype != "success" {
				if settings != nil {
					return &sandboxVerificationError{err: errors.New("claude cannot verify effective isolation settings")}
				}
				return fmt.Errorf("%w: control request %s failed", ErrResumeUnavailable, subtype)
			}
			if subtype == "get_settings" && settings != nil {
				if err := VerifyEffectiveIsolation(settings, response.Response.Response.Effective); err != nil {
					return err
				}
			}
			break
		}
	}
	return nil
}

func VerifyEffectiveIsolation(expected, effective map[string]any) error {
	encoded, err := json.Marshal(expected)
	if err != nil {
		return err
	}
	var normalized map[string]any
	if err := json.Unmarshal(encoded, &normalized); err != nil {
		return err
	}
	if !containsIsolationSettings(effective, normalized) {
		return &sandboxVerificationError{err: errors.New("claude effective settings do not enforce runner isolation")}
	}
	return nil
}

func containsIsolationSettings(actual, expected map[string]any) bool {
	for key, value := range expected {
		got, exists := actual[key]
		if !exists {
			return false
		}
		if nested, ok := value.(map[string]any); ok {
			provided, ok := got.(map[string]any)
			if !ok || !containsIsolationSettings(provided, nested) {
				return false
			}
		} else if !reflect.DeepEqual(got, value) {
			return false
		}
	}
	return true
}
