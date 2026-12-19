package runner

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/runner/phaserecovery"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type refreshableFeedbackExecution struct {
	*testExecution
	refreshed tracker.NativeRecovery
	previous  *progresscheck.RoundVerdict
	calls     int
}

func (e *refreshableFeedbackExecution) RefreshRecovery(context.Context) (tracker.NativeRecovery, error) {
	e.calls++
	return e.refreshed, nil
}

func (e *refreshableFeedbackExecution) LatestRoundVerdict(context.Context) (*progresscheck.RoundVerdict, error) {
	return e.previous, nil
}

func (e *refreshableFeedbackExecution) RecordRoundVerdict(context.Context, progresscheck.RoundInput) error {
	return nil
}

func TestPhaseRecoveryFeedbackAndPolicyDecisions(t *testing.T) {
	t.Parallel()
	const head = "1111111111111111111111111111111111111111"
	publishedAt := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	commentAt := publishedAt.Add(time.Minute)

	cfg := config.Default()
	contract, err := cfg.PolicyIssueContract()
	if err != nil {
		t.Fatal(err)
	}
	descA := "## Acceptance Criteria\n- Criterion A\n"
	descB := "## Acceptance Criteria\n- Criterion A\n- Criterion B\n"
	revA, err := progresscheck.CriteriaRevision(contract.AcceptanceCriteria(descA))
	if err != nil {
		t.Fatal(err)
	}

	versionPolicy := policy.Descriptor{
		ID:      "pol-1",
		Profile: "default",
		Gates:   policy.Gates{MergeMethod: "squash"},
		Configuration: &policy.Configuration{
			Prompt: "implement issue",
		},
	}
	unrelatedPolicy := policy.Descriptor{
		ID:      "pol-2",
		Profile: "fast",
		Gates:   policy.Gates{MergeMethod: "rebase", AutoPromote: true},
		Configuration: &policy.Configuration{
			Prompt: "implement issue",
		},
	}
	promptChangedPolicy := policy.Descriptor{
		ID:      "pol-3",
		Profile: "default",
		Gates:   policy.Gates{MergeMethod: "squash"},
		Configuration: &policy.Configuration{
			Prompt: "implement issue with new requirement",
		},
	}

	baseRecovery := func() tracker.NativeRecovery {
		return tracker.NativeRecovery{
			Lease:  tracker.NativeLease{PolicyID: "pol-1"},
			Issue:  tracker.NativeIssue{Body: descA},
			Change: &tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head},
			ChangeDetail: &tracker.ChangeDetail{
				Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
				Versions: []tracker.ChangeVersion{
					{ID: "ver-1", Policy: versionPolicy, ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head, AttemptID: "att-1", PolicyID: "pol-1"}, CreatedAt: publishedAt},
				},
			},
			Attempts: []tracker.NativeAttempt{
				{
					NativeRunData: tracker.NativeRunData{AttemptID: "att-1"},
					Status:        "interrupted",
					UpdatedAt:     publishedAt,
				},
			},
		}
	}

	tests := []struct {
		name                string
		issueDesc           string
		activePolicy        policy.Descriptor
		publicationRecovery bool
		mutateInitial       func(*tracker.NativeRecovery)
		mutateRefreshed     func(*tracker.NativeRecovery)
		wantAction          phaserecovery.PhaseAction
		wantDirection       int
		wantRefreshCalls    int
	}{
		{
			name:      "thanks phrase preserves valid evidence and passes direction to session",
			issueDesc: descA,
			mutateInitial: func(r *tracker.NativeRecovery) {
				r.Discussion = []tracker.NativeComment{
					{
						ID:        "cmt-1",
						Actor:     tracker.Actor{Kind: "human", PrincipalID: "user-1"},
						Body:      "Thanks for taking care of this!",
						CreatedAt: commentAt,
					},
				}
			},
			wantAction:    phaserecovery.PhaseActionPreserve,
			wantDirection: 1,
		},
		{
			name:      "thumbs-down emoji is not stripped and reaches session with evidence preserved",
			issueDesc: descA,
			mutateInitial: func(r *tracker.NativeRecovery) {
				r.Discussion = []tracker.NativeComment{
					{
						ID:        "cmt-thumbs",
						Actor:     tracker.Actor{Kind: "human", PrincipalID: "user-1"},
						Body:      "👎",
						CreatedAt: commentAt,
					},
				}
			},
			wantAction:    phaserecovery.PhaseActionPreserve,
			wantDirection: 1,
		},
		{
			name:      "substantive follow-up after thanks preserves evidence until session interprets",
			issueDesc: descA,
			mutateInitial: func(r *tracker.NativeRecovery) {
				r.Discussion = []tracker.NativeComment{
					{
						ID:        "cmt-1",
						Actor:     tracker.Actor{Kind: "human", PrincipalID: "user-1"},
						Body:      "thanks, please also handle empty input",
						CreatedAt: commentAt,
					},
				}
			},
			wantAction:    phaserecovery.PhaseActionPreserve,
			wantDirection: 1,
		},
		{
			name:      "edited acceptance criterion invalidates affected work",
			issueDesc: descB,
			mutateInitial: func(r *tracker.NativeRecovery) {
				r.Issue.Body = descB
			},
			wantAction: phaserecovery.PhaseActionImplement,
		},
		{
			name:      "omitted reviews read missing feedback and preserve approved work",
			issueDesc: descA,
			mutateInitial: func(r *tracker.NativeRecovery) {
				r.Read = &tracker.NativeRecoveryRead{Omitted: []string{"change_detail.reviews", "change_detail.discussion"}}
			},
			mutateRefreshed: func(r *tracker.NativeRecovery) {
				r.ChangeDetail.Reviews = []tracker.ChangeReview{
					{ID: "rev-1", VersionID: "ver-1", Decision: "approved", Actor: tracker.Actor{Kind: "human", PrincipalID: "reviewer-1"}, CreatedAt: commentAt},
				}
			},
			wantAction:       phaserecovery.PhaseActionPreserve,
			wantRefreshCalls: 1,
		},
		{
			name:      "omitted reviews read missing feedback and honor rejection",
			issueDesc: descA,
			mutateInitial: func(r *tracker.NativeRecovery) {
				r.Read = &tracker.NativeRecoveryRead{Omitted: []string{"change_detail.reviews"}}
			},
			mutateRefreshed: func(r *tracker.NativeRecovery) {
				r.ChangeDetail.Reviews = []tracker.ChangeReview{
					{ID: "rev-1", VersionID: "ver-1", Decision: "changes_requested", Actor: tracker.Actor{Kind: "human", PrincipalID: "reviewer-1"}, CreatedAt: commentAt},
				}
			},
			wantAction:       phaserecovery.PhaseActionImplement,
			wantRefreshCalls: 1,
		},
		{
			name:      "omitted discussion hydrated with human comment carries direction",
			issueDesc: descA,
			mutateInitial: func(r *tracker.NativeRecovery) {
				r.Read = &tracker.NativeRecoveryRead{Omitted: []string{"discussion"}}
			},
			mutateRefreshed: func(r *tracker.NativeRecovery) {
				r.Discussion = []tracker.NativeComment{
					{ID: "cmt-hydrated", Actor: tracker.Actor{Kind: "human", PrincipalID: "user-1"}, Body: "please also handle empty input", CreatedAt: commentAt},
				}
			},
			wantAction:       phaserecovery.PhaseActionPreserve,
			wantDirection:    1,
			wantRefreshCalls: 1,
		},
		{
			name:      "partial pagination keeping omitted discussion schedules implementation",
			issueDesc: descA,
			mutateInitial: func(r *tracker.NativeRecovery) {
				r.Read = &tracker.NativeRecoveryRead{Omitted: []string{"discussion"}}
			},
			mutateRefreshed: func(r *tracker.NativeRecovery) {
				r.Read = &tracker.NativeRecoveryRead{Omitted: []string{"discussion"}}
			},
			wantAction:       phaserecovery.PhaseActionImplement,
			wantRefreshCalls: 1,
		},
		{
			name:         "unrelated policy edit does not restart implementation",
			issueDesc:    descA,
			activePolicy: unrelatedPolicy,
			mutateInitial: func(r *tracker.NativeRecovery) {
				r.Lease.PolicyID = unrelatedPolicy.ID
				r.ChangeDetail.Summary.Status = "stale_policy"
			},
			wantAction: phaserecovery.PhaseActionPreserve,
		},
		{
			name:         "implementation prompt policy edit schedules implementation",
			issueDesc:    descA,
			activePolicy: promptChangedPolicy,
			mutateInitial: func(r *tracker.NativeRecovery) {
				r.Lease.PolicyID = promptChangedPolicy.ID
				r.ChangeDetail.Summary.Status = "stale_policy"
			},
			wantAction: phaserecovery.PhaseActionImplement,
		},
		{
			name:                "publication recovery filters duplicate review comment by recorded origin and version",
			issueDesc:           descA,
			publicationRecovery: true,
			mutateInitial: func(r *tracker.NativeRecovery) {
				r.Discussion = []tracker.NativeComment{
					{
						ID:        "cmt-review",
						Actor:     tracker.Actor{Kind: "human", PrincipalID: "reviewer-1"},
						Body:      "Arbitrary review prose without legacy prefix.",
						CreatedAt: commentAt,
						Provenance: &tracker.Provenance{
							Provider:   tracker.ChangeReviewCommentProvider,
							ExternalID: tracker.ChangeReviewCommentExternalID("chg-1", "ver-1", "rev-1"),
						},
					},
				}
			},
			wantAction: phaserecovery.PhaseActionPreserve,
		},
		{
			name:                "publication recovery suppresses duplicate comment and defers current typed changes_requested until publication settles",
			issueDesc:           descA,
			publicationRecovery: true,
			mutateInitial: func(r *tracker.NativeRecovery) {
				r.ChangeDetail.Summary.NativeReview = "changes_requested"
				r.ChangeDetail.Reviews = []tracker.ChangeReview{
					{ID: "rev-1", VersionID: "ver-1", Decision: "changes_requested", Body: "Fix nil dereference", Actor: tracker.Actor{Kind: "human", PrincipalID: "reviewer-1"}, CreatedAt: commentAt},
				}
				r.Discussion = []tracker.NativeComment{
					{
						ID:        "cmt-review",
						Actor:     tracker.Actor{Kind: "human", PrincipalID: "reviewer-1"},
						Body:      "Changes requested on Change Request chg-1 (version ver-1).\n\nFix nil dereference",
						CreatedAt: commentAt,
						Provenance: &tracker.Provenance{
							Provider:   tracker.ChangeReviewCommentProvider,
							ExternalID: tracker.ChangeReviewCommentExternalID("chg-1", "ver-1", "rev-1"),
						},
					},
				}
			},
			wantAction:    phaserecovery.PhaseActionPreserve,
			wantDirection: 0,
		},
		{
			name:                "publication recovery does not filter ordinary human comment matching legacy prefix",
			issueDesc:           descA,
			publicationRecovery: true,
			mutateInitial: func(r *tracker.NativeRecovery) {
				r.Discussion = []tracker.NativeComment{
					{
						ID:        "cmt-human",
						Actor:     tracker.Actor{Kind: "human", PrincipalID: "user-1"},
						Body:      "Changes requested on Change Request chg-1 (version ver-1).\n\nPlease fix this edge case.",
						CreatedAt: commentAt,
					},
				}
			},
			wantAction:    phaserecovery.PhaseActionPreserve,
			wantDirection: 1,
		},
		{
			name:                "publication recovery keeps review comment belonging to a different version",
			issueDesc:           descA,
			publicationRecovery: true,
			mutateInitial: func(r *tracker.NativeRecovery) {
				r.Discussion = []tracker.NativeComment{
					{
						ID:        "cmt-other-ver",
						Actor:     tracker.Actor{Kind: "human", PrincipalID: "reviewer-1"},
						Body:      "Fix needed.",
						CreatedAt: commentAt,
						Provenance: &tracker.Provenance{
							Provider:   tracker.ChangeReviewCommentProvider,
							ExternalID: tracker.ChangeReviewCommentExternalID("chg-1", "ver-2", "rev-1"),
						},
					},
				}
			},
			wantAction:    phaserecovery.PhaseActionPreserve,
			wantDirection: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			initial := baseRecovery()
			if tt.mutateInitial != nil {
				tt.mutateInitial(&initial)
			}
			refreshed := baseRecovery()
			if tt.mutateRefreshed != nil {
				tt.mutateRefreshed(&refreshed)
			}
			exec := &refreshableFeedbackExecution{
				testExecution: &testExecution{recovery: initial},
				refreshed:     refreshed,
				previous: &progresscheck.RoundVerdict{
					RoundInput: progresscheck.RoundInput{CriteriaRevision: revA, HeadSHA: head},
					AttemptID:  "att-1",
				},
			}
			runCfg := cfg
			if tt.activePolicy.ID != "" {
				runCfg.Policy = tt.activePolicy
			}
			run := &runnerRun{
				r:                   &Runner{logger: slog.New(slog.DiscardHandler)},
				workflow:            config.Workflow{Config: runCfg},
				mode:                RunModeImplement,
				reviewRecovery:      &initial.Attempts[0],
				publicationRecovery: tt.publicationRecovery,
				req: RunRequest{
					Mode:      RunModeImplement,
					Execution: exec,
					Issue:     connector.Issue{ID: "wi_1", Description: tt.issueDesc},
				},
			}
			got, err := run.evaluateImplementationSchedule(t.Context(), nil)
			if err != nil {
				t.Fatalf("evaluateImplementationSchedule() error = %v", err)
			}
			if got.Action != tt.wantAction {
				t.Fatalf("evaluateImplementationSchedule().Action = %q, want %q (eval=%+v)", got.Action, tt.wantAction, got)
			}
			if len(got.Direction.Comments)+len(got.Direction.Change) != tt.wantDirection {
				t.Fatalf("direction count = %d, want %d (direction=%+v)", len(got.Direction.Comments)+len(got.Direction.Change), tt.wantDirection, got.Direction)
			}
			if exec.calls != tt.wantRefreshCalls {
				t.Fatalf("RefreshRecovery calls = %d, want %d", exec.calls, tt.wantRefreshCalls)
			}
		})
	}
}

