package progresscheck

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/digitaldrywood/detent/internal/gate"
)

func refusalRequest() Request {
	return Request{
		ProjectID: "example-project", IssueID: "example-issue", PolicyID: "policy", EvidenceRevision: "revision-1",
		SourceSHA: "head", BaseSHA: "base", Instance: "instance-1", AvailableSteps: []string{"implement", "security_audit", "rebase"},
		Attempts: []Attempt{
			{ID: "attempt-1", Step: "publication", Outcome: "failed", Error: "422: landing requires security audit evidence for its exact base and head", FailureClass: "publication", Attribution: "instance", Instance: "instance-1", SourceSHA: "head", BaseSHA: "base"},
			{ID: "attempt-2", Step: "publication", Outcome: "failed", Error: "422: landing requires security audit evidence for its exact base and head", FailureClass: "publication", Attribution: "instance", Instance: "instance-1", SourceSHA: "head", BaseSHA: "base"},
		},
	}
}

func TestEmptyLandingCompletionRequiresAcceptanceEvidence(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		mutate func(*Request, *Decision)
		valid  bool
	}{
		{name: "passing regression on the base", valid: true},
		{name: "recorded incorporated reviewed delta", valid: true, mutate: func(r *Request, d *Decision) { d.Evidence = []string{"base-proof"} }},
		{name: "nonempty delta", mutate: func(r *Request, d *Decision) { r.EmptyDelta = false }},
		{name: "missing landing refusal", mutate: func(r *Request, d *Decision) { r.Attempts[1].LandingRefusal = "" }},
		{name: "real undelivered work", mutate: func(r *Request, d *Decision) { r.Attempts[1].LandingRefusal = "conflict" }},
		{name: "review or audit gate pending", mutate: func(r *Request, d *Decision) { r.AvailableSteps = []string{"implement", "merge"} }},
		{name: "empty delta alone", mutate: func(r *Request, d *Decision) { d.Evidence = []string{"empty-version"} }},
		{name: "refusal alone", mutate: func(r *Request, d *Decision) { d.Evidence = []string{"attempt-2:landing"} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := refusalRequest()
			request.EmptyDelta = true
			request.AvailableSteps = append(request.AvailableSteps, CompleteStep)
			request.Attempts[1].Outcome = "success"
			request.Attempts[1].LandingRefusal = "nothing_to_land"
			request.Receipts = []Receipt{{ID: "attempt-2:landing", Step: "landing", Outcome: "nothing_to_land"}, {ID: "empty-version", Step: "source"}, {ID: "base-test", Step: "check", Outcome: "success", HeadSHA: "base", Detail: "Acceptance regression passes"}}
			request.Comments = []Comment{{ID: "base-proof", Body: "Previously reviewed delta is incorporated in base"}}
			decision := Decision{Outcome: Reroute, Step: CompleteStep, Diagnosis: "base-test and base-proof show the required behavior is already on the base", Instruction: "Complete the issue using the verified base acceptance evidence", Reason: "Acceptance regression passes on the base", Evidence: []string{"base-test"}}
			if test.mutate != nil {
				test.mutate(&request, &decision)
			}
			if err := validateDecision(request, decision); (err == nil) != test.valid {
				t.Fatalf("completion validation error=%v want valid=%v", err, test.valid)
			}
		})
	}
}

func TestRetainedLegacyDecisionsRemainValid(t *testing.T) {
	for _, outcome := range []Outcome{Progressing, Reroute, SystemDefect} {
		t.Run(string(outcome), func(t *testing.T) {
			request := refusalRequest()
			decision := Decision{Outcome: outcome, Reason: "Retained judgment", Evidence: []string{"attempt-2"}}
			if outcome == Reroute {
				decision.Step = "implement"
			}
			if outcome == SystemDefect {
				decision.DefectKey, decision.DefectTitle, decision.DefectBody = "key", "title", "body"
			}
			id, err := request.ID()
			if err != nil {
				t.Fatal(err)
			}
			record := Record{RequestID: id, ProjectID: request.ProjectID, IssueID: request.IssueID, EvidenceRevision: request.EvidenceRevision, Decision: decision, CommentID: "comment", DefectIssueID: "defect"}
			if err := validateDecision(request, decision); err == nil {
				t.Fatal("new AI decision accepted legacy shape")
			}
			if err := record.Validate(request); err != nil {
				t.Fatalf("retained legacy record invalid: %v", err)
			}
			if err := record.ValidatePublication(request); err == nil {
				t.Fatal("new publication accepted legacy shape")
			}
		})
	}
}

