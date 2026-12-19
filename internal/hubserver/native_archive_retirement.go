package hubserver

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	archiveRetirementPages = 32
	archiveRetirementPage  = 32
	archiveBacklogPages    = 16
	archiveRetirementAge   = time.Hour
)

type archiveRetirer interface {
	RetireArchiveCandidates(context.Context, time.Time, time.Time, int) (artifactstore.ArchiveRetirement, error)
	QueueArchiveRetirementBacklog(context.Context, time.Time, int) (artifactstore.ArchiveRetirement, error)
}

func (s *Service) retireArchiveObjectsBudget(ctx context.Context, organization tracker.OrganizationID, now time.Time, budget *retentionBudget, share int) error {
	retirement, discovery := -1, -1
	if budget.bounded {
		allowance := max(share, 0) / 2
		retirement = (allowance + 1) / 2
		discovery = allowance - retirement
	}
	retired, bytes := 0, int64(0)
	defer func() {
		if retired > 0 && s.config.Logger != nil {
			s.config.Logger.InfoContext(ctx, "retired unreferenced archive objects", "organization", organization, "objects", retired, "bytes", bytes)
		}
	}()
	run := func(allowance, pages, size int, step func(archiveRetirer, int) (artifactstore.ArchiveRetirement, error)) error {
		for range pages {
			limit := size
			if allowance >= 0 {
				limit = min(limit, allowance, budget.remaining)
			}
			if limit <= 0 || ctx.Err() != nil {
				return nil
			}
			var page artifactstore.ArchiveRetirement
			supported := false
			if err := s.config.TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
				retirer, ok := w.(archiveRetirer)
				if !ok {
					return nil
				}
				supported = true
				var err error
				page, err = step(retirer, limit)
				return err
			}); err != nil {
				return err
			}
			if !supported {
				return nil
			}
			budget.consume(page.Retired)
			if allowance >= 0 {
				allowance -= page.Examined
			}
			retired, bytes = retired+page.Retired, bytes+page.Bytes
			if page.Complete {
				return nil
			}
		}
		return nil
	}
	if err := run(retirement, archiveRetirementPages, archiveRetirementPage, func(retirer archiveRetirer, limit int) (artifactstore.ArchiveRetirement, error) {
		return retirer.RetireArchiveCandidates(ctx, now, now.Add(-archiveRetirementAge), limit)
	}); err != nil {
		return err
	}
	return run(discovery, archiveBacklogPages, artifactstore.MaxArchiveBacklogPage, func(retirer archiveRetirer, limit int) (artifactstore.ArchiveRetirement, error) {
		return retirer.QueueArchiveRetirementBacklog(ctx, now, limit)
	})
}