func TestPhaseRecoveryTypedStopTakesPrecedenceImmediately(t *testing.T) {
	t.Parallel()
	const head = "1111111111111111111111111111111111111111"
	publishedAt := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	paths := []struct {
		name              string
		checkpoint        *tracker.NativeCheckpoint
		phaseReceipts     bool
		phaseContinuation *tracker.NativePhaseContinuation
	}{
		{
			name: "ambiguous publication checkpoint",
			checkpoint: &tracker.NativeCheckpoint{
				HeadSHA:        head,
				ExternalEffect: "git_push",
				EffectID:       "eff-1",
				EffectState:    "ambiguous",
			},
		},
		{
			name:              "phase receipts implement with nil checkpoint",
			checkpoint:        nil,
			phaseReceipts:     true,
			phaseContinuation: &tracker.NativePhaseContinuation{NextPhase: RunModeImplement},
		},
	}

	stops := []struct {
		name   string
		mutate func(*tracker.NativeRecovery)
	}{
		{
			name: "decision request stops immediately",
			mutate: func(r *tracker.NativeRecovery) {
				r.Issue.DecisionRequest = &tracker.DecisionRequest{Summary: "Stop", Question: "Hold?"}
			},
		},
		{
			name: "terminal issue stops immediately",
			mutate: func(r *tracker.NativeRecovery) {
				r.Issue.Terminal = true
			},
		},
	}

	for _, path := range paths {
		for _, tc := range stops {
			t.Run(path.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				recovery := tracker.NativeRecovery{
					Change: &tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head},
					ChangeDetail: &tracker.ChangeDetail{
						Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
						Versions: []tracker.ChangeVersion{
							{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head, AttemptID: "att-1"}, CreatedAt: publishedAt},
						},
					},
					Attempts: []tracker.NativeAttempt{
						{
							NativeRunData: tracker.NativeRunData{AttemptID: "att-1"},
							Status:        "interrupted",
							UpdatedAt:     publishedAt,
							Checkpoint:    path.checkpoint,
						},
					},
				}
				tc.mutate(&recovery)
				run := &runnerRun{
					r:        &Runner{logger: slog.New(slog.DiscardHandler)},
					workflow: config.Workflow{Config: config.Default()},
					mode:     RunModeImplement,
					req: RunRequest{
						Mode:              RunModeImplement,
						Execution:         &testExecution{recovery: recovery},
						Issue:             connector.Issue{ID: "wi_1"},
						phaseReceipts:     path.phaseReceipts,
						phaseContinuation: path.phaseContinuation,
					},
				}
				result, handled, err := run.prepareRecoveryAndPolicy(t.Context())
				if !handled || !errors.Is(err, ErrOperatorStopped) || result.FinalState != FinalStateOperatorStopped {
					t.Fatalf("prepareRecoveryAndPolicy() = (result=%+v, handled=%v, err=%v), want (operator_stopped, true, ErrOperatorStopped)", result, handled, err)
				}
				if run.publicationRecovery || run.reviewRecovery != nil || run.turnRecovery != nil {
					t.Fatalf("expected all recovery paths cleared on typed stop: pub=%v review=%v turn=%v", run.publicationRecovery, run.reviewRecovery, run.turnRecovery)
				}
			})
		}
	}
}

