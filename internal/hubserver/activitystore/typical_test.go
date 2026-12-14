package activitystore

import (
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestEligibleForTypicalRollups(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	sevenDaysAgo := now.Add(-TypicalWindowDays * 24 * time.Hour)
	for _, tt := range []struct {
		name      string
		from, to  time.Time
		runnerID  string
		principal string
		want      bool
	}{
		{name: "default 7d window ending at now", from: sevenDaysAgo, to: now, want: true},
		{name: "default 7d window with tiny clock drift", from: sevenDaysAgo.Add(-10 * time.Second), to: now.Add(-10 * time.Second), want: true},
		{name: "runner filter disables project-wide rollup", from: sevenDaysAgo, to: now, runnerID: "runner_a", want: false},
		{name: "reporter principal disables project-wide rollup", from: sevenDaysAgo, to: now, principal: "user_1", want: false},
		{name: "non-7d window disables rollup", from: now.Add(-24 * time.Hour), to: now, want: false},
		{name: "historical window ending earlier disables rollup", from: sevenDaysAgo.Add(-2 * time.Hour), to: now.Add(-2 * time.Hour), want: false},
		{name: "future window rejected", from: sevenDaysAgo.Add(time.Minute), to: now.Add(time.Minute), want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := EligibleForTypicalRollups(tt.from, tt.to, now, tt.runnerID, tt.principal); got != tt.want {
				t.Fatalf("EligibleForTypicalRollups = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestHasFreshTypicalRollups(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	fresh := now.Add(-5 * time.Minute)
	stale := now.Add(-TypicalRollupMaxAge - time.Second)
	p1, p2 := tracker.ProjectID("prj_a"), tracker.ProjectID("prj_b")

	for _, tt := range []struct {
		name     string
		rows     []IssueTypicalRow
		projects []tracker.ProjectID
		want     bool
	}{
		{
			name:     "all projects have fresh total rows",
			rows:     []IssueTypicalRow{{ProjectID: p1, LaneName: "", RefreshedAt: fresh}, {ProjectID: p1, LaneName: "Build", RefreshedAt: fresh}, {ProjectID: p2, LaneName: "", SampleCount: 0, RefreshedAt: fresh}},
			projects: []tracker.ProjectID{p1, p2},
			want:     true,
		},
		{
			name:     "missing project forces fallback",
			rows:     []IssueTypicalRow{{ProjectID: p1, LaneName: "", RefreshedAt: fresh}},
			projects: []tracker.ProjectID{p1, p2},
			want:     false,
		},
		{
			name:     "stale project forces fallback",
			rows:     []IssueTypicalRow{{ProjectID: p1, LaneName: "", RefreshedAt: fresh}, {ProjectID: p2, LaneName: "", RefreshedAt: stale}},
			projects: []tracker.ProjectID{p1, p2},
			want:     false,
		},
		{
			name:     "lane row without total coverage marker is not fresh",
			rows:     []IssueTypicalRow{{ProjectID: p1, LaneName: "Build", RefreshedAt: fresh}},
			projects: []tracker.ProjectID{p1},
			want:     false,
		},
		{
			name:     "empty project list returns false",
			rows:     nil,
			projects: nil,
			want:     false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := HasFreshTypicalRollups(tt.rows, tt.projects, now); got != tt.want {
				t.Fatalf("HasFreshTypicalRollups = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestIssueFetchLimit(t *testing.T) {
	if got := IssueFetchLimit(1000, 50, false); got != 1000 {
		t.Fatalf("without rollups = %d, want 1000", got)
	}
	if got := IssueFetchLimit(1000, 50, true); got != 100 {
		t.Fatalf("with rollups = %d, want 100", got)
	}
	if got := IssueFetchLimit(1000, 600, true); got != 1000 {
		t.Fatalf("capped at population limit = %d, want 1000", got)
	}
}
