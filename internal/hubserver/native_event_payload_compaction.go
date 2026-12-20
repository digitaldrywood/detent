package hubserver

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const eventPayloadCompactionPages = 8

type eventPayloadCompactor interface {
	EventPayloadCompactionPage(context.Context, time.Time, time.Time, int, int) (eventstore.PayloadCompactionPage, error)
	CommitEventPayloadCompaction(context.Context, eventstore.PayloadCompaction, time.Time, time.Time) (bool, error)
}

func (s *Service) compactEventPayloadsBudget(ctx context.Context, organization tracker.OrganizationID, now time.Time, budget *retentionBudget, share int) error {
	allowance := -1
	if budget.bounded {
		allowance = min(budget.remaining, max(share/4, 1))
	}
	before := now.Add(-issueStorageArchiveAge)
	content := eventstore.NewContent(s.RunDetailStore())
	compacted, released := 0, int64(0)
	defer func() {
		if compacted > 0 && s.config.Logger != nil {
			s.config.Logger.InfoContext(ctx, "compacted superseded run observations", "organization", organization, "events", compacted, "bytes", released)
		}
	}()
	for range eventPayloadCompactionPages {
		limit := eventstore.MaxPayloadCompactionEvents
		if allowance >= 0 {
			limit = min(limit, allowance)
		}
		if limit <= 0 || ctx.Err() != nil {
			return nil
		}
		var page eventstore.PayloadCompactionPage
		supported := false
		if err := s.config.TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
			compactor, ok := w.(eventPayloadCompactor)
			if !ok {
				return nil
			}
			supported = true
			var err error
			page, err = compactor.EventPayloadCompactionPage(ctx, before, now, limit, limit)
			return err
		}); err != nil || !supported {
			return err
		}
		if allowance >= 0 {
			allowance -= max(page.Examined, len(page.Events), 1)
		}
		stalled := map[string]bool{}
		for _, event := range page.Events {
			if ctx.Err() != nil {
				return nil
			}
			if stalled[event.AttemptID] {
				continue
			}
			compaction := eventstore.PayloadCompaction{Event: event}
			var err error
			compaction.Target, compaction.Changed, err = content.CompactObservation(ctx, event)
			if ctx.Err() != nil {
				return nil
			}
			if err != nil && !errors.Is(err, artifact.ErrIntegrity) && !errors.Is(err, artifact.ErrMissing) {
				return err
			}
			if compaction.Changed {
				compaction.ArchiveID = hubapi.NewID("archive")
			}
			var committed bool
			commit := func() error {
				return s.config.TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
					compactor, ok := w.(eventPayloadCompactor)
					if !ok {
						return hubapi.NativeWorkItemStorageUnavailable()
					}
					var err error
					committed, err = compactor.CommitEventPayloadCompaction(ctx, compaction, before, now)
					return err
				})
			}
			err = commit()
			if errors.Is(err, eventstore.ErrPayloadRetained) {
				compaction.Changed = false
				err = commit()
			}
			if err != nil {
				return err
			}
			if !committed && compaction.Changed {
				stalled[event.AttemptID] = true
			}
			if committed {
				budget.consume(1)
				compacted, released = compacted+1, released+event.PayloadBytes-compaction.Target.CompressedSize
			}
		}
		if page.Complete && len(page.Events) == 0 && !page.Restarted {
			return nil
		}
	}
	return nil
}