func TestPhaseRecoveryDirectionReachesPromptAndContinuation(t *testing.T) {
	t.Parallel()
	const head = "1111111111111111111111111111111111111111"
	publishedAt := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	commentAt := publishedAt.Add(2 * time.Minute)
	cfg := config.Default()
	contract, err := cfg.PolicyIssueContract()
	if err != nil {
		t.Fatal(err)
	}
	desc := "## Acceptance Criteria\n- Criterion A\n"
	rev, err := progresscheck.CriteriaRevision(contract.AcceptanceCriteria(desc))
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name              string
		omittedDiscussion bool
		issueBody         string
		changeBody        string
		wantSnippets      []string
	}{
		{
			name:         "thanks phrase reaches session prompt with preserved evidence",
			issueBody:    "Thanks for taking care of this!",
			wantSnippets: []string{"Thanks for taking care of this!", "existing verified work is preserved"},
		},
		{
			name:         "thumbs-down emoji reaches session prompt with preserved evidence",
			issueBody:    "👎",
			wantSnippets: []string{"👎", "existing verified work is preserved"},
		},
		{
			name:              "hydrated omitted discussion and change comments reach continuation prompt",
			omittedDiscussion: true,
			issueBody:         "please also handle empty input",
			changeBody:        "Also guard nil slices in parser",
			wantSnippets:      []string{"please also handle empty input", "Also guard nil slices in parser", "existing verified work is preserved"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			initial := tracker.NativeRecovery{
				Issue:  tracker.NativeIssue{Body: desc},
				Change: &tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head},
				ChangeDetail: &tracker.ChangeDetail{
					Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
					Versions: []tracker.ChangeVersion{
						{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head, AttemptID: "att-1"}, CreatedAt: publishedAt},
					},
				},
			}
			refreshed := tracker.NativeRecovery{
				Issue:  tracker.NativeIssue{Body: desc},
				Change: &tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head},
				ChangeDetail: &tracker.ChangeDetail{
					Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
					Versions: []tracker.ChangeVersion{
						{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: head, AttemptID: "att-1"}, CreatedAt: publishedAt},
					},
				},
			}
			if tc.issueBody != "" {
				refreshed.Discussion = []tracker.NativeComment{
					{ID: "cmt-1", Actor: tracker.Actor{Kind: "human", PrincipalID: "user-1"}, Body: tc.issueBody, CreatedAt: commentAt},
				}
			}
			if tc.changeBody != "" {
				refreshed.ChangeDetail.Discussion = []tracker.ChangeDiscussion{
					{ID: "chg-cmt-1", VersionID: "ver-1", Actor: tracker.Actor{Kind: "human", PrincipalID: "user-1"}, Body: tc.changeBody, CreatedAt: commentAt},
				}
			}
			if tc.omittedDiscussion {
				initial.Read = &tracker.NativeRecoveryRead{Omitted: []string{"discussion", "change_detail.discussion"}}
			} else {
				initial.Discussion = refreshed.Discussion
				initial.ChangeDetail.Discussion = refreshed.ChangeDetail.Discussion
			}

			ws := &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Branch: "detent/example"}}
			agent := &roundVerdictTestAgent{response: "verified"}
			r, err := NewRunner(Dependencies{
				Workflow:     config.Workflow{Config: cfg, Prompt: "Complete the issue"},
				Workspace:    ws,
				AgentBackend: agent,
				Logger:       slog.New(slog.DiscardHandler),
			})
			if err != nil {
				t.Fatal(err)
			}
			exec := &refreshableFeedbackExecution{
				testExecution: &testExecution{recovery: initial},
				refreshed:     refreshed,
				previous: &progresscheck.RoundVerdict{
					RoundInput: progresscheck.RoundInput{CriteriaRevision: rev, HeadSHA: head},
					AttemptID:  "att-1",
				},
			}
			_, err = r.runExecution(t.Context(), RunRequest{
				Mode:      RunModeImplement,
				Execution: exec,
				Issue:     connector.Issue{ID: "wi_1", Identifier: "prj_example#1", State: "In Progress", Description: desc},
				NativeReviewContinuation: &NativeReviewContinuation{
					Source:       tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: head},
					FinalMessage: "ready for review",
				},
			})
			if err != nil {
				t.Fatalf("runExecution() error = %v", err)
			}
			if agent.prompt == "" {
				t.Fatal("expected AI session to run and receive human direction")
			}
			for _, want := range tc.wantSnippets {
				if !strings.Contains(agent.prompt, want) {
					t.Fatalf("turn prompt missing %q:\n%s", want, agent.prompt)
				}
			}

			directRun := &runnerRun{
				r:        &Runner{logger: slog.New(slog.DiscardHandler)},
				workflow: config.Workflow{Config: cfg, Prompt: "Complete the issue"},
				mode:     RunModeImplement,
				req: RunRequest{
					Mode:      RunModeImplement,
					Execution: &refreshableFeedbackExecution{testExecution: &testExecution{recovery: initial}, refreshed: refreshed},
					Issue:     connector.Issue{ID: "wi_1", Description: desc},
				},
			}
			directRun.appendPriorRoundVerdictReason(t.Context())
			if tc.issueBody != "" && !strings.Contains(directRun.promptOptions.PriorAttempt.Reason, tc.issueBody) {
				t.Fatalf("appendPriorRoundVerdictReason() missing issue comment %q:\n%s", tc.issueBody, directRun.promptOptions.PriorAttempt.Reason)
			}
			if tc.changeBody != "" && !strings.Contains(directRun.promptOptions.PriorAttempt.Reason, tc.changeBody) {
				t.Fatalf("appendPriorRoundVerdictReason() missing change comment %q:\n%s", tc.changeBody, directRun.promptOptions.PriorAttempt.Reason)
			}
		})
	}
}