func TestRecordValidatePublicationRequiresDecisionEvidence(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		outcome Outcome
		mutate  func(*Decision)
	}{
		{"cited reroute with instruction", Reroute, nil},
		{"uncited diagnosis", Reroute, func(d *Decision) { d.Diagnosis = "The validation receipt is missing" }},
		{"missing reroute instruction", Reroute, func(d *Decision) { d.Instruction = "" }},
		{"progressing with convergence evidence", Progressing, nil},
		{"missing convergence evidence", Progressing, func(d *Decision) { d.Convergence = "" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := refusalRequest()
			id, err := request.ID()
			if err != nil {
				t.Fatal(err)
			}
			decision := Decision{
				Outcome:   test.outcome,
				Reason:    "Resolve the missing validation receipt",
				Diagnosis: "attempt-2 failed because the validation receipt was missing",
				Evidence:  []string{"attempt-2"},
			}
			if test.outcome == Reroute {
				decision.Step = "implement"
				decision.Instruction = "Run the missing validation and retain its receipt"
			} else {
				decision.Convergence = "The repaired source passed validation and now has its receipt"
			}
			if test.mutate != nil {
				test.mutate(&decision)
			}
			record := Record{RequestID: id, ProjectID: request.ProjectID, IssueID: request.IssueID, EvidenceRevision: request.EvidenceRevision, Decision: decision, CommentID: "comment"}
			if err := record.ValidatePublication(request); (err != nil) != (test.mutate != nil) {
				t.Fatalf("ValidatePublication error = %v, want rejection = %t", err, test.mutate != nil)
			}
		})
	}
}

func TestRequestIDRejectsInvalidEvidence(t *testing.T) {
	t.Parallel()
	if id, err := refusalRequest().ID(); err != nil || id == "" {
		t.Fatalf("valid request ID = %q, error = %v", id, err)
	}
	for _, test := range []struct {
		name   string
		mutate func(*Request)
	}{
		{"attempt count", func(r *Request) {
			attempts := make([]Attempt, MaxAttempts+1)
			for i := range attempts {
				attempts[i] = Attempt{ID: strconv.Itoa(i), Outcome: "failed"}
			}
			r.Attempts = attempts
		}},
		{"receipt count", func(r *Request) {
			r.Receipts = make([]Receipt, MaxReceipts+1)
			for i := range r.Receipts {
				r.Receipts[i].ID = strconv.Itoa(i)
			}
		}},
		{"comment count", func(r *Request) {
			r.Comments = make([]Comment, MaxComments+1)
			for i := range r.Comments {
				r.Comments[i].ID = strconv.Itoa(i)
			}
		}},
		{"byte count", func(r *Request) { r.Attempts[0].Error = strings.Repeat("x", MaxInputBytes) }},
		{"receipt ID collides with attempt ID", func(r *Request) { r.Receipts = []Receipt{{ID: "attempt-2"}} }},
		{"comment ID collides with attempt ID", func(r *Request) { r.Comments = []Comment{{ID: "attempt-2"}} }},
		{"nonterminal attempt", func(r *Request) { r.Attempts[1].Outcome = "running" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := refusalRequest()
			test.mutate(&request)
			if id, err := request.ID(); err == nil || id != "" {
				t.Fatalf("invalid request ID = %q, error = %v", id, err)
			}
		})
	}
}

