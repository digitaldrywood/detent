package usagecosts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	SpriteSpendWindow24h = "24h"
	SpriteSpendWindow7d  = "7d"
	SpriteSpendWindow30d = "30d"
	SpriteSpendWindow12w = "12w"
	SpriteSpendWindowAll = "all"
)

type SpriteSpendBucket struct {
	From            time.Time `json:"from"`
	To              time.Time `json:"to"`
	KnownMicros     *int64    `json:"known_micros"`
	EstimatedMicros *int64    `json:"estimated_micros"`
	BilledMicros    *int64    `json:"billed_micros"`
	Unknown         int       `json:"unknown_observations"`
	Stale           int       `json:"stale_observations"`
}

type SpriteProjectSpend struct {
	ProjectID       string `json:"project_id"`
	KnownMicros     *int64 `json:"known_micros"`
	EstimatedMicros *int64 `json:"estimated_micros"`
	BilledMicros    *int64 `json:"billed_micros"`
	Unknown         int    `json:"unknown_observations"`
	Stale           int    `json:"stale_observations"`
}

type SpriteSpendWindow struct {
	Window          string               `json:"window"`
	Granularity     string               `json:"granularity"`
	Period          Window               `json:"period"`
	Currency        string               `json:"currency"`
	Coverage        string               `json:"coverage"`
	Unavailable     []string             `json:"unavailable"`
	HasData         bool                 `json:"has_data"`
	KnownMicros     *int64               `json:"known_micros"`
	EstimatedMicros *int64               `json:"estimated_micros"`
	BilledMicros    *int64               `json:"billed_micros"`
	Unknown         int                  `json:"unknown_observations"`
	Stale           int                  `json:"stale_observations"`
	SourceCount     int                  `json:"source_count"`
	GapCount        int                  `json:"gap_count"`
	ByProject       []SpriteProjectSpend `json:"by_project"`
	Buckets         []SpriteSpendBucket  `json:"buckets"`
}

type SpriteSpendReport struct {
	OrganizationID    string              `json:"organization_id"`
	Scope             string              `json:"scope"`
	ProjectID         string              `json:"project_id,omitempty"`
	Timezone          string              `json:"timezone"`
	GeneratedAt       time.Time           `json:"generated_at"`
	ConfiguredSprites int                 `json:"configured_sprites"`
	Windows           []SpriteSpendWindow `json:"windows"`
}

type spriteWindowSpec struct {
	Name        string
	Granularity string
	Period      Window
	BucketCount int
}

func spriteSpendWindowSpec(name string, now time.Time) (spriteWindowSpec, error) {
	nowUTC := now.UTC()
	today := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)
	switch name {
	case SpriteSpendWindow24h:
		end := nowUTC.Truncate(time.Hour).Add(time.Hour)
		return spriteWindowSpec{
			Name:        SpriteSpendWindow24h,
			Granularity: "hour",
			Period:      Window{From: end.Add(-24 * time.Hour), To: end, Hourly: true},
			BucketCount: 24,
		}, nil
	case SpriteSpendWindow7d:
		end := today.AddDate(0, 0, 1)
		return spriteWindowSpec{
			Name:        SpriteSpendWindow7d,
			Granularity: "day",
			Period:      Window{From: end.AddDate(0, 0, -7), To: end},
			BucketCount: 7,
		}, nil
	case SpriteSpendWindow30d:
		end := today.AddDate(0, 0, 1)
		return spriteWindowSpec{
			Name:        SpriteSpendWindow30d,
			Granularity: "day",
			Period:      Window{From: end.AddDate(0, 0, -30), To: end},
			BucketCount: 30,
		}, nil
	case SpriteSpendWindow12w:
		offset := (int(today.Weekday()) + 6) % 7
		currentWeekStart := today.AddDate(0, 0, -offset)
		end := currentWeekStart.AddDate(0, 0, 7)
		return spriteWindowSpec{
			Name:        SpriteSpendWindow12w,
			Granularity: "week",
			Period:      Window{From: end.AddDate(0, 0, -12*7), To: end},
			BucketCount: 12,
		}, nil
	default:
		return spriteWindowSpec{}, hubapi.PublicInvalid("Window must be 24h, 7d, 30d, 12w or all")
	}
}

