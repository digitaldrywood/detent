package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"sync"

	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/gate"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type validatorCommands struct {
	validationSem chan struct{}
	mu            sync.Mutex
	results       []gate.CommandResult
	failure       error
	run           workspace.ReviewCommandRunner
	info          workspace.Info
	issue         workspace.Issue
	base          string
	shell         string
}

func (v *validatorCommands) validationSlot() chan struct{} {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.validationSem == nil {
		v.validationSem = make(chan struct{}, 1)
	}
	return v.validationSem
}

func (v *validatorCommands) reuse(tree string, receipts []gate.CommandResult) {
	if tree == "" {
		return
	}
	latest := make(map[string]gate.CommandResult)
	seen := make(map[string]bool)
	var commands []string
	for _, receipt := range receipts {
		if receipt.HeadSHA != v.issue.PullRequestHeadSHA || receipt.TreeSHA != tree {
			continue
		}
		if receipt.ReceiptID != "" {
			if seen[receipt.ReceiptID] {
				continue
			}
			seen[receipt.ReceiptID] = true
		}
		_, exists := latest[receipt.Command]
		if !exists {
			commands = append(commands, receipt.Command)
		}
		latest[receipt.Command] = receipt
	}
	for _, command := range commands {
		receipt := latest[command]
		if workspace.ValidationCoversHead(&receipt, command, v.issue.PullRequestHeadSHA) {
			v.results = append(v.results, receipt)
		}
	}
}

func (v *validatorCommands) execute(ctx context.Context, command string, validation bool) (receipt gate.CommandResult, resultErr error) {
	return v.executeWith(ctx, command, validation, func(ctx context.Context) (gate.CommandResult, error) {
		return v.run.RunReviewCommand(ctx, v.info, v.issue, command)
	})
}

func isPureContextCanceled(err error) bool {
	if err == nil {
		return false
	}
	if err == context.Canceled {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs := joined.Unwrap()
		found := false
		for _, child := range errs {
			if child == nil {
				continue
			}
			if !isPureContextCanceled(child) {
				return false
			}
			found = true
		}
		return found
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		return isPureContextCanceled(wrapped)
	}
	return false
}

func isBenignValidationCommandCancel(ctx context.Context, err error) bool {
	if !isPureContextCanceled(err) || isFatalSiblingEvaluationError(err) {
		return false
	}
	return ctx == nil || !isFatalSiblingEvaluationError(context.Cause(ctx))
}

func wrapValidationCommandError(ctx context.Context, err error) error {
	if ctx != nil {
		if cause := context.Cause(ctx); cause != nil && isFatalSiblingEvaluationError(cause) && !errors.Is(err, cause) {
			err = errors.Join(err, cause)
		}
	}
	return fmt.Errorf("%w: validation command: %w", ErrValidatorInfrastructure, err)
}

func (v *validatorCommands) executeWith(ctx context.Context, command string, validation bool, run func(context.Context) (gate.CommandResult, error)) (receipt gate.CommandResult, resultErr error) {
	if validation {
		slot := v.validationSlot()
		select {
		case slot <- struct{}{}:
			defer func() { <-slot }()
		case <-ctx.Done():
			err := ctx.Err()
			if isBenignValidationCommandCancel(ctx, err) {
				return gate.CommandResult{}, err
			}
			err = wrapValidationCommandError(ctx, err)
			v.mu.Lock()
			v.failure = err
			v.mu.Unlock()
			return gate.CommandResult{}, err
		}
	}
	defer func() {
		if resultErr != nil && !isBenignValidationCommandCancel(ctx, resultErr) {
			v.mu.Lock()
			v.failure = resultErr
			v.mu.Unlock()
		}
	}()
	result, err := run(ctx)
	if err != nil {
		if isBenignValidationCommandCancel(ctx, err) {
			return result, err
		}
		return result, wrapValidationCommandError(ctx, err)
	}
	if result.Command != command || result.HeadSHA != v.issue.PullRequestHeadSHA || result.TreeSHA == "" {
		return result, fmt.Errorf("%w: validation command evidence differs from reviewed content", ErrValidatorInfrastructure)
	}

	if validation && result.ExitCode != 0 {
		attributeCommandFailure(ctx, v.run, v.info, v.issue, v.base, &result)
	}

	v.mu.Lock()
	v.results = append(v.results, result)
	v.mu.Unlock()
	return result, nil
}

