package usagecosts

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	spriteCPUHourMicros   int64   = 38_250
	spriteRAMGBHourMicros int64   = 21_875
	defaultSpriteVCPUs    float64 = 4.0
	defaultSpriteRAMGB    float64 = 8.0
	spriteRateSource              = "https://fly.io/sprites/"
)

var spriteRateEffectiveAt = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

type SpriteRequest struct {
	tracker.Mutation
	Observations []Observation `json:"observations"`
}

func SpriteMetrics() []string {
	return []string{"cpu", "ram", "storage_hot", "storage_cold"}
}

func ValidateSpriteObservation(o *Observation, now time.Time) error {
	if o.Provider != "fly_sprites" || o.Bucket != SpriteBucket {
		return hubapi.PublicInvalid("Sprite usage requires the fly_sprites provider and sprite_infrastructure bucket")
	}
	unit := "GB-hour"
	if o.Metric == "cpu" {
		unit = "CPU-hour"
	}
	if !slices.Contains(SpriteMetrics(), o.Metric) || o.Unit != unit {
		return hubapi.PublicInvalid("Sprite quantities use cpu in CPU-hour or ram, storage_hot, storage_cold in GB-hour")
	}
	return Normalize(o, now)
}

func ValidateSpriteRequest(request *SpriteRequest, now time.Time) error {
	if len(request.Observations) == 0 || len(request.Observations) > 128 {
		return hubapi.PublicInvalid("Import between 1 and 128 Sprite usage observations")
	}
	for index := range request.Observations {
		if err := ValidateSpriteObservation(&request.Observations[index], now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) RecordSpriteCheckJobCost(ctx context.Context, organization tracker.OrganizationID, project tracker.ProjectID, runnerID, jobID string, attempt int, startedAt, finishedAt, now time.Time) error {
	if s == nil || s.deps.Repository == nil || s.deps.Details == nil {
		return nil
	}
	runnerID = strings.TrimSpace(runnerID)
	jobID = strings.TrimSpace(jobID)
	startedAt = startedAt.UTC()
	finishedAt = finishedAt.UTC()
	if now.IsZero() {
		now = s.deps.Now()
	}
	now = now.UTC()
	if runnerID == "" || jobID == "" || startedAt.IsZero() || !finishedAt.After(startedAt) {
		return nil
	}
	if finishedAt.After(now) {
		now = finishedAt
	}

	var (
		spriteName      string
		resourceID      string
		providerAccount = "fly_sprites"
	)
	err := s.deps.Repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
		identity, err := r.RunnerIdentity(ctx, runnerID)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		machine, err := r.Machine(ctx, string(identity.MachineID))
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		spriteName = strings.TrimSpace(machine.SpriteName)
		if spriteName == "" {
			return nil
		}
		resourceID = "remote-check:" + jobID
		member, err := r.RunnerSpriteMembershipByEnrollment(ctx, identity.EnrollmentID)
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if err == nil && strings.TrimSpace(member.ProviderOrganization) != "" {
			providerAccount = strings.TrimSpace(member.ProviderOrganization)
		}
		return nil
	})
	if err != nil || spriteName == "" {
		return err
	}

	hours := finishedAt.Sub(startedAt).Hours()
	cpuQty := hours * defaultSpriteVCPUs
	ramQty := hours * defaultSpriteRAMGB
	cpuRate := spriteCPUHourMicros
	ramRate := spriteRAMGBHourMicros

	revision := int64(max(attempt, 1))
	observations := []Observation{
		{
			Provider:        "fly_sprites",
			ProviderAccount: providerAccount,
			ResourceID:      resourceID,
			ResourceName:    spriteName,
			Bucket:          SpriteBucket,
			Metric:          "cpu",
			SourceID:        "remote-check-" + jobID + "-cpu",
			Revision:        revision,
			From:            startedAt,
			To:              finishedAt,
			Quantity:        &cpuQty,
			Unit:            "CPU-hour",
			QuantityBasis:   "estimated",
			Currency:        "USD",
			Basis:           "estimated",
			UnitPriceMicros: &cpuRate,
			RateSource:      spriteRateSource,
			RateEffectiveAt: spriteRateEffectiveAt,
			EvidenceSource:  "remote_check_job",
			ObservedAt:      now,
			FreshUntil:      now.AddDate(1, 0, 0),
			Coverage:        "complete",
		},
		{
			Provider:        "fly_sprites",
			ProviderAccount: providerAccount,
			ResourceID:      resourceID,
			ResourceName:    spriteName,
			Bucket:          SpriteBucket,
			Metric:          "ram",
			SourceID:        "remote-check-" + jobID + "-ram",
			Revision:        revision,
			From:            startedAt,
			To:              finishedAt,
			Quantity:        &ramQty,
			Unit:            "GB-hour",
			QuantityBasis:   "estimated",
			Currency:        "USD",
			Basis:           "estimated",
			UnitPriceMicros: &ramRate,
			RateSource:      spriteRateSource,
			RateEffectiveAt: spriteRateEffectiveAt,
			EvidenceSource:  "remote_check_job",
			ObservedAt:      now,
			FreshUntil:      now.AddDate(1, 0, 0),
			Coverage:        "complete",
		},
	}

	ctx = s.deps.ContentContext(ctx)
	records := make([]billingstore.CostObservation, 0, len(observations))
	for i := range observations {
		if err := ValidateSpriteObservation(&observations[i], now); err != nil {
			return err
		}
		raw, err := json.Marshal(observations[i])
		if err != nil {
			return err
		}
		ref, err := s.deps.Details.StoreDetail(ctx, string(organization), raw)
		if err != nil {
			return err
		}
		records = append(records, billingstore.CostObservation{
			OrganizationID: organization,
			ProjectID:      project,
			Observation:    observations[i],
			Reference:      billingstore.AuditReferenceFromArchive(ref),
			ReceivedAt:     now,
		})
	}
	return s.deps.Repository.WriteTenant(ctx, organization, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.RecordBillingCosts(ctx, records)
		return err
	})
}
