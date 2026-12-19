package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type sequenceCommandRunner struct {
	results    []gate.CommandResult
	baseResult gate.CommandResult
	baseErr    error
	index      int
}

func (r *sequenceCommandRunner) RunReviewCommand(context.Context, workspace.Info, workspace.Issue, string) (gate.CommandResult, error) {
	res := r.results[r.index]
	r.index++
	return res, nil
}

func (r *sequenceCommandRunner) RunBaseCommand(context.Context, workspace.Info, workspace.Issue, string, string) (gate.CommandResult, error) {
	return r.baseResult, r.baseErr
}

func TestValidatorCommandsPreserveAIVerdictOnFailedCommand(t *testing.T) {
	t.Parallel()

	base := strings.Repeat("a", 40)
	head := strings.Repeat("b", 40)
	tree := strings.Repeat("c", 40)

	tests := []struct {
		name            string
		commands        []gate.CommandResult
		baseErr         error
		verdict         string
		summary         string
		wantExitCodes   []int
		wantAttribution string
	}{
		{
			name: "pass preserved after baseline failure",
			commands: []gate.CommandResult{
				{ReceiptID: "rcpt_fail", Command: "go test ./pkg/foo", HeadSHA: head, TreeSHA: tree, ExitCode: 1, Output: "foo_test.go:12: baseline failure\n", FinishedAt: time.Now()},
			},
			verdict:         gate.ValidatorVerdictPass,
			summary:         "Verified failure is a pre-existing baseline failure.",
			wantExitCodes:   []int{1},
			wantAttribution: "independent",
		},
		{
			name: "pass preserved after non-zero validation failure without base reproduction",
			commands: []gate.CommandResult{
				{ReceiptID: "rcpt_fail", Command: "go test ./pkg/bar", HeadSHA: head, TreeSHA: tree, ExitCode: 2, Output: "bar_test.go:8: fail\n", FinishedAt: time.Now()},
			},
			baseErr:         errors.New("base unavailable"),
			verdict:         gate.ValidatorVerdictPass,
			summary:         "AI judged command output under WORKFLOW.md.",
			wantExitCodes:   []int{2},
			wantAttribution: "unknown",
		},
		{
			name: "rework preserved after failed validation command",
			commands: []gate.CommandResult{
				{ReceiptID: "rcpt_fail", Command: "go test ./pkg/baz", HeadSHA: head, TreeSHA: tree, ExitCode: 1, Output: "baz_test.go:20: regression\n", FinishedAt: time.Now()},
			},
			baseErr:         errors.New("base unavailable"),
			verdict:         gate.ValidatorVerdictRework,
			summary:         "Introduced regression requires rework.",
			wantExitCodes:   []int{1},
			wantAttribution: "unknown",
		},
		{
			name: "wait preserved after failed validation command",
			commands: []gate.CommandResult{
				{ReceiptID: "rcpt_fail", Command: "go test ./pkg/qux", HeadSHA: head, TreeSHA: tree, ExitCode: 1, Output: "qux_test.go:5: fail\n", FinishedAt: time.Now()},
			},
			baseErr:         errors.New("base unavailable"),
			verdict:         gate.ValidatorVerdictWait,
			summary:         "Waiting on external clarification.",
			wantExitCodes:   []int{1},
			wantAttribution: "unknown",
		},
		{
			name: "pass preserved with both failed and passing receipts retained",
			commands: []gate.CommandResult{
				{ReceiptID: "rcpt_fail", Command: "go test ./pkg/baseline", HeadSHA: head, TreeSHA: tree, ExitCode: 1, Output: "baseline_test.go:3: pre-existing\n", FinishedAt: time.Now()},
				{ReceiptID: "rcpt_pass", Command: "go test ./pkg/changed", HeadSHA: head, TreeSHA: tree, ExitCode: 0, Output: "ok\n", FinishedAt: time.Now()},
			},
			verdict:         gate.ValidatorVerdictPass,
			summary:         "Changed package passes; baseline failure verified.",
			wantExitCodes:   []int{1, 0},
			wantAttribution: "independent",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			baseResult := tc.commands[0]
			baseResult.HeadSHA = base
			host := &sequenceCommandRunner{
				results:    tc.commands,
				baseResult: baseResult,
				baseErr:    tc.baseErr,
			}
			commands := &validatorCommands{
				run:   host,
				base:  base,
				issue: workspace.Issue{PullRequestHeadSHA: head},
			}
			for _, cmd := range tc.commands {
				if _, err := commands.execute(t.Context(), cmd.Command, true); err != nil {
					t.Fatalf("execute(%q): %v", cmd.Command, err)
				}
			}

			result := gate.ValidatorResult{
				Verdict: tc.verdict,
				Summary: tc.summary,
			}
			if err := commands.apply(&result); err != nil {
				t.Fatalf("apply: %v", err)
			}
			if result.Verdict != tc.verdict {
				t.Fatalf("verdict=%q want=%q summary=%q", result.Verdict, tc.verdict, result.Summary)
			}
			if result.Summary != tc.summary {
				t.Fatalf("summary=%q want=%q", result.Summary, tc.summary)
			}
			if len(result.Commands) != len(tc.wantExitCodes) {
				t.Fatalf("got %d command receipts, want %d", len(result.Commands), len(tc.wantExitCodes))
			}
			for i, wantExit := range tc.wantExitCodes {
				got := result.Commands[i]
				want := tc.commands[i]
				if got.ReceiptID != want.ReceiptID || got.Command != want.Command || got.ExitCode != wantExit || got.HeadSHA != head || got.TreeSHA != tree || got.Output != want.Output {
					t.Fatalf("receipt[%d]=%+v want exit=%d head=%s tree=%s", i, got, wantExit, head, tree)
				}
			}
			if result.Commands[0].Attribution != tc.wantAttribution {
				t.Fatalf("receipt[0].Attribution=%q want=%q", result.Commands[0].Attribution, tc.wantAttribution)
			}
		})
	}
}

