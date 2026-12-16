package runnerauth

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestConnectivitySummaryValidate(t *testing.T) {
	t.Parallel()

	valid := ConnectivitySummary{
		RecentFailureCount: 3,
		LongestStallMS:     30000,
		LastClassification: ConnectivityClassificationRouteToHub,
		LastFailurePhase:   ConnectivityPhaseWaitFirstByte,
		LastFailureAt:      time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
		LastRequestID:      "req_0123456789abcdef",
		PhaseCounts: ConnectivityPhaseCounts{
			Connect:       1,
			WaitFirstByte: 2,
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid summary failed validation: %v", err)
	}

	invalidCases := []struct {
		name    string
		summary ConnectivitySummary
	}{
		{name: "negative failure count", summary: ConnectivitySummary{RecentFailureCount: -1}},
		{name: "negative longest stall", summary: ConnectivitySummary{LongestStallMS: -1}},
		{name: "negative phase count", summary: ConnectivitySummary{PhaseCounts: ConnectivityPhaseCounts{DNS: -1}}},
		{name: "invalid classification", summary: ConnectivitySummary{LastClassification: "bogus"}},
		{name: "invalid phase", summary: ConnectivitySummary{LastFailurePhase: "bogus"}},
		{name: "oversized request id", summary: ConnectivitySummary{LastRequestID: strings.Repeat("a", 65)}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := tc.summary.Validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestHubConnectivityDegradedProblemCode(t *testing.T) {
	t.Parallel()

	problem := NewProblem("hub_connectivity_degraded")
	if problem.Code != "hub_connectivity_degraded" || problem.Message == "" || problem.FixHint == "" {
		t.Fatalf("unexpected problem: %+v", problem)
	}
	if strings.Contains(problem.FixHint, "local workflow and runner routing settings") {
		t.Fatalf("hub_connectivity_degraded fix hint should not point to workflow/routing settings: %q", problem.FixHint)
	}
	if err := ValidateReportedProblems([]Problem{problem}); err != nil {
		t.Fatalf("ValidateReportedProblems rejected hub_connectivity_degraded: %v", err)
	}

	problems := WorkflowLoadProblems("proj_example", errors.New("Hub request timed out after 30s waiting for the first response byte on a reused connection (request_id=req_abc)"))
	if len(problems) != 1 || problems[0].Code != "hub_connectivity_degraded" {
		t.Fatalf("WorkflowLoadProblems() = %+v, want hub_connectivity_degraded", problems)
	}
}
