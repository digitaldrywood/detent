package planphase

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/runner/runworkspace"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workpad"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type revisionSource struct {
	workspace.Backend
	runworkspace.PhasePublisher
}

func (revisionSource) ItemPhaseHead(context.Context, workspace.Info, workspace.Issue) (string, string, error) {
	return "head", "tree", nil
}

func TestHumanRevisionIncludesStoredDraft(t *testing.T) {
	t.Parallel()
	stop := errors.New("stop after inspecting the revision prompt")
	_, _, err := Run(t.Context(), Request{
		Backend: revisionSource{},
		Continuation: &tracker.NativePhaseContinuation{Plan: &tracker.NativePlanState{
			Draft: "Add a README example.", Answer: "Include the empty input case.", AnswerID: "answer",
		}},
		HumanReview: true,
		Prompt:      func() (string, error) { return "Draft the implementation plan.", nil },
		OpenAgent: func() (func(context.Context, string) (string, error), error) {
			return func(_ context.Context, prompt string) (string, error) {
				if !strings.Contains(prompt, "Add a README example.") || !strings.Contains(prompt, "Include the empty input case.") {
					t.Fatalf("revision is missing the bound draft or reply: %q", prompt)
				}
				return "", stop
			}, nil
		},
	})
	if !errors.Is(err, stop) {
		t.Fatalf("revision did not reach the planner: %v", err)
	}
}

type planPublication struct {
	Execution
	plan  tracker.NativeStepReceipt
	phase string
}

func (p *planPublication) RecordStep(_ context.Context, plan tracker.NativeStepReceipt) error {
	p.plan = plan
	return nil
}

func (p *planPublication) RecordPhaseReceipt(_ context.Context, phase, _, _, _, _ string) error {
	p.phase = phase
	return nil
}

func (revisionSource) PushItemPhase(context.Context, workspace.Info, workspace.Issue, func(context.Context) error) (string, string, string, error) {
	return "branch", "head", "tree", nil
}

func TestPlanQuestionOwnsTheDraft(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"replacement question", "draft contains status", "draft contains unfinished status", "long human draft", "review turn limit", "malformed review", "omitted findings", "automated approval followed by human review"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const draft = "Add a README example."
			plan := &tracker.NativePlanState{}
			output := draft
			stop := errors.New("agent session turn limit exceeded")
			if name == "replacement question" {
				plan.Draft = draft
			}
			if name == "draft contains status" {
				output = workpad.BlockedDetail(draft, "What file should I change?")
			}
			if name == "draft contains unfinished status" {
				output = draft + "\n\n```detent-status\nstatus: blocked"
			}
			if name == "long human draft" {
				output = strings.Repeat(draft+" ", workpad.MaxFinalSummaryBytes/len(draft))
			}
			publication := &planPublication{}
			turns := 0
			request := Request{
				Execution: publication, Backend: revisionSource{}, Now: time.Now,
				Continuation: &tracker.NativePhaseContinuation{Plan: plan},
				HumanReview:  true, AutomatedReview: name == "review turn limit" || name == "malformed review" || name == "omitted findings" || name == "automated approval followed by human review",
				Prompt: func() (string, error) { return "Draft the plan.", nil },
				OpenAgent: func() (func(context.Context, string) (string, error), error) {
					return func(_ context.Context, prompt string) (string, error) {
						turns++
						if name == "malformed review" || name == "omitted findings" {
							switch turns {
							case 2:
								if name == "omitted findings" {
									return "CHANGES REQUESTED", nil
								}
								return "The draft looks good.", nil
							case 3:
								if !strings.HasPrefix(prompt, "Independently review") || !strings.Contains(prompt, draft) || !strings.Contains(prompt, "Previous review response:") {
									t.Fatalf("review retry lost draft or parse feedback: %q", prompt)
								}
								return "APPROVED", nil
							}
						}
						if turns > 1 {
							if name == "automated approval followed by human review" {
								return "APPROVED", nil
							}
							return "", stop
						}
						return output, nil
					}, nil
				},
			}
			_, question, err := Run(t.Context(), request)
			if name == "review turn limit" {
				if !errors.Is(err, stop) || publication.phase != "plan_review" || publication.plan.CompletionBody != draft {
					t.Fatalf("the next attempt cannot review this draft: phase=%q draft=%q err=%v", publication.phase, publication.plan.CompletionBody, err)
				}
				request.Continuation = &tracker.NativePhaseContinuation{Plan: &tracker.NativePlanState{Draft: publication.plan.CompletionBody, ReviewPending: true}}
				request.OpenAgent = func() (func(context.Context, string) (string, error), error) {
					return func(_ context.Context, prompt string) (string, error) {
						if !strings.HasPrefix(prompt, "Independently review") || !strings.Contains(prompt, draft) {
							t.Fatalf("replacement regenerated the draft: %q", prompt)
						}
						return "APPROVED", nil
					}, nil
				}
				approved, question, err := Run(t.Context(), request)
				if err != nil || question == "" || approved != "" || publication.phase != "plan_draft" {
					t.Fatalf("replacement did not finish review: %q, %q, %q, %v", approved, question, publication.phase, err)
				}
				return
			}
			signal, ok := workpad.SignalFromComment(question, "", "")
			if err != nil || !ok || signal.Invalid != nil || signal.HumanAction != tracker.PlanApprovalQuestion {
				t.Fatalf("completion did not ask the runner-owned question: %q, %v", question, err)
			}
			if name == "long human draft" {
				if publication.phase != "plan_draft" || publication.plan.CompletionBody != workpad.PlainSummary(question) ||
					len(publication.plan.CompletionBody) >= len(output) {
					t.Fatal("the published plan differs from the draft shown to the human")
				}
				return
			}
			if publication.phase != "plan_draft" || publication.plan.CompletionBody != draft {
				t.Fatalf("question lacks its own draft binding: phase=%q draft=%q", publication.phase, publication.plan.CompletionBody)
			}
		})
	}
}