func TestRunRoundExecutesSingleAttemptWithoutRetryLoop(t *testing.T) {
	t.Parallel()
	var assessed, published int
	pubErr := errors.New("reply unavailable")
	_, err := RunRound(t.Context(),
		func(context.Context) error { return nil },
		func(_ context.Context, _ RoundInput) error {
			published++
			return pubErr
		},
		func(ctx context.Context) (RoundAssessment, RoundInput, error) {
			assessed++
			return AssessRound(ctx, RoundEvidence{Phase: "implement"}, RoundAssessment{Action: RoundContinue, NextPhase: "merge"}, false, false,
				func(context.Context, string) (string, error) {
					t.Fatal("deterministic continue should not invoke LLM generator")
					return "", nil
				})
		})
	if !errors.Is(err, pubErr) || assessed != 1 || published != 1 {
		t.Fatalf("assessed=%d published=%d err=%v", assessed, published, err)
	}
}

func TestRoundCriterionEvidenceFitsPublicationBound(t *testing.T) {
	_, input, err := AssessRound(t.Context(), RoundEvidence{Phase: "implement", Criteria: []gate.CriterionEvidence{
		{Criterion: "Small criterion"},
		{Criterion: strings.Repeat("large", MaxOutputBytes)},
	}}, RoundAssessment{Action: RoundContinue, NextPhase: "implement"}, false, false,
		func(context.Context, string) (string, error) {
			return `{"action":"continue","next_phase":"implement","reason":"continue"}`, nil
		})
	data, marshalErr := json.Marshal(input)
	if err != nil || marshalErr != nil || len(data) > MaxOutputBytes || len(input.Criteria) != 1 || input.Criteria[0].Criterion != "Small criterion" {
		t.Fatalf("serialized bytes=%d criteria=%d errors=%v / %v", len(data), len(input.Criteria), err, marshalErr)
	}
}

func TestRoundBackoffTracksVerifiedSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var deadlines RoundDeadlines
		var attempts []int
		delay := func(attempt int) time.Duration {
			attempts = append(attempts, attempt)
			return time.Second
		}
		for _, source := range []string{"tree-1", "tree-1", "", "tree-2", "tree-2"} {
			if err := deadlines.WaitForSource(t.Context(), source, delay); err != nil {
				t.Fatal(err)
			}
		}
		if !slices.Equal(attempts, []int{1, 2, 3, 1, 2}) {
			t.Fatalf("retry attempts = %v", attempts)
		}
	})
}

func TestAssessRoundShortCircuitsVerifiedDone(t *testing.T) {
	called := false
	assessment, input, err := AssessRound(t.Context(), RoundEvidence{
		Phase:      "merge",
		Head:       "abc123",
		Tree:       "tree123",
		Completion: "verified landing on the current source",
	}, RoundAssessment{Action: RoundDone}, false, false, func(context.Context, string) (string, error) {
		called = true
		return "", nil
	})
	if err != nil {
		t.Fatalf("AssessRound() error = %v", err)
	}
	if called {
		t.Fatal("AssessRound() invoked LLM generator for deterministic verified done")
	}
	if assessment.Action != RoundDone || input.Action != RoundDone || input.NextPhase != "" || input.HeadSHA != "abc123" || input.TreeSHA != "tree123" {
		t.Fatalf("assessment=%+v input=%+v", assessment, input)
	}
}