func ParseSpriteSpendWindows(value string, now time.Time) ([]spriteWindowSpec, Window, error) {
	trimmed := strings.TrimSpace(value)
	var names []string
	switch trimmed {
	case "", SpriteSpendWindowAll:
		names = []string{SpriteSpendWindow24h, SpriteSpendWindow7d, SpriteSpendWindow30d, SpriteSpendWindow12w}
	case SpriteSpendWindow24h, SpriteSpendWindow7d, SpriteSpendWindow30d, SpriteSpendWindow12w:
		names = []string{trimmed}
	default:
		return nil, Window{}, hubapi.PublicInvalid("Window must be 24h, 7d, 30d, 12w or all")
	}
	specs := make([]spriteWindowSpec, 0, len(names))
	var union Window
	for i, name := range names {
		spec, err := spriteSpendWindowSpec(name, now)
		if err != nil {
			return nil, Window{}, err
		}
		specs = append(specs, spec)
		if i == 0 || spec.Period.From.Before(union.From) {
			union.From = spec.Period.From
		}
		if i == 0 || spec.Period.To.After(union.To) {
			union.To = spec.Period.To
		}
	}
	return specs, union, nil
}

func spriteWindowBuckets(spec spriteWindowSpec) []SpriteSpendBucket {
	buckets := make([]SpriteSpendBucket, spec.BucketCount)
	cursor := spec.Period.From
	for i := range spec.BucketCount {
		var next time.Time
		switch spec.Granularity {
		case "hour":
			next = cursor.Add(time.Hour)
		case "day":
			next = cursor.AddDate(0, 0, 1)
		case "week":
			next = cursor.AddDate(0, 0, 7)
		}
		buckets[i] = SpriteSpendBucket{From: cursor, To: next}
		cursor = next
	}
	return buckets
}

func addSpriteSpendAmount(known, estimated, billed **int64, unknown, stale *int, micros *int64, basis string, isStale bool) error {
	if isStale {
		*stale++
	}
	if micros == nil {
		*unknown++
		return nil
	}
	if err := addCostAmount(known, *micros); err != nil {
		return err
	}
	if basis == "provider_billed" {
		return addCostAmount(billed, *micros)
	}
	return addCostAmount(estimated, *micros)
}

func BuildSpriteSpendReport(organization, scope, projectID, windowName string, now time.Time, observations []AttributedObservation, resources []Resource) (SpriteSpendReport, error) {
	specs, _, err := ParseSpriteSpendWindows(windowName, now)
	if err != nil {
		return SpriteSpendReport{}, err
	}
	nowUTC := now.UTC()
	report := SpriteSpendReport{
		OrganizationID:    organization,
		Scope:             scope,
		ProjectID:         projectID,
		Timezone:          "UTC",
		GeneratedAt:       nowUTC,
		ConfiguredSprites: len(resources),
		Windows:           make([]SpriteSpendWindow, 0, len(specs)),
	}
	for _, spec := range specs {
		win, err := buildSpriteSpendWindow(spec, nowUTC, observations, resources)
		if err != nil {
			return SpriteSpendReport{}, err
		}
		report.Windows = append(report.Windows, win)
	}
	return report, nil
}

func unavailableSpriteSpendWindow(spec spriteWindowSpec, reason string) SpriteSpendWindow {
	if strings.TrimSpace(reason) == "" {
		reason = "sprite_spend_unavailable"
	}
	return SpriteSpendWindow{
		Window:      spec.Name,
		Granularity: spec.Granularity,
		Period:      spec.Period,
		Currency:    DefaultCurrency,
		Coverage:    "unknown",
		Unavailable: []string{reason},
		ByProject:   []SpriteProjectSpend{},
		Buckets:     spriteWindowBuckets(spec),
	}
}

func UnavailableSpriteSpendReport(organization, scope, projectID, windowName string, now time.Time, reason string) (SpriteSpendReport, error) {
	specs, _, err := ParseSpriteSpendWindows(windowName, now)
	if err != nil {
		return SpriteSpendReport{}, err
	}
	nowUTC := now.UTC()
	report := SpriteSpendReport{
		OrganizationID: organization,
		Scope:          scope,
		ProjectID:      projectID,
		Timezone:       "UTC",
		GeneratedAt:    nowUTC,
		Windows:        make([]SpriteSpendWindow, 0, len(specs)),
	}
	for _, spec := range specs {
		report.Windows = append(report.Windows, unavailableSpriteSpendWindow(spec, reason))
	}
	return report, nil
}

