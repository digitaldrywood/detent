package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runner/internal/runobserve"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

type reviewCarryoverBackend struct {
	mu          sync.Mutex
	turns       int
	requests    []AgentTurnRequest
	verifyCalls []AgentResume
	verifyErr   func(call int, resume AgentResume) error
	turnFn      func(turn int, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error)
}

func (b *reviewCarryoverBackend) VerifyResume(_ context.Context, _ AgentProcessRequest, resume AgentResume) error {
	b.mu.Lock()
	b.verifyCalls = append(b.verifyCalls, resume)
	call := len(b.verifyCalls)
	fn := b.verifyErr
	b.mu.Unlock()
	if fn != nil {
		return fn(call, resume)
	}
	return nil
}

func (b *reviewCarryoverBackend) RunTurn(ctx context.Context, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	return b.RunTurnWithTools(ctx, req, nil, nil, update)
}

func (b *reviewCarryoverBackend) RunTurnWithTools(_ context.Context, req AgentTurnRequest, _ []AgentTool, _ AgentToolHandler, update AgentUpdateHandler) (AgentTurnResult, error) {
	b.mu.Lock()
	b.turns++
	turn := b.turns
	b.requests = append(b.requests, req)
	fn := b.turnFn
	b.mu.Unlock()
	return fn(turn, req, update)
}