func TestAssessRoundBlockedAndAttemptHistory(t *testing.T) {
	cases := []struct {
		name           string
		evidence       RoundEvidence
		fallback       RoundAssessment
		canAskHuman    bool
		llmResponse    string
		wantAction     string
		wantNextPhase  string
		wantPhasesLine string
	}{
		{
			name: "acceptance failure rejects blocked and continues in implement",
			evidence: RoundEvidence{
				Phase:          "acceptance",
				Head:           "abc123",
				Tree:           "tree123",
				AttemptHistory: "- attempt=att-1 status=failed error=\"excluded source path\"\n",
				ProviderError:  errors.New("checkpoint could not be safely published: excluded source path"),
			},
			fallback:       RoundAssessment{Action: RoundContinue, NextPhase: "implement"},
			canAskHuman:    false,
			llmResponse:    `{"action":"blocked","next_phase":"","reason":"Same excluded source path failure repeated on unchanged tree."}`,
			wantAction:     RoundContinue,
			wantNextPhase:  "implement",
			wantPhasesLine: "Attempt history (newest first).",
		},
		{
			name: "validator failure rejects blocked and continues in implement",
			evidence: RoundEvidence{
				Phase:    "validator",
				Head:     "def456",
				Tree:     "tree456",
				Findings: "Missing edge-case test.",
				Previous: &RoundVerdict{RoundInput: RoundInput{HeadSHA: "abc123", TreeSHA: "tree123"}},
			},
			fallback:       RoundAssessment{Action: RoundContinue, NextPhase: "implement"},
			canAskHuman:    false,
			llmResponse:    `{"action":"blocked","next_phase":"","reason":"Validator failed twice."}`,
			wantAction:     RoundContinue,
			wantNextPhase:  "implement",
			wantPhasesLine: "Current head_sha: def456\nCurrent tree_sha: tree456 (changed vs prior verdict (tree123))\n",
		},
		{
			name: "unchanged tree status is explicit in judge prompt",
			evidence: RoundEvidence{
				Phase:    "validator",
				Head:     "abc123",
				Tree:     "tree123",
				Findings: "Still missing edge-case test.",
				Previous: &RoundVerdict{RoundInput: RoundInput{HeadSHA: "abc123", TreeSHA: "tree123"}},
			},
			fallback:       RoundAssessment{Action: RoundContinue, NextPhase: "implement"},
			canAskHuman:    false,
			llmResponse:    `{"action":"continue","next_phase":"implement","reason":"Add the missing edge-case test."}`,
			wantAction:     RoundContinue,
			wantNextPhase:  "implement",
			wantPhasesLine: "Current head_sha: abc123\nCurrent tree_sha: tree123 (unchanged vs prior verdict (tree123))\n",
		},
		{
			name: "project_gate failure rejects blocked and continues in implement",
			evidence: RoundEvidence{
				Phase:          "project_gate",
				Head:           "abc123",
				Tree:           "tree123",
				AttemptHistory: "- attempt=att-1 status=failed error=\"gofmt failed\"\n",
				ProviderError:  errors.New("internal/foo/bar.go:42: File is not properly formatted (gofmt)"),
			},
			fallback:       RoundAssessment{Action: RoundContinue, NextPhase: "implement"},
			canAskHuman:    false,
			llmResponse:    `{"action":"blocked","next_phase":"","reason":"Same gofmt failure repeated on unchanged tree."}`,
			wantAction:     RoundContinue,
			wantNextPhase:  "implement",
			wantPhasesLine: "An unchanged source tree on an actionable project_gate, lint, format, or test failure means the prior turn did not apply the fix yet",
		},
		{
			name: "host infrastructure failure instructs judge to continue instead of blocking",
			evidence: RoundEvidence{
				Phase:          "implement",
				Head:           "abc123",
				Tree:           "tree123",
				AttemptHistory: "- attempt=att-1 status=failed error=\"workspace preparation failed\"\n",
				ProviderError:  errors.New("Xcode requires developer tools access"),
			},
			fallback:       RoundAssessment{Action: RoundContinue, NextPhase: "implement"},
			canAskHuman:    false,
			llmResponse:    `{"action":"continue","next_phase":"implement","reason":"Host toolchain failure belongs to the runner instance, not the issue."}`,
			wantAction:     RoundContinue,
			wantNextPhase:  "implement",
			wantPhasesLine: "Never choose blocked for runner or host infrastructure failures",
		},
		{
			name: "machine failure with empty next phase defaults to implement",
			evidence: RoundEvidence{
				Phase:         "project_gate",
				Head:          "abc123",
				Tree:          "tree123",
				ProviderError: errors.New("exit status 2"),
			},
			fallback:       RoundAssessment{Action: RoundContinue, NextPhase: ""},
			canAskHuman:    false,
			llmResponse:    `{"action":"continue","next_phase":"implement","reason":"Retry gate fix in implement."}`,
			wantAction:     RoundContinue,
			wantNextPhase:  "implement",
			wantPhasesLine: "Available phases: implement\n",
		},
		{
			name: "machine judge cannot fabricate human_action and falls back to continue",
			evidence: RoundEvidence{
				Phase:    "implement",
				Head:     "abc123",
				Tree:     "tree123",
				Findings: "Needs clarification",
			},
			fallback:       RoundAssessment{Action: RoundContinue, NextPhase: "implement"},
			canAskHuman:    true,
			llmResponse:    `{"action":"human_action","next_phase":"","reason":"Needs production credentials.","human_action":"Grant deploy key access for this repo."}`,
			wantAction:     RoundContinue,
			wantNextPhase:  "implement",
			wantPhasesLine: "Never choose blocked or human_action",
		},
		{
			name: "explicit human question without machine failure stays human_action without llm",
			evidence: RoundEvidence{
				Phase: "implement",
				Head:  "abc123",
				Tree:  "tree123",
			},
			fallback:      RoundAssessment{Action: RoundHumanAction, HumanAction: "Which endpoint should we use?"},
			canAskHuman:   true,
			wantAction:    RoundHumanAction,
			wantNextPhase: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var capturedPrompt string
			called := false
			assessment, input, err := AssessRound(t.Context(), tc.evidence, tc.fallback, false, tc.canAskHuman, func(_ context.Context, prompt string) (string, error) {
				called = true
				capturedPrompt = prompt
				return tc.llmResponse, nil
			})
			if err != nil {
				t.Fatalf("AssessRound() error = %v", err)
			}
			if tc.wantPhasesLine == "" {
				if called {
					t.Fatalf("AssessRound() unexpectedly invoked LLM generator")
				}
			} else if !strings.Contains(capturedPrompt, tc.wantPhasesLine) {
				t.Fatalf("prompt missing %q:\n%s", tc.wantPhasesLine, capturedPrompt)
			}
			if assessment.Action != tc.wantAction || assessment.NextPhase != tc.wantNextPhase || input.Action != tc.wantAction || input.NextPhase != tc.wantNextPhase {
				t.Fatalf("got assessment=%+v input=%+v, want action=%q next_phase=%q", assessment, input, tc.wantAction, tc.wantNextPhase)
			}
		})
	}
}

