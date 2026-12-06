package runnerops

import (
	"encoding/json"
	"testing"
	"time"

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
