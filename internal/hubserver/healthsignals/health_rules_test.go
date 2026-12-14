package healthsignals

import (
	"strings"
	"testing"
	"time"
)

func TestHealthRules(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 6, 18, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name      string
		signal    string
		snapshot  Snapshot
		recovered Snapshot
	}{
		{"heartbeat with ranks", "runner_heartbeat_gap", Snapshot{Runners: []Runner{{ID: "runner", Projects: []string{"project"}, Heartbeat: now.Add(-5 * time.Minute)}}}, Snapshot{Runners: []Runner{{ID: "runner", Projects: []string{"project"}, Heartbeat: now}}}},
		{"heartbeat with leases", "runner_heartbeat_gap", Snapshot{Runners: []Runner{{ID: "runner", Leases: 1, Heartbeat: now.Add(-5 * time.Minute)}}}, Snapshot{Runners: []Runner{{ID: "runner", Heartbeat: now.Add(-5 * time.Minute)}}}},
		{"sleeping sprite with active lease", "runner_heartbeat_gap", Snapshot{Runners: []Runner{{ID: "sprite", Projects: []string{"project"}, Leases: 1, Sprite: true, Heartbeat: now.Add(-5 * time.Minute)}}}, Snapshot{Runners: []Runner{{ID: "sprite", Projects: []string{"project"}, Leases: 0, Sprite: true, Heartbeat: now.Add(-5 * time.Minute)}}}},
		{"sleeping sprite with wake failure", "runner_heartbeat_gap", Snapshot{Runners: []Runner{{ID: "sprite", Projects: []string{"project"}, Sprite: true, SpriteWakeFailed: true, Heartbeat: now.Add(-5 * time.Minute)}}}, Snapshot{Runners: []Runner{{ID: "sprite", Projects: []string{"project"}, Sprite: true, Heartbeat: now.Add(-5 * time.Minute)}}}},
		{"remote check queue stalled", "remote_check_queue_stalled", Snapshot{Projects: []Project{{ID: "project", QueuedRemoteChecks: 2, OldestQueuedRemoteCheck: now.Add(-2 * time.Minute)}}}, Snapshot{Projects: []Project{{ID: "project"}}}},
		{"dead man", "dead_man", Snapshot{Projects: []Project{{ID: "project", Candidates: 1, FreeSlots: 1, LastLanding: now.Add(-30 * time.Minute)}}}, Snapshot{Projects: []Project{{ID: "project", Candidates: 1, FreeSlots: 1, LastLanding: now}}}},
		{"dead man without landing history", "dead_man", Snapshot{Projects: []Project{{ID: "project", Candidates: 1, FreeSlots: 1, CandidateSince: now.Add(-30 * time.Minute)}}}, Snapshot{Projects: []Project{{ID: "project", Candidates: 0, FreeSlots: 1, CandidateSince: now.Add(-30 * time.Minute)}}}},
		{"scheduled silent minimum window", "dead_man", Snapshot{Projects: []Project{{ID: "project", Scheduled: ScheduledValidation{LastReport: now.Add(-6 * time.Hour), Cadence: time.Hour}}}}, Snapshot{Projects: []Project{{ID: "project", Scheduled: ScheduledValidation{LastReport: now, LastGreen: now}}}}},
		{"scheduled silent observed cadence", "dead_man", Snapshot{Projects: []Project{{ID: "project", Scheduled: ScheduledValidation{LastReport: now.Add(-12 * time.Hour), Cadence: 6 * time.Hour}}}}, Snapshot{Projects: []Project{{ID: "project", Scheduled: ScheduledValidation{LastReport: now, LastGreen: now, Cadence: 6 * time.Hour}}}}},
		{"scheduled red without a green", "dead_man", Snapshot{Projects: []Project{{ID: "project", Scheduled: ScheduledValidation{FirstReport: now.Add(-24 * time.Hour), LastReport: now, LastFailed: true, Failures: 2}}}}, Snapshot{Projects: []Project{{ID: "project", Scheduled: ScheduledValidation{FirstReport: now.Add(-24 * time.Hour), LastReport: now, LastGreen: now, Failures: 2}}}}},
		{"scheduled red since last green", "dead_man", Snapshot{Projects: []Project{{ID: "project", Scheduled: ScheduledValidation{LastGreen: now.Add(-24 * time.Hour), LastReport: now, LastFailed: true, Failures: 2}}}}, Snapshot{Projects: []Project{{ID: "project", Scheduled: ScheduledValidation{LastGreen: now, LastReport: now, Failures: 2}}}}},
		{"scheduler stale", "scheduler_loop_behind", Snapshot{Projects: []Project{{ID: "project", RefreshAt: now.Add(-5*time.Minute - time.Nanosecond)}}}, Snapshot{Projects: []Project{{ID: "project", RefreshAt: now}}}},
		{"scheduler slow", "scheduler_loop_behind", Snapshot{Projects: []Project{{ID: "project", RefreshAt: now, RefreshDuration: 5*time.Minute + time.Nanosecond}}}, Snapshot{Projects: []Project{{ID: "project", RefreshAt: now, RefreshDuration: time.Second}}}},
		{"all refused", "every_candidate_refused", Snapshot{Projects: []Project{{ID: "project", Candidates: 2, RefusalReasons: []string{"policy_mismatch", "policy_mismatch"}}}}, Snapshot{Projects: []Project{{ID: "project", Candidates: 2, RefusalReasons: []string{"policy_mismatch", "capacity_full"}}}}},
		{"unavailable runner", "every_candidate_refused", Snapshot{Projects: []Project{{ID: "project", Candidates: 2, RefusalReasons: []string{"runner_heartbeat_stale", "runner_heartbeat_stale"}}}}, Snapshot{}},
		{"human question", "unanswered_human_wait", Snapshot{Waits: []Wait{{Item: "item", Project: "project", Since: now.Add(-30*time.Minute - time.Nanosecond), Active: true}}}, Snapshot{Waits: []Wait{{Item: "item", Project: "project", Since: now.Add(-time.Hour)}}}},
		{"unlinked project question", "unanswered_human_wait", Snapshot{Waits: []Wait{{Project: "project", Since: now.Add(-time.Hour), Active: true}}}, Snapshot{Waits: []Wait{{Project: "project", Since: now.Add(-time.Hour)}}}},
		{"current contract wait", "unanswered_human_wait", Snapshot{Waits: []Wait{{Item: "item", Project: "project", Since: now, Active: true, Reason: "Complete required issue sections"}}}, Snapshot{}},
		{"permission wait", "unanswered_human_wait", Snapshot{Waits: []Wait{{Item: "item", Project: "project", Attempt: "attempt", Since: now.Add(-time.Hour), Active: true}}}, Snapshot{Waits: []Wait{{Item: "item", Project: "project", Attempt: "attempt", Since: now, Active: true}}}},
		{"dependency hold", "dependency_hold", Snapshot{Projects: []Project{{ID: "project", FreeSlots: 1, DependencyGated: 3, HeldCount: 1, HeldBlockers: []string{"held"}, HoldSince: now.Add(-time.Hour), LastLanding: now.Add(-30 * time.Minute)}}}, Snapshot{Projects: []Project{{ID: "project", FreeSlots: 1, DependencyGated: 3, HeldCount: 1, HeldBlockers: []string{"held"}, HoldSince: now.Add(-time.Hour), LastLanding: now}}}},
		{"dependency hold without landing history", "dependency_hold", Snapshot{Projects: []Project{{ID: "project", FreeSlots: 1, DependencyGated: 1, HeldCount: 1, HeldBlockers: []string{"held"}, HoldSince: now.Add(-30 * time.Minute)}}}, Snapshot{Projects: []Project{{ID: "project", FreeSlots: 1, DependencyGated: 1, HoldSince: now.Add(-30 * time.Minute)}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := Evaluate(now, test.snapshot)
			if len(got) != 1 || got[0].Signal != test.signal || got[0].Severity != "attention" || got[0].Subject.ID == "" || got[0].NextAction == "" {
				t.Fatalf("findings = %+v", got)
			}
			if len(test.snapshot.Waits) == 1 {
				wait := test.snapshot.Waits[0]
				if !got[0].ConditionSince.Equal(wait.Since) {
					t.Fatalf("wait condition start=%s want=%s", got[0].ConditionSince, wait.Since)
				}
				if wait.Item == "" && (got[0].Subject.Kind != "project" || got[0].Subject.ID != wait.Project) {
					t.Fatalf("unlinked question subject=%+v", got[0].Subject)
				}
			}
			if test.name == "sleeping sprite with wake failure" {
				if got[0].Evidence.Reason != "sprite_wake_failed" {
					t.Fatalf("sprite wake failure evidence = %+v", got[0].Evidence)
				}
			}
			if test.name == "remote check queue stalled" {
				if got[0].Evidence.Counts["queued_remote_checks"] != 2 || got[0].Evidence.Counts["wait_seconds"] != 120 {
					t.Fatalf("remote check queue evidence = %+v", got[0].Evidence)
				}
			}
			if test.name == "all refused" {
				if got[0].Evidence.Reason != "policy_mismatch" || got[0].Summary != "Candidates cannot start work because runners refused every claim." || got[0].NextAction != "The runner operator checks the claim refusal in the runner's logs." {
					t.Fatalf("policy refusal guidance = %+v", got[0])
				}
			}
			if repeat := Evaluate(now.Add(time.Second), test.snapshot); len(repeat) != 1 || repeat[0].Fingerprint != got[0].Fingerprint {
				t.Fatalf("unstable fingerprint: %+v", repeat)
			}
			if recovered := Evaluate(now, test.recovered); len(recovered) != 0 {
				t.Fatalf("recovered findings = %+v", recovered)
			}
		})
	}
	for _, test := range []struct {
		name     string
		snapshot Snapshot
	}{
		{"empty tenant", Snapshot{}},
		{"idle runner", Snapshot{Runners: []Runner{{ID: "runner", Heartbeat: now.Add(-time.Hour)}}}},
		{"sleeping sprite with zero leases", Snapshot{Runners: []Runner{{ID: "sprite", Projects: []string{"project"}, Sprite: true, Heartbeat: now.Add(-time.Hour)}}}},
		{"remote check queue before threshold", Snapshot{Projects: []Project{{ID: "project", QueuedRemoteChecks: 1, OldestQueuedRemoteCheck: now.Add(-2*time.Minute + time.Nanosecond)}}}},
		{"heartbeat before threshold", Snapshot{Runners: []Runner{{ID: "runner", Leases: 1, Heartbeat: now.Add(-5*time.Minute + time.Nanosecond)}}}},
		{"no free slot", Snapshot{Projects: []Project{{ID: "project", Candidates: 1, LastLanding: now.Add(-time.Hour)}}}},
		{"no candidates", Snapshot{Projects: []Project{{ID: "project", FreeSlots: 1, LastLanding: now.Add(-time.Hour)}}}},
		{"scheduled never reported", Snapshot{Projects: []Project{{ID: "project"}}}},
		{"scheduled before minimum window", Snapshot{Projects: []Project{{ID: "project", Scheduled: ScheduledValidation{LastReport: now.Add(-6*time.Hour + time.Nanosecond), Cadence: time.Hour}}}}},
		{"scheduled before observed cadence window", Snapshot{Projects: []Project{{ID: "project", Scheduled: ScheduledValidation{LastReport: now.Add(-12*time.Hour + time.Nanosecond), Cadence: 6 * time.Hour}}}}},
		{"scheduled recently green", Snapshot{Projects: []Project{{ID: "project", Scheduled: ScheduledValidation{LastGreen: now.Add(-24*time.Hour + time.Nanosecond), LastReport: now, LastFailed: true, Failures: 2}}}}},
		{"scheduled only one failure", Snapshot{Projects: []Project{{ID: "project", Scheduled: ScheduledValidation{FirstReport: now.Add(-24 * time.Hour), LastReport: now, LastFailed: true, Failures: 1}}}}},
		{"dead man before threshold", Snapshot{Projects: []Project{{ID: "project", Candidates: 1, FreeSlots: 1, LastLanding: now.Add(-30*time.Minute + time.Nanosecond)}}}},
		{"refresh exact threshold", Snapshot{Projects: []Project{{ID: "project", RefreshAt: now.Add(-5 * time.Minute), RefreshDuration: 5 * time.Minute}}}},
		{"claim in cycle", Snapshot{Projects: []Project{{ID: "project", Candidates: 1, Claims: 1, RefusalReasons: []string{"policy_mismatch"}}}}},
		{"incomplete cycle", Snapshot{Projects: []Project{{ID: "project", Candidates: 2, RefusalReasons: []string{"policy_mismatch"}}}}},
		{"active work fills every runner", Snapshot{Projects: []Project{{ID: "project", Candidates: 2, RefusalReasons: []string{"runner_capacity_full", "runner_capacity_full"}}}}},
		{"saturated project runners with organization room", Snapshot{Projects: []Project{{ID: "project", Candidates: 2, RefusalReasons: []string{"runner_capacity_full", "runner_capacity_full"}}, {ID: "other-project", FreeSlots: 1}}}},
		{"recorded capacity backpressure", Snapshot{Projects: []Project{{ID: "project", Candidates: 2, RefusalReasons: []string{"capacity_full", "capacity_full"}}}}},
		{"missing refusal reason", Snapshot{Projects: []Project{{ID: "project", Candidates: 1, RefusalReasons: []string{""}}}}},
		{"dependency hold with a claimable candidate", Snapshot{Projects: []Project{{ID: "project", Candidates: 1, FreeSlots: 1, DependencyGated: 1, HeldCount: 1, HeldBlockers: []string{"held"}, HoldSince: now.Add(-time.Hour)}}}},
		{"new dependency hold without landing history", Snapshot{Projects: []Project{{ID: "project", FreeSlots: 1, DependencyGated: 1, HeldCount: 1, HeldBlockers: []string{"held"}, HoldSince: now.Add(-30*time.Minute + time.Nanosecond)}}}},
		{"new dependency hold after an old landing", Snapshot{Projects: []Project{{ID: "project", FreeSlots: 1, DependencyGated: 1, HeldCount: 1, HeldBlockers: []string{"held"}, HoldSince: now.Add(-time.Minute), LastLanding: now.Add(-24 * time.Hour)}}}},
		{"dependency hold without free slots", Snapshot{Projects: []Project{{ID: "project", DependencyGated: 1, HeldCount: 1, HeldBlockers: []string{"held"}}}}},
		{"wait exact threshold", Snapshot{Waits: []Wait{{Item: "item", Project: "project", Since: now.Add(-30 * time.Minute), Active: true}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := Evaluate(now, test.snapshot); len(got) != 0 {
				t.Fatalf("findings = %+v", got)
			}
		})
	}
}

func TestHealthEvidenceBound(t *testing.T) {
	t.Parallel()
	events := make([]string, EvidenceLimit+5)
	for i := range events {
		events[i] = strings.Repeat("e", 10)
	}
	got := NewFinding("signal", "instance", "runner", "runner", "summary", "action", []string{"project"}, Evidence{EventIDs: events, AttemptIDs: events})
	if len(got.Evidence.EventIDs) != EvidenceLimit || len(got.Evidence.AttemptIDs) != EvidenceLimit {
		t.Fatalf("unbounded evidence: %+v", got.Evidence)
	}
	events[0] = "changed"
	if got.Evidence.EventIDs[0] == "changed" {
		t.Fatal("finding aliases snapshot evidence")
	}
}
