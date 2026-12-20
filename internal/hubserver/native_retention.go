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

type retentionBudget struct {
	bounded   bool
	remaining int
	used      int
}

func newRetentionBudget(limit int) *retentionBudget {
	if limit <= 0 {
		return &retentionBudget{}
	}
	return &retentionBudget{bounded: true, remaining: limit}
}

func (b *retentionBudget) exhausted() bool {
	return b.bounded && b.remaining <= 0
}

func (b *retentionBudget) limit(defaultMax int) int {
	if !b.bounded {
		return defaultMax
	}
	if b.remaining <= 0 {
		return 0
	}
	if defaultMax <= 0 {
		return b.remaining
	}
	return min(defaultMax, b.remaining)
}

func (b *retentionBudget) consume(count int) {
	if count <= 0 {
		return
	}
	b.used += count
	if b.bounded {
		b.remaining = max(0, b.remaining-count)
	}
}

func (s *Service) maintainNativeBackfillsBudget(ctx context.Context, budget *retentionBudget) error {
	stages := []nativeRetentionStage{}
	if !budget.bounded {
		stages = append(stages, nativeRetentionStage{"populate Change columns", s.populateChangeColumns})
	}
	stages = append(stages,
		nativeRetentionStage{"populate claim facts", func(ctx context.Context) error {
			if budget.exhausted() {
				return nil
			}
			processed, err := s.populateClaimRecoveryProjectionsBudget(ctx, budget.limit(corestore.MaxPageSize))
			budget.consume(processed)
			return err
		}},
		nativeRetentionStage{"expire request metrics", func(ctx context.Context) error {
			if budget.bounded {
				return nil
			}
			return s.expireRequestMetrics(ctx, s.config.Clock())
		}},
	)
	return s.runNativeRetentionStages(ctx, stages)
}

func (s *Service) populateClaimRecoveryProjections(ctx context.Context) error {
	_, err := s.populateClaimRecoveryProjectionsBudget(ctx, corestore.MaxPageSize)
	return err
}

func (s *Service) populateClaimRecoveryProjectionsBudget(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	owner, ok := s.config.TenantRepository.(interface {
		BackfillChangeRecoveryProjections(context.Context, tracker.OrganizationID, *eventstore.Content, int) (int, error)
	})
	if !ok {
		return 0, hubapi.NativeWorkItemStorageUnavailable()
	}
	return owner.BackfillChangeRecoveryProjections(ctx, tracker.OrganizationID(s.appOrganizationID()), eventstore.NewContent(s.RunDetailStore()), min(limit, corestore.MaxPageSize))
}

func (s *Service) maintainNativeRetention(ctx context.Context, now time.Time) error {
	_, err := s.maintainNativeRetentionBudget(ctx, now, 0)
	return err
}

func (s *Service) maintainNativeRetentionBudget(ctx context.Context, now time.Time, limit int) (int, error) {
	budget := newRetentionBudget(limit)
	share := budget.remaining
	reclaimErr := s.reclaimNativeStorageBudget(ctx, now, budget)
	archiveErr := s.runNativeRetentionStages(ctx, []nativeRetentionStage{
		{"archive issue payloads", func(ctx context.Context) error {
			if budget.exhausted() {
				return nil
			}
			limit := budget.limit(0)
			if budget.bounded {
				limit = min(limit, max(share/8, 1))
			}
			archived, err := s.archiveClosedNativeIssuesBudget(ctx, now, limit)
			budget.consume(archived)
			return err
		}},
	})
	backfillErr := s.maintainNativeBackfillsBudget(ctx, budget)
	cleanupErr := s.expireNativeRecordsBudget(ctx, now, budget)
	return budget.used, errors.Join(reclaimErr, archiveErr, backfillErr, cleanupErr)
}

func (s *Service) reclaimNativeStorageBudget(ctx context.Context, now time.Time, budget *retentionBudget) error {
	organization := tracker.OrganizationID(s.appOrganizationID())
	if s.config.TenantRepository == nil || organization == "" || budget.exhausted() {
		return nil
	}
	share := budget.remaining
	stage := budget
	if budget.bounded {
		stage = newRetentionBudget(max(share-share/4, 1))
		defer func() { budget.consume(stage.used) }()
	}
	return s.runNativeRetentionStages(ctx, []nativeRetentionStage{
		{"summarize superseded observations", func(ctx context.Context) error {
			return s.compactEventPayloadsBudget(ctx, organization, now, stage, share)
		}},
		{"reclaim unreferenced detail objects", func(ctx context.Context) error {
			var reclaimErr error
			if !stage.exhausted() && s.database != nil && s.database.detailObjects != nil {
				limit := stage.limit(0)
				if stage.bounded {
					limit = min(limit, max(share/8, 1))
				}
				reclaimed, err := s.database.detailObjects.ReclaimBudget(ctx, organization, now.Add(-attachment.OrphanTTL), limit)
				stage.consume(reclaimed)
				reclaimErr = err
			}
			if !stage.exhausted() {
				reclaimErr = errors.Join(reclaimErr, s.reconcileUncertainRunEventContent(ctx, organization))
			}
			return reclaimErr
		}},
		{"release unreferenced archive objects", func(ctx context.Context) error {
			if stage.exhausted() {
				return nil
			}
			return s.retireArchiveObjectsBudget(ctx, organization, now, stage)
		}},
	})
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
	budget := newRetentionBudget(0)
	cleanupErr := s.expireNativeRecordsBudget(ctx, now, budget)
	return errors.Join(cleanupErr, s.reclaimNativeStorageBudget(ctx, now, budget))
}

