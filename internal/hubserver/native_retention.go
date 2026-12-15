package hubserver

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/receiptstore"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	commandReceiptRetention         = receiptstore.ReplayRetention
	commandReceiptPruneBatch        = 5000
	hostedAuditRetention            = 30 * 24 * time.Hour
	hostValidationSessionRetention  = 7 * 24 * time.Hour
	hostValidationSessionPruneBatch = 100
	runnerDeltaPruneBatch           = 2048
	runnerDeltaPruneMaxBatches      = 32
	nativeCleanupInterval           = time.Hour
)

type nativeRetentionStage struct {
	name string
	run  func(context.Context) error
}

func (s *Service) maintainNativeBackfills(ctx context.Context) error {
	return s.runNativeRetentionStages(ctx, []nativeRetentionStage{
		{"populate Change columns", s.populateChangeColumns},
		{"populate claim facts", s.populateClaimRecoveryProjections},
		{"expire request metrics", func(ctx context.Context) error { return s.expireRequestMetrics(ctx, s.config.Clock()) }},
	})
}

func (s *Service) populateClaimRecoveryProjections(ctx context.Context) error {
	owner, ok := s.config.TenantRepository.(interface {
		BackfillChangeRecoveryProjections(context.Context, tracker.OrganizationID, *eventstore.Content, int) (int, error)
	})
	if !ok {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	_, err := owner.BackfillChangeRecoveryProjections(ctx, tracker.OrganizationID(s.appOrganizationID()), eventstore.NewContent(s.RunDetailStore()), corestore.MaxPageSize)
	return err
}

func (s *Service) maintainNativeRetention(ctx context.Context, now time.Time) error {
	backfillErr := s.maintainNativeBackfills(ctx)
	cleanupErr := s.expireNativeRecords(ctx, now)
	conversationErr := s.runNativeRetentionStages(ctx, []nativeRetentionStage{
		{"archive issue payloads", func(ctx context.Context) error { return s.archiveClosedNativeIssues(ctx, now) }},
		{"compact conversation events", func(ctx context.Context) error {
			if s.conversations == nil {
				return nil
			}
			_, err := s.conversations.CompactEventsPG(ctx, tracker.OrganizationID(s.appOrganizationID()), now)
			return err
		}},
	})
	return errors.Join(backfillErr, cleanupErr, conversationErr)
}

func (s *Service) runNativeRetentionStages(ctx context.Context, stages []nativeRetentionStage) error {
	withTimeout := s.config.Deps().RetentionTimeout
	if withTimeout == nil {
		withTimeout = context.WithTimeout
	}
	var failures []error
	for _, stage := range stages {
		stageCtx, cancel := withTimeout(ctx, backgroundStorageBudget)
		err := stage.run(stageCtx)
		cancel()
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", stage.name, err))
		}
	}
	return errors.Join(failures...)
}

func (s *Service) expireNativeRecords(ctx context.Context, now time.Time) error {
	if s.config.TenantRepository == nil {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	organization := tracker.OrganizationID(s.appOrganizationID())
	if organization == "" {
		return errors.New("runner host metric retention requires an organization")
	}
	cutoff := now.UTC().Truncate(time.Hour).Add(-720 * time.Hour)
	return s.runNativeRetentionStages(ctx, []nativeRetentionStage{
		{"archive closed issues", func(ctx context.Context) error { return s.retainClosedWorkItems(ctx, organization, now) }},
		{"prune legacy read audits", func(ctx context.Context) error {
			return s.config.TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
				_, err := w.PruneAccessAuditReads(ctx, commandReceiptPruneBatch)
				return err
			})
		}},
		{"prune expired audits", func(ctx context.Context) error {
			return s.config.TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
				_, err := w.PruneAccessAuditsBefore(ctx, now.Add(-hostedAuditRetention), commandReceiptPruneBatch)
				return err
			})
		}},
		{"prune native records", func(ctx context.Context) error {
			return s.config.TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
				if err := w.PruneRunnerHostMetrics(ctx, cutoff, runnerstore.MaxRunnerHostPruneBatch); err != nil {
					return err
				}
				if _, err := w.PruneHostValidationSessions(ctx, now.Add(-hostValidationSessionRetention), hostValidationSessionPruneBatch); err != nil {
					return err
				}
				if _, err := w.PruneExpiredArtifactReadGrants(ctx, now, artifactstore.MaxReadGrantPruneBatch); err != nil {
					return err
				}
				if _, err := w.PruneExpiredArtifactUploadAuthorizations(ctx, artifactstore.MaxUploadAuthorizationPruneBatch); err != nil {
					return err
				}
				if _, err := w.PruneTerminalTurnBatches(ctx, now, commandReceiptPruneBatch); err != nil {
					return err
				}
				if err := reportstore.PruneSupersededEvents(ctx, w, now); err != nil {
					return err
				}
				writer, ok := w.(corestore.DuplicateChallengeWriter)
				if !ok {
					return hubapi.NativeWorkItemStorageUnavailable()
				}
				_, err := writer.PruneDuplicateChallenges(ctx, now, commandReceiptPruneBatch)
				return err
			})
		}},
		{"trim runner change deltas", func(ctx context.Context) error {
			for range runnerDeltaPruneMaxBatches {
				var deleted int
				err := s.config.TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
					var trimErr error
					deleted, trimErr = w.TrimRunnerChangeDeltas(ctx, runnerDeltaPruneBatch)
					return trimErr
				})
				if err != nil {
					return err
				}
				if deleted < runnerDeltaPruneBatch {
					return nil
				}
			}
			return nil
		}},
		{"expire command receipts", func(ctx context.Context) error { return s.retainCommandPayloads(ctx, now) }},
		{"reclaim unreferenced detail objects", func(ctx context.Context) error {
			var reclaimErr error
			if s.database != nil && s.database.detailObjects != nil {
				if _, err := s.database.detailObjects.Reclaim(ctx, organization, now.Add(-attachment.OrphanTTL)); err != nil {
					reclaimErr = errors.Join(reclaimErr, err)
				}
			}
			if err := s.reconcileUncertainRunEventContent(ctx, organization); err != nil {
				reclaimErr = errors.Join(reclaimErr, err)
			}
			return reclaimErr
		}},
	})
}

func (s *Service) expireHostValidationSessions(ctx context.Context, now time.Time) error {
	organization := tracker.OrganizationID(s.appOrganizationID())
	if s.config.TenantRepository == nil || organization == "" {
		return nil
	}
	return s.config.TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
		_, err := w.PruneHostValidationSessions(ctx, now.Add(-hostValidationSessionRetention), hostValidationSessionPruneBatch)
		return err
	})
}
