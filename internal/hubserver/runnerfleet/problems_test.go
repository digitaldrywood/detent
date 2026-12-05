package runnerfleet

import (
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestProviderSignInProblems(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)
	checks := &runnerauth.LocalChecks{
		ProviderAt: now,
		BackendSignIn: []runnerauth.BackendSignIn{
			{ID: "codex", Kind: "codex", Status: runnerauth.BackendSignInFailed},
			{ID: "claude", Kind: "claude_code", Status: runnerauth.BackendSignInFailed},
			{ID: "agy-default", Kind: "antigravity", Status: runnerauth.BackendSignInFailed},
			{ID: "agy-shared", Kind: "antigravity", Status: runnerauth.BackendSignInFailed, Home: "/var/tmp/detent-agy-home"},
			{ID: "codex-ready", Kind: "codex", Status: runnerauth.BackendSignedIn},
		},
	}
	got := providerSignInProblems(nil, "prj_example", checks, 10)
	want := map[string]string{
		"codex":       "codex login --device-auth",
		"claude":      "claude auth login",
		"agy-default": "agy",
		"agy-shared":  "HOME=/var/tmp/detent-agy-home agy",
	}
	if len(got) != len(want) {
		t.Fatalf("len(problems) = %d, want %d: %+v", len(got), len(want), got)
	}
	for _, problem := range got {
		if problem.Code != "backend_missing" || problem.Check != runnerauth.ProviderSignInCheck {
			t.Fatalf("unexpected problem classification: %+v", problem)
		}
		if wantCmd, ok := want[problem.Subject]; !ok || problem.FixCommand != wantCmd {
			t.Fatalf("problem %q fix_command = %q, want %q", problem.Subject, problem.FixCommand, wantCmd)
		}
	}
}
