package runnerauth

import (
	"strings"
	"testing"
	"time"
)

func TestRunnerUpdateViewFreshness(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	build := BuildEvidence{
		Version:         "0.224.0",
		Commit:          strings.Repeat("a", 40),
		Source:          "release",
		SHA256:          strings.Repeat("b", 64),
		OS:              "linux",
		Architecture:    "amd64",
		VerifiedRelease: true,
		ObservedAt:      now.Add(-2 * time.Hour),
	}
	baseObservation := func(receivedAt time.Time, supported bool) *UpdateObservation {
		obs := &UpdateObservation{
			Discovery:           "available",
			Protocol:            1,
			Service:             "detent",
			Supported:           supported,
			AvailableVersion:    "0.224.5",
			AvailableObservedAt: receivedAt,
			Running:             build,
			ObservedAt:          receivedAt,
			ReceivedAt:          receivedAt,
		}
		obs.Revision = obs.BuildRevision()
		return obs
	}
	request := &UpdateRequest{
		RequestedAt:           now.Add(-time.Minute),
		ID:                    "update_example",
		Service:               "detent",
		ExpectedBuildRevision: baseObservation(now.Add(-2*time.Hour), true).Revision,
		Version:               "0.224.5",
		Release:               true,
		FromRelease:           true,
	}

	for _, tc := range []struct {
		name       string
		runner     Runner
		wantStatus string
	}{
		{
			name: "online runner with old update observation remains ready",
			runner: Runner{
				Binding:          Binding{RunnerID: "runner_1"},
				Health:           "active",
				ConnectionHealth: "online",
				LastHeartbeatAt:  now.Add(-15 * time.Second),
				Update:           baseObservation(now.Add(-2*time.Hour), true),
			},
			wantStatus: "ready",
		},
		{
			name: "online runner with old update observation and desired request remains requested",
			runner: Runner{
				Binding:          Binding{RunnerID: "runner_1"},
				Health:           "active",
				ConnectionHealth: "online",
				LastHeartbeatAt:  now.Add(-15 * time.Second),
				Update:           baseObservation(now.Add(-2*time.Hour), true),
				Routing:          Routing{UpdateRequest: request},
			},
			wantStatus: "requested",
		},
		{
			name: "stale heartbeat is unavailable",
			runner: Runner{
				Binding:          Binding{RunnerID: "runner_1"},
				Health:           "active",
				ConnectionHealth: "online",
				LastHeartbeatAt:  now.Add(-HeartbeatTimeout),
				Update:           baseObservation(now.Add(-time.Second), true),
			},
			wantStatus: "unavailable",
		},
		{
			name: "offline runner is unavailable",
			runner: Runner{
				Binding:          Binding{RunnerID: "runner_1"},
				Health:           "active",
				ConnectionHealth: "offline",
				LastHeartbeatAt:  now.Add(-15 * time.Second),
				Update:           baseObservation(now.Add(-time.Second), true),
			},
			wantStatus: "unavailable",
		},
		{
			name: "unsupported update observation is unavailable",
			runner: Runner{
				Binding:          Binding{RunnerID: "runner_1"},
				Health:           "active",
				ConnectionHealth: "online",
				LastHeartbeatAt:  now.Add(-15 * time.Second),
				Update:           baseObservation(now.Add(-time.Second), false),
			},
			wantStatus: "unavailable",
		},
		{
			name: "future update observation timestamp is unavailable",
			runner: Runner{
				Binding:          Binding{RunnerID: "runner_1"},
				Health:           "active",
				ConnectionHealth: "online",
				LastHeartbeatAt:  now.Add(-15 * time.Second),
				Update:           baseObservation(now.Add(time.Second), true),
			},
			wantStatus: "unavailable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			view := tc.runner.UpdateView(now)
			if view.Status != tc.wantStatus {
				t.Fatalf("UpdateView().Status = %q, want %q (view=%+v)", view.Status, tc.wantStatus, view)
			}
		})
	}
}