func TestRunRoundReturnsAssessmentErrorImmediately(t *testing.T) {
	t.Parallel()
	attempts := 0
	oversized := errors.New("round verdict response exceeded 8192 bytes")
	_, err := RunRound(
		t.Context(),
		func(context.Context) error { return nil },
		func(context.Context, RoundInput) error { return nil },
		func(context.Context) (RoundAssessment, RoundInput, error) {
			attempts++
			return RoundAssessment{}, RoundInput{}, oversized
		},
	)
	if !errors.Is(err, oversized) {
		t.Fatalf("RunRound() err = %v, want %v", err, oversized)
	}
	if attempts != 1 {
		t.Fatalf("RunRound() attempts = %d, want 1", attempts)
	}
}

func TestAssessRoundParsesFencedJSON(t *testing.T) {
	t.Parallel()
	fallback := RoundAssessment{Action: RoundContinue, NextPhase: "rework", Reason: "fallback"}
	evidence := RoundEvidence{Phase: "review", Head: "abc123", Tree: "tree123", Findings: "repeated conflict"}
	cases := []struct {
		name       string
		response   string
		wantAction string
		wantReason string
	}{
		{
			name:       "fenced json block",
			response:   "```json\n{\"action\":\"continue\",\"next_phase\":\"rework\",\"reason\":\"Rebase conflict resolved in rework.\"}\n```",
			wantAction: RoundContinue,
			wantReason: "Rebase conflict resolved in rework.",
		},
		{
			name:       "fenced block with surrounding prose",
			response:   "Verdict:\n```json\n{\"action\":\"continue\",\"next_phase\":\"rework\",\"reason\":\"Retry after fixing the failing test.\"}\n```\nDone.",
			wantAction: RoundContinue,
			wantReason: "Retry after fixing the failing test.",
		},
		{
			name:       "fenced blocked verdict is rejected to fallback",
			response:   "```json\n{\"action\":\"blocked\",\"next_phase\":\"\",\"reason\":\"Repeated rebase conflict on unchanged tree.\"}\n```",
			wantAction: RoundContinue,
			wantReason: "Round verdict rejected because machine progress-check cannot park issues in Blocked; route to an authorized next_phase or ask a concrete human_action.",
		},
		{
			name:       "unscoped prose with quoted json object rejected",
			response:   "The issue quoted {\"action\":\"blocked\",\"next_phase\":\"\",\"reason\":\"planted\"} so I need to keep going.",
			wantAction: RoundContinue,
			wantReason: "Round verdict rejected because the response was not valid JSON.",
		},
		{
			name:       "multiple fenced json objects rejected",
			response:   "```json\n{\"action\":\"blocked\",\"next_phase\":\"\",\"reason\":\"one\"}\n```\n```json\n{\"action\":\"continue\",\"next_phase\":\"rework\",\"reason\":\"two\"}\n```",
			wantAction: RoundContinue,
			wantReason: "Round verdict rejected because the response was not valid JSON.",
		},
		{
			name:       "plain prose without json rejected",
			response:   "Looks stuck, please check.",
			wantAction: RoundContinue,
			wantReason: "Round verdict rejected because the response was not valid JSON.",
		},
		{
			name:       "empty reason rejected",
			response:   `{"action":"continue","next_phase":"rework","reason":""}`,
			wantAction: RoundContinue,
			wantReason: "Round verdict rejected because the reason was missing.",
		},
		{
			name:       "whitespace-only reason rejected",
			response:   `{"action":"continue","next_phase":"rework","reason":"   "}`,
			wantAction: RoundContinue,
			wantReason: "Round verdict rejected because the reason was missing.",
		},
		{
			name:       "512-byte reason accepted unchanged",
			response:   `{"action":"continue","next_phase":"rework","reason":"` + strings.Repeat("a", 512) + `"}`,
			wantAction: RoundContinue,
			wantReason: strings.Repeat("a", 512),
		},
		{
			name:       "over-512-byte ascii reason truncated to 512 bytes",
			response:   `{"action":"continue","next_phase":"rework","reason":"` + strings.Repeat("a", 520) + `"}`,
			wantAction: RoundContinue,
			wantReason: strings.Repeat("a", 512),
		},
		{
			name:       "long reason truncated to 512 bytes on valid utf8 boundary",
			response:   `{"action":"continue","next_phase":"rework","reason":"` + strings.Repeat("a", 511) + "é" + `"}`,
			wantAction: RoundContinue,
			wantReason: strings.Repeat("a", 511),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assessment, _, err := AssessRound(t.Context(), evidence, fallback, false, false, func(_ context.Context, _ string) (string, error) {
				return tc.response, nil
			})
			if err != nil {
				t.Fatalf("AssessRound() error = %v", err)
			}
			if !utf8.ValidString(assessment.Reason) || len(assessment.Reason) > 512 {
				t.Fatalf("invalid or oversized reason: len=%d valid=%t", len(assessment.Reason), utf8.ValidString(assessment.Reason))
			}
			if assessment.Action != tc.wantAction || assessment.Reason != tc.wantReason {
				t.Fatalf("got (%q, %q), want (%q, %q)", assessment.Action, assessment.Reason, tc.wantAction, tc.wantReason)
			}
		})
	}
}
