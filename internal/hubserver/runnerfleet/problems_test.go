package runnerfleet

import (
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestApplyProblemViewCheckWorker(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	antigravityMissing := runnerauth.Problem{Code: "backend_missing", Subject: "native/antigravity", Check: "agy", Message: "not signed in", FixHint: "Run agy"}
	providerSignIn := runnerauth.Problem{Code: "backend_missing", ProjectID: "prj_1", Subject: "codex", Check: runnerauth.ProviderSignInCheck, Message: "not signed in", FixHint: "Sign in"}
	bwrapMissing := runnerauth.Problem{Code: "backend_missing", Subject: "native/codex/sandbox", Check: "isolation sandbox", Message: "The backend prerequisite bubblewrap (bwrap) is missing from PATH.", FixHint: "Install bubblewrap", FixCommand: "sudo apt-get install bubblewrap socat"}
	subjectlessMissing := runnerauth.NewProblem("backend_missing")
	emptyBackendTier := runnerauth.Problem{Code: "tier_unavailable", Subject: "native-trusted", Message: "Agent access native-trusted is unavailable: no backend has reported isolation support.", FixHint: "Repair backend"}
	realTierUnavailable := runnerauth.Problem{Code: "tier_unavailable", Subject: "sandbox", Message: "Sandbox isolation is unavailable on Sprites.", FixHint: "Switch access"}
	settingsInvalid := runnerauth.NewProblem("settings_invalid")

	for _, tc := range []struct {
		name          string
		tags          []string
		spriteName    string
		isolationTier string
		problems      []runnerauth.Problem
		wantHealth    string
		wantCodes     []string
	}{
		{
			name:          "sandbox sprite check-worker filters empty-backend tier_unavailable before message rewrite",
			tags:          []string{"remote_check"},
			spriteName:    "ci-sprite",
			isolationTier: isolation.Sandbox,
			problems:      []runnerauth.Problem{emptyBackendTier},
			wantHealth:    "online",
		},
		{
			name:       "check-worker ignores backend_missing, provider sign-in, and empty-backend tier_unavailable",
			tags:       []string{"remote_check"},
			problems:   []runnerauth.Problem{antigravityMissing, providerSignIn, subjectlessMissing, emptyBackendTier},
			wantHealth: "online",
		},
		{
			name:       "check-worker keeps real tier_unavailable alongside empty-backend tier_unavailable",
			tags:       []string{"remote_check"},
			problems:   []runnerauth.Problem{emptyBackendTier, realTierUnavailable},
			wantHealth: "needs_attention",
			wantCodes:  []string{"tier_unavailable"},
		},
		{
			name:       "check-worker keeps host prerequisite backend_missing alongside provider sign-in and subjectless missing",
			tags:       []string{"remote_check"},
			problems:   []runnerauth.Problem{antigravityMissing, providerSignIn, subjectlessMissing, bwrapMissing},
			wantHealth: "needs_attention",
			wantCodes:  []string{"backend_missing"},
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
				Routing:         runnerauth.Routing{Tags: tc.tags, IsolationTier: tc.isolationTier},
				Problems:        tc.problems,
			}
			ApplyProblemView(&r, tc.spriteName, now)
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
			{Code: "backend_missing", Subject: "native/codex/sandbox", Check: "isolation sandbox", Message: "The backend prerequisite bubblewrap (bwrap) is missing from PATH.", FixHint: "Install bubblewrap", FixCommand: "sudo apt-get install bubblewrap socat"},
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
	if len(gotCheckWorker) != 2 || gotCheckWorker[0].Code != "backend_missing" || gotCheckWorker[0].Subject != "native/codex/sandbox" || gotCheckWorker[1].Code != "host_service_unreachable" {
		t.Fatalf("check-worker merged problems = %+v, want bubblewrap prerequisite and host_service_unreachable", gotCheckWorker)
	}

	gotRegular := mergeHeartbeatProblems(previous, req, tracker.ProjectID("prj_1"), false, now)
	if len(gotRegular) != 7 {
		t.Fatalf("regular runner merged problems count = %d (%+v), want 7", len(gotRegular), gotRegular)
	}
}