type blockingValidationRunner struct {
	head              string
	tree              string
	validationStarted chan struct{}
	releaseValidation chan struct{}
	secondStarted     chan struct{}
	validationCalls   int
}

func (r *blockingValidationRunner) RunReviewCommand(ctx context.Context, _ workspace.Info, _ workspace.Issue, command string) (gate.CommandResult, error) {
	r.validationCalls++
	if r.validationCalls == 1 {
		close(r.validationStarted)
		select {
		case <-r.releaseValidation:
		case <-ctx.Done():
			return gate.CommandResult{}, ctx.Err()
		}
	} else if r.secondStarted != nil {
		close(r.secondStarted)
	}
	return gate.CommandResult{ReceiptID: "rcpt_val", Command: command, HeadSHA: r.head, TreeSHA: r.tree, ExitCode: 0}, nil
}

func (r *blockingValidationRunner) ReadReviewSource(_ context.Context, _ workspace.Info, _ workspace.Issue, command string, _ []string, _ workspace.ReviewOutputRange) (gate.CommandResult, error) {
	return gate.CommandResult{ReceiptID: "rcpt_read", Command: command, HeadSHA: r.head, TreeSHA: r.tree, ExitCode: 0, Output: "source"}, nil
}

func TestValidatorCommandsReadSourceDoesNotBlockOnValidation(t *testing.T) {
	t.Parallel()

	base := strings.Repeat("a", 40)
	head := strings.Repeat("b", 40)
	tree := strings.Repeat("c", 40)

	for _, tc := range []struct {
		name               string
		secondTool         string
		secondArgs         string
		wantConcurrentDone bool
	}{
		{
			name:               "read source completes while validation is running",
			secondTool:         "detent_read_source",
			secondArgs:         `{"operation":"read","revision":"head","path":"main.go"}`,
			wantConcurrentDone: true,
		},
		{
			name:               "second validation stays serialized behind first validation",
			secondTool:         "detent_run_validation",
			secondArgs:         `{"command":"go vet ./..."}`,
			wantConcurrentDone: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				host := &blockingValidationRunner{
					head:              head,
					tree:              tree,
					validationStarted: make(chan struct{}),
					releaseValidation: make(chan struct{}),
					secondStarted:     make(chan struct{}),
				}
				released := false
				release := func() {
					if !released {
						released = true
						close(host.releaseValidation)
					}
				}
				defer func() {
					release()
					synctest.Wait()
				}()

				commands := &validatorCommands{
					run:   host,
					base:  base,
					issue: workspace.Issue{PullRequestHeadSHA: head},
				}
				_, handler := commands.tools()

				firstDone := make(chan error, 1)
				go func() {
					_, err := handler(t.Context(), AgentToolCall{Name: "detent_run_validation", Arguments: []byte(`{"command":"go test ./..."}`)})
					firstDone <- err
				}()
				<-host.validationStarted

				secondDone := make(chan error, 1)
				go func() {
					_, err := handler(t.Context(), AgentToolCall{Name: tc.secondTool, Arguments: []byte(tc.secondArgs)})
					secondDone <- err
				}()

				synctest.Wait()
				if tc.wantConcurrentDone {
					select {
					case err := <-secondDone:
						if err != nil {
							t.Fatalf("second tool error = %v", err)
						}
					default:
						t.Fatal("read source blocked while validation was running")
					}
					release()
					if err := <-firstDone; err != nil {
						t.Fatalf("first validation error = %v", err)
					}
					return
				}

				select {
				case <-host.secondStarted:
					t.Fatal("second validation started while first validation was still running")
				default:
				}
				release()
				if err := <-firstDone; err != nil {
					t.Fatalf("first validation error = %v", err)
				}
				if err := <-secondDone; err != nil {
					t.Fatalf("second validation error = %v", err)
				}
			})
		})
	}
}

