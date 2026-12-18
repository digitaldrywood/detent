package runnerfleet

import (
	"strings"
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
		wantActions   []string
	}{
		{
			name:       "Sprite missing a Claude executable keeps only the other project's sign-in action",
			spriteName: "example-sprite",
			problems: []runnerauth.Problem{
				{Code: "backend_missing", ProjectID: "project-a", Subject: "project-a/design", Check: "claude --version", FixCommand: "npm install -g @anthropic-ai/claude-code"},
				{Code: "backend_missing", ProjectID: "project-a", Subject: "design", Check: runnerauth.ProviderSignInCheck, FixCommand: "claude auth login"},
				{Code: "backend_missing", ProjectID: "project-b", Subject: "design", Check: runnerauth.ProviderSignInCheck, FixCommand: "claude auth login"},
			},
			wantHealth: "needs_attention", wantCodes: []string{"backend_missing", "backend_missing"}, wantActions: []string{"project-a/npm install -g @anthropic-ai/claude-code", "project-b/claude auth login"},
		},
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
			for i, action := range tc.wantActions {
				if p := r.Problems[i]; p.ProjectID+"/"+p.FixCommand != action {
					t.Fatalf("Sprite action = %+v, want %s", p, action)
				}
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
			{ID: "my 'agy' backend", Kind: "antigravity", Status: runnerauth.BackendSignInFailed, Home: "/var/tmp/my agy"},
			{ID: "codex-ready", Kind: "codex", Status: runnerauth.BackendSignedIn},
		},
	}
	for _, tc := range []struct {
		name    string
		version string
		want    map[string]string
	}{
		{
			name:    "current release uses detent hub runner login",
			version: runnerauth.RunnerLoginMinVersion,
			want: map[string]string{
				"codex":            "detent hub runner login codex",
				"claude":           "detent hub runner login claude",
				"agy-default":      "detent hub runner login agy-default",
				"agy-shared":       "detent hub runner login agy-shared",
				"my 'agy' backend": `detent hub runner login 'my '\''agy'\'' backend'`,
			},
		},
		{
			name:    "dev build uses detent hub runner login",
			version: "dev",
			want: map[string]string{
				"codex":            "detent hub runner login codex",
				"claude":           "detent hub runner login claude",
				"agy-default":      "detent hub runner login agy-default",
				"agy-shared":       "detent hub runner login agy-shared",
				"my 'agy' backend": `detent hub runner login 'my '\''agy'\'' backend'`,
			},
		},
		{
			name:    "older runner keeps raw provider commands",
			version: "v0.224.5",
			want: map[string]string{
				"codex":            "codex login --device-auth",
				"claude":           "claude auth login",
				"agy-default":      "agy",
				"agy-shared":       "HOME=/var/tmp/detent-agy-home agy",
				"my 'agy' backend": "HOME='/var/tmp/my agy' agy",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := providerSignInProblems(nil, "prj_example", checks, tc.version, 10)
			if len(got) != len(tc.want) {
				t.Fatalf("len(problems) = %d, want %d: %+v", len(got), len(tc.want), got)
			}
			for _, problem := range got {
				if problem.Code != "backend_missing" || problem.Check != runnerauth.ProviderSignInCheck {
					t.Fatalf("unexpected problem classification: %+v", problem)
				}
				if wantCmd, ok := tc.want[problem.Subject]; !ok || problem.FixCommand != wantCmd {
					t.Fatalf("problem %q fix_command = %q, want %q", problem.Subject, problem.FixCommand, wantCmd)
				}
			}
		})
	}
}

func TestApplyProblemViewUpdateAppliedNotRunning(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	applied := runnerauth.BuildEvidence{
		Version:         "0.224.0",
		Commit:          strings.Repeat("a", 40),
		Source:          "release",
		SHA256:          strings.Repeat("b", 64),
		OS:              "linux",
		Architecture:    "amd64",
		VerifiedRelease: true,
		ObservedAt:      now.Add(-time.Hour),
	}

	for _, tc := range []struct {
		name        string
		running     runnerauth.BuildEvidence
		wantProblem bool
	}{
		{
			name: "newer running version than applied does not report problem",
			running: runnerauth.BuildEvidence{
				Version:         "0.224.5",
				Commit:          strings.Repeat("c", 40),
				Source:          "release",
				SHA256:          strings.Repeat("d", 64),
				OS:              "linux",
				Architecture:    "amd64",
				VerifiedRelease: true,
				ObservedAt:      now,
			},
			wantProblem: false,
		},
		{
			name: "newer v-prefixed running version than applied does not report problem",
			running: runnerauth.BuildEvidence{
				Version:         "v0.224.5",
				Commit:          strings.Repeat("c", 40),
				Source:          "release",
				SHA256:          strings.Repeat("d", 64),
				OS:              "linux",
				Architecture:    "amd64",
				VerifiedRelease: true,
				ObservedAt:      now,
			},
			wantProblem: false,
		},
		{
			name:        "matching running build does not report problem",
			running:     applied,
			wantProblem: false,
		},
		{
			name: "older running version than applied reports problem",
			running: runnerauth.BuildEvidence{
				Version:         "0.223.9",
				Commit:          strings.Repeat("e", 40),
				Source:          "release",
				SHA256:          strings.Repeat("f", 64),
				OS:              "linux",
				Architecture:    "amd64",
				VerifiedRelease: true,
				ObservedAt:      now,
			},
			wantProblem: true,
		},
		{
			name: "same version with mismatched build digest reports problem",
			running: runnerauth.BuildEvidence{
				Version:         "0.224.0",
				Commit:          strings.Repeat("c", 40),
				Source:          "release",
				SHA256:          strings.Repeat("d", 64),
				OS:              "linux",
				Architecture:    "amd64",
				VerifiedRelease: false,
				ObservedAt:      now,
			},
			wantProblem: true,
		},
		{
			name: "non-semver running version reports problem",
			running: runnerauth.BuildEvidence{
				Version:      "dev",
				Commit:       "none",
				Source:       "development",
				OS:           "linux",
				Architecture: "amd64",
				ObservedAt:   now,
			},
			wantProblem: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			appliedCopy := applied
			r := runnerauth.Runner{
				Health:          "online",
				LastHeartbeatAt: now,
				Update: &runnerauth.UpdateObservation{
					Running:    tc.running,
					ObservedAt: now,
					Receipt: &runnerauth.UpdateReceipt{
						Status:     "applied",
						Applied:    &appliedCopy,
						ObservedAt: now.Add(-time.Hour),
					},
				},
			}
			ApplyProblemView(&r, "", now)
			hasProblem := false
			for _, p := range r.Problems {
				if p.Code == "update_applied_not_running" {
					hasProblem = true
					break
				}
			}
			if hasProblem != tc.wantProblem {
				t.Fatalf("has update_applied_not_running = %v, want %v (problems=%+v)", hasProblem, tc.wantProblem, r.Problems)
			}
			wantHealth := "online"
			if tc.wantProblem {
				wantHealth = "needs_attention"
			}
			if r.Health != wantHealth {
				t.Fatalf("Health = %q, want %q", r.Health, wantHealth)
			}
		})
	}
}
