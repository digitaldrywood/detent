package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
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