func (s *Service) expireNativeRecordsBudget(ctx context.Context, now time.Time, budget *retentionBudget) error {
	if s.config.TenantRepository == nil {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	organization := tracker.OrganizationID(s.appOrganizationID())
	if organization == "" {
		return errors.New("runner host metric retention requires an organization")
	}
	cutoff := now.UTC().Truncate(time.Hour).Add(-720 * time.Hour)
	return s.runNativeRetentionStages(ctx, []nativeRetentionStage{
		{"archive closed issues", func(ctx context.Context) error {
			if budget.exhausted() {
				return nil
			}
			processed, err := s.retainClosedWorkItemsBudget(ctx, organization, now, budget.limit(4))
			budget.consume(processed)
			return err
		}},
		{"prune legacy read audits", func(ctx context.Context) error {
			if budget.exhausted() {
				return nil
			}
			return s.config.TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
				pruned, err := w.PruneAccessAuditReads(ctx, budget.limit(commandReceiptPruneBatch))
				budget.consume(pruned)
				return err
			})
		}},
		{"prune expired audits", func(ctx context.Context) error {
			if budget.exhausted() {
				return nil
			}
			return s.config.TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
				pruned, err := w.PruneAccessAuditsBefore(ctx, now.Add(-hostedAuditRetention), budget.limit(commandReceiptPruneBatch))
				budget.consume(pruned)
				return err
			})
		}},
		{"prune native records", func(ctx context.Context) error {
			if budget.exhausted() {
				return nil
			}
			return s.config.TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
				if pruned, err := w.PruneRunnerHostMetrics(ctx, cutoff, budget.limit(runnerstore.MaxRunnerHostPruneBatch)); err != nil {
					return err
				} else {
					budget.consume(int(pruned))
				}
				if budget.exhausted() {
					return nil
				}
				if pruned, err := w.PruneHostValidationSessions(ctx, now.Add(-hostValidationSessionRetention), budget.limit(hostValidationSessionPruneBatch)); err != nil {
					return err
				} else {
					budget.consume(pruned)
				}
				if budget.exhausted() {
					return nil
				}
				if pruned, err := w.PruneExpiredArtifactReadGrants(ctx, now, budget.limit(artifactstore.MaxReadGrantPruneBatch)); err != nil {
					return err
				} else {
					budget.consume(int(pruned))
				}
				if budget.exhausted() {
					return nil
				}
				if pruned, err := w.PruneExpiredArtifactUploadAuthorizations(ctx, budget.limit(artifactstore.MaxUploadAuthorizationPruneBatch)); err != nil {
					return err
				} else {
					budget.consume(int(pruned))
				}
				if budget.exhausted() {
					return nil
				}
				if pruned, err := w.PruneTerminalTurnBatches(ctx, now, budget.limit(commandReceiptPruneBatch)); err != nil {
					return err
				} else {
					budget.consume(int(pruned))
				}
				if budget.exhausted() {
					return nil
				}
				if pruned, err := reportstore.PruneSupersededEventsBudget(ctx, w, now, budget.limit(reportstore.EventFactCompactionEventBatch)); err != nil {
					return err
				} else {
					budget.consume(int(pruned))
				}
				if budget.exhausted() {
					return nil
				}
				writer, ok := w.(corestore.DuplicateChallengeWriter)
				if !ok {
					return hubapi.NativeWorkItemStorageUnavailable()
				}
				pruned, err := writer.PruneDuplicateChallenges(ctx, now, budget.limit(commandReceiptPruneBatch))
				budget.consume(int(pruned))
				return err
			})
		}},
		{"trim runner change deltas", func(ctx context.Context) error {
			for range runnerDeltaPruneMaxBatches {
				if budget.exhausted() {
					return nil
				}
				limit := budget.limit(runnerDeltaPruneBatch)
				var deleted int
				err := s.config.TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
					var trimErr error
					deleted, trimErr = w.TrimRunnerChangeDeltas(ctx, limit)
					return trimErr
				})
				budget.consume(deleted)
				if err != nil {
					return err
				}
				if deleted < limit {
					return nil
				}
			}
			return nil
		}},
		{"expire command receipts", func(ctx context.Context) error {
			if budget.exhausted() {
				return nil
			}
			expired, err := s.retainCommandPayloadsBudget(ctx, now, budget.limit(receiptstore.MaxRetentionBatch))
			budget.consume(expired)
			return err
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