func TestValidatorCommandsCancelDoesNotLatchInfrastructureFailure(t *testing.T) {
	t.Parallel()

	base := strings.Repeat("a", 40)
	head := strings.Repeat("b", 40)
	tree := strings.Repeat("c", 40)

	cleanupErr := errors.New("cleanup failed")

	tests := []struct {
		name           string
		waitSlotCancel bool
		cancelCause    error
		runErr         error
		wantErrIs      error
		wantCause      error
		wantFatal      bool
		wantInfra      bool
		wantLatch      bool
	}{
		{
			name:      "direct context canceled does not latch infrastructure failure",
			runErr:    context.Canceled,
			wantErrIs: context.Canceled,
		},
		{
			name:      "wrapped context canceled does not latch infrastructure failure",
			runErr:    fmt.Errorf("run command: %w", context.Canceled),
			wantErrIs: context.Canceled,
		},
		{
			name:      "single-child joined context canceled does not latch infrastructure failure",
			runErr:    errors.Join(context.Canceled),
			wantErrIs: context.Canceled,
		},
		{
			name:           "slot wait context canceled does not latch infrastructure failure",
			waitSlotCancel: true,
			wantErrIs:      context.Canceled,
		},
		{
			name:      "mixed cancel and deadline exceeded latches infrastructure failure",
			runErr:    errors.Join(context.Canceled, context.DeadlineExceeded),
			wantErrIs: ErrValidatorInfrastructure,
			wantCause: context.DeadlineExceeded,
			wantInfra: true,
			wantLatch: true,
		},
		{
			name:      "mixed cancel and cleanup error latches infrastructure failure",
			runErr:    errors.Join(context.Canceled, cleanupErr),
			wantErrIs: ErrValidatorInfrastructure,
			wantCause: cleanupErr,
			wantInfra: true,
			wantLatch: true,
		},
		{
			name:        "fatal authority cancel cause on run preserves sentinel",
			cancelCause: ErrExecutionAuthorityUnavailable,
			runErr:      context.Canceled,
			wantErrIs:   ErrValidatorInfrastructure,
			wantCause:   ErrExecutionAuthorityUnavailable,
			wantFatal:   true,
			wantInfra:   true,
			wantLatch:   true,
		},
		{
			name:        "fatal reap cancel cause on run preserves sentinel",
			cancelCause: ErrWorkerProcessReap,
			runErr:      context.Canceled,
			wantErrIs:   ErrValidatorInfrastructure,
			wantCause:   ErrWorkerProcessReap,
			wantFatal:   true,
			wantInfra:   true,
			wantLatch:   true,
		},
		{
			name:        "fatal operator stop cancel cause on run preserves sentinel",
			cancelCause: ErrOperatorStopped,
			runErr:      context.Canceled,
			wantErrIs:   ErrValidatorInfrastructure,
			wantCause:   ErrOperatorStopped,
			wantFatal:   true,
			wantInfra:   true,
			wantLatch:   true,
		},
		{
			name:           "fatal authority cancel cause on slot wait preserves sentinel",
			cancelCause:    ErrExecutionAuthorityUnavailable,
			waitSlotCancel: true,
			wantErrIs:      ErrValidatorInfrastructure,
			wantCause:      ErrExecutionAuthorityUnavailable,
			wantFatal:      true,
			wantInfra:      true,
			wantLatch:      true,
		},
		{
			name:           "fatal reap cancel cause on slot wait preserves sentinel",
			cancelCause:    ErrWorkerProcessReap,
			waitSlotCancel: true,
			wantErrIs:      ErrValidatorInfrastructure,
			wantCause:      ErrWorkerProcessReap,
			wantFatal:      true,
			wantInfra:      true,
			wantLatch:      true,
		},
		{
			name:           "fatal operator stop cancel cause on slot wait preserves sentinel",
			cancelCause:    ErrOperatorStopped,
			waitSlotCancel: true,
			wantErrIs:      ErrValidatorInfrastructure,
			wantCause:      ErrOperatorStopped,
			wantFatal:      true,
			wantInfra:      true,
			wantLatch:      true,
		},
		{
			name:      "fatal error joined with cancel still latches infrastructure failure",
			runErr:    errors.Join(ErrWorkerProcessReap, context.Canceled),
			wantErrIs: ErrValidatorInfrastructure,
			wantCause: ErrWorkerProcessReap,
			wantFatal: true,
			wantInfra: true,
			wantLatch: true,
		},
		{
			name:      "deadline exceeded still latches infrastructure failure",
			runErr:    context.DeadlineExceeded,
			wantErrIs: ErrValidatorInfrastructure,
			wantCause: context.DeadlineExceeded,
			wantInfra: true,
			wantLatch: true,
		},
		{
			name:      "non-canceled launch error still latches infrastructure failure",
			runErr:    errors.New("exec: binary not found"),
			wantErrIs: ErrValidatorInfrastructure,
			wantInfra: true,
			wantLatch: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			commands := &validatorCommands{
				base:  base,
				issue: workspace.Issue{PullRequestHeadSHA: head},
			}

			callCtx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			if tc.cancelCause != nil {
				cancel(tc.cancelCause)
			}

			var err error
			if tc.waitSlotCancel {
				slot := commands.validationSlot()
				slot <- struct{}{}
				if tc.cancelCause == nil {
					cancel(nil)
				}
				_, err = commands.executeWith(callCtx, "go test ./...", true, func(context.Context) (gate.CommandResult, error) {
					t.Fatal("run should not execute after canceled slot wait")
					return gate.CommandResult{}, nil
				})
				<-slot
			} else {
				_, err = commands.executeWith(callCtx, "go test ./...", true, func(context.Context) (gate.CommandResult, error) {
					return gate.CommandResult{}, tc.runErr
				})
			}

			if !errors.Is(err, tc.wantErrIs) {
				t.Fatalf("executeWith() error = %v, want %v", err, tc.wantErrIs)
			}
			if tc.wantCause != nil && !errors.Is(err, tc.wantCause) {
				t.Fatalf("executeWith() error = %v, want cause %v", err, tc.wantCause)
			}
			if gotFatal := isFatalSiblingEvaluationError(err); gotFatal != tc.wantFatal {
				t.Fatalf("isFatalSiblingEvaluationError(err) = %t, want %t (err=%v)", gotFatal, tc.wantFatal, err)
			}
			if gotInfra := errors.Is(err, ErrValidatorInfrastructure); gotInfra != tc.wantInfra {
				t.Fatalf("errors.Is(err, ErrValidatorInfrastructure) = %t, want %t (err=%v)", gotInfra, tc.wantInfra, err)
			}

			_, evidenceErr := commands.evidence()
			if tc.wantLatch {
				if !errors.Is(evidenceErr, ErrValidatorInfrastructure) {
					t.Fatalf("evidence() error = %v, want ErrValidatorInfrastructure", evidenceErr)
				}
				if tc.wantCause != nil && !errors.Is(evidenceErr, tc.wantCause) {
					t.Fatalf("evidence() error = %v, want cause %v", evidenceErr, tc.wantCause)
				}
				if gotFatal := isFatalSiblingEvaluationError(evidenceErr); gotFatal != tc.wantFatal {
					t.Fatalf("isFatalSiblingEvaluationError(evidenceErr) = %t, want %t (err=%v)", gotFatal, tc.wantFatal, evidenceErr)
				}
				return
			}
			if evidenceErr != nil {
				t.Fatalf("evidence() error = %v, want nil after benign cancel", evidenceErr)
			}

			receipt, err := commands.executeWith(t.Context(), "go test ./internal/runner", true, func(context.Context) (gate.CommandResult, error) {
				return gate.CommandResult{
					ReceiptID: "rcpt_after_cancel",
					Command:   "go test ./internal/runner",
					HeadSHA:   head,
					TreeSHA:   tree,
					ExitCode:  0,
				}, nil
			})
			if err != nil {
				t.Fatalf("subsequent executeWith() error = %v", err)
			}
			var result gate.ValidatorResult
			if err := commands.apply(&result); err != nil {
				t.Fatalf("apply() error = %v, want nil", err)
			}
			if len(result.Commands) != 1 || result.Commands[0].ReceiptID != receipt.ReceiptID {
				t.Fatalf("apply() commands = %+v, want [%s]", result.Commands, receipt.ReceiptID)
			}
		})
	}
}
