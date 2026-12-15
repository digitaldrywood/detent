package workpad

import (
	"strings"
	"testing"
)

func TestParseStatusBlockDecisionRequest(t *testing.T) {
	t.Parallel()

	validYAML := `schema: 1
status: blocked
blockers: []
human_action: "Which service naming convention should we use?"
decision_request:
  summary: "Migration is ready; only the new service name needs confirmation."
  question: "Which service naming convention should we use?"
  custom_allowed: true
  options:
    - label: "Use example-api"
      consequence: "Resumes implementation in Rework using example-api."
      target_state: rework
      recommended: true
    - label: "Keep legacy-api"
      consequence: "Returns the issue to Todo with legacy-api scope."
      target_state: Todo
`

	for _, tt := range []struct {
		name               string
		content            string
		wantErrContains    string
		wantCompletionErr  string
		wantOptionCount    int
		wantRecommendedIdx int
		wantCustomAllowed  bool
		wantFirstTarget    string
	}{
		{
			name:               "valid request",
			content:            validYAML,
			wantOptionCount:    2,
			wantRecommendedIdx: 0,
			wantCustomAllowed:  true,
			wantFirstTarget:    "Rework",
		},
		{
			name: "missing question",
			content: `schema: 1
status: blocked
blockers: []
human_action: "Need decision"
decision_request:
  summary: "Ready for confirmation."
  options:
    - label: "Option A"
      consequence: "Does A"
      target_state: Rework
      recommended: true
    - label: "Option B"
      consequence: "Does B"
      target_state: Todo
`,
			wantErrContains: "decision_request.question is required",
		},
		{
			name: "zero options",
			content: `schema: 1
status: blocked
blockers: []
human_action: "Need decision"
decision_request:
  summary: "Ready for confirmation."
  question: "Which path?"
  options: []
`,
			wantErrContains: "decision_request.options must contain between 2 and 4 options",
		},
		{
			name: "more than four options",
			content: `schema: 1
status: blocked
blockers: []
human_action: "Need decision"
decision_request:
  summary: "Ready for confirmation."
  question: "Which path?"
  options:
    - label: "One"
      consequence: "1"
      target_state: Rework
      recommended: true
    - label: "Two"
      consequence: "2"
      target_state: Rework
    - label: "Three"
      consequence: "3"
      target_state: Todo
    - label: "Four"
      consequence: "4"
      target_state: Todo
    - label: "Five"
      consequence: "5"
      target_state: Todo
`,
			wantErrContains: "decision_request.options must contain between 2 and 4 options",
		},
		{
			name: "zero recommended options",
			content: `schema: 1
status: blocked
blockers: []
decision_request:
  summary: "Ready."
  question: "Which path?"
  options:
    - label: "One"
      consequence: "1"
      target_state: Rework
    - label: "Two"
      consequence: "2"
      target_state: Todo
`,
			wantErrContains: "exactly one option as recommended",
		},
		{
			name: "invalid target state",
			content: `schema: 1
status: blocked
blockers: []
decision_request:
  summary: "Ready."
  question: "Which path?"
  options:
    - label: "One"
      consequence: "1"
      target_state: Done
      recommended: true
    - label: "Two"
      consequence: "2"
      target_state: Todo
`,
			wantErrContains: "must be Todo or Rework",
		},
		{
			name: "blocked completion without decision_request is refused by completion contract",
			content: `schema: 1
status: blocked
blockers: []
human_action: "Which option?"
`,
			wantCompletionErr: "blocked completion with human_action requires a decision_request",
		},
		{
			name: "decision_request on non-blocked status is rejected",
			content: `schema: 1
status: complete
blockers: []
decision_request:
  summary: "Ready."
  question: "Which path?"
  options:
    - label: "One"
      consequence: "1"
      target_state: Rework
      recommended: true
    - label: "Two"
      consequence: "2"
      target_state: Todo
`,
			wantErrContains: "decision_request is only valid when status is blocked",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			signal, err := ParseStatusBlock(tt.content, "example-org/example-repo")
			if tt.wantErrContains != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErrContains) {
					t.Fatalf("ParseStatusBlock() error = %v, want containing %q", err, tt.wantErrContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseStatusBlock() unexpected error = %v", err)
			}
			compErr := ValidateCompletionDecision(signal)
			if tt.wantCompletionErr != "" {
				if compErr == nil || !strings.Contains(compErr.Error(), tt.wantCompletionErr) {
					t.Fatalf("ValidateCompletionDecision() error = %v, want containing %q", compErr, tt.wantCompletionErr)
				}
				return
			}
			if compErr != nil {
				t.Fatalf("ValidateCompletionDecision() unexpected error = %v", compErr)
			}
			if signal.DecisionRequest == nil {
				t.Fatal("DecisionRequest = nil, want populated")
			}
			if len(signal.DecisionRequest.Options) != tt.wantOptionCount {
				t.Fatalf("len(Options) = %d, want %d", len(signal.DecisionRequest.Options), tt.wantOptionCount)
			}
			if signal.DecisionRequest.CustomAllowed != tt.wantCustomAllowed {
				t.Fatalf("CustomAllowed = %t, want %t", signal.DecisionRequest.CustomAllowed, tt.wantCustomAllowed)
			}
			if signal.DecisionRequest.Options[0].TargetState != tt.wantFirstTarget {
				t.Fatalf("Options[0].TargetState = %q, want %q", signal.DecisionRequest.Options[0].TargetState, tt.wantFirstTarget)
			}
			if !signal.DecisionRequest.Options[tt.wantRecommendedIdx].Recommended {
				t.Fatalf("Options[%d].Recommended = false, want true", tt.wantRecommendedIdx)
			}
			cloned := CloneSignal(signal)
			cloned.DecisionRequest.Options[0].Label = "mutated"
			if signal.DecisionRequest.Options[0].Label == "mutated" {
				t.Fatal("CloneSignal did not deep-copy DecisionRequest.Options")
			}
		})
	}
}