type changingPlanSource struct {
	revisionSource
	head, tree             string
	pushedHead, pushedTree string
	pushes                 int
}

func (s *changingPlanSource) ItemPhaseHead(context.Context, workspace.Info, workspace.Issue) (string, string, error) {
	return s.head, s.tree, nil
}

func (s *changingPlanSource) PushItemPhase(context.Context, workspace.Info, workspace.Issue, func(context.Context) error) (string, string, string, error) {
	s.pushes++
	return "branch", s.pushedHead, s.pushedTree, nil
}

func TestPlanReviewFailureKeepsPinnedSource(t *testing.T) {
	t.Parallel()
	for _, changed := range []string{"head during review", "tree during review", "pushed head", "pushed tree"} {
		t.Run(changed, func(t *testing.T) {
			t.Parallel()
			stop := errors.New("provider failed during review")
			publication := &planPublication{}
			source := &changingPlanSource{head: "head", tree: "tree", pushedHead: "head", pushedTree: "tree"}
			_, _, err := Run(t.Context(), Request{
				Execution: publication, Backend: source, Now: time.Now, AutomatedReview: true,
				Continuation: &tracker.NativePhaseContinuation{Plan: &tracker.NativePlanState{Draft: "Test empty input.", ReviewPending: true}},
				Prompt:       func() (string, error) { return "Draft the plan.", nil },
				OpenAgent: func() (func(context.Context, string) (string, error), error) {
					return func(context.Context, string) (string, error) {
						switch changed {
						case "head during review":
							source.head = "changed"
						case "tree during review":
							source.tree = "changed"
						case "pushed head":
							source.pushedHead = "changed"
						case "pushed tree":
							source.pushedTree = "changed"
						}
						return "", stop
					}, nil
				},
			})
			if !errors.Is(err, stop) || publication.phase != "" {
				t.Fatalf("recorded a review of changed source: phase=%q error=%v", publication.phase, err)
			}
			if strings.HasSuffix(changed, "during review") && (source.pushes != 0 || publication.plan.Step != "") {
				t.Fatalf("published pending progress for changed source: pushes=%d step=%q", source.pushes, publication.plan.Step)
			}
		})
	}
}