type noEditValidationRetentionExecution struct {
	*refreshableFeedbackExecution
	steps              []tracker.NativeStepReceipt
	recordedValidation *gate.CommandResult
}

func (e *noEditValidationRetentionExecution) Step(_ context.Context, binding tracker.NativeStepReceipt) (tracker.NativeStepReceipt, error) {
	for i := len(e.steps) - 1; i >= 0; i-- {
		if e.steps[i].Matches(binding) {
			return e.steps[i], nil
		}
	}
	return tracker.NativeStepReceipt{}, nil
}

func (e *noEditValidationRetentionExecution) RecordStep(_ context.Context, receipt tracker.NativeStepReceipt) error {
	e.steps = append(e.steps, receipt)
	return nil
}

func (e *noEditValidationRetentionExecution) PrepareFinish(context.Context, string, string, *tracker.NativeTerminalFailure) error {
	return nil
}

func (e *noEditValidationRetentionExecution) RecordSourceValidation(_ context.Context, result gate.CommandResult) error {
	copied := result
	e.recordedValidation = &copied
	return nil
}

func (e *noEditValidationRetentionExecution) Finish(context.Context, string) error {
	return nil
}

func TestPhaseRecoveryNoEditCommentRetainsValidationReceipt(t *testing.T) {
	t.Parallel()
	const (
		headA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		headB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		treeA = "1111111111111111111111111111111111111111"
		treeB = "2222222222222222222222222222222222222222"
	)
	publishedAt := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	commentAt := publishedAt.Add(2 * time.Minute)
	cfg := config.Default()
	cfg.Gate = gate.Config{Kind: gate.KindCommand, Run: "make pr-gate"}
	contract, err := cfg.PolicyIssueContract()
	if err != nil {
		t.Fatal(err)
	}
	descA := "## Acceptance Criteria\n- Criterion A\n"
	descB := "## Acceptance Criteria\n- Criterion A\n- Criterion B\n"
	revA, err := progresscheck.CriteriaRevision(contract.AcceptanceCriteria(descA))
	if err != nil {
		t.Fatal(err)
	}

	baseRecovery := func() tracker.NativeRecovery {
		return tracker.NativeRecovery{
			Lease:  tracker.NativeLease{PolicyID: "pol-1"},
			Issue:  tracker.NativeIssue{Title: "Example issue", Body: descA},
			Change: &tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: headA},
			ChangeDetail: &tracker.ChangeDetail{
				Change: tracker.ChangeRequest{ID: "chg-1", CurrentVersion: "ver-1"},
				Versions: []tracker.ChangeVersion{
					{ID: "ver-1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: headA, AttemptID: "att-1", PolicyID: "pol-1"}, CreatedAt: publishedAt},
				},
			},
		}
	}

	priorValidationReceipt := tracker.NativeStepReceipt{
		Step:        "validation",
		PolicyID:    "pol-1",
		ReviewState: tracker.NativeStepReviewStateFor("validation", baseRecovery()),
		Source: tracker.NativeCheckpoint{
			HeadSHA:         headA,
			TreeSHA:         treeA,
			WorkspaceDigest: "fp-a",
		},
		Validation: &gate.CommandResult{
			Command:  "make pr-gate",
			ExitCode: 0,
			HeadSHA:  headA,
			TreeSHA:  treeA,
			Output:   "cached ok",
		},
	}

	tests := []struct {
		name             string
		mutateRefreshed  func(*tracker.NativeRecovery)
		currentHead      string
		currentTree      string
		currentDigest    string
		wantPromptSubstr string
		wantGateCalls    int
	}{
		{
			name: "no-edit AI interpretation of unstructured comment retains matching validation receipt",
			mutateRefreshed: func(r *tracker.NativeRecovery) {
				r.Discussion = []tracker.NativeComment{
					{ID: "cmt-1", Actor: tracker.Actor{Kind: "human", PrincipalID: "user-1"}, Body: "Thanks for taking care of this!", CreatedAt: commentAt, UpdatedAt: commentAt},
				}
			},
			currentHead:      headA,
			currentTree:      treeA,
			currentDigest:    "fp-a",
			wantPromptSubstr: "Thanks for taking care of this!",
			wantGateCalls:    0,
		},
		{
			name: "edited acceptance criteria invalidates validation receipt and reruns gate",
			mutateRefreshed: func(r *tracker.NativeRecovery) {
				r.Issue.Body = descB
			},
			currentHead:   headA,
			currentTree:   treeA,
			currentDigest: "fp-a",
			wantGateCalls: 1,
		},
		{
			name: "typed changes_requested review invalidates validation receipt and reruns gate",
			mutateRefreshed: func(r *tracker.NativeRecovery) {
				r.ChangeDetail.Reviews = []tracker.ChangeReview{
					{ID: "rev-1", VersionID: "ver-1", Decision: "changes_requested", CreatedAt: commentAt},
				}
			},
			currentHead:   headA,
			currentTree:   treeA,
			currentDigest: "fp-a",
			wantGateCalls: 1,
		},
		{
			name: "policy change invalidates validation receipt and reruns gate",
			mutateRefreshed: func(r *tracker.NativeRecovery) {
				r.Lease.PolicyID = "pol-2"
				r.Discussion = []tracker.NativeComment{
					{ID: "cmt-1", Actor: tracker.Actor{Kind: "human", PrincipalID: "user-1"}, Body: "Thanks for taking care of this!", CreatedAt: commentAt, UpdatedAt: commentAt},
				}
			},
			currentHead:   headA,
			currentTree:   treeA,
			currentDigest: "fp-a",
			wantGateCalls: 1,
		},
		{
			name: "source edit after comment invalidates validation receipt and reruns gate",
			mutateRefreshed: func(r *tracker.NativeRecovery) {
				r.Discussion = []tracker.NativeComment{
					{ID: "cmt-1", Actor: tracker.Actor{Kind: "human", PrincipalID: "user-1"}, Body: "Please adjust edge case", CreatedAt: commentAt, UpdatedAt: commentAt},
				}
			},
			currentHead:   headB,
			currentTree:   treeB,
			currentDigest: "fp-b",
			wantGateCalls: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			initial := baseRecovery()
			refreshed := baseRecovery()
			if tc.mutateRefreshed != nil {
				tc.mutateRefreshed(&refreshed)
			}
			ws := &postImplActivityWorkspace{
				completedExecutionWorkspace: completedExecutionWorkspace{
					retainedExecutionWorkspace: retainedExecutionWorkspace{
						fakeWorkspaceBackend: &fakeWorkspaceBackend{
							info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "detent/example"},
							recoveryStates: []workspace.RecoveryState{
								{
									HeadSHA:              tc.currentHead,
									WorkspaceFingerprint: tc.currentDigest,
									DiffStat:             workspace.DiffStat{TreeSHA: tc.currentTree},
								},
							},
						},
					},
				},
			}
			agent := &roundVerdictTestAgent{response: "verified"}
			r, err := NewRunner(Dependencies{
				ProcessSource: emptyProcessSource,
				Workflow:      config.Workflow{Config: cfg, Prompt: "Complete the issue"},
				Workspace:     ws,
				AgentBackend:  agent,
				Logger:        slog.New(slog.DiscardHandler),
			})
			if err != nil {
				t.Fatal(err)
			}
			exec := &noEditValidationRetentionExecution{
				refreshableFeedbackExecution: &refreshableFeedbackExecution{
					testExecution: &testExecution{recovery: initial},
					refreshed:     refreshed,
					previous: &progresscheck.RoundVerdict{
						RoundInput: progresscheck.RoundInput{CriteriaRevision: revA, HeadSHA: headA},
						AttemptID:  "att-1",
					},
				},
				steps: []tracker.NativeStepReceipt{priorValidationReceipt},
			}
			_, err = r.runExecution(t.Context(), RunRequest{
				Mode:      RunModeImplement,
				Execution: exec,
				Issue:     connector.Issue{ID: "wi_1", Identifier: "prj_example#1", State: "In Progress", Description: descA},
				NativeReviewContinuation: &NativeReviewContinuation{
					Source:       tracker.NativeChangeReference{ChangeID: "chg-1", VersionID: "ver-1", HeadSHA: headA},
					FinalMessage: "ready for review",
				},
			})
			if err != nil {
				t.Fatalf("runExecution() error = %v", err)
			}
			if agent.prompt == "" {
				t.Fatal("expected AI session to run")
			}
			if tc.wantPromptSubstr != "" && !strings.Contains(agent.prompt, tc.wantPromptSubstr) {
				t.Fatalf("turn prompt missing %q:\n%s", tc.wantPromptSubstr, agent.prompt)
			}
			if ws.validationCalls != tc.wantGateCalls {
				t.Fatalf("gate.run calls = %d, want %d", ws.validationCalls, tc.wantGateCalls)
			}
			if exec.recordedValidation == nil || exec.recordedValidation.ExitCode != 0 {
				t.Fatalf("recordedValidation = %+v, want passing validation receipt", exec.recordedValidation)
			}
		})
	}
}
