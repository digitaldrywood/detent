package runnerops

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestHostedFleetRunnerViewBackendIsolationJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		isolation map[string][]string
		want      string
	}{
		{name: "nil tiers become empty list", isolation: map[string][]string{"native/codex": nil}, want: `{"native/codex":[]}`},
		{name: "populated tiers kept", isolation: map[string][]string{"codex": {"sandbox", "native-trusted"}}, want: `{"codex":["sandbox","native-trusted"]}`},
		{name: "no backends", isolation: nil, want: `{}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			view := hostedFleetRunnerView(runnerauth.Runner{BackendIsolation: test.isolation}, "test", nil, time.Unix(0, 0))
			got, err := json.Marshal(view.BackendIsolation)
			if err != nil {
				t.Fatalf("marshal backend isolation: %v", err)
			}
			if string(got) != test.want {
				t.Fatalf("backend_isolation = %s, want %s", got, test.want)
			}
		})
	}
}

func TestHostedFleetRunnerViewAntigravityHomeJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		home        string
		wantPresent bool
	}{
		{name: "configured home is serialized", home: "/srv/example-agy-home", wantPresent: true},
		{name: "empty home is omitted", home: "", wantPresent: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			view := hostedFleetRunnerView(runnerauth.Runner{AntigravityHome: test.home}, "test", nil, time.Unix(0, 0))
			raw, err := json.Marshal(view)
			if err != nil {
				t.Fatalf("marshal runner view: %v", err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("unmarshal runner view: %v", err)
			}
			got, ok := decoded["antigravity_home"]
			if ok != test.wantPresent {
				t.Fatalf("antigravity_home present = %v (%v), want %v", ok, got, test.wantPresent)
			}
			if test.wantPresent && got != test.home {
				t.Fatalf("antigravity_home = %v, want %q", got, test.home)
			}
		})
	}
}

func TestTenantFleetProviderViewsSupersedesOldLimitWithoutModelMembership(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	reservedReport := providercapacity.Report{
		Provider:      "antigravity",
		Backend:       "antigravity",
		AccountAlias:  "work",
		Models:        []string{"provider_default"},
		MaxConcurrent: 1,
		Availability:  "available",
		ObservedAt:    now.Add(-time.Minute),
	}
	leases := []runnerstore.FleetLease{{
		RunnerID: "runner_1",
		Reservation: &providercapacity.Reservation{
			Requirement: providercapacity.Requirement{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
			Report:      reservedReport,
		},
	}}
	for _, test := range []struct {
		name      string
		observed  time.Time
		wantLimit int
	}{
		{
			name:      "fresh report supersedes old reservation limit even when reserved model is unlisted",
			observed:  now.Add(-10 * time.Second),
			wantLimit: 4,
		},
		{
			name:      "stale report retains old reservation limit",
			observed:  now.Add(-providercapacity.MaxAge - time.Second),
			wantLimit: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			current := reservedReport
			current.MaxConcurrent = 4
			current.ObservedAt = test.observed
			records := []runnerstore.FleetRecord{{
				Identity:            runnerstore.Identity{RunnerID: "runner_1"},
				CredentialCreatedAt: now.Add(-time.Hour),
				Reports:             []providercapacity.Report{current},
			}}
			views := TenantFleetProviderViews(records, leases, now)["runner_1"]
			if len(views) != 1 || views[0].MaxConcurrent != test.wantLimit || views[0].Used != 1 {
				t.Fatalf("views = %+v, want MaxConcurrent=%d Used=1", views, test.wantLimit)
			}
		})
	}
}

func TestHostedFleetRunnerCheckOnly(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	report := providercapacity.Report{
		Provider:     "openai",
		Backend:      "codex",
		AccountAlias: "local",
		Availability: "available",
		ObservedAt:   now,
	}
	records := []runnerstore.FleetRecord{
		{
			Identity: runnerstore.Identity{
				RunnerID:        "runner_ci",
				MachineID:       "machine_ci",
				State:           "active",
				Tags:            []string{"remote_check"},
				LastHeartbeatAt: now,
				ExpiresAt:       now.Add(time.Hour),
			},
			CredentialCreatedAt: now.Add(-time.Hour),
			Problems: []runnerauth.Problem{
				{Code: "backend_missing", Subject: "native/antigravity", Check: "agy", Message: "not signed in", FixHint: "Run agy"},
			},
			Reports: []providercapacity.Report{report},
		},
		{
			Identity: runnerstore.Identity{
				RunnerID:        "runner_agent",
				MachineID:       "machine_agent",
				State:           "active",
				Tags:            []string{"linux"},
				LastHeartbeatAt: now,
				ExpiresAt:       now.Add(time.Hour),
			},
			CredentialCreatedAt: now.Add(-time.Hour),
			Reports:             []providercapacity.Report{report},
		},
	}

	providerViews := TenantFleetProviderViews(records, nil, now)
	if len(providerViews["runner_ci"]) != 0 {
		t.Fatalf("check-worker provider views = %+v, want empty", providerViews["runner_ci"])
	}
	if len(providerViews["runner_agent"]) != 1 {
		t.Fatalf("agent provider views = %+v, want 1", providerViews["runner_agent"])
	}

	ciRunner := RunnerFromFleetRecord(records[0], now, runnerstore.UrgentUpdate{})
	ciRunner.ProviderCapacity = []providercapacity.View{{Report: report, State: "available"}}
	ciView := hostedFleetRunnerView(ciRunner, "1.0.0", nil, now)
	if !ciView.CheckOnly {
		t.Fatalf("ciView.CheckOnly = false, want true")
	}
	if ciView.Health != "online" {
		t.Fatalf("ciView.Health = %q, want online", ciView.Health)
	}
	if len(ciView.Problems) != 0 {
		t.Fatalf("ciView.Problems = %+v, want empty", ciView.Problems)
	}
	if len(ciView.ProviderCapacity) != 0 {
		t.Fatalf("ciView.ProviderCapacity = %+v, want empty", ciView.ProviderCapacity)
	}
	raw, err := json.Marshal(ciView)
	if err != nil {
		t.Fatalf("marshal ciView: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal ciView: %v", err)
	}
	if checkOnly, ok := decoded["check_only"].(bool); !ok || !checkOnly {
		t.Fatalf("decoded check_only = %v (%T), want true", decoded["check_only"], decoded["check_only"])
	}

	agentRunner := RunnerFromFleetRecord(records[1], now, runnerstore.UrgentUpdate{})
	agentRunner.ProviderCapacity = providerViews["runner_agent"]
	agentView := hostedFleetRunnerView(agentRunner, "1.0.0", nil, now)
	if agentView.CheckOnly {
		t.Fatalf("agentView.CheckOnly = true, want false")
	}
	if len(agentView.ProviderCapacity) != 1 {
		t.Fatalf("agentView.ProviderCapacity = %+v, want 1", agentView.ProviderCapacity)
	}

	untaggedSprite := runnerstore.FleetRecord{
		Identity: runnerstore.Identity{
			RunnerID:        "runner_sprite_untagged",
			MachineID:       "machine_sprite_untagged",
			State:           "active",
			LastHeartbeatAt: now,
			ExpiresAt:       now.Add(time.Hour),
		},
		Machine:             leasestore.Machine{ID: "machine_sprite_untagged", SpriteName: "sprite-ci"},
		CredentialCreatedAt: now.Add(-time.Hour),
		Problems: []runnerauth.Problem{
			{Code: "backend_missing", Subject: "native/antigravity", Check: "agy", Message: "not signed in", FixHint: "Run agy"},
		},
	}
	remoteViews := tenantFleetProviderViews([]runnerstore.FleetRecord{untaggedSprite}, nil, map[string]bool{"runner_sprite_untagged": true}, now)
	if len(remoteViews["runner_sprite_untagged"]) != 0 {
		t.Fatalf("untagged remote-check sprite provider views = %+v, want empty", remoteViews["runner_sprite_untagged"])
	}
	untaggedRunner := runnerFromFleetRecord(untaggedSprite, now, runnerstore.UrgentUpdate{}, true)
	untaggedView := hostedFleetRunnerView(untaggedRunner, "1.0.0", nil, now)
	if !untaggedView.CheckOnly || untaggedView.Health != "online" || len(untaggedView.Problems) != 0 || len(untaggedView.ProviderCapacity) != 0 {
		t.Fatalf("untaggedView = %+v, want CheckOnly=true Health=online empty problems/providers", untaggedView)
	}
	if untaggedSpriteServingAgentWork(untaggedSprite, false) {
		t.Fatalf("untagged check-worker sprite without providers or leases should not be treated as serving agent work")
	}

	unhealthyAgentSprite := untaggedSprite
	unhealthyAgentSprite.Reports = []providercapacity.Report{report}
	if !untaggedSpriteServingAgentWork(unhealthyAgentSprite, false) {
		t.Fatalf("untagged sprite with configured provider reports (even with backend_missing) should not be classified CheckOnly")
	}
	if !untaggedSpriteServingAgentWork(untaggedSprite, true) {
		t.Fatalf("untagged sprite with an unfiltered active agent lease should not be classified CheckOnly")
	}
}

func TestRedactProviderAccountLabelsByRole(t *testing.T) {
	t.Parallel()
	hosted := &auth.HostedIdentity{Subject: "user_1"}
	views := []providercapacity.View{{
		Report: providercapacity.Report{
			Provider:     "anthropic",
			Backend:      "claude",
			AccountAlias: "work",
			AccountLabel: "operator@example.com",
		},
		State: "available",
	}}
	for _, tc := range []struct {
		name       string
		credential hubapi.APICredential
		wantLabel  string
	}{
		{name: "local admin", credential: hubapi.APICredential{Scope: hubapi.APIScopeAdmin}, wantLabel: "operator@example.com"},
		{name: "runner worker key", credential: hubapi.APICredential{Scope: hubapi.APIScopeWorker, Runner: runnerauth.Identity{Binding: runnerauth.Binding{RunnerID: "runner_1"}}}, wantLabel: ""},
		{name: "hosted owner", credential: hubapi.APICredential{Hosted: hosted, HostedRole: "owner"}, wantLabel: "operator@example.com"},
		{name: "hosted admin", credential: hubapi.APICredential{Hosted: hosted, HostedRole: "admin"}, wantLabel: "operator@example.com"},
		{name: "hosted member", credential: hubapi.APICredential{Hosted: hosted, HostedRole: "member"}, wantLabel: ""},
		{name: "hosted viewer", credential: hubapi.APICredential{Hosted: hosted, HostedRole: "viewer"}, wantLabel: ""},
		{name: "hosted reporter", credential: hubapi.APICredential{Hosted: hosted, HostedRole: "reporter"}, wantLabel: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := redactProviderAccountLabels(views, hubscope.CanViewProviderAccountLabels(tc.credential))
			if len(got) != 1 || got[0].AccountLabel != tc.wantLabel {
				t.Fatalf("AccountLabel = %q, want %q", got[0].AccountLabel, tc.wantLabel)
			}
			if views[0].AccountLabel != "operator@example.com" {
				t.Fatalf("original slice mutated: %q", views[0].AccountLabel)
			}
		})
	}
}

func TestHostedFleetRunnerViewUpdateDiagnostics(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name            string
		discovery       string
		runningVersion  string
		verifiedRelease bool
		requestVersion  string
		failureReason   string
		supported       bool
		wantUpdate      string
		wantHealth      string
	}{
		{
			name:           "stale refused receipt with up_to_date discovery and matching version clears warning",
			discovery:      "up_to_date",
			runningVersion: "1.2.4",
			requestVersion: "1.2.4",
			supported:      true,
			wantUpdate:     "running",
			wantHealth:     "online",
		},
		{
			name:           "stale refused receipt with up_to_date discovery and v-prefixed version clears warning",
			discovery:      "up_to_date",
			runningVersion: "v1.2.4",
			requestVersion: "1.2.4",
			supported:      true,
			wantUpdate:     "running",
			wantHealth:     "online",
		},
		{
			name:            "stale refused receipt with verified running release matching target clears warning",
			discovery:       "unknown",
			runningVersion:  "1.2.4",
			verifiedRelease: true,
			requestVersion:  "1.2.4",
			supported:       true,
			wantUpdate:      "running",
			wantHealth:      "online",
		},
		{
			name:           "genuine verification refusal on unverified matching version with up_to_date discovery surfaces in Diagnostics",
			discovery:      "up_to_date",
			runningVersion: "1.2.4",
			requestVersion: "1.2.4",
			failureReason:  "Release signature verification failed",
			supported:      true,
			wantUpdate:     "refused",
			wantHealth:     "needs_attention",
		},
		{
			name:            "genuine refusal while behind Hub version surfaces in Diagnostics",
			discovery:       "up_to_date",
			runningVersion:  "1.2.3",
			verifiedRelease: true,
			requestVersion:  "1.2.4",
			supported:       true,
			wantUpdate:      "refused",
			wantHealth:      "needs_attention",
		},
		{
			name:           "genuine refusal for unverified release while discovery is available surfaces in Diagnostics",
			discovery:      "available",
			runningVersion: "1.2.4",
			requestVersion: "1.2.4",
			supported:      true,
			wantUpdate:     "refused",
			wantHealth:     "needs_attention",
		},
		{
			name:           "unsupported platform does not report running",
			discovery:      "up_to_date",
			runningVersion: "1.2.4",
			requestVersion: "1.2.4",
			supported:      false,
			wantUpdate:     "unavailable",
			wantHealth:     "online",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			failureReason := test.failureReason
			if failureReason == "" {
				failureReason = runnerauth.UpdateTargetNotApplicableReason
			}
			request := runnerauth.UpdateRequest{
				RequestedAt:           now.Add(-time.Minute),
				ID:                    "update_follow_hub",
				Service:               "detent",
				ExpectedBuildRevision: strings.Repeat("e", 64),
				Version:               test.requestVersion,
				Release:               true,
				FromRelease:           true,
				FollowHub:             true,
			}
			obs := &runnerauth.UpdateObservation{
				Discovery: test.discovery,
				Protocol:  1,
				Service:   "detent",
				Supported: test.supported,
				Running: runnerauth.BuildEvidence{
					Version:         test.runningVersion,
					Commit:          strings.Repeat("a", 40),
					Source:          "release",
					SHA256:          strings.Repeat("b", 64),
					OS:              "linux",
					Architecture:    "amd64",
					VerifiedRelease: test.verifiedRelease,
					ObservedAt:      now,
				},
				Receipt: &runnerauth.UpdateReceipt{
					Request:       request,
					Status:        "refused",
					FailureReason: failureReason,
					ObservedAt:    now.Add(-30 * time.Second),
				},
				ObservedAt: now,
				ReceivedAt: now,
			}
			obs.Revision = obs.BuildRevision()
			runner := runnerauth.Runner{
				Binding:          runnerauth.Binding{RunnerID: "runner_1", MachineID: "machine_1"},
				Health:           "online",
				ConnectionHealth: "online",
				LastHeartbeatAt:  now,
				Update:           obs,
				Routing:          runnerauth.Routing{State: "active", UpdateRequest: &request},
			}
			view := hostedFleetRunnerView(runner, test.runningVersion, nil, now)
			if view.Update.Status != test.wantUpdate || view.Health != test.wantHealth {
				t.Fatalf("view update.status=%q health=%q, want update.status=%q health=%q", view.Update.Status, view.Health, test.wantUpdate, test.wantHealth)
			}
		})
	}
}