func initCarryoverGitRepo(t *testing.T) (dir, baseSHA, head1SHA, head2SHA, siblingSHA string) {
	t.Helper()
	dir = t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		out, err := gitexec.WithEnvCapture(t.Context(), dir, []string{
			"GIT_AUTHOR_NAME=Detent Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Detent Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		}, false, args...)
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(out)
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package app\n\nfunc Value() int { return 0 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.go")
	runGit("commit", "-m", "base")
	baseSHA = runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package app\n\nfunc Value() int { return 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("commit", "-am", "v1")
	head1SHA = runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package app\n\nfunc Value() int { return 2 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("commit", "-am", "v2")
	head2SHA = runGit("rev-parse", "HEAD")

	runGit("checkout", "-b", "sibling", baseSHA)
	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package app\n\nfunc Value() int { return 9 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("commit", "-am", "sibling")
	siblingSHA = runGit("rev-parse", "HEAD")

	runGit("checkout", "main")
	return dir, baseSHA, head1SHA, head2SHA, siblingSHA
}

func checkoutCarryoverHead(t *testing.T, dir, sha string) {
	t.Helper()
	if out, err := gitexec.WithEnvCapture(t.Context(), dir, nil, false, "checkout", "--detach", sha); err != nil {
		t.Fatalf("git checkout %s: %v\n%s", sha, err, out)
	}
}

func newCarryoverWorkspace(dir string, heads ...string) *validatorFormatRepairWorkspace {
	return &validatorFormatRepairWorkspace{
		reviewMutationWorkspace: reviewMutationWorkspace{
			fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: dir, Branch: "detent/carryover"}},
			heads:                heads,
		},
	}
}

func newCarryoverRunner(t *testing.T, backend AgentBackend, ws workspace.Backend, model string) *Runner {
	t.Helper()
	maxInline := 8192
	r, err := NewRunner(Dependencies{
		ProcessSource: emptyProcessSource,
		Store:         &fakeSessionStore{sessionID: 91},
		Workflow: config.Workflow{
			Config: config.Config{
				Agents: config.Agents{
					Backends: []config.AgentBackend{{ID: "codex", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "codex app-server"}},
					Routes: []config.AgentRoute{
						{Name: "validator", Role: RoleValidator, Backend: "codex", Model: model},
						{Name: "review", Role: RoleReview, Backend: "codex", Model: model},
					},
				},
				Gate: gate.Config{
					AutomatedReview: gate.AutomatedReviewRequired,
					Validator: gate.ValidatorConfig{
						Enabled:            true,
						BlockOn:            []string{"p1"},
						UnverifiedCriteria: gate.UnverifiedCriteriaRework,
						MaxInlineDiffBytes: &maxInline,
					},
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
	return r
}

func carryoverValidation(versionID, baseSHA, headSHA, patch string, validation *gate.CommandResult) NativeValidation {
	return NativeValidation{
		Version: &tracker.ChangeVersion{
			ID: versionID,
			ChangeVersionInput: tracker.ChangeVersionInput{
				Repository: "example-org/example-project",
				BaseSHA:    baseSHA,
				HeadSHA:    headSHA,
				Validation: validation,
			},
			Policy: policy.Descriptor{Gates: policy.Gates{Validator: true, AutomatedReview: gate.AutomatedReviewRequired}},
		},
		Diff: &connector.ValidationDiff{
			Repository: "example-org/example-project",
			BaseSHA:    baseSHA,
			HeadSHA:    headSHA,
			Digest:     strings.Repeat(versionID[len(versionID)-1:], 64),
			Files:      []string{"app.go"},
			Patch:      patch,
		},
	}
}

func TestNativeReviewCarryover(t *testing.T) {
	t.Parallel()

	t.Run("resumes_and_scopes_delta_with_resumed_usage_accounting", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, head1, head2, _ := initCarryoverGitRepo(t)

		ws := newCarryoverWorkspace(dir, head1, head1, head1, head2, head2, head2)
		var reportedUsage []UsageUpdate
		backend := &reviewCarryoverBackend{
			turnFn: func(turn int, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
				threadID := fmt.Sprintf("thread-r%d", turn)
				if req.Resume.ThreadID != "" {
					threadID = req.Resume.ThreadID
				}
				if err := update(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: threadID, TurnID: fmt.Sprintf("turn-%d", turn)}); err != nil {
					return AgentTurnResult{}, err
				}
				if turn == 1 {
					if err := update(AgentUpdate{
						Type: AgentUpdateTokenUsage,
						Tokens: runobserve.AgentTokenUsage{
							ThreadTotal: &runobserve.AgentTokenCounts{InputTokens: 800, OutputTokens: 200, TotalTokens: 1000},
						},
					}); err != nil {
						return AgentTurnResult{}, err
					}
					payload := `{"verdict":"rework","score":0.4,"summary":"return 2 instead of 1","findings":[{"severity":"p1","body":"Value returns 1 instead of 2","path":"app.go","line":3}]}`
					_ = update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: payload})
				} else {
					if err := update(AgentUpdate{
						Type: AgentUpdateTokenUsage,
						Tokens: runobserve.AgentTokenUsage{
							ThreadTotal: &runobserve.AgentTokenCounts{InputTokens: 1100, OutputTokens: 300, TotalTokens: 1400},
						},
					}); err != nil {
						return AgentTurnResult{}, err
					}
					payload := `{"verdict":"pass","score":0.95,"summary":"delta fix verified","findings":[]}`
					_ = update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: payload})
				}
				_ = update(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
				return AgentTurnResult{ThreadID: threadID, TurnID: fmt.Sprintf("turn-%d", turn)}, nil
			},
		}
		r := newCarryoverRunner(t, backend, ws, "gpt-test")
		exec := &retainedReviewExecution{}
		memory := &nativeReviewMemory{}
		issue := connector.Issue{ID: "wi_1", Identifier: "example-org/example-project#1", Title: "Carryover"}

		checkoutCarryoverHead(t, dir, head1)
		exec.input = carryoverValidation("ver_1", baseSHA, head1, "+full base to head1 patch\n", &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"})
		req := RunRequest{
			Issue:        issue,
			Execution:    exec,
			reviewMemory: memory,
			retainedReview: &retainedReviewWorkspace{
				backend:    ws,
				info:       ws.info,
				issue:      workspace.Issue{ID: issue.ID, Identifier: issue.Identifier, PullRequestHeadSHA: head1},
				validation: &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"},
			},
			OnUsageUpdate: func(u UsageUpdate) error {
				reportedUsage = append(reportedUsage, u)
				return nil
			},
		}
		approved, _, review1, _, err := r.evaluateNativeReview(t.Context(), req)
		if err != nil {
			t.Fatalf("round 1 evaluateNativeReview() error = %v", err)
		}
		if approved || review1 == nil || review1.Verdict != gate.ValidatorVerdictRework {
			t.Fatalf("round 1 got approved=%t review=%+v, want rework", approved, review1)
		}

		checkoutCarryoverHead(t, dir, head2)
		exec.input = carryoverValidation("ver_2", baseSHA, head2, "+full base to head2 patch\n", &gate.CommandResult{HeadSHA: head2, TreeSHA: "tree2"})
		req.retainedReview.issue.PullRequestHeadSHA = head2
		req.retainedReview.validation = &gate.CommandResult{HeadSHA: head2, TreeSHA: "tree2"}
		approved, _, review2, _, err := r.evaluateNativeReview(t.Context(), req)
		if err != nil {
			t.Fatalf("round 2 evaluateNativeReview() error = %v", err)
		}
		if !approved || review2 != nil {
			t.Fatalf("round 2 got approved=%t review=%+v, want approved", approved, review2)
		}

		if len(backend.verifyCalls) != 1 || backend.verifyCalls[0].ThreadID != "thread-r1" {
			t.Fatalf("verifyCalls = %+v, want [thread-r1]", backend.verifyCalls)
		}
		if len(backend.requests) != 2 {
			t.Fatalf("turns = %d, want 2", len(backend.requests))
		}
		r2 := backend.requests[1]
		if r2.Resume.ThreadID != "thread-r1" {
			t.Fatalf("round 2 Resume.ThreadID = %q, want thread-r1", r2.Resume.ThreadID)
		}
		for _, want := range []string{
			fmt.Sprintf("git --no-pager diff --no-ext-diff --no-textconv %s %s --", head1, head2),
			"Value returns 1 instead of 2",
			"return 2",
		} {
			if !strings.Contains(r2.Prompt, want) {
				t.Fatalf("round 2 prompt missing %q:\n%s", want, r2.Prompt)
			}
		}
		for _, forbidden := range []string{
			fmt.Sprintf("git --no-pager diff --no-ext-diff --no-textconv %s %s --", baseSHA, head2),
			"+full base to head2 patch",
		} {
			if strings.Contains(r2.Prompt, forbidden) {
				t.Fatalf("round 2 prompt unexpectedly contained %q", forbidden)
			}
		}
		var round2Total int64
		for _, u := range reportedUsage {
			if u.Tokens.TotalTokens > 0 {
				round2Total = u.Tokens.TotalTokens
			}
		}
		if round2Total != 400 {
			t.Fatalf("round 2 normalized TotalTokens = %d, want 400 (1400 - 1000 baseline)", round2Total)
		}
	})

	t.Run("non_fatal_verify_resume_falls_back_to_fresh_delta", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, head1, head2, _ := initCarryoverGitRepo(t)

		ws := newCarryoverWorkspace(dir, head1, head1, head1, head2, head2, head2)
		backend := &reviewCarryoverBackend{
			verifyErr: func(int, AgentResume) error { return ErrAgentResumeUnavailable },
			turnFn: func(turn int, _ AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
				verdict := `{"verdict":"rework","score":0.4,"summary":"fix bug","findings":[{"severity":"p1","body":"bug in v1"}]}`
				if turn > 1 {
					verdict = `{"verdict":"pass","score":0.95,"summary":"ok","findings":[]}`
				}
				_ = update(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: fmt.Sprintf("thread-%d", turn), TurnID: fmt.Sprintf("turn-%d", turn)})
				_ = update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: verdict})
				_ = update(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
				return AgentTurnResult{ThreadID: fmt.Sprintf("thread-%d", turn), TurnID: fmt.Sprintf("turn-%d", turn)}, nil
			},
		}
		r := newCarryoverRunner(t, backend, ws, "gpt-test")
		exec := &retainedReviewExecution{}
		memory := &nativeReviewMemory{}
		issue := connector.Issue{ID: "wi_2", Identifier: "example-org/example-project#2", Title: "Fallback"}

		checkoutCarryoverHead(t, dir, head1)
		exec.input = carryoverValidation("ver_1", baseSHA, head1, "+v1\n", &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"})
		req := RunRequest{
			Issue:        issue,
			Execution:    exec,
			reviewMemory: memory,
			retainedReview: &retainedReviewWorkspace{
				backend:    ws,
				info:       ws.info,
				issue:      workspace.Issue{ID: issue.ID, Identifier: issue.Identifier, PullRequestHeadSHA: head1},
				validation: &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"},
			},
		}
		if _, _, _, _, err := r.evaluateNativeReview(t.Context(), req); err != nil {
			t.Fatalf("round 1 error = %v", err)
		}

		checkoutCarryoverHead(t, dir, head2)
		exec.input = carryoverValidation("ver_2", baseSHA, head2, "+v2\n", &gate.CommandResult{HeadSHA: head2, TreeSHA: "tree2"})
		req.retainedReview.issue.PullRequestHeadSHA = head2
		req.retainedReview.validation = &gate.CommandResult{HeadSHA: head2, TreeSHA: "tree2"}
		approved, _, _, _, err := r.evaluateNativeReview(t.Context(), req)
		if err != nil || !approved {
			t.Fatalf("round 2 got approved=%t err=%v, want approved nil", approved, err)
		}
		if backend.requests[1].Resume != (AgentResume{}) {
			t.Fatalf("round 2 Resume = %+v, want empty after non-fatal verify failure", backend.requests[1].Resume)
		}
		if !strings.Contains(backend.requests[1].Prompt, fmt.Sprintf("git --no-pager diff --no-ext-diff --no-textconv %s %s --", head1, head2)) {
			t.Fatalf("round 2 should still receive delta prompt on fresh fallback")
		}
	})

	t.Run("resumed_turn_failure_propagates_and_discards_token", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, head1, head2, _ := initCarryoverGitRepo(t)

		ws := newCarryoverWorkspace(dir, head1, head1, head1, head2, head2, head2, head2, head2, head2)
		backend := &reviewCarryoverBackend{
			turnFn: func(turn int, _ AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
				if turn == 2 {
					return AgentTurnResult{}, errors.New("resumed turn failed")
				}
				verdict := `{"verdict":"rework","score":0.4,"summary":"fix bug","findings":[{"severity":"p1","body":"bug"}]}`
				if turn == 3 {
					verdict = `{"verdict":"pass","score":0.95,"summary":"ok","findings":[]}`
				}
				_ = update(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: fmt.Sprintf("thread-%d", turn), TurnID: fmt.Sprintf("turn-%d", turn)})
				_ = update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: verdict})
				_ = update(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
				return AgentTurnResult{ThreadID: fmt.Sprintf("thread-%d", turn), TurnID: fmt.Sprintf("turn-%d", turn)}, nil
			},
		}
		r := newCarryoverRunner(t, backend, ws, "gpt-test")
		exec := &retainedReviewExecution{}
		memory := &nativeReviewMemory{}
		issue := connector.Issue{ID: "wi_3", Identifier: "example-org/example-project#3", Title: "DiscardToken"}

		checkoutCarryoverHead(t, dir, head1)
		exec.input = carryoverValidation("ver_1", baseSHA, head1, "+v1\n", &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"})
		req := RunRequest{
			Issue:        issue,
			Execution:    exec,
			reviewMemory: memory,
			retainedReview: &retainedReviewWorkspace{
				backend:    ws,
				info:       ws.info,
				issue:      workspace.Issue{ID: issue.ID, Identifier: issue.Identifier, PullRequestHeadSHA: head1},
				validation: &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"},
			},
		}
		if _, _, _, _, err := r.evaluateNativeReview(t.Context(), req); err != nil {
			t.Fatalf("round 1 error = %v", err)
		}

		checkoutCarryoverHead(t, dir, head2)
		exec.input = carryoverValidation("ver_2", baseSHA, head2, "+v2\n", &gate.CommandResult{HeadSHA: head2, TreeSHA: "tree2"})
		req.retainedReview.issue.PullRequestHeadSHA = head2
		req.retainedReview.validation = &gate.CommandResult{HeadSHA: head2, TreeSHA: "tree2"}
		if _, _, _, _, err := r.evaluateNativeReview(t.Context(), req); err == nil || !strings.Contains(err.Error(), "resumed turn failed") {
			t.Fatalf("round 2 error = %v, want resumed turn failed", err)
		}
		if backend.requests[1].Resume.ThreadID != "thread-1" {
			t.Fatalf("round 2 Resume = %+v, want thread-1", backend.requests[1].Resume)
		}

		approved, _, _, _, err := r.evaluateNativeReview(t.Context(), req)
		if err != nil || !approved {
			t.Fatalf("round 3 got approved=%t err=%v, want approved nil", approved, err)
		}
		if backend.requests[2].Resume != (AgentResume{}) {
			t.Fatalf("round 3 Resume = %+v, want empty because token was invalidated before round 2", backend.requests[2].Resume)
		}
	})

	t.Run("non_ancestor_head_falls_back_to_fresh_full_review", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, head1, _, sibling := initCarryoverGitRepo(t)

		ws := newCarryoverWorkspace(dir, head1, head1, head1, sibling, sibling, sibling)
		backend := &reviewCarryoverBackend{
			turnFn: func(turn int, _ AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
				verdict := `{"verdict":"rework","score":0.4,"summary":"fix","findings":[{"severity":"p1","body":"bug"}]}`
				if turn > 1 {
					verdict = `{"verdict":"pass","score":0.95,"summary":"ok","findings":[]}`
				}
				_ = update(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: fmt.Sprintf("thread-%d", turn), TurnID: fmt.Sprintf("turn-%d", turn)})
				_ = update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: verdict})
				_ = update(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
				return AgentTurnResult{ThreadID: fmt.Sprintf("thread-%d", turn), TurnID: fmt.Sprintf("turn-%d", turn)}, nil
			},
		}
		r := newCarryoverRunner(t, backend, ws, "gpt-test")
		exec := &retainedReviewExecution{}
		memory := &nativeReviewMemory{}
		issue := connector.Issue{ID: "wi_4", Identifier: "example-org/example-project#4", Title: "NonAncestor"}

		checkoutCarryoverHead(t, dir, head1)
		exec.input = carryoverValidation("ver_1", baseSHA, head1, "+v1\n", &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"})
		req := RunRequest{
			Issue:        issue,
			Execution:    exec,
			reviewMemory: memory,
			retainedReview: &retainedReviewWorkspace{
				backend:    ws,
				info:       ws.info,
				issue:      workspace.Issue{ID: issue.ID, Identifier: issue.Identifier, PullRequestHeadSHA: head1},
				validation: &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"},
			},
		}
		if _, _, _, _, err := r.evaluateNativeReview(t.Context(), req); err != nil {
			t.Fatalf("round 1 error = %v", err)
		}

		checkoutCarryoverHead(t, dir, sibling)
		exec.input = carryoverValidation("ver_2", baseSHA, sibling, "+full sibling patch\n", &gate.CommandResult{HeadSHA: sibling, TreeSHA: "tree2"})
		req.retainedReview.issue.PullRequestHeadSHA = sibling
		req.retainedReview.validation = &gate.CommandResult{HeadSHA: sibling, TreeSHA: "tree2"}
		approved, _, _, _, err := r.evaluateNativeReview(t.Context(), req)
		if err != nil || !approved {
			t.Fatalf("round 2 got approved=%t err=%v, want approved nil", approved, err)
		}
		if backend.requests[1].Resume != (AgentResume{}) {
			t.Fatalf("round 2 Resume = %+v, want empty for non-ancestor head", backend.requests[1].Resume)
		}
		if !strings.Contains(backend.requests[1].Prompt, fmt.Sprintf("git --no-pager diff --no-ext-diff --no-textconv %s %s --", baseSHA, sibling)) {
			t.Fatalf("round 2 should fall back to full base..head diff for non-ancestor head")
		}
		if !strings.Contains(backend.requests[1].Prompt, "+full sibling patch") {
			t.Fatalf("round 2 should include full inline patch for non-ancestor head")
		}
	})

	t.Run("policy_change_falls_back_to_fresh_full_review", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, head1, head2, _ := initCarryoverGitRepo(t)

		ws := newCarryoverWorkspace(dir, head1, head1, head1, head2, head2, head2)
		backend := &reviewCarryoverBackend{
			turnFn: func(turn int, _ AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
				verdict := `{"verdict":"rework","score":0.4,"summary":"fix","findings":[{"severity":"p1","body":"bug"}]}`
				if turn > 1 {
					verdict = `{"verdict":"pass","score":0.95,"summary":"ok","findings":[]}`
				}
				_ = update(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: fmt.Sprintf("thread-%d", turn), TurnID: fmt.Sprintf("turn-%d", turn)})
				_ = update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: verdict})
				_ = update(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
				return AgentTurnResult{ThreadID: fmt.Sprintf("thread-%d", turn), TurnID: fmt.Sprintf("turn-%d", turn)}, nil
			},
		}
		r := newCarryoverRunner(t, backend, ws, "gpt-test")
		exec := &retainedReviewExecution{}
		memory := &nativeReviewMemory{}

		checkoutCarryoverHead(t, dir, head1)
		exec.input = carryoverValidation("ver_1", baseSHA, head1, "+v1\n", &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"})
		req := RunRequest{
			Issue:        connector.Issue{ID: "wi_5", Identifier: "example-org/example-project#5", Title: "Policy", Description: "## Acceptance Criteria\n- Original"},
			Execution:    exec,
			reviewMemory: memory,
			retainedReview: &retainedReviewWorkspace{
				backend:    ws,
				info:       ws.info,
				issue:      workspace.Issue{ID: "wi_5", Identifier: "example-org/example-project#5", PullRequestHeadSHA: head1},
				validation: &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"},
			},
		}
		if _, _, _, _, err := r.evaluateNativeReview(t.Context(), req); err != nil {
			t.Fatalf("round 1 error = %v", err)
		}

		checkoutCarryoverHead(t, dir, head2)
		exec.input = carryoverValidation("ver_2", baseSHA, head2, "+v2\n", &gate.CommandResult{HeadSHA: head2, TreeSHA: "tree2"})
		req.Issue.Description = "## Acceptance Criteria\n- Updated requirement"
		req.retainedReview.issue.PullRequestHeadSHA = head2
		req.retainedReview.validation = &gate.CommandResult{HeadSHA: head2, TreeSHA: "tree2"}
		approved, _, _, _, err := r.evaluateNativeReview(t.Context(), req)
		if err != nil || !approved {
			t.Fatalf("round 2 got approved=%t err=%v, want approved nil", approved, err)
		}
		if backend.requests[1].Resume != (AgentResume{}) {
			t.Fatalf("round 2 Resume = %+v, want empty when policy digest changed", backend.requests[1].Resume)
		}
		if !strings.Contains(backend.requests[1].Prompt, fmt.Sprintf("git --no-pager diff --no-ext-diff --no-textconv %s %s --", baseSHA, head2)) {
			t.Fatalf("round 2 should fall back to full base..head diff when policy digest changed")
		}
	})

	t.Run("prior_pass_is_context_only_never_skips_new_head", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, head1, head2, _ := initCarryoverGitRepo(t)

		ws := newCarryoverWorkspace(dir, head1, head1, head1, head2, head2, head2)
		backend := &reviewCarryoverBackend{
			turnFn: func(turn int, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
				threadID := "pass-thread-1"
				if req.Resume.ThreadID != "" {
					threadID = req.Resume.ThreadID
				}
				verdict := `{"verdict":"pass","score":0.95,"summary":"v1 clean","findings":[]}`
				if turn == 2 {
					verdict = `{"verdict":"rework","score":0.3,"summary":"v2 regression","findings":[{"severity":"p1","body":"regression in delta"}]}`
				}
				_ = update(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: threadID, TurnID: fmt.Sprintf("turn-%d", turn)})
				_ = update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: verdict})
				_ = update(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
				return AgentTurnResult{ThreadID: threadID, TurnID: fmt.Sprintf("turn-%d", turn)}, nil
			},
		}
		r := newCarryoverRunner(t, backend, ws, "gpt-test")
		exec := &retainedReviewExecution{}
		memory := &nativeReviewMemory{}
		issue := connector.Issue{ID: "wi_7", Identifier: "example-org/example-project#7", Title: "PassContextOnly"}

		checkoutCarryoverHead(t, dir, head1)
		exec.input = carryoverValidation("ver_1", baseSHA, head1, "+v1\n", &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"})
		req := RunRequest{
			Issue:        issue,
			Execution:    exec,
			reviewMemory: memory,
			retainedReview: &retainedReviewWorkspace{
				backend:    ws,
				info:       ws.info,
				issue:      workspace.Issue{ID: issue.ID, Identifier: issue.Identifier, PullRequestHeadSHA: head1},
				validation: &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"},
			},
		}
		approved, _, _, _, err := r.evaluateNativeReview(t.Context(), req)
		if err != nil || !approved {
			t.Fatalf("round 1 got approved=%t err=%v, want approved", approved, err)
		}

		checkoutCarryoverHead(t, dir, head2)
		exec.input = carryoverValidation("ver_2", baseSHA, head2, "+v2\n", &gate.CommandResult{HeadSHA: head2, TreeSHA: "tree2"})
		req.retainedReview.issue.PullRequestHeadSHA = head2
		req.retainedReview.validation = &gate.CommandResult{HeadSHA: head2, TreeSHA: "tree2"}
		approved, _, review2, _, err := r.evaluateNativeReview(t.Context(), req)
		if err != nil {
			t.Fatalf("round 2 error = %v", err)
		}
		if approved || review2 == nil || review2.Verdict != gate.ValidatorVerdictRework {
			t.Fatalf("round 2 got approved=%t review=%+v, want rework (must not reuse v1 pass)", approved, review2)
		}
		if backend.requests[1].Resume.ThreadID != "pass-thread-1" {
			t.Fatalf("round 2 Resume = %+v, want pass-thread-1", backend.requests[1].Resume)
		}
	})

	t.Run("validator_delta_round_resumes_and_requires_current_head_criteria", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, head1, head2, _ := initCarryoverGitRepo(t)

		ws := newCarryoverWorkspace(dir, head1, head1, head1, head2, head2, head2)
		issue := connector.Issue{
			ID:          "wi_6",
			Identifier:  "example-org/example-project#6",
			Title:       "Validator delta",
			Description: "## Acceptance Criteria\n- Value returns 2.",
		}
		refs := gate.CriterionReferences([]string{"Value returns 2."})
		backend := &reviewCarryoverBackend{
			turnFn: func(turn int, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
				threadID := "val-thread-1"
				if req.Resume.ThreadID != "" {
					threadID = req.Resume.ThreadID
				}
				var payload string
				if turn == 1 {
					res := map[string]any{
						"verdict": "rework",
						"score":   0.3,
						"summary": "value is 1",
						"criteria_evidence": []map[string]any{{
							"criterion_ref":    refs[0].Ref,
							"criterion":        refs[0].Criterion,
							"kind":             "not_verified",
							"unverified_class": "rework_fixable",
							"reference":        "app.go",
							"behavior":         "returns 1",
						}},
						"findings": []map[string]any{{
							"severity": "p1",
							"body":     "Value returns 1",
							"path":     "app.go",
							"line":     3,
						}},
					}
					raw, _ := json.Marshal(res)
					payload = string(raw)
				} else {
					res := map[string]any{
						"verdict": "pass",
						"score":   0.95,
						"summary": "verified on head2",
						"criteria_evidence": []map[string]any{{
							"criterion_ref": refs[0].Ref,
							"criterion":     refs[0].Criterion,
							"kind":          "receipt",
							"receipt_ids":   []string{"rcpt_head2"},
							"reference":     "go test ./...",
							"behavior":      "passes on head2",
						}},
						"findings": []any{},
					}
					raw, _ := json.Marshal(res)
					payload = string(raw)
				}
				_ = update(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: threadID, TurnID: fmt.Sprintf("turn-%d", turn)})
				_ = update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: payload})
				_ = update(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
				return AgentTurnResult{ThreadID: threadID, TurnID: fmt.Sprintf("turn-%d", turn)}, nil
			},
		}
		r := newCarryoverRunner(t, backend, ws, "gpt-test")
		exec := &retainedReviewExecution{}
		memory := &nativeReviewMemory{}

		checkoutCarryoverHead(t, dir, head1)
		exec.input = carryoverValidation("ver_1", baseSHA, head1, "+v1\n", &gate.CommandResult{ReceiptID: "rcpt_head1", Command: "go test ./...", HeadSHA: head1, TreeSHA: "tree1", ExitCode: 0, DurationNS: int64(time.Millisecond), FinishedAt: time.Now()})
		req := RunRequest{
			Issue:        issue,
			Execution:    exec,
			reviewMemory: memory,
			retainedReview: &retainedReviewWorkspace{
				backend:    ws,
				info:       ws.info,
				issue:      workspace.Issue{ID: issue.ID, Identifier: issue.Identifier, PullRequestHeadSHA: head1},
				validation: exec.input.Version.Validation,
			},
		}
		approved, _, review1, _, err := r.evaluateNativeValidator(t.Context(), req)
		if err != nil || approved || review1 == nil {
			t.Fatalf("round 1 got approved=%t review=%+v err=%v, want rework", approved, review1, err)
		}

		checkoutCarryoverHead(t, dir, head2)
		exec.input = carryoverValidation("ver_2", baseSHA, head2, "+v2\n", &gate.CommandResult{ReceiptID: "rcpt_head2", Command: "go test ./...", HeadSHA: head2, TreeSHA: "tree2", ExitCode: 0, DurationNS: int64(time.Millisecond), FinishedAt: time.Now()})
		req.retainedReview.issue.PullRequestHeadSHA = head2
		req.retainedReview.validation = exec.input.Version.Validation
		approved, _, review2, _, err := r.evaluateNativeValidator(t.Context(), req)
		if err != nil || !approved {
			t.Fatalf("round 2 got approved=%t review=%+v err=%v, want approved nil", approved, review2, err)
		}
		if backend.requests[1].Resume.ThreadID != "val-thread-1" {
			t.Fatalf("validator round 2 Resume = %+v, want val-thread-1", backend.requests[1].Resume)
		}
		if !strings.Contains(backend.requests[1].Prompt, "Every acceptance criterion below remains mandatory on this new head") {
			t.Fatalf("validator round 2 prompt missing mandatory criteria reminder")
		}
	})

	t.Run("wait_verdict_not_carried_over", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, head1, head2, _ := initCarryoverGitRepo(t)

		ws := newCarryoverWorkspace(dir, head1, head1, head1, head2, head2, head2)
		backend := &reviewCarryoverBackend{
			turnFn: func(turn int, _ AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
				verdict := `{"verdict":"wait","score":0.1,"summary":"inconclusive review","findings":[]}`
				if turn > 1 {
					verdict = `{"verdict":"pass","score":0.95,"summary":"full review passed","findings":[]}`
				}
				_ = update(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: fmt.Sprintf("wait-thread-%d", turn), TurnID: fmt.Sprintf("turn-%d", turn)})
				_ = update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: verdict})
				_ = update(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
				return AgentTurnResult{ThreadID: fmt.Sprintf("wait-thread-%d", turn), TurnID: fmt.Sprintf("turn-%d", turn)}, nil
			},
		}
		r := newCarryoverRunner(t, backend, ws, "gpt-test")
		exec := &retainedReviewExecution{}
		memory := &nativeReviewMemory{}
		issue := connector.Issue{ID: "wi_8", Identifier: "example-org/example-project#8", Title: "WaitNotCached"}

		checkoutCarryoverHead(t, dir, head1)
		exec.input = carryoverValidation("ver_1", baseSHA, head1, "+v1\n", &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"})
		req := RunRequest{
			Issue:        issue,
			Execution:    exec,
			reviewMemory: memory,
			retainedReview: &retainedReviewWorkspace{
				backend:    ws,
				info:       ws.info,
				issue:      workspace.Issue{ID: issue.ID, Identifier: issue.Identifier, PullRequestHeadSHA: head1},
				validation: &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"},
			},
		}
		approved, _, _, _, err := r.evaluateNativeReview(t.Context(), req)
		if err != nil || approved {
			t.Fatalf("round 1 got approved=%t err=%v, want wait/false", approved, err)
		}

		checkoutCarryoverHead(t, dir, head2)
		exec.input = carryoverValidation("ver_2", baseSHA, head2, "+full v2 patch\n", &gate.CommandResult{HeadSHA: head2, TreeSHA: "tree2"})
		req.retainedReview.issue.PullRequestHeadSHA = head2
		req.retainedReview.validation = &gate.CommandResult{HeadSHA: head2, TreeSHA: "tree2"}
		approved, _, _, _, err = r.evaluateNativeReview(t.Context(), req)
		if err != nil || !approved {
			t.Fatalf("round 2 got approved=%t err=%v, want approved nil", approved, err)
		}
		if backend.requests[1].Resume != (AgentResume{}) {
			t.Fatalf("round 2 Resume = %+v, want empty after wait verdict", backend.requests[1].Resume)
		}
		if !strings.Contains(backend.requests[1].Prompt, fmt.Sprintf("git --no-pager diff --no-ext-diff --no-textconv %s %s --", baseSHA, head2)) {
			t.Fatalf("round 2 should receive full base..head diff after wait verdict")
		}
		if !strings.Contains(backend.requests[1].Prompt, "+full v2 patch") {
			t.Fatalf("round 2 should include full inline patch after wait verdict")
		}
	})

	t.Run("oversized_prior_findings_falls_back_to_fresh_full_review", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, head1, head2, _ := initCarryoverGitRepo(t)

		ws := newCarryoverWorkspace(dir, head1, head1, head1, head2, head2, head2)
		bigBody := strings.Repeat("a", 17*1024)
		backend := &reviewCarryoverBackend{
			turnFn: func(turn int, _ AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
				var verdict string
				if turn == 1 {
					raw, _ := json.Marshal(map[string]any{
						"verdict": "rework",
						"score":   0.2,
						"summary": "many findings",
						"findings": []map[string]any{
							{"severity": "p1", "body": bigBody},
							{"severity": "p1", "body": "final critical finding"},
						},
					})
					verdict = string(raw)
				} else {
					verdict = `{"verdict":"pass","score":0.95,"summary":"ok","findings":[]}`
				}
				_ = update(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: fmt.Sprintf("big-thread-%d", turn), TurnID: fmt.Sprintf("turn-%d", turn)})
				_ = update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: verdict})
				_ = update(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"})
				return AgentTurnResult{ThreadID: fmt.Sprintf("big-thread-%d", turn), TurnID: fmt.Sprintf("turn-%d", turn)}, nil
			},
		}
		r := newCarryoverRunner(t, backend, ws, "gpt-test")
		exec := &retainedReviewExecution{}
		memory := &nativeReviewMemory{}
		issue := connector.Issue{ID: "wi_9", Identifier: "example-org/example-project#9", Title: "OversizedFindings"}

		checkoutCarryoverHead(t, dir, head1)
		exec.input = carryoverValidation("ver_1", baseSHA, head1, "+v1\n", &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"})
		req := RunRequest{
			Issue:        issue,
			Execution:    exec,
			reviewMemory: memory,
			retainedReview: &retainedReviewWorkspace{
				backend:    ws,
				info:       ws.info,
				issue:      workspace.Issue{ID: issue.ID, Identifier: issue.Identifier, PullRequestHeadSHA: head1},
				validation: &gate.CommandResult{HeadSHA: head1, TreeSHA: "tree1"},
			},
		}
		if _, _, _, _, err := r.evaluateNativeReview(t.Context(), req); err != nil {
			t.Fatalf("round 1 error = %v", err)
		}

		checkoutCarryoverHead(t, dir, head2)
		exec.input = carryoverValidation("ver_2", baseSHA, head2, "+full v2 patch\n", &gate.CommandResult{HeadSHA: head2, TreeSHA: "tree2"})
		req.retainedReview.issue.PullRequestHeadSHA = head2
		req.retainedReview.validation = &gate.CommandResult{HeadSHA: head2, TreeSHA: "tree2"}
		approved, _, _, _, err := r.evaluateNativeReview(t.Context(), req)
		if err != nil || !approved {
			t.Fatalf("round 2 got approved=%t err=%v, want approved nil", approved, err)
		}
		if backend.requests[1].Resume != (AgentResume{}) {
			t.Fatalf("round 2 Resume = %+v, want empty when prior findings exceed limit", backend.requests[1].Resume)
		}
		if !strings.Contains(backend.requests[1].Prompt, fmt.Sprintf("git --no-pager diff --no-ext-diff --no-textconv %s %s --", baseSHA, head2)) {
			t.Fatalf("round 2 should fall back to full base..head diff when prior findings exceed limit")
		}
		if !strings.Contains(backend.requests[1].Prompt, "+full v2 patch") {
			t.Fatalf("round 2 should include full inline patch when prior findings exceed limit")
		}
	})
}
