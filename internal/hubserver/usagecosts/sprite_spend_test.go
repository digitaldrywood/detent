package usagecosts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestBuildSpriteSpendReportWindowsAndCoverage(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 3, 18, 14, 30, 0, 0, time.UTC) // Wednesday 14:30 UTC (mid-hour)
	mondayMidnight := time.Date(2026, 3, 16, 0, 0, 0, 0, time.UTC)

	makeObs := func(observedAt time.Time, project, resource, metric string, from, to time.Time, micros *int64, basis, coverage string, freshUntil time.Time) AttributedObservation {
		q := 1.0
		unit := "GB-hour"
		if metric == "cpu" {
			unit = "CPU-hour"
		}
		var rate *int64
		if micros != nil {
			r := *micros
			rate = &r
		}
		return AttributedObservation{
			ProjectID: project,
			Observation: Observation{
				Provider:        "fly_sprites",
				ProviderAccount: "acct_1",
				ResourceID:      resource,
				Bucket:          SpriteBucket,
				Metric:          metric,
				SourceID:        resource + ":" + metric + ":" + from.Format(time.RFC3339),
				Revision:        1,
				From:            from,
				To:              to,
				Quantity:        &q,
				Unit:            unit,
				QuantityBasis:   "provider_reported",
				AmountMicros:    micros,
				Currency:        "USD",
				Basis:           basis,
				UnitPriceMicros: rate,
				RateSource:      "fly_published",
				RateEffectiveAt: from,
				EvidenceSource:  "fly_usage_api",
				ObservedAt:      observedAt,
				FreshUntil:      freshUntil,
				Coverage:        coverage,
			},
		}
	}

	int64Ptr := func(v int64) *int64 { return &v }

	// Build a complete 24h observation set across all 4 Sprite metrics for one sprite.
	complete24hObs := make([]AttributedObservation, 0, 4)
	short23h30mObs := make([]AttributedObservation, 0, 4)
	for _, m := range SpriteMetrics() {
		complete24hObs = append(complete24hObs, makeObs(now, "prj_a", "spr_1", m, now.Add(-24*time.Hour), now, int64Ptr(25_000), "provider_billed", "complete", now.Add(time.Hour)))
		short23h30mObs = append(short23h30mObs, makeObs(now, "prj_a", "spr_1", m, now.Add(-23*time.Hour-30*time.Minute), now, int64Ptr(25_000), "provider_billed", "complete", now.Add(time.Hour)))
	}

	// Build fixed charges placed just outside ([L-10m, L)) and just inside ([L, L+10m))
	// each of the four trailing lower bounds relative to a given generated_at instant.
	makeBoundaryObs := func(at time.Time) []AttributedObservation {
		bounds := []struct {
			name        string
			lower       time.Time
			outsideCost int64
			insideCost  int64
		}{
			{name: "24h", lower: at.Add(-24 * time.Hour), outsideCost: 1_000, insideCost: 2_000},
			{name: "7d", lower: at.AddDate(0, 0, -7), outsideCost: 4_000, insideCost: 8_000},
			{name: "30d", lower: at.AddDate(0, 0, -30), outsideCost: 16_000, insideCost: 32_000},
			{name: "12w", lower: at.AddDate(0, 0, -12*7), outsideCost: 64_000, insideCost: 128_000},
		}
		out := make([]AttributedObservation, 0, len(bounds)*2)
		for _, b := range bounds {
			out = append(out,
				makeObs(at, "prj_a", "spr_"+b.name+"_out", "cpu", b.lower.Add(-10*time.Minute), b.lower, int64Ptr(b.outsideCost), "provider_billed", "complete", at.Add(time.Hour)),
				makeObs(at, "prj_a", "spr_"+b.name+"_in", "cpu", b.lower, b.lower.Add(10*time.Minute), int64Ptr(b.insideCost), "provider_billed", "complete", at.Add(time.Hour)),
			)
		}
		return out
	}

	// Build a multi-project, cross-boundary dataset:
	// - prj_a: 3 hours spanning 11:00..14:00 UTC today (100_000 micros)
	// - prj_b: 2 days ago (50_000 micros) + 3 weeks ago (75_000 micros)
	// - non-sprite observation in runner_api (must be ignored)
	multiObs := []AttributedObservation{
		makeObs(now, "prj_a", "spr_a", "cpu", time.Date(2026, 3, 18, 11, 0, 0, 0, time.UTC), time.Date(2026, 3, 18, 14, 0, 0, 0, time.UTC), int64Ptr(100_000), "provider_billed", "complete", now.Add(time.Hour)),
		makeObs(now, "prj_b", "spr_b", "ram", time.Date(2026, 3, 16, 10, 0, 0, 0, time.UTC), time.Date(2026, 3, 16, 12, 0, 0, 0, time.UTC), int64Ptr(50_000), "estimated", "complete", now.Add(time.Hour)),
		makeObs(now, "prj_b", "spr_b", "storage_hot", time.Date(2026, 2, 25, 0, 0, 0, 0, time.UTC), time.Date(2026, 2, 26, 0, 0, 0, 0, time.UTC), int64Ptr(75_000), "provider_billed", "complete", now.Add(time.Hour)),
		{
			ProjectID: "prj_a",
			Observation: Observation{
				Provider:        "openai",
				ProviderAccount: "acct_1",
				ResourceID:      "att_1",
				Bucket:          RunnerBucket,
				Metric:          "tokens",
				From:            time.Date(2026, 3, 18, 12, 0, 0, 0, time.UTC),
				To:              time.Date(2026, 3, 18, 13, 0, 0, 0, time.UTC),
				AmountMicros:    int64Ptr(999_999),
				Currency:        "USD",
				Basis:           "estimated",
				Coverage:        "complete",
				FreshUntil:      now.Add(time.Hour),
			},
		},
	}

	staleAndUnknownObs := []AttributedObservation{
		makeObs(now, "prj_a", "spr_a", "cpu", time.Date(2026, 3, 18, 12, 0, 0, 0, time.UTC), time.Date(2026, 3, 18, 13, 0, 0, 0, time.UTC), nil, "unknown", "partial", now.Add(-time.Minute)),
	}

	tests := []struct {
		name              string
		now               time.Time
		window            string
		obs               []AttributedObservation
		resources         []Resource
		wantErr           bool
		wantWindowCount   int
		wantBuckets       map[string]int
		wantKnown         map[string]*int64
		wantCoverage      map[string]string
		wantUnavailable   map[string][]string
		wantByProject     map[string]map[string]int64
		wantConfiguredCnt int
	}{
		{
			name:              "empty org with no sprites configured",
			window:            "all",
			wantWindowCount:   4,
			wantBuckets:       map[string]int{"24h": 24, "7d": 7, "30d": 30, "12w": 12},
			wantKnown:         map[string]*int64{"24h": nil, "7d": nil, "30d": nil, "12w": nil},
			wantCoverage:      map[string]string{"24h": "unknown", "7d": "unknown", "30d": "unknown", "12w": "unknown"},
			wantUnavailable:   map[string][]string{"24h": {"no_sprite_usage_recorded"}, "7d": {"no_sprite_usage_recorded"}, "30d": {"no_sprite_usage_recorded"}, "12w": {"no_sprite_usage_recorded"}},
			wantConfiguredCnt: 0,
		},
		{
			name:              "configured sprite with no usage records",
			window:            "24h",
			resources:         []Resource{{ProjectID: "prj_a", Provider: "fly_sprites", ProviderAccount: "acct_1", ResourceName: "worker-1"}},
			wantWindowCount:   1,
			wantBuckets:       map[string]int{"24h": 24},
			wantKnown:         map[string]*int64{"24h": nil},
			wantCoverage:      map[string]string{"24h": "unknown"},
			wantUnavailable:   map[string][]string{"24h": {"sprite_usage_missing"}},
			wantConfiguredCnt: 1,
		},
		{
			name:            "complete 24h coverage across all 4 sprite metrics",
			window:          "24h",
			obs:             complete24hObs,
			wantWindowCount: 1,
			wantBuckets:     map[string]int{"24h": 24},
			wantKnown:       map[string]*int64{"24h": int64Ptr(100_000)},
			wantCoverage:    map[string]string{"24h": "complete"},
			wantUnavailable: map[string][]string{"24h": {}},
			wantByProject:   map[string]map[string]int64{"24h": {"prj_a": 100_000}},
		},
		{
			name:            "short 23h30m coverage is partial not complete",
			window:          "24h",
			obs:             short23h30mObs,
			wantWindowCount: 1,
			wantBuckets:     map[string]int{"24h": 24},
			wantKnown:       map[string]*int64{"24h": int64Ptr(100_000)},
			wantCoverage:    map[string]string{"24h": "partial"},
			wantUnavailable: map[string][]string{"24h": {"sprite_coverage_gaps"}},
			wantByProject:   map[string]map[string]int64{"24h": {"prj_a": 100_000}},
		},
		{
			name:            "mid-hour trailing lower bounds include charges just inside and exclude charges just outside",
			now:             now,
			window:          "all",
			obs:             makeBoundaryObs(now),
			wantWindowCount: 4,
			wantBuckets:     map[string]int{"24h": 24, "7d": 7, "30d": 30, "12w": 12},
			wantKnown: map[string]*int64{
				"24h": int64Ptr(2_000),
				"7d":  int64Ptr(11_000),
				"30d": int64Ptr(47_000),
				"12w": int64Ptr(191_000),
			},
			wantCoverage: map[string]string{"24h": "partial", "7d": "partial", "30d": "partial", "12w": "partial"},
		},
		{
			name:            "exact Monday midnight trailing lower bounds include full 12 elapsed weeks",
			now:             mondayMidnight,
			window:          "all",
			obs:             makeBoundaryObs(mondayMidnight),
			wantWindowCount: 4,
			wantBuckets:     map[string]int{"24h": 24, "7d": 7, "30d": 30, "12w": 12},
			wantKnown: map[string]*int64{
				"24h": int64Ptr(2_000),
				"7d":  int64Ptr(11_000),
				"30d": int64Ptr(47_000),
				"12w": int64Ptr(191_000),
			},
			wantCoverage: map[string]string{"24h": "partial", "7d": "partial", "30d": "partial", "12w": "partial"},
		},
		{
			name:            "multi-project totals across 24h, 7d, 30d, and 12w without double counting",
			window:          "all",
			obs:             multiObs,
			wantWindowCount: 4,
			wantBuckets:     map[string]int{"24h": 24, "7d": 7, "30d": 30, "12w": 12},
			wantKnown: map[string]*int64{
				"24h": int64Ptr(100_000),
				"7d":  int64Ptr(150_000),
				"30d": int64Ptr(225_000),
				"12w": int64Ptr(225_000),
			},
			wantCoverage: map[string]string{"24h": "partial", "7d": "partial", "30d": "partial", "12w": "partial"},
			wantByProject: map[string]map[string]int64{
				"24h": {"prj_a": 100_000},
				"7d":  {"prj_a": 100_000, "prj_b": 50_000},
				"30d": {"prj_a": 100_000, "prj_b": 125_000},
				"12w": {"prj_a": 100_000, "prj_b": 125_000},
			},
		},
		{
			name:            "stale and unknown observations report partial coverage with reasons",
			window:          "24h",
			obs:             staleAndUnknownObs,
			wantWindowCount: 1,
			wantBuckets:     map[string]int{"24h": 24},
			wantKnown:       map[string]*int64{"24h": nil},
			wantCoverage:    map[string]string{"24h": "partial"},
			wantUnavailable: map[string][]string{"24h": {"sprite_coverage_gaps", "unknown_cost_observations", "stale_observations"}},
		},
		{
			name:    "invalid window rejected",
			window:  "90d",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caseNow := tt.now
			if caseNow.IsZero() {
				caseNow = now
			}
			report, err := BuildSpriteSpendReport("org_example", "organization", "", tt.window, caseNow, tt.obs, tt.resources)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("BuildSpriteSpendReport() error = %v", err)
			}
			if report.Timezone != "UTC" {
				t.Fatalf("timezone = %q, want UTC", report.Timezone)
			}
			if report.ConfiguredSprites != tt.wantConfiguredCnt {
				t.Fatalf("configured_sprites = %d, want %d", report.ConfiguredSprites, tt.wantConfiguredCnt)
			}
			if len(report.Windows) != tt.wantWindowCount {
				t.Fatalf("len(windows) = %d, want %d", len(report.Windows), tt.wantWindowCount)
			}
			for _, win := range report.Windows {
				if wantB := tt.wantBuckets[win.Window]; len(win.Buckets) != wantB {
					t.Fatalf("window %s buckets = %d, want %d", win.Window, len(win.Buckets), wantB)
				}
				switch win.Window {
				case "24h":
					if !win.Period.To.Equal(caseNow) || !win.Period.From.Equal(caseNow.Add(-24*time.Hour)) {
						t.Fatalf("24h period = [%s, %s), want [%s, %s)", win.Period.From, win.Period.To, caseNow.Add(-24*time.Hour), caseNow)
					}
				case "7d":
					if !win.Period.To.Equal(caseNow) || !win.Period.From.Equal(caseNow.AddDate(0, 0, -7)) {
						t.Fatalf("7d period = [%s, %s), want [%s, %s)", win.Period.From, win.Period.To, caseNow.AddDate(0, 0, -7), caseNow)
					}
				case "30d":
					if !win.Period.To.Equal(caseNow) || !win.Period.From.Equal(caseNow.AddDate(0, 0, -30)) {
						t.Fatalf("30d period = [%s, %s), want [%s, %s)", win.Period.From, win.Period.To, caseNow.AddDate(0, 0, -30), caseNow)
					}
				case "12w":
					if !win.Period.To.Equal(caseNow) || !win.Period.From.Equal(caseNow.AddDate(0, 0, -12*7)) {
						t.Fatalf("12w period = [%s, %s), want [%s, %s)", win.Period.From, win.Period.To, caseNow.AddDate(0, 0, -12*7), caseNow)
					}
				}
				wantK := tt.wantKnown[win.Window]
				if (wantK == nil) != (win.KnownMicros == nil) || (wantK != nil && *wantK != *win.KnownMicros) {
					t.Fatalf("window %s known_micros = %v, want %v", win.Window, win.KnownMicros, wantK)
				}
				if win.KnownMicros != nil {
					var bucketSum int64
					for _, b := range win.Buckets {
						if b.KnownMicros != nil {
							bucketSum += *b.KnownMicros
						}
					}
					if bucketSum != *win.KnownMicros {
						t.Fatalf("window %s bucket sum %d != window total %d", win.Window, bucketSum, *win.KnownMicros)
					}
					var projectSum int64
					for _, p := range win.ByProject {
						if p.KnownMicros != nil {
							projectSum += *p.KnownMicros
						}
					}
					if projectSum != *win.KnownMicros {
						t.Fatalf("window %s project breakdown sum %d != org total %d", win.Window, projectSum, *win.KnownMicros)
					}
				}
				if wantCov := tt.wantCoverage[win.Window]; wantCov != "" && win.Coverage != wantCov {
					t.Fatalf("window %s coverage = %q, want %q", win.Window, win.Coverage, wantCov)
				}
				if wantUnavail, ok := tt.wantUnavailable[win.Window]; ok {
					if !slices.Equal(win.Unavailable, wantUnavail) {
						t.Fatalf("window %s unavailable = %v, want %v", win.Window, win.Unavailable, wantUnavail)
					}
				}
				if wantProjects, ok := tt.wantByProject[win.Window]; ok {
					if len(win.ByProject) != len(wantProjects) {
						t.Fatalf("window %s by_project len = %d, want %d", win.Window, len(win.ByProject), len(wantProjects))
					}
					for _, proj := range win.ByProject {
						if proj.KnownMicros == nil || *proj.KnownMicros != wantProjects[proj.ProjectID] {
							t.Fatalf("window %s project %s known_micros = %v, want %d", win.Window, proj.ProjectID, proj.KnownMicros, wantProjects[proj.ProjectID])
						}
					}
				}
			}
		})
	}
}

