package runnerfleet_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestRunnerConnectivitySummaryAndProblemCodePostgres(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	h := hubfixture.Open(t, hubfixture.Config{Clock: func() time.Time { return now }})
	f := hubfixture.NewNative(t, h, h.Primary, t.Name())

	r1 := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Heartbeat)
	r1.Enroll(t)
	r2 := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Heartbeat)
	r2.Enroll(t)

	summary1 := runnerauth.ConnectivitySummary{
		RecentFailureCount: 3,
		LongestStallMS:     30000,
		LastClassification: runnerauth.ConnectivityClassificationRouteToHub,
		LastFailurePhase:   runnerauth.ConnectivityPhaseWaitFirstByte,
		LastFailureAt:      now.Add(-2 * time.Minute),
		LastRequestID:      "req_runner1_stall",
		PhaseCounts: runnerauth.ConnectivityPhaseCounts{
			Connect:       1,
			WaitFirstByte: 2,
		},
	}
	summary2 := runnerauth.ConnectivitySummary{
		RecentFailureCount: 1,
		LongestStallMS:     12000,
		LastClassification: runnerauth.ConnectivityClassificationHub,
		LastFailurePhase:   runnerauth.ConnectivityPhaseReadBody,
		LastFailureAt:      now.Add(-time.Minute),
		LastRequestID:      "req_runner2_stall",
		PhaseCounts: runnerauth.ConnectivityPhaseCounts{
			ReadBody: 1,
		},
	}

	postHeartbeat := func(r *hubfixture.Runner, summary runnerauth.ConnectivitySummary) {
		t.Helper()
		payload := map[string]any{
			"display_name":      "Runner",
			"capacity":          2,
			"version":           "test",
			"backend_isolation": isolation.Report{"test": {isolation.Sandbox, isolation.NativeTrusted}},
			"problems": []runnerauth.Problem{
				func() runnerauth.Problem {
					p := runnerauth.NewProblem("hub_connectivity_degraded")
					p.ProjectID = string(f.Project.ID)
					p.ReportedAt = now
					return p
				}(),
			},
			"connectivity": summary,
		}
		resp := h.Request(t, http.MethodPost, f.Base+"/machines/"+string(r.Binding.MachineID)+"/heartbeat", r.Redemption.Credential, payload)
		hubfixture.RequireStatus(t, resp, http.StatusOK)
		if got := resp.Header().Get(auth.RequestIDHeader); got == "" {
			t.Fatalf("expected %s header on Hub response", auth.RequestIDHeader)
		}
	}

	postHeartbeat(&r1, summary1)
	postHeartbeat(&r2, summary2)

	assertRouting := func(r *hubfixture.Runner, want runnerauth.ConnectivitySummary) {
		t.Helper()
		resp := h.Request(t, http.MethodGet, r.IdentityPath()+"/routing", h.AdminToken(), nil)
		hubfixture.RequireStatus(t, resp, http.StatusOK)
		var view runnerauth.Runner
		hubfixture.Decode(t, resp, &view)
		if view.Connectivity == nil {
			t.Fatalf("runner %s missing connectivity summary in routing view", r.Binding.RunnerID)
		}
		if view.Connectivity.RecentFailureCount != want.RecentFailureCount ||
			view.Connectivity.LongestStallMS != want.LongestStallMS ||
			view.Connectivity.LastClassification != want.LastClassification ||
			view.Connectivity.LastFailurePhase != want.LastFailurePhase ||
			view.Connectivity.LastRequestID != want.LastRequestID ||
			view.Connectivity.PhaseCounts != want.PhaseCounts {
			t.Fatalf("runner %s connectivity = %+v, want %+v", r.Binding.RunnerID, *view.Connectivity, want)
		}
		if len(view.Problems) != 1 || view.Problems[0].Code != "hub_connectivity_degraded" {
			t.Fatalf("runner %s problems = %+v, want hub_connectivity_degraded", r.Binding.RunnerID, view.Problems)
		}
	}

	assertRouting(&r1, summary1)
	assertRouting(&r2, summary2)
}
