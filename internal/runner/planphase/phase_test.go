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

type statelessAgent struct {
	turn func(context.Context, string) (string, error)
}

func (a statelessAgent) NewSession() Session {
	return statelessSession(a)
}

type statelessSession struct {
	turn func(context.Context, string) (string, error)
}

func (s statelessSession) Turn(ctx context.Context, prompt string) (string, error) {
	return s.turn(ctx, prompt)
}

func (statelessSession) Resumable() bool {
	return false
}

func openStatelessAgent(turn func(context.Context, string) (string, error)) func() (Agent, error) {
	return func() (Agent, error) {
		return statelessAgent{turn: turn}, nil
	}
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
		OpenAgent: openStatelessAgent(func(_ context.Context, prompt string) (string, error) {
			if !strings.Contains(prompt, "Add a README example.") || !strings.Contains(prompt, "Include the empty input case.") {
				t.Fatalf("revision is missing the bound draft or reply: %q", prompt)
			}
			return "", stop
		}),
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
				OpenAgent: openStatelessAgent(func(_ context.Context, prompt string) (string, error) {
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
				}),
			}
			_, question, err := Run(t.Context(), request)
			if name == "review turn limit" {
				if !errors.Is(err, stop) || publication.phase != "plan_review" || publication.plan.CompletionBody != draft {
					t.Fatalf("the next attempt cannot review this draft: phase=%q draft=%q err=%v", publication.phase, publication.plan.CompletionBody, err)
				}
				request.Continuation = &tracker.NativePhaseContinuation{Plan: &tracker.NativePlanState{Draft: publication.plan.CompletionBody, ReviewPending: true}}
				request.OpenAgent = openStatelessAgent(func(_ context.Context, prompt string) (string, error) {
					if !strings.HasPrefix(prompt, "Independently review") || !strings.Contains(prompt, draft) {
						t.Fatalf("replacement regenerated the draft: %q", prompt)
					}
					return "APPROVED", nil
				})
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
				OpenAgent: openStatelessAgent(func(context.Context, string) (string, error) {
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
				}),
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
				OpenAgent: openStatelessAgent(func(_ context.Context, prompt string) (string, error) {
					prompts = append(prompts, prompt)
					resp := tc.responses[turns]
					turns++
					return resp, nil
				}),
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
		cancelAtCall   int
		reviewResponse func(reviewCall int) string
		wantCalls      int
		wantErr        error
		wantPhase      string
		wantDraft      string
		wantFindings   string
	}{
		{
			name: "fourth revision continues and approves with latest draft",
			reviewResponse: func(reviewCall int) string {
				if reviewCall <= 4 {
					return "CHANGES REQUESTED\nFinding " + strings.Repeat("x", reviewCall)
				}
				return "APPROVED"
			},
			wantCalls: 10,
			wantPhase: "plan",
			wantDraft: "Draft 5",
		},
		{
			name:        "human review continues past three revisions then approves to plan_draft",
			humanReview: true,
			reviewResponse: func(reviewCall int) string {
				if reviewCall <= 4 {
					return "CHANGES REQUESTED\nFinding " + strings.Repeat("x", reviewCall)
				}
				return "APPROVED"
			},
			wantCalls: 10,
			wantPhase: "plan_draft",
			wantDraft: "Draft 5",
		},
		{
			name: "more than two unparseable reviews continue until explicit valid decision",
			reviewResponse: func(reviewCall int) string {
				if reviewCall <= 3 {
					return "Looks mostly okay to me."
				}
				return "APPROVED"
			},
			wantCalls: 5,
			wantPhase: "plan",
			wantDraft: "Draft 1",
		},
		{
			name: "automated review escalates to plan_draft on human review decision",
			reviewResponse: func(int) string {
				return "HUMAN REVIEW\nProduct approval required."
			},
			wantCalls: 2,
			wantPhase: "plan_draft",
			wantDraft: "Draft 1",
		},
		{
			name: "long automated plan is not truncated to question limit",
			reviewResponse: func(int) string {
				return "APPROVED"
			},
			wantCalls: 2,
			wantPhase: "plan",
			wantDraft: strings.Repeat("a", 12<<10) + "\nFINAL_STEP",
		},
		{
			name:         "enclosing context cancellation stops review loop",
			cancelAtCall: 3,
			reviewResponse: func(int) string {
				return "Looks mostly okay to me."
			},
			wantCalls: 3,
			wantErr:   context.Canceled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			publication := &planPublication{}
			calls, drafts, reviews := 0, 0, 0
			plan, question, err := Run(ctx, Request{
				Execution:       publication,
				Backend:         revisionSource{},
				Now:             time.Now,
				HumanReview:     tc.humanReview,
				AutomatedReview: true,
				Continuation:    &tracker.NativePhaseContinuation{Plan: &tracker.NativePlanState{}},
				Prompt:          func() (string, error) { return "Draft the plan.", nil },
				OpenAgent: openStatelessAgent(func(turnCtx context.Context, prompt string) (string, error) {
					calls++
					if tc.cancelAtCall > 0 && calls >= tc.cancelAtCall {
						cancel()
						return "", turnCtx.Err()
					}
					if strings.HasPrefix(prompt, "Independently review") {
						reviews++
						if strings.HasSuffix(tc.wantDraft, "\nFINAL_STEP") && !strings.Contains(prompt, "FINAL_STEP") {
							t.Errorf("reviewer prompt truncated long automated draft: len=%d", len(prompt))
						}
						return tc.reviewResponse(reviews), nil
					}
					drafts++
					if strings.HasSuffix(tc.wantDraft, "\nFINAL_STEP") {
						return tc.wantDraft, nil
					}
					return "Draft " + string(rune('0'+drafts)), nil
				}),
			})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Run() error = %v, want %v", err, tc.wantErr)
				}
				if calls != tc.wantCalls {
					t.Fatalf("calls = %d, want %d", calls, tc.wantCalls)
				}
				return
			}
			if err != nil {
				t.Fatalf("Run() error = %v, want nil", err)
			}
			if tc.wantPhase == "plan_draft" {
				signal, ok := workpad.SignalFromComment(question, "", "")
				if plan != "" || !ok || signal.Invalid != nil || signal.HumanAction != tracker.PlanApprovalQuestion {
					t.Fatalf("Run() = (%q, %q, %v), want plan approval question", plan, question, err)
				}
			} else if plan != tc.wantDraft {
				t.Fatalf("Run() plan = %q, want %q", plan, tc.wantDraft)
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
					"Revision 1.",
					"Prior blocking findings\nAC-1 missing rollback step",
					"Do not invent new non-blocking concerns or move the goalposts",
				},
				{
					"Revision 2.",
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
					"Revision 1.",
					"Prior blocking findings\nAC-3 rollback drops index",
				},
			},
			wantAbsent: [][]string{
				{"Revision 1."},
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
				OpenAgent: openStatelessAgent(func(_ context.Context, prompt string) (string, error) {
					if strings.HasPrefix(prompt, "Independently review") {
						reviewPrompts = append(reviewPrompts, prompt)
					}
					resp := tc.responses[turns]
					turns++
					return resp, nil
				}),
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

type recordedSessionTurn struct {
	sessionID int
	resumed   bool
	prompt    string
}

type recordingResumableAgent struct {
	nextID int
	turns  []recordedSessionTurn
	reply  func(turn recordedSessionTurn) (string, error)
}

func (a *recordingResumableAgent) NewSession() Session {
	a.nextID++
	return &recordingResumableSession{agent: a, id: a.nextID}
}

type recordingResumableSession struct {
	agent   *recordingResumableAgent
	id      int
	started bool
}

func (s *recordingResumableSession) Resumable() bool {
	return s.started
}

func (s *recordingResumableSession) Turn(_ context.Context, prompt string) (string, error) {
	turn := recordedSessionTurn{sessionID: s.id, resumed: s.started, prompt: prompt}
	s.agent.turns = append(s.agent.turns, turn)
	resp, err := s.agent.reply(turn)
	if err == nil {
		s.started = true
	}
	return resp, err
}

func TestPlanPhaseRoutesRevisionsAndFormatCorrectionsToResumableSessions(t *testing.T) {
	t.Parallel()
	publication := &planPublication{}
	responses := []string{
		"Draft v1",
		"Looks fine to me.",
		"CHANGES REQUESTED\nHandle empty input",
		"Draft v2",
		"APPROVED",
	}
	agent := &recordingResumableAgent{
		reply: func(recordedSessionTurn) (string, error) {
			resp := responses[0]
			responses = responses[1:]
			return resp, nil
		},
	}
	plan, wait, err := Run(t.Context(), Request{
		Execution:       publication,
		Backend:         revisionSource{},
		Now:             time.Now,
		AutomatedReview: true,
		Description:     "Handle empty input cleanly.",
		Continuation:    &tracker.NativePhaseContinuation{Plan: &tracker.NativePlanState{}},
		Prompt:          func() (string, error) { return "Draft the plan.", nil },
		OpenAgent:       func() (Agent, error) { return agent, nil },
	})
	if err != nil || wait != "" || plan != "Draft v2" || publication.phase != "plan" {
		t.Fatalf("Run() = (%q, %q, %v), phase=%q", plan, wait, err, publication.phase)
	}
	if len(agent.turns) != 5 {
		t.Fatalf("turns = %d, want 5", len(agent.turns))
	}
	authorID := agent.turns[0].sessionID
	reviewerID := agent.turns[1].sessionID
	if authorID == reviewerID {
		t.Fatalf("author and reviewer shared session %d", authorID)
	}
	if agent.turns[0].resumed || agent.turns[1].resumed {
		t.Fatalf("initial author/reviewer turns unexpectedly resumed: %+v", agent.turns[:2])
	}
	if agent.turns[2].sessionID != reviewerID || !agent.turns[2].resumed {
		t.Fatalf("format correction turn = %+v, want resumed reviewer session %d", agent.turns[2], reviewerID)
	}
	if strings.Contains(agent.turns[2].prompt, "Previous review response:") {
		t.Fatalf("resumed format correction unnecessarily repeated previous response: %q", agent.turns[2].prompt)
	}
	if agent.turns[3].sessionID != authorID || !agent.turns[3].resumed {
		t.Fatalf("author revision turn = %+v, want resumed author session %d", agent.turns[3], authorID)
	}
	if !strings.Contains(agent.turns[3].prompt, "Handle empty input") || strings.Contains(agent.turns[3].prompt, "Draft the plan.") {
		t.Fatalf("resumed author revision prompt = %q, want focused feedback only", agent.turns[3].prompt)
	}
	if agent.turns[4].sessionID != reviewerID || !agent.turns[4].resumed {
		t.Fatalf("second review turn = %+v, want resumed reviewer session %d", agent.turns[4], reviewerID)
	}
}

func TestPlanReviewPreservesRevisedDraftAndResumesReviewWithoutRewrite(t *testing.T) {
	t.Parallel()
	interrupted := errors.New("reviewer connection reset")
	for _, tc := range []struct {
		name             string
		secondReviewFail func() (string, error)
		wantErr          error
		wantErrSubstr    string
	}{
		{
			name: "malformed reviewer answers before interruption",
			secondReviewFail: func() (string, error) {
				return "", interrupted
			},
			wantErr: interrupted,
		},
		{
			name: "reviewer provider interruption",
			secondReviewFail: func() (string, error) {
				return "", interrupted
			},
			wantErr: interrupted,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			publication := &planPublication{}
			authorCalls, reviewCalls := 0, 0
			_, _, err := Run(t.Context(), Request{
				Execution:       publication,
				Backend:         revisionSource{},
				Now:             time.Now,
				AutomatedReview: true,
				Description:     "Handle empty input cleanly.",
				Continuation:    &tracker.NativePhaseContinuation{Plan: &tracker.NativePlanState{}},
				Prompt:          func() (string, error) { return "Draft the plan.", nil },
				OpenAgent: openStatelessAgent(func(_ context.Context, prompt string) (string, error) {
					if strings.HasPrefix(prompt, "Independently review") {
						reviewCalls++
						if reviewCalls == 1 {
							return "CHANGES REQUESTED\nHandle empty input", nil
						}
						return tc.secondReviewFail()
					}
					authorCalls++
					return "Draft " + string(rune('0'+authorCalls)), nil
				}),
			})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Turn 1 Run() error = %v, want %v", err, tc.wantErr)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("Turn 1 Run() error = %v, want substring %q", err, tc.wantErrSubstr)
			}
			if publication.phase != "plan_review" {
				t.Fatalf("Turn 1 publication.phase = %q, want plan_review", publication.phase)
			}
			if publication.plan.CompletionBody != "Draft 2" {
				t.Fatalf("Turn 1 preserved draft = %q, want %q", publication.plan.CompletionBody, "Draft 2")
			}
			if !strings.Contains(publication.plan.PlanApproval, "Handle empty input") {
				t.Fatalf("Turn 1 preserved PlanApproval = %q, want it to contain %q", publication.plan.PlanApproval, "Handle empty input")
			}
			findings, priorFindings := tracker.DecodePlanReviewState(publication.plan.PlanApproval)
			if findings != "" || priorFindings != "Handle empty input" {
				t.Fatalf("DecodePlanReviewState(%q) = (%q, %q), want (%q, %q)", publication.plan.PlanApproval, findings, priorFindings, "", "Handle empty input")
			}

			publication2 := &planPublication{}
			var resumedPrompts []string
			plan, wait, err := Run(t.Context(), Request{
				Execution:       publication2,
				Backend:         revisionSource{},
				Now:             time.Now,
				AutomatedReview: true,
				Description:     "Handle empty input cleanly.",
				Continuation: &tracker.NativePhaseContinuation{Plan: &tracker.NativePlanState{
					Draft:         publication.plan.CompletionBody,
					ReviewPending: true,
					Findings:      findings,
					PriorFindings: priorFindings,
				}},
				Prompt: func() (string, error) { return "Draft the plan.", nil },
				OpenAgent: openStatelessAgent(func(_ context.Context, prompt string) (string, error) {
					resumedPrompts = append(resumedPrompts, prompt)
					return "APPROVED", nil
				}),
			})
			if err != nil || wait != "" || plan != "Draft 2" || publication2.phase != "plan" {
				t.Fatalf("Turn 2 Run() = (%q, %q, %v), phase=%q, want approved Draft 2", plan, wait, err, publication2.phase)
			}
			if len(resumedPrompts) != 1 {
				t.Fatalf("Turn 2 calls = %d, want 1 (direct review without author rewrite)", len(resumedPrompts))
			}
			if !strings.HasPrefix(resumedPrompts[0], "Independently review") {
				t.Fatalf("Turn 2 first call was not a review:\n%s", resumedPrompts[0])
			}
			if !strings.Contains(resumedPrompts[0], "Draft 2") || !strings.Contains(resumedPrompts[0], "Handle empty input") {
				t.Fatalf("Turn 2 review prompt missing Draft 2 or prior findings:\n%s", resumedPrompts[0])
			}
		})
	}
}