func TestBuildSpriteSpendReportBucketAllocationAndUTCBoundaries(t *testing.T) {
	t.Parallel()
	// Non-UTC local clock: 2026-03-18 08:30:00 -0600 == 2026-03-18 14:30:00 UTC (Wednesday).
	denver := time.FixedZone("America/Denver", -6*3600)
	nowLocal := time.Date(2026, 3, 18, 8, 30, 0, 0, denver)
	nowUTC := nowLocal.UTC()

	int64Ptr := func(v int64) *int64 { return &v }
	makeObs := func(project, metric string, from, to time.Time, micros int64, basis string) AttributedObservation {
		q := 1.0
		r := micros
		return AttributedObservation{
			ProjectID: project,
			Observation: Observation{
				Provider:        "fly_sprites",
				ProviderAccount: "acct_1",
				ResourceID:      "spr_boundary",
				Bucket:          SpriteBucket,
				Metric:          metric,
				SourceID:        metric + ":" + from.UTC().Format(time.RFC3339),
				Revision:        1,
				From:            from,
				To:              to,
				Quantity:        &q,
				Unit:            "CPU-hour",
				QuantityBasis:   "provider_reported",
				AmountMicros:    int64Ptr(micros),
				Currency:        "USD",
				Basis:           basis,
				UnitPriceMicros: &r,
				RateSource:      "fly_published",
				RateEffectiveAt: from,
				EvidenceSource:  "fly_usage_api",
				ObservedAt:      nowUTC,
				FreshUntil:      nowUTC.Add(time.Hour),
				Coverage:        "complete",
			},
		}
	}

	tests := []struct {
		name           string
		window         string
		obs            []AttributedObservation
		wantBuckets    map[time.Time]int64
		wantProratedAt []time.Time
	}{
		{
			name:   "hourly 3h span splits across trailing UTC hour buckets anchored to generated_at",
			window: SpriteSpendWindow24h,
			obs: []AttributedObservation{
				makeObs("prj_a", "cpu", time.Date(2026, 3, 18, 11, 0, 0, 0, time.UTC), time.Date(2026, 3, 18, 14, 0, 0, 0, time.UTC), 100_000, "provider_billed"),
			},
			wantBuckets: map[time.Time]int64{
				time.Date(2026, 3, 18, 10, 30, 0, 0, time.UTC): 16_666,
				time.Date(2026, 3, 18, 11, 30, 0, 0, time.UTC): 33_334,
				time.Date(2026, 3, 18, 12, 30, 0, 0, time.UTC): 33_333,
				time.Date(2026, 3, 18, 13, 30, 0, 0, time.UTC): 16_667,
			},
			wantProratedAt: []time.Time{
				time.Date(2026, 3, 18, 10, 30, 0, 0, time.UTC),
				time.Date(2026, 3, 18, 11, 30, 0, 0, time.UTC),
				time.Date(2026, 3, 18, 12, 30, 0, 0, time.UTC),
				time.Date(2026, 3, 18, 13, 30, 0, 0, time.UTC),
			},
		},
		{
			name:   "span crossing trailing daily boundary splits evenly across two daily buckets",
			window: SpriteSpendWindow7d,
			obs: []AttributedObservation{
				makeObs("prj_a", "ram", time.Date(2026, 3, 17, 12, 30, 0, 0, time.UTC), time.Date(2026, 3, 17, 16, 30, 0, 0, time.UTC), 40_000, "provider_billed"),
			},
			wantBuckets: map[time.Time]int64{
				time.Date(2026, 3, 16, 14, 30, 0, 0, time.UTC): 20_000,
				time.Date(2026, 3, 17, 14, 30, 0, 0, time.UTC): 20_000,
			},
			wantProratedAt: []time.Time{
				time.Date(2026, 3, 16, 14, 30, 0, 0, time.UTC),
				time.Date(2026, 3, 17, 14, 30, 0, 0, time.UTC),
			},
		},
		{
			name:   "span crossing trailing weekly boundary splits across prior and current weeks",
			window: SpriteSpendWindow12w,
			obs: []AttributedObservation{
				makeObs("prj_a", "storage_hot", time.Date(2026, 3, 10, 14, 30, 0, 0, time.UTC), time.Date(2026, 3, 12, 14, 30, 0, 0, time.UTC), 60_000, "estimated"),
			},
			wantBuckets: map[time.Time]int64{
				time.Date(2026, 3, 4, 14, 30, 0, 0, time.UTC):  30_000,
				time.Date(2026, 3, 11, 14, 30, 0, 0, time.UTC): 30_000,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report, err := BuildSpriteSpendReport("org_example", "organization", "", tt.window, nowLocal, tt.obs, nil)
			if err != nil {
				t.Fatalf("BuildSpriteSpendReport() error = %v", err)
			}
			if report.Timezone != "UTC" || !report.GeneratedAt.Equal(nowUTC) {
				t.Fatalf("generated_at/timezone = %s / %q, want %s / UTC", report.GeneratedAt, report.Timezone, nowUTC)
			}
			win := report.Windows[0]
			matched := 0
			for _, b := range win.Buckets {
				want, expected := tt.wantBuckets[b.From]
				if !expected {
					if b.KnownMicros != nil {
						t.Fatalf("bucket %s unexpectedly received %d micros", b.From, *b.KnownMicros)
					}
					continue
				}
				matched++
				if b.KnownMicros == nil || *b.KnownMicros != want {
					t.Fatalf("bucket %s known_micros = %v, want %d", b.From, b.KnownMicros, want)
				}
				if slices.ContainsFunc(tt.wantProratedAt, func(ts time.Time) bool { return ts.Equal(b.From) }) {
					if b.BilledMicros != nil || b.EstimatedMicros == nil || *b.EstimatedMicros != want {
						t.Fatalf("prorated bucket %s should be estimated=%d billed=nil, got est=%v billed=%v", b.From, want, b.EstimatedMicros, b.BilledMicros)
					}
				}
			}
			if matched != len(tt.wantBuckets) {
				t.Fatalf("matched %d expected buckets, want %d", matched, len(tt.wantBuckets))
			}
		})
	}

	t.Run("unavailable fallback report marks all windows unknown with reason", func(t *testing.T) {
		report, err := UnavailableSpriteSpendReport("org_example", "organization", "", SpriteSpendWindowAll, nowLocal, "sprite_population_exceeded")
		if err != nil {
			t.Fatalf("UnavailableSpriteSpendReport() error = %v", err)
		}
		if len(report.Windows) != 4 || report.Timezone != "UTC" {
			t.Fatalf("unexpected unavailable report: %+v", report)
		}
		for _, win := range report.Windows {
			if win.HasData || win.Coverage != "unknown" || !slices.Equal(win.Unavailable, []string{"sprite_population_exceeded"}) {
				t.Fatalf("window %s = %+v, want unknown/sprite_population_exceeded", win.Window, win)
			}
		}
	})
}