func TestPlanReviewParsesFormattedDecisions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		responses        []string
		wantTurns        int
		wantRevisionText string
	}{
		{name: "bold approved", responses: []string{"Draft v1", "**APPROVED**"}, wantTurns: 2},
		{name: "heading approved", responses: []string{"Draft v1", "## APPROVED\nCovers the issue."}, wantTurns: 2},
		{name: "heading bold approved", responses: []string{"Draft v1", "### **APPROVED** — ready"}, wantTurns: 2},
		{name: "leading blank lines", responses: []string{"Draft v1", "\n\n  `APPROVED`\nNo blocking findings."}, wantTurns: 2},
		{
			name:             "bold changes requested with inline findings",
			responses:        []string{"Draft v1", "**CHANGES REQUESTED:** Missing error handling", "Draft v2", "APPROVED"},
			wantTurns:        4,
			wantRevisionText: "Missing error handling",
		},
		{
			name:             "heading changes requested with multiline findings",
			responses:        []string{"Draft v1", "## CHANGES REQUESTED — First point\nSecond point", "Draft v2", "**APPROVED**: looks good"},
			wantTurns:        4,
			wantRevisionText: "First point\nSecond point",
		},
		{
			name:      "prose starting with approved is not treated as approval",
			responses: []string{"Draft v1", "APPROVED BY ME", "APPROVED"},
			wantTurns: 3,
		},
		{
			name:      "quoted approved is not treated as approval",
			responses: []string{"Draft v1", `"APPROVED" cannot be returned yet`, "APPROVED"},
			wantTurns: 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			publication := &planPublication{}
			turns := 0
			var prompts []string
			plan, wait, err := Run(t.Context(), Request{
				Execution:       publication,
				Backend:         revisionSource{},
				Now:             time.Now,
				AutomatedReview: true,
				Continuation:    &tracker.NativePhaseContinuation{Plan: &tracker.NativePlanState{}},
				Prompt:          func() (string, error) { return "Draft the plan.", nil },
				OpenAgent: func() (func(context.Context, string) (string, error), error) {
					return func(_ context.Context, prompt string) (string, error) {
						prompts = append(prompts, prompt)
						resp := tc.responses[turns]
						turns++
						return resp, nil
					}, nil
				},
			})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if wait != "" || publication.phase != "plan" || plan == "" {
				t.Fatalf("Run() = (%q, %q), phase=%q", plan, wait, publication.phase)
			}
			if turns != tc.wantTurns {
				t.Fatalf("turns = %d, want %d", turns, tc.wantTurns)
			}
			if tc.wantRevisionText != "" && !strings.Contains(prompts[2], tc.wantRevisionText) {
				t.Fatalf("revision prompt missing %q:\n%s", tc.wantRevisionText, prompts[2])
			}
		})
	}
}

func TestPlanReviewBoundsLoops(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		humanReview    bool
		reviewResponse func(reviewCall int) string
		wantCalls      int
		wantErrSubstr  string
		wantPhase      string
		wantDraft      string
		wantFindings   string
	}{
		{
			name: "repeated changes requested stops at revision cap and preserves latest draft and findings",
			reviewResponse: func(reviewCall int) string {
				return "CHANGES REQUESTED\nFinding " + strings.Repeat("x", reviewCall)
			},
			wantCalls:     2 * (maxReviewRevisions + 1),
			wantErrSubstr: "did not approve the plan after 3 revisions",
			wantPhase:     "plan_review",
			wantDraft:     "Draft 4",
			wantFindings:  "Finding xxxx",
		},
		{
			name:        "human review routes to plan_draft when revision cap is exhausted",
			humanReview: true,
			reviewResponse: func(reviewCall int) string {
				return "CHANGES REQUESTED\nFinding " + strings.Repeat("x", reviewCall)
			},
			wantCalls: 2 * (maxReviewRevisions + 1),
			wantPhase: "plan_draft",
			wantDraft: "Draft 4",
		},
		{
			name: "repeated unparseable reviews stop at parse retry cap and preserve draft",
			reviewResponse: func(int) string {
				return "Looks mostly okay to me."
			},
			wantCalls:     1 + maxReviewParseRetries + 1,
			wantErrSubstr: "did not return a valid decision after 2 retries",
			wantPhase:     "plan_review",
			wantDraft:     "Draft 1",
			wantFindings:  "",
		},
		{
			name: "repeated disallowed human review decisions stop at parse retry cap",
			reviewResponse: func(int) string {
				return "HUMAN REVIEW\nPlease check."
			},
			wantCalls:     1 + maxReviewParseRetries + 1,
			wantErrSubstr: "did not return a valid decision after 2 retries",
			wantPhase:     "plan_review",
			wantDraft:     "Draft 1",
			wantFindings:  "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			publication := &planPublication{}
			calls, drafts, reviews := 0, 0, 0
			plan, question, err := Run(t.Context(), Request{
				Execution:       publication,
				Backend:         revisionSource{},
				Now:             time.Now,
				HumanReview:     tc.humanReview,
				AutomatedReview: true,
				Continuation:    &tracker.NativePhaseContinuation{Plan: &tracker.NativePlanState{}},
				Prompt:          func() (string, error) { return "Draft the plan.", nil },
				OpenAgent: func() (func(context.Context, string) (string, error), error) {
					return func(_ context.Context, prompt string) (string, error) {
						calls++
						if strings.HasPrefix(prompt, "Independently review") {
							reviews++
							return tc.reviewResponse(reviews), nil
						}
						drafts++
						return "Draft " + string(rune('0'+drafts)), nil
					}, nil
				},
			})
			if tc.wantErrSubstr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("Run() error = %v, want substring %q", err, tc.wantErrSubstr)
				}
			} else {
				signal, ok := workpad.SignalFromComment(question, "", "")
				if err != nil || plan != "" || !ok || signal.Invalid != nil || signal.HumanAction != tracker.PlanApprovalQuestion {
					t.Fatalf("Run() = (%q, %q, %v), want plan approval question", plan, question, err)
				}
			}
			if calls != tc.wantCalls {
				t.Fatalf("calls = %d, want %d", calls, tc.wantCalls)
			}
			if publication.phase != tc.wantPhase {
				t.Fatalf("publication.phase = %q, want %q", publication.phase, tc.wantPhase)
			}
			if publication.plan.CompletionBody != tc.wantDraft {
				t.Fatalf("preserved draft = %q, want %q", publication.plan.CompletionBody, tc.wantDraft)
			}
			if publication.plan.PlanApproval != tc.wantFindings {
				t.Fatalf("preserved findings = %q, want %q", publication.plan.PlanApproval, tc.wantFindings)
			}
		})
	}
}

