package orchestrator

import (
	"testing"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/testutil/fakehub"
)

func TestSessionProgressProbeTracksLatestWorkpadContent(t *testing.T) {
	t.Parallel()

	issue := connector.Issue{
		ID:         "issue-workpad-probe",
		Identifier: "digitaldrywood/detent#1572",
		State:      "In Progress",
		Comments: []connector.IssueComment{
			{Body: "## Codex Workpad\n\ninitial"},
		},
	}
	tracker := fakehub.New(fakehub.Config{Issues: []connector.Issue{issue}, Stateful: true})
	orch := &Orchestrator{connector: tracker}
	probe := orch.sessionProgressProbe(issue)
	if probe == nil {
		t.Fatal("sessionProgressProbe() = nil")
	}

	before, err := probe(t.Context())
	if err != nil {
		t.Fatalf("initial probe error = %v", err)
	}
	if err := tracker.CreateComment(t.Context(), issue.ID, "## Codex Workpad\n\nupdated"); err != nil {
		t.Fatalf("CreateComment() error = %v", err)
	}
	after, err := probe(t.Context())
	if err != nil {
		t.Fatalf("updated probe error = %v", err)
	}
	if before == "" || after == "" || before == after {
		t.Fatalf("workpad fingerprints = %q then %q, want change", before, after)
	}
}
