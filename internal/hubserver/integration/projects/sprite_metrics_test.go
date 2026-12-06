package projects_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectops"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestProjectSpriteMetricsHTTPAndMCP(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{
		Clock: func() time.Time { return now },
	})
	other := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "Metrics project B")

	// Empty project returns clean zeroed metrics via HTTP and MCP.
	var empty projectops.ProjectSpriteMetrics
	res := f.Hub.Request(t, http.MethodGet, f.Base+"/sprite-pool/metrics", f.Hub.AdminToken(), nil)
	hubfixture.RequireStatus(t, res, http.StatusOK)
	hubfixture.Decode(t, res, &empty)
	if empty.ProjectID != f.Project.ID || empty.Window != "24h" || empty.TotalJobs != 0 || empty.SpriteActiveMinutes != 0 {
		t.Fatalf("empty HTTP metrics = %+v", empty)
	}

	// Invalid window is rejected.
	bad := f.Hub.Request(t, http.MethodGet, f.Base+"/sprite-pool/metrics?window=99d", f.Hub.AdminToken(), nil)
	hubfixture.RequireStatus(t, bad, http.StatusUnprocessableEntity)

	// Seed remote check jobs in both projects to verify metrics calculation and project isolation.
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		store := w.(leasestore.RemoteCheckJobStore)
		seedDone := func(prj tracker.ProjectID, id string, createdAt time.Time, waitSec, runSec int, exitCode int, attr string) error {
			if _, err := store.SubmitRemoteCheckJob(t.Context(), prj, id, tracker.RemoteCheckJobSubmitRequest{
				IdempotencyKey: "idem-" + id,
				HeadSHA:        "sha-" + id,
				Command:        "go test ./...",
				MaxAttempts:    1,
			}, createdAt); err != nil {
				return err
			}
			claimed, ok, err := store.ClaimNextRemoteCheckJob(t.Context(), prj, "tok-"+id, tracker.RemoteCheckJobClaimRequest{
				RunnerID:   "sprite-1",
				RunnerOS:   "linux",
				RunnerArch: "amd64",
			}, createdAt.Add(time.Duration(waitSec)*time.Second))
			if err != nil || !ok {
				t.Fatalf("claim %s = (%v, %v)", id, ok, err)
			}
			_, err = store.CompleteRemoteCheckJob(t.Context(), prj, claimed.JobID, tracker.RemoteCheckJobCompleteRequest{
				RunnerID:           "sprite-1",
				LeaseToken:         claimed.LeaseToken,
				ExitCode:           exitCode,
				RunnerOS:           "linux",
				RunnerArch:         "amd64",
				FailureAttribution: attr,
			}, createdAt.Add(time.Duration(waitSec+runSec)*time.Second))
			return err
		}

		// Project A: 1 succeeded (30m ago), 1 source failure (2h ago), 1 instance failure (3h ago), 1 queued (5m ago).
		if err := seedDone(f.Project.ID, "a-inst", now.Add(-3*time.Hour), 40, 120, 1, tracker.RemoteCheckFailureInstance); err != nil {
			return err
		}
		if err := seedDone(f.Project.ID, "a-src", now.Add(-2*time.Hour), 20, 60, 1, tracker.RemoteCheckFailureSource); err != nil {
			return err
		}
		if err := seedDone(f.Project.ID, "a-ok", now.Add(-30*time.Minute), 10, 60, 0, tracker.RemoteCheckFailureNone); err != nil {
			return err
		}
		if _, err := store.SubmitRemoteCheckJob(t.Context(), f.Project.ID, "a-queued", tracker.RemoteCheckJobSubmitRequest{
			IdempotencyKey: "idem-a-queued",
			HeadSHA:        "sha-a-queued",
			Command:        "go test ./...",
		}, now.Add(-5*time.Minute)); err != nil {
			return err
		}

		// Project B: 1 succeeded (15m ago) — must stay isolated from Project A.
		return seedDone(other.Project.ID, "b-ok", now.Add(-15*time.Minute), 5, 30, 0, tracker.RemoteCheckFailureNone)
	}); err != nil {
		t.Fatal(err)
	}

	// HTTP read for Project A (default 24h).
	var gotA projectops.ProjectSpriteMetrics
	resA := f.Hub.Request(t, http.MethodGet, f.Base+"/sprite-pool/metrics", f.Hub.AdminToken(), nil)
	hubfixture.RequireStatus(t, resA, http.StatusOK)
	hubfixture.Decode(t, resA, &gotA)
	if gotA.TotalJobs != 4 || gotA.SucceededJobs != 1 || gotA.FailedJobs != 2 || gotA.QueuedJobs != 1 || gotA.RunningJobs != 0 {
		t.Fatalf("project A counts = %+v", gotA)
	}
	if gotA.FailureAttribution.Source != 1 || gotA.FailureAttribution.Instance != 1 || gotA.FailureAttribution.Unattributed != 0 {
		t.Fatalf("project A failure attribution = %+v", gotA.FailureAttribution)
	}
	// Active minutes = (120 + 60 + 60) / 60 = 4.0
	if gotA.SpriteActiveMinutes != 4 {
		t.Fatalf("project A sprite_active_minutes = %v, want 4", gotA.SpriteActiveMinutes)
	}
	// Queue waits: [10, 20, 40] -> p50=20, p90=36.
	if gotA.QueueWaitP50Seconds != 20 || gotA.QueueWaitP90Seconds != 36 {
		t.Fatalf("project A queue wait p50=%v p90=%v, want 20, 36", gotA.QueueWaitP50Seconds, gotA.QueueWaitP90Seconds)
	}
	// Run durations: [60, 60, 120] -> p50=60, p90=108.
	if gotA.RunDurationP50Seconds != 60 || gotA.RunDurationP90Seconds != 108 {
		t.Fatalf("project A run duration p50=%v p90=%v, want 60, 108", gotA.RunDurationP50Seconds, gotA.RunDurationP90Seconds)
	}
	if gotA.Offload.RemoteJobsTotal != 4 || gotA.Offload.RemoteJobsSucceeded != 1 || gotA.Offload.RemoteJobsFailed != 2 || gotA.Offload.RemoteJobsInFlight != 1 {
		t.Fatalf("project A offload = %+v", gotA.Offload)
	}

	// HTTP read for Project B verifies multi-project isolation.
	var gotB projectops.ProjectSpriteMetrics
	resB := f.Hub.Request(t, http.MethodGet, other.Base+"/sprite-pool/metrics", f.Hub.AdminToken(), nil)
	hubfixture.RequireStatus(t, resB, http.StatusOK)
	hubfixture.Decode(t, resB, &gotB)
	if gotB.TotalJobs != 1 || gotB.SucceededJobs != 1 || gotB.SpriteActiveMinutes != 0.5 {
		t.Fatalf("project B metrics = %+v, want 1 succeeded / 0.5 min", gotB)
	}

	// MCP read for Project A with 1h window (only a-ok + a-queued are within 1h).
	call := hubfixture.MCP(t, f.Hub.Handler(), hubfixture.MCPPath(f.Project.OrganizationID), hubfixture.AdminToken)
	reply := call("tools/call", operatortool.GetProjectSpriteMetrics, map[string]any{
		"project_id": string(f.Project.ID),
		"window":     "1h",
	})
	raw := hubfixture.MCPData(t, reply, false)
	var page struct {
		Data projectops.ProjectSpriteMetrics `json:"data"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatal(err)
	}
	if page.Data.Window != "1h" || page.Data.TotalJobs != 2 || page.Data.SucceededJobs != 1 || page.Data.QueuedJobs != 1 || page.Data.SpriteActiveMinutes != 1 {
		t.Fatalf("MCP 1h metrics = %+v", page.Data)
	}
}