func buildSpriteSpendWindow(spec spriteWindowSpec, nowUTC time.Time, observations []AttributedObservation, resources []Resource) (SpriteSpendWindow, error) {
	win := SpriteSpendWindow{
		Window:      spec.Name,
		Granularity: spec.Granularity,
		Period:      spec.Period,
		Currency:    DefaultCurrency,
		Coverage:    "unknown",
		Unavailable: []string{},
		ByProject:   []SpriteProjectSpend{},
		Buckets:     spriteWindowBuckets(spec),
	}
	type resourceMetric struct {
		resource Resource
		metric   string
	}
	coverage := map[resourceMetric][]Window{}
	byProject := map[string]*SpriteProjectSpend{}
	windowObs := []AttributedObservation{}

	for _, entry := range observations {
		if entry.Bucket != SpriteBucket || entry.Voided {
			continue
		}
		start, end := entry.From.UTC(), entry.To.UTC()
		if start.Before(spec.Period.From) {
			start = spec.Period.From
		}
		if end.After(spec.Period.To) {
			end = spec.Period.To
		}
		if !end.After(start) {
			continue
		}
		windowObs = append(windowObs, entry)
		win.HasData = true
		win.SourceCount++
		if entry.Currency != "" {
			win.Currency = entry.Currency
		}
		isStale := nowUTC.After(entry.FreshUntil.UTC())
		windowBasis := entry.Basis
		if !start.Equal(entry.From.UTC()) || !end.Equal(entry.To.UTC()) {
			if windowBasis == "provider_billed" {
				windowBasis = "estimated"
			}
		}
		var windowMicros *int64
		if entry.AmountMicros != nil {
			value := allocateMicros(*entry.AmountMicros, entry.From.UTC(), entry.To.UTC(), start, end)
			windowMicros = &value
		}
		if err := addSpriteSpendAmount(&win.KnownMicros, &win.EstimatedMicros, &win.BilledMicros, &win.Unknown, &win.Stale, windowMicros, windowBasis, isStale); err != nil {
			return win, err
		}
		proj := byProject[entry.ProjectID]
		if proj == nil {
			proj = &SpriteProjectSpend{ProjectID: entry.ProjectID}
			byProject[entry.ProjectID] = proj
		}
		if err := addSpriteSpendAmount(&proj.KnownMicros, &proj.EstimatedMicros, &proj.BilledMicros, &proj.Unknown, &proj.Stale, windowMicros, windowBasis, isStale); err != nil {
			return win, err
		}

		for i := range win.Buckets {
			b := &win.Buckets[i]
			oStart, oEnd := start, end
			if oStart.Before(b.From) {
				oStart = b.From
			}
			if oEnd.After(b.To) {
				oEnd = b.To
			}
			if !oEnd.After(oStart) {
				continue
			}
			bucketBasis := entry.Basis
			if !oStart.Equal(entry.From.UTC()) || !oEnd.Equal(entry.To.UTC()) {
				if bucketBasis == "provider_billed" {
					bucketBasis = "estimated"
				}
			}
			var bucketMicros *int64
			if entry.AmountMicros != nil {
				value := allocateMicros(*entry.AmountMicros, entry.From.UTC(), entry.To.UTC(), oStart, oEnd)
				bucketMicros = &value
			}
			if err := addSpriteSpendAmount(&b.KnownMicros, &b.EstimatedMicros, &b.BilledMicros, &b.Unknown, &b.Stale, bucketMicros, bucketBasis, isStale); err != nil {
				return win, err
			}
		}

		resource := Resource{
			ProjectID:       entry.ProjectID,
			Provider:        entry.Provider,
			ProviderAccount: entry.ProviderAccount,
			ResourceID:      entry.ResourceID,
			ResourceName:    entry.ResourceName,
		}
		if resource.ResourceID != "" {
			resource.ResourceName = ""
		}
		for _, metric := range SpriteMetrics() {
			expected := resourceMetric{resource: resource, metric: metric}
			if _, found := coverage[expected]; !found {
				coverage[expected] = nil
			}
		}
		key := resourceMetric{resource: resource, metric: entry.Metric}
		if entry.Coverage == "complete" && !isStale && entry.Quantity != nil && entry.AmountMicros != nil {
			coverage[key] = append(coverage[key], Window{From: start, To: end})
		}
	}

	for _, resource := range resources {
		found := slices.ContainsFunc(windowObs, func(o AttributedObservation) bool {
			return o.ProjectID == resource.ProjectID &&
				o.Provider == resource.Provider &&
				o.ProviderAccount == resource.ProviderAccount &&
				(o.ResourceID == resource.ResourceID && resource.ResourceID != "" || o.ResourceName == resource.ResourceName && resource.ResourceName != "")
		})
		if !found {
			for _, metric := range SpriteMetrics() {
				coverage[resourceMetric{resource: resource, metric: metric}] = nil
			}
		}
	}

	coverageEnd := spec.Period.To
	if nowUTC.Before(coverageEnd) {
		coverageEnd = nowUTC
	}
	for _, spans := range coverage {
		slices.SortFunc(spans, func(a, b Window) int { return a.From.Compare(b.From) })
		cursor := spec.Period.From
		for _, span := range spans {
			if span.From.After(cursor) && cursor.Before(coverageEnd) {
				win.GapCount++
			}
			if span.To.After(cursor) {
				cursor = span.To
			}
		}
		if cursor.Before(coverageEnd) {
			win.GapCount++
		}
	}

	if !win.HasData {
		win.Coverage = "unknown"
		if len(resources) == 0 {
			win.Unavailable = append(win.Unavailable, "no_sprite_usage_recorded")
		} else {
			win.Unavailable = append(win.Unavailable, "sprite_usage_missing")
		}
	} else {
		if win.GapCount > 0 {
			win.Unavailable = append(win.Unavailable, "sprite_coverage_gaps")
		}
		if win.Unknown > 0 {
			win.Unavailable = append(win.Unavailable, "unknown_cost_observations")
		}
		if win.Stale > 0 {
			win.Unavailable = append(win.Unavailable, "stale_observations")
		}
		if len(win.Unavailable) == 0 {
			win.Coverage = "complete"
		} else {
			win.Coverage = "partial"
		}
	}

	for _, proj := range byProject {
		win.ByProject = append(win.ByProject, *proj)
	}
	slices.SortFunc(win.ByProject, func(a, b SpriteProjectSpend) int {
		return strings.Compare(a.ProjectID, b.ProjectID)
	})
	return win, nil
}

