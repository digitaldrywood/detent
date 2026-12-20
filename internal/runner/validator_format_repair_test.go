package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type validatorFormatRepairBackend struct {
	mu             sync.Mutex
	turns          int
	requests       []AgentTurnRequest
	verifyCalls    int
	verifyErr      error
	threadID       string
	runCommandOnce bool
	responses      func(turn int, req AgentTurnRequest, receiptID string) string
	receiptID      string
}

func (b *validatorFormatRepairBackend) VerifyResume(_ context.Context, _ AgentProcessRequest, resume AgentResume) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.verifyCalls++
	if b.verifyErr != nil {
		return b.verifyErr
	}
	if resume.ThreadID != b.threadID {
		return ErrAgentResumeUnavailable
	}
	return nil
}

func (b *validatorFormatRepairBackend) RunTurn(ctx context.Context, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	return b.RunTurnWithTools(ctx, req, nil, nil, update)
}

func (b *validatorFormatRepairBackend) RunTurnWithTools(ctx context.Context, req AgentTurnRequest, _ []AgentTool, handle AgentToolHandler, update AgentUpdateHandler) (AgentTurnResult, error) {
	b.mu.Lock()
	b.turns++
	turn := b.turns
	b.requests = append(b.requests, req)
	runCmd := b.runCommandOnce && turn == 1
	receiptID := b.receiptID
	b.mu.Unlock()

	if runCmd && handle != nil {
		out, err := handle(ctx, AgentToolCall{
			Name:      "detent_run_validation",
			Arguments: json.RawMessage(`{"command":"go test ./..."}`),
		})
		if err != nil || !out.Success {
			return AgentTurnResult{}, fmt.Errorf("detent_run_validation failed: err=%v out=%+v", err, out)
		}
		var cmd gate.CommandResult
		if err := json.Unmarshal([]byte(out.Content), &cmd); err != nil {
			return AgentTurnResult{}, err
		}
		b.mu.Lock()
		b.receiptID = cmd.ReceiptID
		receiptID = cmd.ReceiptID
		b.mu.Unlock()
	}

	delta := b.responses(turn, req, receiptID)
	if err := update(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: b.threadID, TurnID: fmt.Sprintf("turn-%d", turn)}); err != nil {
		return AgentTurnResult{}, err
	}
	if err := update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: delta}); err != nil {
		return AgentTurnResult{}, err
	}
	if err := update(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"}); err != nil {
		return AgentTurnResult{}, err
	}
	return AgentTurnResult{ThreadID: b.threadID, TurnID: fmt.Sprintf("turn-%d", turn)}, nil
}

type validatorFormatRepairWorkspace struct {
	reviewMutationWorkspace
	mu         sync.Mutex
	cmdCalls   int
	afterCalls int
}

func (w *validatorFormatRepairWorkspace) RunReviewCommand(_ context.Context, _ workspace.Info, issue workspace.Issue, command string) (gate.CommandResult, error) {
	w.mu.Lock()
	w.cmdCalls++
	id := fmt.Sprintf("cmd_%d", w.cmdCalls)
	w.mu.Unlock()
	return gate.CommandResult{
		ReceiptID: id,
		Command:   command,
		ExitCode:  0,
		HeadSHA:   issue.PullRequestHeadSHA,
		TreeSHA:   "tree-sha",
	}, nil
}

func (w *validatorFormatRepairWorkspace) AfterRun(ctx context.Context, info workspace.Info, issue workspace.Issue) {
	w.mu.Lock()
	w.afterCalls++
	w.mu.Unlock()
	w.reviewMutationWorkspace.AfterRun(ctx, info, issue)
}