func TestPlanReviewCarriesForwardPriorFindings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		state        *tracker.NativePlanState
		responses    []string
		wantContains [][]string
		wantAbsent   [][]string
	}{
		{
			name:  "within-attempt revisions carry forward prior findings and round context",
			state: &tracker.NativePlanState{},
			responses: []string{
				"Draft 1",
				"CHANGES REQUESTED\nAC-1 missing rollback step",
				"Draft 2",
				"CHANGES REQUESTED\nAC-2 missing nil guard",
				"Draft 3",
				"APPROVED",
			},
			wantContains: [][]string{
				{
					"concrete blocking defects",
					"Do not request changes for stylistic preferences, optional refactors, or speculative edge cases.",
				},
				{
					"Revision 1 of 3.",
					"Prior blocking findings\nAC-1 missing rollback step",
					"Do not invent new non-blocking concerns or move the goalposts",
				},
				{
					"Revision 2 of 3.",
					"Prior blocking findings\nAC-2 missing nil guard",
				},
			},
			wantAbsent: [][]string{
				{"Prior blocking findings"},
				{"AC-2 missing nil guard"},
				{"AC-1 missing rollback step"},
			},
		},
		{
			name: "resumed attempt carries forward persisted state findings",
			state: &tracker.NativePlanState{
				Draft:         "Draft 1",
				ReviewPending: true,
				Findings:      "AC-3 missing migration rollback",
			},
			responses: []string{
				"Draft 2",
				"CHANGES REQUESTED\nAC-3 rollback drops index",
				"Draft 3",
				"APPROVED",
			},
			wantContains: [][]string{
				{
					"Resumed revision addressing prior automated review findings.",
					"Prior blocking findings\nAC-3 missing migration rollback",
					"Do not invent new non-blocking concerns or move the goalposts",
				},
				{
					"Revision 1 of 3.",
					"Prior blocking findings\nAC-3 rollback drops index",
				},
			},
			wantAbsent: [][]string{
				{"Revision 1 of 3."},
				{"AC-3 missing migration rollback"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			publication := &planPublication{}
			turns := 0
			var reviewPrompts []string
			plan, wait, err := Run(t.Context(), Request{
				Execution:       publication,
				Backend:         revisionSource{},
				Now:             time.Now,
				AutomatedReview: true,
				Continuation:    &tracker.NativePhaseContinuation{Plan: tc.state},
				Prompt:          func() (string, error) { return "Draft the plan.", nil },
				OpenAgent: func() (func(context.Context, string) (string, error), error) {
					return func(_ context.Context, prompt string) (string, error) {
						if strings.HasPrefix(prompt, "Independently review") {
							reviewPrompts = append(reviewPrompts, prompt)
						}
						resp := tc.responses[turns]
						turns++
						return resp, nil
					}, nil
				},
			})
			if err != nil || wait != "" || publication.phase != "plan" || plan == "" {
				t.Fatalf("Run() = (%q, %q, %v), phase=%q", plan, wait, err, publication.phase)
			}
			if len(reviewPrompts) != len(tc.wantContains) {
				t.Fatalf("reviewPrompts = %d, want %d", len(reviewPrompts), len(tc.wantContains))
			}
			for i, prompt := range reviewPrompts {
				for _, want := range tc.wantContains[i] {
					if !strings.Contains(prompt, want) {
						t.Fatalf("review prompt %d missing %q:\n%s", i, want, prompt)
					}
				}
				for _, absent := range tc.wantAbsent[i] {
					if strings.Contains(prompt, absent) {
						t.Fatalf("review prompt %d unexpectedly contained %q:\n%s", i, absent, prompt)
					}
				}
			}
		})
	}
}