func (v *validatorCommands) tools() ([]AgentTool, AgentToolHandler) {
	return []AgentTool{
		{Name: "detent_run_validation", Description: "Run one required acceptance validation command through the host on the immutable reviewed head; returns a host command receipt with observed exit status and output to assess under WORKFLOW.md. Use detent_read_source for source inspection.", InputSchema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"],"additionalProperties":false}`)},
		{Name: "detent_read_source", Description: "Read a file or list files from the pinned review head or base. Returns a host command receipt for source inspection, never test execution. Pages start at byte offset 0 and default to 16384 bytes; length must be 1..16384. Text boundaries align to complete UTF-8 characters; a short length may return one whole character and an offset within a character includes its beginning. Receipts identify the actual byte range, total size, next_offset and eof; request subsequent relevant pages explicitly. A failed read is retained but may be recovered by a successful read; missing criterion evidence remains unverified.", InputSchema: json.RawMessage(`{"type":"object","properties":{"operation":{"type":"string","enum":["read","list"]},"revision":{"type":"string","enum":["head","base"]},"path":{"type":"string"},"offset":{"type":"integer","minimum":0},"length":{"type":"integer","minimum":1,"maximum":16384}},"required":["operation","revision","path"],"additionalProperties":false}`), Concurrent: true},
	}, func(ctx context.Context, call AgentToolCall) (AgentToolResult, error) {
		var result gate.CommandResult
		var err error
		switch call.Name {
		case "detent_run_validation":
			var input struct {
				Command string `json:"command"`
			}
			if err := json.Unmarshal(call.Arguments, &input); err != nil {
				return AgentToolResult{}, err
			}
			result, err = v.execute(ctx, input.Command, true)
		case "detent_read_source":
			command, gitArgs, selection, parseErr := v.sourceCommand(call.Arguments)
			if parseErr != nil {
				return AgentToolResult{Content: parseErr.Error()}, nil
			}
			if reader, ok := v.run.(workspace.ReviewSourceReader); ok {
				result, err = v.executeWith(ctx, command, false, func(ctx context.Context) (gate.CommandResult, error) {
					return reader.ReadReviewSource(ctx, v.info, v.issue, command, gitArgs, selection)
				})
			} else {
				result, err = v.execute(workspace.WithReviewOutputRange(ctx, selection), command, false)
			}
		default:
			return AgentToolResult{Content: "unsupported tool"}, nil
		}
		if err != nil {
			return AgentToolResult{}, err
		}
		data, err := json.Marshal(result)
		return AgentToolResult{Success: result.ExitCode == 0, Content: string(data)}, err
	}
}

func (v *validatorCommands) sourceCommand(raw json.RawMessage) (string, []string, workspace.ReviewOutputRange, error) {
	var input struct {
		Operation string `json:"operation"`
		Revision  string `json:"revision"`
		Path      string `json:"path"`
		Offset    int64  `json:"offset"`
		Length    *int   `json:"length"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return "", nil, workspace.ReviewOutputRange{}, err
	}
	selection := workspace.ReviewOutputRange{Offset: input.Offset, Length: workspace.ReviewSourcePageBytes}
	if input.Length != nil {
		selection.Length = *input.Length
	}
	if selection.Offset < 0 || selection.Length < 1 || selection.Length > workspace.ReviewSourcePageBytes {
		return "", nil, workspace.ReviewOutputRange{}, errors.New("source offset must be nonnegative and length must be 1..16384 bytes")
	}
	if !fs.ValidPath(input.Path) || strings.ContainsAny(input.Path, "\x00\\") {
		return "", nil, workspace.ReviewOutputRange{}, errors.New("source path must be a repository-relative file or directory")
	}
	commit := v.issue.PullRequestHeadSHA
	switch input.Revision {
	case "head":
	case "base":
		commit = v.base
	default:
		return "", nil, workspace.ReviewOutputRange{}, errors.New("source revision must be the pinned head or base")
	}
	if !changerequest.ValidHash(commit, 40) && !changerequest.ValidHash(commit, 64) {
		return "", nil, workspace.ReviewOutputRange{}, errors.New("pinned source revision is unavailable")
	}
	args := []string{"--no-pager", "--literal-pathspecs"}
	switch input.Operation {
	case "read":
		args = append(args, "show", "--no-ext-diff", "--no-textconv", commit+":"+input.Path)
	case "list":
		args = append(args, "ls-tree", "-r", "--name-only", commit, "--", input.Path)
	default:
		return "", nil, workspace.ReviewOutputRange{}, errors.New("source operation must be read or list")
	}
	return commandshell.WithArgs("git", v.shell, args), args, selection, nil
}

func (v *validatorCommands) apply(result *gate.ValidatorResult) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	result.Commands = slices.Clone(v.results)
	return v.failure
}

func (v *validatorCommands) evidence() ([]gate.CommandResult, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.results), v.failure
}

func attributeCommandFailure(ctx context.Context, runner workspace.ReviewCommandRunner, info workspace.Info, issue workspace.Issue, base string, result *gate.CommandResult) {
	if result.ExitCode == 0 {
		return
	}
	if result.ExitCode == gate.TemporaryFailureExitCode {
		gate.NormalizeCommandAttribution(base, result.HeadSHA, result)
		return
	}
	var reproduction gate.CommandResult
	err := errors.New("base reproduction is unavailable")
	if host, ok := runner.(interface {
		RunBaseCommand(context.Context, workspace.Info, workspace.Issue, string, string) (gate.CommandResult, error)
	}); ok {
		reproduction, err = host.RunBaseCommand(ctx, info, issue, base, result.Command)
	}
	workspace.AttributeCommandFailure(result, base, reproduction, err)
}