func TestRunnerValidateRepairsMalformedResponseInSameSession(t *testing.T) {
	t.Parallel()

	criteria := []string{
		"Returns 200 on valid request",
		"Returns 400 on invalid request",
	}
	refs := gate.CriterionReferences(criteria)
	issue := connector.Issue{
		ID:          "issue-val-repair",
		Identifier:  "owner/repo#42",
		Description: "## Acceptance Criteria\n- " + criteria[0] + "\n- " + criteria[1] + "\n",
	}

	tests := []struct {
		name            string
		runCommandOnce  bool
		verifyErr       error
		responses       func(turn int, req AgentTurnRequest, receiptID string) string
		wantTurns       int
		wantCmdCalls    int
		wantPromptHas   string
		wantLogReason   string
		wantVerdict     string
		wantUnsubmitted bool
		wantErr         bool
		wantNotVerified int
	}{
		{
			name:           "invalid JSON repaired in same session reusing captured command",
			runCommandOnce: true,
			responses: func(turn int, _ AgentTurnRequest, receiptID string) string {
				if turn == 1 {
					return "Looks good, all tests passed. SECRET_MODEL_TOKEN"
				}
				return fmt.Sprintf(`{"verdict":"pass","score":0.95,"summary":"Verified","criteria_evidence":[{"criterion_ref":%q,"criterion":%q,"kind":"receipt","reference":"go test ./...","receipt_ids":[%q],"behavior":"200 verified"},{"criterion_ref":%q,"criterion":%q,"kind":"receipt","reference":"go test ./...","receipt_ids":[%q],"behavior":"400 verified"}]}`,
					refs[0].Ref, criteria[0], receiptID, refs[1].Ref, criteria[1], receiptID)
			},
			wantTurns:     2,
			wantCmdCalls:  1,
			wantPromptHas: "did not contain a JSON object",
			wantLogReason: "parse_error",
			wantVerdict:   gate.ValidatorVerdictPass,
		},
		{
			name: "missing criterion_ref repaired in same session",
			responses: func(turn int, _ AgentTurnRequest, _ string) string {
				if turn == 1 {
					return fmt.Sprintf(`{"verdict":"pass","score":0.95,"summary":"Verified","criteria_evidence":[{"criterion_ref":%q,"criterion":%q,"kind":"test","reference":"api_test.go:TestOK","behavior":"returns 200"}]}`,
						refs[0].Ref, criteria[0])
				}
				return fmt.Sprintf(`{"verdict":"pass","score":0.95,"summary":"Verified","criteria_evidence":[{"criterion_ref":%q,"criterion":%q,"kind":"test","reference":"api_test.go:TestOK","behavior":"returns 200"},{"criterion_ref":%q,"criterion":%q,"kind":"test","reference":"api_test.go:TestBad","behavior":"returns 400"}]}`,
					refs[0].Ref, criteria[0], refs[1].Ref, criteria[1])
			},
			wantTurns:     2,
			wantPromptHas: refs[1].Ref,
			wantLogReason: "criterion_ref_mismatch",
			wantVerdict:   gate.ValidatorVerdictPass,
		},
		{
			name: "duplicated criterion_ref repaired in same session",
			responses: func(turn int, _ AgentTurnRequest, _ string) string {
				if turn == 1 {
					return fmt.Sprintf(`{"verdict":"pass","score":0.95,"summary":"Verified","criteria_evidence":[{"criterion_ref":%q,"criterion":%q,"kind":"test","reference":"api_test.go:TestOK","behavior":"returns 200"},{"criterion_ref":%q,"criterion":%q,"kind":"test","reference":"api_test.go:TestOK2","behavior":"returns 200 again"}]}`,
						refs[0].Ref, criteria[0], refs[0].Ref, criteria[0])
				}
				return fmt.Sprintf(`{"verdict":"pass","score":0.95,"summary":"Verified","criteria_evidence":[{"criterion_ref":%q,"criterion":%q,"kind":"test","reference":"api_test.go:TestOK","behavior":"returns 200"},{"criterion_ref":%q,"criterion":%q,"kind":"test","reference":"api_test.go:TestBad","behavior":"returns 400"}]}`,
					refs[0].Ref, criteria[0], refs[1].Ref, criteria[1])
			},
			wantTurns:     2,
			wantPromptHas: refs[0].Ref,
			wantLogReason: "criterion_ref_mismatch",
			wantVerdict:   gate.ValidatorVerdictPass,
		},
		{
			name:      "non-resumable validator with missing criterion_ref never infers pass",
			verifyErr: ErrAgentResumeUnsupported,
			responses: func(_ int, _ AgentTurnRequest, _ string) string {
				return fmt.Sprintf(`{"verdict":"pass","score":0.95,"summary":"Verified","criteria_evidence":[{"criterion_ref":%q,"criterion":%q,"kind":"test","reference":"api_test.go:TestOK","behavior":"returns 200"}]}`,
					refs[0].Ref, criteria[0])
			},
			wantTurns:       1,
			wantVerdict:     gate.ValidatorVerdictRework,
			wantNotVerified: 1,
		},
		{
			name:      "malformed JSON with unsupported resume preserves non-approving outcome",
			verifyErr: ErrAgentResumeUnsupported,
			responses: func(_ int, _ AgentTurnRequest, _ string) string {
				return "Not JSON at all. SECRET_MODEL_TOKEN"
			},
			wantTurns:       1,
			wantVerdict:     gate.ValidatorVerdictError,
			wantUnsubmitted: true,
		},
		{
			name:           "more than two malformed JSON responses repaired in same session",
			runCommandOnce: true,
			responses: func(turn int, _ AgentTurnRequest, receiptID string) string {
				if turn <= 3 {
					return "Still not JSON. SECRET_MODEL_TOKEN"
				}
				return fmt.Sprintf(`{"verdict":"pass","score":0.95,"summary":"Verified","criteria_evidence":[{"criterion_ref":%q,"criterion":%q,"kind":"receipt","reference":"go test ./...","receipt_ids":[%q],"behavior":"200 verified"},{"criterion_ref":%q,"criterion":%q,"kind":"receipt","reference":"go test ./...","receipt_ids":[%q],"behavior":"400 verified"}]}`,
					refs[0].Ref, criteria[0], receiptID, refs[1].Ref, criteria[1], receiptID)
			},
			wantTurns:     4,
			wantCmdCalls:  1,
			wantPromptHas: "did not contain a JSON object",
			wantLogReason: "parse_error",
			wantVerdict:   gate.ValidatorVerdictPass,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ws := &validatorFormatRepairWorkspace{
				reviewMutationWorkspace: reviewMutationWorkspace{
					fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
					heads:                []string{"head-sha", "head-sha", "head-sha"},
				},
			}
			backend := &validatorFormatRepairBackend{
				threadID:       "val-thread-1",
				runCommandOnce: tt.runCommandOnce,
				verifyErr:      tt.verifyErr,
				responses:      tt.responses,
			}
			var logBuf bytes.Buffer
			r, err := NewRunner(Dependencies{
				Logger:        slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
				ProcessSource: emptyProcessSource,
				Workflow: config.Workflow{
					Config: config.Config{
						Agents: config.Agents{
							Backends: []config.AgentBackend{{ID: "codex", Kind: "codex", Protocol: "app-server", Command: "codex app-server"}},
							Routes:   []config.AgentRoute{{Name: "validator", Role: RoleValidator, Backend: "codex", Model: "test"}},
						},
					},
					Prompt: "Review",
				},
				Workspace:    ws,
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}

			version := &tracker.ChangeVersion{
				ID: "ver-1",
				ChangeVersionInput: tracker.ChangeVersionInput{
					Repository: "example-org/example-project",
					BaseSHA:    "base-sha",
					HeadSHA:    "head-sha",
					Validation: &gate.CommandResult{HeadSHA: "head-sha", TreeSHA: "tree-sha"},
				},
				Policy: policy.Descriptor{Gates: policy.Gates{Validator: true}},
			}
			req := ValidatorRequest{
				Issue:         issue,
				NativeVersion: version,
				Diff: &connector.ValidationDiff{
					Repository: "example-org/example-project",
					BaseSHA:    "base-sha",
					HeadSHA:    "head-sha",
					Digest:     "digest-1",
					Files:      []string{"api.go"},
					Patch:      "+ok",
				},
				retainedReview: &retainedReviewWorkspace{
					backend:    ws,
					info:       ws.info,
					issue:      workspace.Issue{ID: issue.ID, Identifier: issue.Identifier, PullRequestHeadSHA: "head-sha"},
					validation: &gate.CommandResult{HeadSHA: "head-sha", TreeSHA: "tree-sha"},
				},
			}

			result, err := r.Validate(t.Context(), req)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Validate() error = %v, wantErr %t", err, tt.wantErr)
			}
			if errors.Is(err, ErrValidatorInfrastructure) {
				t.Fatalf("Validate() error = %v, must not wrap ErrValidatorInfrastructure", err)
			}
			if backend.turns != tt.wantTurns {
				t.Fatalf("validator turns = %d, want %d", backend.turns, tt.wantTurns)
			}
			if ws.cmdCalls != tt.wantCmdCalls {
				t.Fatalf("command executions = %d, want %d", ws.cmdCalls, tt.wantCmdCalls)
			}
			if ws.afterCalls != 0 {
				t.Fatalf("after_run calls = %d, want 0 for retained review", ws.afterCalls)
			}
			if tt.wantTurns > 1 {
				if backend.requests[1].Resume.ThreadID != "val-thread-1" {
					t.Fatalf("repair turn resume thread = %q, want val-thread-1", backend.requests[1].Resume.ThreadID)
				}
				if tt.wantPromptHas != "" && !strings.Contains(backend.requests[1].Prompt, tt.wantPromptHas) {
					t.Fatalf("repair prompt = %q, want containing %q", backend.requests[1].Prompt, tt.wantPromptHas)
				}
			}
			logs := logBuf.String()
			if tt.wantLogReason != "" {
				if !strings.Contains(logs, "reason="+tt.wantLogReason) || !strings.Contains(logs, "issue_count=") {
					t.Fatalf("repair log = %q, want reason=%s and issue_count=", logs, tt.wantLogReason)
				}
			}
			for _, forbidden := range []string{criteria[0], criteria[1], "SECRET_MODEL_TOKEN"} {
				if strings.Contains(logs, forbidden) {
					t.Fatalf("repair log leaked %q: %s", forbidden, logs)
				}
			}
			if result.Verdict != tt.wantVerdict {
				t.Fatalf("verdict = %q, want %q (not_verified=%v summary=%q)", result.Verdict, tt.wantVerdict, result.NotVerified, result.Summary)
			}
			if result.Submitted == tt.wantUnsubmitted {
				t.Fatalf("submitted = %t, want %t", result.Submitted, !tt.wantUnsubmitted)
			}
			if tt.wantUnsubmitted {
				decision, stopped := gate.EvaluateValidator(gate.ValidatorConfig{Enabled: true}, result)
				if !stopped || decision.Action != gate.ActionWait || decision.Reason != gate.ReasonValidatorError {
					t.Fatalf("EvaluateValidator() = (%+v, %t), want (wait/validator_error, true)", decision, stopped)
				}
			}
			if len(result.NotVerified) != tt.wantNotVerified {
				t.Fatalf("not_verified = %v, want len %d", result.NotVerified, tt.wantNotVerified)
			}
		})
	}

	t.Run("native acceptance preserves non-approving invalid review without infrastructure error", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name      string
			response  string
			verifyErr error
			wantTurns int
		}{
			{
				name:      "malformed JSON unsupported resume",
				response:  "Malformed non-JSON review response",
				verifyErr: ErrAgentResumeUnsupported,
				wantTurns: 1,
			},
			{
				name:      "missing verdict unsupported resume",
				response:  `{"summary":"undecided"}`,
				verifyErr: ErrAgentResumeUnsupported,
				wantTurns: 1,
			},
			{
				name:      "invalid verdict unsupported resume",
				response:  `{"verdict":"maybe"}`,
				verifyErr: ErrAgentResumeUnsupported,
				wantTurns: 1,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				ws := &validatorFormatRepairWorkspace{
					reviewMutationWorkspace: reviewMutationWorkspace{
						fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
						heads:                []string{"head-sha", "head-sha", "head-sha"},
					},
				}
				backend := &validatorFormatRepairBackend{
					threadID:  "val-thread-native",
					verifyErr: tc.verifyErr,
					responses: func(_ int, _ AgentTurnRequest, _ string) string {
						return tc.response
					},
				}
				r, err := NewRunner(Dependencies{
					ProcessSource: emptyProcessSource,
					Store:         &fakeSessionStore{sessionID: 73},
					Workflow: config.Workflow{
						Config: config.Config{
							Agents: config.Agents{
								Backends: []config.AgentBackend{{ID: "codex", Kind: "codex", Protocol: "app-server", Command: "codex app-server"}},
								Routes: []config.AgentRoute{
									{Name: "validator", Role: RoleValidator, Backend: "codex", Model: "test"},
									{Name: "review", Role: RoleReview, Backend: "codex", Model: "test"},
								},
							},
							Gate: gate.Config{
								Validator: gate.ValidatorConfig{Enabled: true},
							},
						},
						Prompt: "Review",
					},
					Workspace:    ws,
					AgentBackend: backend,
				})
				if err != nil {
					t.Fatal(err)
				}

				version := &tracker.ChangeVersion{
					ID: "ver-1",
					ChangeVersionInput: tracker.ChangeVersionInput{
						Repository: "example-org/example-project",
						BaseSHA:    "base-sha",
						HeadSHA:    "head-sha",
						Validation: &gate.CommandResult{HeadSHA: "head-sha", TreeSHA: "tree-sha"},
					},
					Policy: policy.Descriptor{Gates: policy.Gates{Validator: true, AutomatedReview: gate.AutomatedReviewRequired}},
				}
				exec := &retainedReviewExecution{
					input: NativeValidation{
						Version: version,
						Diff: &connector.ValidationDiff{
							Repository: "example-org/example-project",
							BaseSHA:    "base-sha",
							HeadSHA:    "head-sha",
							Digest:     strings.Repeat("a", 64),
							Files:      []string{"api.go"},
							Patch:      "+ok",
						},
					},
				}
				runReq := RunRequest{
					Issue:     issue,
					Execution: exec,
					retainedReview: &retainedReviewWorkspace{
						backend:    ws,
						info:       ws.info,
						issue:      workspace.Issue{ID: issue.ID, Identifier: issue.Identifier, PullRequestHeadSHA: "head-sha"},
						validation: &gate.CommandResult{HeadSHA: "head-sha", TreeSHA: "tree-sha"},
					},
				}

				approved, gotVersion, _, publish, evalErr := r.evaluateNativeValidator(t.Context(), runReq)
				if evalErr != nil {
					t.Fatalf("evaluateNativeValidator() error = %v, want nil (is infra=%t)", evalErr, errors.Is(evalErr, ErrValidatorInfrastructure))
				}
				if approved {
					t.Fatal("evaluateNativeValidator() approved = true, want false")
				}
				if gotVersion != nil {
					t.Fatalf("evaluateNativeValidator() version = %+v, want nil", gotVersion)
				}
				if publish != nil {
					t.Fatal("evaluateNativeValidator() publish != nil, want nil for unsubmitted invalid review")
				}
				if backend.turns != tc.wantTurns {
					t.Fatalf("validator turns = %d, want %d", backend.turns, tc.wantTurns)
				}

				reviewResult, revErr := r.validate(t.Context(), ValidatorRequest{
					Issue:                issue,
					Diff:                 exec.input.Diff,
					NativeVersion:        version,
					retainedReview:       runReq.retainedReview,
					implementationReview: true,
				})
				if revErr != nil {
					t.Fatalf("implementation review validate() error = %v, want nil", revErr)
				}
				if reviewResult.Submitted || reviewResult.Verdict != gate.ValidatorVerdictError {
					t.Fatalf("implementation review result = %+v, want Submitted=false Verdict=%q", reviewResult, gate.ValidatorVerdictError)
				}
			})
		}
	})
}