func (s *Service) SpriteRecords(ctx context.Context, organization string, projects []string, window Window) ([]AttributedObservation, []Resource, error) {
	var snapshot billingstore.SpriteCostSnapshot
	err := s.deps.Repository.ReadTenant(ctx, tracker.OrganizationID(organization), corestore.Serving, func(r tenantstore.Reader) error {
		reader, ok := r.(billingstore.SpriteCostReader)
		if !ok {
			return errors.New("sprite cost reader unavailable")
		}
		var err error
		snapshot, err = reader.ReadSpriteCosts(ctx, billingstore.MonthlyCostQuery{Projects: projects, From: window.From, To: window.To})
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	observations := make([]AttributedObservation, 0, len(snapshot.Revisions))
	for _, revision := range snapshot.Revisions {
		if s.deps.Details == nil {
			return nil, nil, errors.New("sprite cost archives unavailable")
		}
		ref := revision.Reference.ArchiveReference()
		if err := ref.Validate(organization); err != nil {
			return nil, nil, err
		}
		raw, err := s.deps.Details.ReadDetail(ctx, organization, ref)
		if err != nil {
			return nil, nil, err
		}
		var o Observation
		if err := json.Unmarshal(raw, &o); err != nil {
			return nil, nil, err
		}
		var identity []byte
		for _, value := range []string{o.Provider, o.ProviderAccount, o.SourceID, o.From.UTC().Format(TimeLayout), o.To.UTC().Format(TimeLayout)} {
			identity = strconv.AppendInt(identity, int64(len(value)), 10)
			identity = append(identity, ':')
			identity = append(identity, value...)
		}
		digest := sha256.Sum256(identity)
		if hex.EncodeToString(digest[:]) != revision.SourceKey || o.Revision != revision.Revision || o.Voided {
			return nil, nil, errors.New("sprite cost archive identity mismatch")
		}
		observations = append(observations, AttributedObservation{ProjectID: string(revision.ProjectID), ReceivedAt: revision.ReceivedAt, Observation: o})
	}
	resources := make([]Resource, 0, len(snapshot.Resources))
	for _, r := range snapshot.Resources {
		resources = append(resources, Resource{ProjectID: string(r.ProjectID), Provider: "fly_sprites", ProviderAccount: r.ProviderAccount, ResourceName: r.Name})
	}
	return observations, resources, nil
}

func (s *Service) SpriteSpend(ctx context.Context, organization, scope, projectID, windowName string, projects []string, now time.Time) (SpriteSpendReport, error) {
	specs, _, err := ParseSpriteSpendWindows(windowName, now)
	if err != nil {
		return SpriteSpendReport{}, err
	}
	nowUTC := now.UTC()
	report := SpriteSpendReport{
		OrganizationID: organization,
		Scope:          scope,
		ProjectID:      projectID,
		Timezone:       "UTC",
		GeneratedAt:    nowUTC,
		Windows:        make([]SpriteSpendWindow, len(specs)),
	}
	for i := len(specs) - 1; i >= 0; i-- {
		observations, resources, err := s.SpriteRecords(ctx, organization, projects, specs[i].Period)
		if errors.Is(err, reportstore.ErrPopulationExceeded) {
			report.Windows[i] = unavailableSpriteSpendWindow(specs[i], "sprite_population_exceeded")
			continue
		}
		if err != nil {
			return SpriteSpendReport{}, err
		}
		report.ConfiguredSprites = len(resources)
		for j := 0; j <= i; j++ {
			win, err := buildSpriteSpendWindow(specs[j], nowUTC, observations, resources)
			if err != nil {
				return SpriteSpendReport{}, err
			}
			report.Windows[j] = win
		}
		break
	}
	return report, nil
}
