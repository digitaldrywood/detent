package githubimport

import (
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestValidateNativeGitHubScopeSanitizesInvalidEntries(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	neg := int64(-5)
	pos := int64(10)
	sub := int64(1)
	validKey := tracker.NativeGitHubKey{
		Stage:          "merging",
		Step:           "land",
		EndpointFamily: "pull requests",
		Outcome:        "200",
	}
	scope := &tracker.NativeGitHubScope{
		Scope:            "native_landing",
		StartedAt:        now.Add(-time.Second),
		ObservedAt:       now,
		CountsDropped:    -2,
		TimingsDropped:   -1,
		WallElapsedNS:    &neg,
		SubStepElapsedNS: &sub,
		RESTCounts: []tracker.NativeGitHubCount{
			{NativeGitHubKey: validKey, Count: 3},
			{NativeGitHubKey: tracker.NativeGitHubKey{Stage: "invalid"}, Count: -1},
		},
		Timings: []tracker.NativeGitHubTiming{
			{
				NativeGitHubKey: validKey,
				Protocol:        "rest",
				Boundary:        "http_transport",
				AttemptCount:    1,
				TimedCount:      1,
				FirstObservedAt: now.Add(-time.Second),
				LastObservedAt:  now,
				ElapsedSumNS:    &pos,
				ElapsedMaxNS:    &pos,
			},
			{
				NativeGitHubKey: validKey,
				Protocol:        "invalid",
				AttemptCount:    0,
			},
		},
	}
	if err := ValidateNativeGitHubScope(scope); err != nil {
		t.Fatalf("ValidateNativeGitHubScope error = %v", err)
	}
	if scope.WallElapsedNS != nil || scope.SubStepElapsedNS != nil {
		t.Fatalf("WallElapsedNS/SubStepElapsedNS = (%v, %v), want (nil, nil)", scope.WallElapsedNS, scope.SubStepElapsedNS)
	}
	if len(scope.RESTCounts) != 1 || scope.CountsDropped != 1 {
		t.Fatalf("RESTCounts = %+v (dropped=%d), want 1 valid and dropped=1", scope.RESTCounts, scope.CountsDropped)
	}
	if len(scope.Timings) != 1 || scope.TimingsDropped != 1 {
		t.Fatalf("Timings = %+v (dropped=%d), want 1 valid and dropped=1", scope.Timings, scope.TimingsDropped)
	}
	if err := ValidateNativeGitHubScope(&tracker.NativeGitHubScope{Scope: "sentinel-private"}); err == nil {
		t.Fatal("ValidateNativeGitHubScope accepted invalid top-level scope")
	}
}