func TestPostgresSpriteSpendMultiTenantAndProjects(t *testing.T) {
	repo := hubtest.Repository(t)
	objects := &memoryRunDetails{}
	now := time.Date(2026, 3, 18, 14, 30, 0, 0, time.UTC)
	recentFrom := time.Date(2026, 3, 18, 12, 0, 0, 0, time.UTC)
	recentTo := time.Date(2026, 3, 18, 13, 0, 0, 0, time.UTC)
	olderFrom := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	olderTo := time.Date(2026, 3, 10, 2, 0, 0, 0, time.UTC)

	seedOrg := func(org tracker.OrganizationID, alphaCost, betaCost int64) {
		t.Helper()
		err := repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
			if err := w.CreateAccessOrganization(t.Context(), accessstore.Organization{OrganizationID: org, Name: string(org), CreatedAt: olderFrom}); err != nil {
				return err
			}
			for _, prj := range []tracker.ProjectID{"prj_alpha", "prj_beta"} {
				if _, err := w.CreateProject(t.Context(), corestore.Project{OrganizationID: org, ID: prj, Name: string(prj), Profile: "native"}); err != nil {
					return err
				}
			}
			for _, entry := range []struct {
				project tracker.ProjectID
				from    time.Time
				to      time.Time
				rate    int64
				source  string
			}{
				{project: "prj_alpha", from: recentFrom, to: recentTo, rate: alphaCost, source: "alpha-recent"},
				{project: "prj_beta", from: olderFrom, to: olderTo, rate: betaCost, source: "beta-older"},
			} {
				obs := costTestObservation("cpu", entry.from, entry.to)
				obs.SourceID = entry.source
				obs.ResourceID = string(entry.project) + "-sprite"
				q := 1.0
				obs.Quantity = &q
				r := entry.rate
				obs.UnitPriceMicros = &r
				obs.AmountMicros = nil
				obs.ObservedAt = now
				obs.FreshUntil = now.Add(time.Hour)
				if err := Normalize(&obs, now); err != nil {
					return err
				}
				raw, err := json.Marshal(obs)
				if err != nil {
					return err
				}
				ref, err := objects.StoreDetail(t.Context(), string(org), raw)
				if err != nil {
					return err
				}
				if _, err := w.RecordBillingCost(t.Context(), billingstore.CostObservation{
					OrganizationID: org,
					ProjectID:      entry.project,
					Observation:    obs,
					Reference:      billingstore.AuditReferenceFromArchive(ref),
					ReceivedAt:     now,
				}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	seedOrg("org_first", 30_000, 70_000)
	seedOrg("org_second", 120_000, 80_000)

	svc := New(Deps{Repository: repo, Details: objects})
	for _, tc := range []struct {
		org          string
		want24h      int64
		want30d      int64
		wantAlpha30d int64
		wantBeta30d  int64
	}{
		{org: "org_first", want24h: 30_000, want30d: 100_000, wantAlpha30d: 30_000, wantBeta30d: 70_000},
		{org: "org_second", want24h: 120_000, want30d: 200_000, wantAlpha30d: 120_000, wantBeta30d: 80_000},
	} {
		orgReport, err := svc.SpriteSpend(t.Context(), tc.org, "organization", "", SpriteSpendWindowAll, nil, now)
		if err != nil {
			t.Fatalf("%s org SpriteSpend() error = %v", tc.org, err)
		}
		if len(orgReport.Windows) != 4 {
			t.Fatalf("%s windows = %d, want 4", tc.org, len(orgReport.Windows))
		}
		if orgReport.Windows[0].KnownMicros == nil || *orgReport.Windows[0].KnownMicros != tc.want24h {
			t.Fatalf("%s 24h known = %v, want %d", tc.org, orgReport.Windows[0].KnownMicros, tc.want24h)
		}
		if orgReport.Windows[2].KnownMicros == nil || *orgReport.Windows[2].KnownMicros != tc.want30d {
			t.Fatalf("%s 30d known = %v, want %d", tc.org, orgReport.Windows[2].KnownMicros, tc.want30d)
		}
		if len(orgReport.Windows[2].ByProject) != 2 {
			t.Fatalf("%s 30d by_project = %+v", tc.org, orgReport.Windows[2].ByProject)
		}
		alphaReport, err := svc.SpriteSpend(t.Context(), tc.org, "project", "prj_alpha", SpriteSpendWindow30d, []string{"prj_alpha"}, now)
		if err != nil {
			t.Fatalf("%s prj_alpha SpriteSpend() error = %v", tc.org, err)
		}
		if len(alphaReport.Windows) != 1 || alphaReport.Windows[0].KnownMicros == nil || *alphaReport.Windows[0].KnownMicros != tc.wantAlpha30d {
			t.Fatalf("%s prj_alpha 30d = %+v, want %d", tc.org, alphaReport.Windows, tc.wantAlpha30d)
		}
		betaReport, err := svc.SpriteSpend(t.Context(), tc.org, "project", "prj_beta", SpriteSpendWindow30d, []string{"prj_beta"}, now)
		if err != nil {
			t.Fatalf("%s prj_beta SpriteSpend() error = %v", tc.org, err)
		}
		if len(betaReport.Windows) != 1 || betaReport.Windows[0].KnownMicros == nil || *betaReport.Windows[0].KnownMicros != tc.wantBeta30d {
			t.Fatalf("%s prj_beta 30d = %+v, want %d", tc.org, betaReport.Windows, tc.wantBeta30d)
		}
	}
}

type fakeSpriteCostRepo struct {
	tenantstore.Repository
	read func(billingstore.MonthlyCostQuery) (billingstore.SpriteCostSnapshot, error)
}

func (f fakeSpriteCostRepo) ReadTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(fakeSpriteCostReader{read: f.read})
}

type fakeSpriteCostReader struct {
	tenantstore.Reader
	read func(billingstore.MonthlyCostQuery) (billingstore.SpriteCostSnapshot, error)
}

func (f fakeSpriteCostReader) ReadSpriteCosts(_ context.Context, q billingstore.MonthlyCostQuery) (billingstore.SpriteCostSnapshot, error) {
	return f.read(q)
}

func TestSpriteSpendPopulationExceededFallback(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 3, 18, 14, 30, 0, 0, time.UTC)
	from := time.Date(2026, 3, 18, 12, 0, 0, 0, time.UTC)
	to := time.Date(2026, 3, 18, 13, 0, 0, 0, time.UTC)

	obs := costTestObservation("cpu", from, to)
	obs.SourceID = "fallback-cpu"
	obs.ResourceID = "spr_1"
	q := 1.0
	rate := int64(42_000)
	obs.Quantity = &q
	obs.UnitPriceMicros = &rate
	obs.AmountMicros = nil
	obs.ObservedAt = now
	obs.FreshUntil = now.Add(time.Hour)
	if err := Normalize(&obs, now); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(obs)
	if err != nil {
		t.Fatal(err)
	}
	objects := &memoryRunDetails{}
	ref, err := objects.StoreDetail(t.Context(), "org_example", raw)
	if err != nil {
		t.Fatal(err)
	}
	var identity []byte
	for _, value := range []string{obs.Provider, obs.ProviderAccount, obs.SourceID, obs.From.UTC().Format(TimeLayout), obs.To.UTC().Format(TimeLayout)} {
		identity = strconv.AppendInt(identity, int64(len(value)), 10)
		identity = append(identity, ':')
		identity = append(identity, value...)
	}
	sum := sha256.Sum256(identity)
	snapshot := billingstore.SpriteCostSnapshot{
		Revisions: []billingstore.MonthlyCostRevision{{
			SourceKey: hex.EncodeToString(sum[:]),
			CostRevision: billingstore.CostRevision{
				ProjectID:  "prj_alpha",
				Revision:   obs.Revision,
				ReceivedAt: now,
				Reference:  billingstore.AuditReferenceFromArchive(ref),
			},
		}},
		Resources: []billingstore.MonthlyCostResource{{
			ProjectID:       "prj_alpha",
			ProviderAccount: obs.ProviderAccount,
			Name:            "spr_1",
		}},
	}

	var queriedWindows []Window
	svc := New(Deps{
		Repository: fakeSpriteCostRepo{
			read: func(query billingstore.MonthlyCostQuery) (billingstore.SpriteCostSnapshot, error) {
				queriedWindows = append(queriedWindows, Window{From: query.From, To: query.To})
				if query.To.Sub(query.From) > 30*24*time.Hour {
					return billingstore.SpriteCostSnapshot{}, reportstore.ErrPopulationExceeded
				}
				return snapshot, nil
			},
		},
		Details: objects,
	})

	report, err := svc.SpriteSpend(t.Context(), "org_example", "organization", "", SpriteSpendWindowAll, nil, now)
	if err != nil {
		t.Fatalf("SpriteSpend(all) error = %v", err)
	}
	wantQueries := []Window{
		{From: now.AddDate(0, 0, -12*7), To: now},
		{From: now.AddDate(0, 0, -30), To: now},
	}
	if len(queriedWindows) != len(wantQueries) || !queriedWindows[0].From.Equal(wantQueries[0].From) || !queriedWindows[0].To.Equal(wantQueries[0].To) || !queriedWindows[1].From.Equal(wantQueries[1].From) || !queriedWindows[1].To.Equal(wantQueries[1].To) {
		t.Fatalf("queried windows = %+v, want %+v", queriedWindows, wantQueries)
	}
	if report.ConfiguredSprites != 1 || len(report.Windows) != 4 {
		t.Fatalf("report metadata = configured:%d windows:%d, want 1 / 4", report.ConfiguredSprites, len(report.Windows))
	}
	for _, idx := range []int{0, 1, 2} {
		win := report.Windows[idx]
		if !win.HasData || win.KnownMicros == nil || *win.KnownMicros != 42_000 {
			t.Fatalf("window %s = %+v, want known_micros=42000", win.Window, win)
		}
	}
	win12w := report.Windows[3]
	if win12w.Window != SpriteSpendWindow12w || win12w.HasData || win12w.Coverage != "unknown" || !slices.Equal(win12w.Unavailable, []string{"sprite_population_exceeded"}) {
		t.Fatalf("12w window = %+v, want unknown/sprite_population_exceeded", win12w)
	}

	single, err := svc.SpriteSpend(t.Context(), "org_example", "organization", "", SpriteSpendWindow12w, nil, now)
	if err != nil {
		t.Fatalf("SpriteSpend(12w) error = %v", err)
	}
	if len(single.Windows) != 1 || single.Windows[0].Coverage != "unknown" || !slices.Equal(single.Windows[0].Unavailable, []string{"sprite_population_exceeded"}) {
		t.Fatalf("single 12w report = %+v, want unknown/sprite_population_exceeded", single.Windows)
	}
}
