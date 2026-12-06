package runnerfleet

import (
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestApplyProblemViewCheckWorker(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	antigravityMissing := runnerauth.Problem{Code: "backend_missing", Subject: "native/antigravity", Check: "agy", Message: "not signed in", FixHint: "Run agy"}
	providerSignIn := runnerauth.Problem{Code: "backend_missing", ProjectID: "prj_1", Subject: "codex", Check: runnerauth.ProviderSignInCheck, Message: "not signed in", FixHint: "Sign in"}
	settingsInvalid := runnerauth.NewProblem("settings_invalid")

	for _, tc := range []struct {
		name       string
		tags       []string
		problems   []runnerauth.Problem
		wantHealth string
		wantCodes  []string
	}{
		{
			name:       "check-worker ignores backend_missing and provider sign-in",
			tags:       []string{"remote_check"},
			problems:   []runnerauth.Problem{antigravityMissing, providerSignIn},
			wantHealth: "online",
		},
		{
			name:       "check-worker keeps non-LLM problems",
			tags:       []string{"check-worker"},
			problems:   []runnerauth.Problem{antigravityMissing, settingsInvalid},
			wantHealth: "needs_attention",
			wantCodes:  []string{"settings_invalid"},
		},
		{
			name:       "regular runner surfaces backend_missing as needs_attention",
			tags:       []string{"linux"},
			problems:   []runnerauth.Problem{antigravityMissing},
			wantHealth: "needs_attention",
			wantCodes:  []string{"backend_missing"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := runnerauth.Runner{
				Health:          "online",
				LastHeartbeatAt: now,
				Routing:         runnerauth.Routing{Tags: tc.tags},
				Problems:        tc.problems,
			}
			ApplyProblemView(&r, "", now)
			if r.Health != tc.wantHealth {
				t.Fatalf("Health = %q, want %q", r.Health, tc.wantHealth)
			}
			if len(r.Problems) != len(tc.wantCodes) {
				t.Fatalf("Problems = %+v, want codes %v", r.Problems, tc.wantCodes)
			}
			for i, code := range tc.wantCodes {
				if r.Problems[i].Code != code {
					t.Fatalf("Problems[%d].Code = %q, want %q", i, r.Problems[i].Code, code)
				}
			}
		})
	}
}

func TestMergeHeartbeatProblemsCheckWorker(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	req := NativeMachineHeartbeatRequest{
		Problems: []runnerauth.Problem{
			{Code: "backend_missing", Subject: "native/antigravity", Check: "agy", Message: "not signed in", FixHint: "Run agy"},
			runnerauth.NewProblem("host_service_unreachable"),
		},
		LocalChecks: &runnerauth.LocalChecks{
			Checkout: "passed",
			Doctor:   "passed",
			Provider: "failed",
			BackendSignIn: []runnerauth.BackendSignIn{
				{ID: "codex", Kind: "codex", Status: runnerauth.BackendSignInFailed},
				{ID: "claude", Kind: "claude_code", Status: runnerauth.BackendSignInFailed},
				{ID: "antigravity", Kind: "antigravity", Status: runnerauth.BackendSignInFailed},
			},
		},
	}
	previous := []runnerauth.Problem{
		{Code: "backend_missing", ProjectID: "prj_other", Subject: "codex", Check: runnerauth.ProviderSignInCheck, Message: "not signed in", FixHint: "Sign in"},
	}

	gotCheckWorker := mergeHeartbeatProblems(previous, req, tracker.ProjectID("prj_1"), true, now)
	if len(gotCheckWorker) != 1 || gotCheckWorker[0].Code != "host_service_unreachable" {
		t.Fatalf("check-worker merged problems = %+v, want only host_service_unreachable", gotCheckWorker)
	}

	gotRegular := mergeHeartbeatProblems(previous, req, tracker.ProjectID("prj_1"), false, now)
	if len(gotRegular) != 6 {
		t.Fatalf("regular runner merged problems count = %d (%+v), want 6", len(gotRegular), gotRegular)
	}
}
