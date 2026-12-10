package runnerauth

import (
	"testing"
	"time"
)

func TestLifecycleHealth(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name               string
		state              LifecycleState
		age                time.Duration
		health, connection string
	}{
		{"starting", LifecycleStarting, 0, "offline", "offline"},
		{"ready deadline boundary", LifecycleStarting, 2 * time.Minute, "needs_attention", "offline"},
		{"ready before deadline", LifecycleStarting, 2*time.Minute - time.Nanosecond, "offline", "offline"},
		{"ready", LifecycleReady, 0, "online", "online"},
		{"failed", LifecycleStartFailed, 0, "needs_attention", "offline"},
		{"shutting down", LifecycleShuttingDown, 0, "offline", "offline"},
		{"stopped", LifecycleStopped, 0, "offline", "offline"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := Runner{Health: "online", ConnectionHealth: "online", Lifecycle: &Lifecycle{LifecycleReport: LifecycleReport{State: test.state, Version: "1.2.3"}, LastTransitionAt: now.Add(-test.age)}}
			r.ApplyLifecycle(now)
			if test.state == LifecycleStarting && test.age == 2*time.Minute && !r.Lifecycle.LastTransitionAt.Equal(now) {
				t.Fatalf("derived transition time=%s want %s", r.Lifecycle.LastTransitionAt, now)
			}
			if r.Health != test.health || r.ConnectionHealth != test.connection || r.Lifecycle.Version != "1.2.3" {
				t.Fatalf("health=%s connection=%s lifecycle=%+v", r.Health, r.ConnectionHealth, r.Lifecycle)
			}
		})
	}
	t.Run("legacy heartbeat", func(t *testing.T) {
		r := Runner{Health: "online", ConnectionHealth: "online"}
		r.ApplyLifecycle(now)
		if r.Health != "online" || r.Lifecycle != nil {
			t.Fatalf("legacy runner=%+v", r)
		}
	})
	t.Run("legacy heartbeat after failed upgrade", func(t *testing.T) {
		failedAt := now.Add(-time.Minute)
		failed := Lifecycle{
			LifecycleReport:  LifecycleReport{State: LifecycleStartFailed, Version: "1.4.0", BuildRevision: "new-rev", ErrorCode: "repeated_start"},
			LastTransitionAt: failedAt,
		}
		preUpgrade := Runner{
			Health: "online", ConnectionHealth: "online", LastHeartbeatAt: failedAt.Add(-time.Second),
			Update:    &UpdateObservation{Running: BuildEvidence{Version: "1.2.3", Commit: "old-rev"}, ReceivedAt: failedAt.Add(-time.Second)},
			Lifecycle: &failed,
		}
		preUpgrade.ApplyLifecycleForVersion(now, "1.2.3")
		if preUpgrade.Health != "needs_attention" || preUpgrade.Lifecycle == nil || preUpgrade.Lifecycle.Version != "1.4.0" {
			t.Fatalf("pre-upgrade observation superseded failed lifecycle: %+v", preUpgrade)
		}
		rolledBack := Runner{
			Health: "online", ConnectionHealth: "online", LastHeartbeatAt: now,
			Update:    &UpdateObservation{Running: BuildEvidence{Version: "1.2.3", Commit: "old-rev"}, ReceivedAt: now},
			Lifecycle: &failed,
		}
		rolledBack.ApplyLifecycleForVersion(now, "1.2.3")
		if rolledBack.Health != "online" || rolledBack.ConnectionHealth != "online" || rolledBack.Lifecycle != nil {
			t.Fatalf("legacy rollback inherited failed lifecycle: %+v", rolledBack)
		}
		protocol1 := Runner{
			Health: "online", ConnectionHealth: "online", LastHeartbeatAt: now,
			Lifecycle: &failed,
		}
		protocol1.ApplyLifecycleForVersion(now, "1.2.3")
		if protocol1.Health != "online" || protocol1.ConnectionHealth != "online" || protocol1.Lifecycle != nil {
			t.Fatalf("protocol 1 legacy rollback inherited failed lifecycle: %+v", protocol1)
		}
		staleObservation := Runner{
			Health: "online", ConnectionHealth: "online", LastHeartbeatAt: now,
			Update:    &UpdateObservation{Running: BuildEvidence{Version: "1.2.3", Commit: "old-rev"}, ReceivedAt: failedAt.Add(-time.Second)},
			Lifecycle: &failed,
		}
		staleObservation.ApplyLifecycleForVersion(now, "1.2.3")
		if staleObservation.Health != "online" || staleObservation.ConnectionHealth != "online" || staleObservation.Lifecycle != nil {
			t.Fatalf("stale observation blocked observation-free legacy rollback: %+v", staleObservation)
		}
	})
}
