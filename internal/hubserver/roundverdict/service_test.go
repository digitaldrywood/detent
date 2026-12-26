package roundverdict

import (
	"testing"

	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestValidRoundPublicationRejectsBlocked(t *testing.T) {
	t.Parallel()
	base := progresscheck.Publication{
		Mutation:  tracker.Mutation{IdempotencyKey: "idem-1", LeaseID: "lease-1", FencingToken: 1},
		AttemptID: "att-1",
		PolicyID:  "pol-1",
		RoundInput: progresscheck.RoundInput{
			RoundID: "round-1",
			Phase:   "project_gate",
			Action:  progresscheck.RoundBlocked,
			Reason:  "Repeated excluded source path failure on unchanged tree.",
		},
	}
	if validRoundPublication(base) {
		t.Fatalf("expected validRoundPublication to reject blocked action")
	}
	withNext := base
	withNext.NextPhase = "implement"
	if validRoundPublication(withNext) {
		t.Fatalf("expected validRoundPublication to reject blocked action with next_phase")
	}
	withoutReason := base
	withoutReason.Reason = ""
	if validRoundPublication(withoutReason) {
		t.Fatalf("expected validRoundPublication to reject blocked action without reason")
	}
}
