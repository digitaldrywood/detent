package analytics

import (
	"context"
	"errors"
	"slices"
	"strconv"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type preloadedBlockedNightsKey struct{}

type preloadedBlockedNights struct {
	byProject map[tracker.ProjectID][]operatortool.AnalyticsBlockedNight
	partial   bool
}

func analyticsReportFilter(r operatortool.AnalyticsRequest) reportstore.Filter {
	filter := reportstore.Filter{
		Labels:  slices.Clone(r.Labels),
		Types:   slices.Clone(r.Types),
		FiledBy: slices.Clone(r.FiledBy),
		Runners: slices.Clone(r.Runners),
	}
	for _, value := range r.Priorities {
		priority := 0
		if parsed, err := strconv.Atoi(value); err == nil {
			priority = parsed
		}
		filter.Priorities = append(filter.Priorities, priority)
	}
	return filter
}

func convertBlockedDays(days []reportstore.BlockedDayCount) []operatortool.AnalyticsBlockedNight {
	nights := make([]operatortool.AnalyticsBlockedNight, len(days))
	for i, d := range days {
		nights[i] = operatortool.AnalyticsBlockedNight{Date: d.Date, Issues: d.Issues}
	}
	return nights
}

func (s *Service) preloadBlockedNights(ctx context.Context, credential hubapi.APICredential, r operatortool.AnalyticsRequest, w operatortool.AnalyticsWindow, projects []string) (context.Context, error) {
	if len(projects) == 0 {
		return ctx, nil
	}
	repository, ok := s.deps.TenantRepository.(tenantstore.SnapshotRepository)
	if !ok {
		return ctx, nil
	}
	org := tracker.OrganizationID(s.deps.OrganizationID)
	ids := make([]tracker.ProjectID, len(projects))
	for i, id := range projects {
		ids[i] = tracker.ProjectID(id)
	}
	var perProject []reportstore.ProjectBlockedDays
	var readerAvailable bool
	err := repository.ReadTenantSnapshot(ctx, org, corestore.Serving, func(reader tenantstore.Reader) error {
		var principal string
		for i, id := range ids {
			scope := hubscope.NativeScope{Organization: org, Project: id, Credential: credential}
			p, err := s.SnapshotPrincipal(ctx, reader, scope)
			if err != nil {
				return err
			}
			if i == 0 {
				principal = p
			} else if p != principal {
				return hubapi.NativeNotFound()
			}
		}
		blockedReader, ok := reader.(reportstore.BlockedDaysReader)
		if !ok {
			return nil
		}
		readerAvailable = true
		var readErr error
		perProject, readErr = blockedReader.ReadBlockedDays(ctx, reportstore.BlockedDaysQuery{
			Projects:  ids,
			Principal: principal,
			From:      w.From,
			To:        w.To,
			Filter:    analyticsReportFilter(r),
			Limit:     reportstore.MaxBlockedDaysIssueLimit,
		})
		return readErr
	})
	if errors.Is(err, reportstore.ErrPopulationExceeded) {
		return context.WithValue(ctx, preloadedBlockedNightsKey{}, &preloadedBlockedNights{partial: true}), nil
	}
	if err != nil {
		return ctx, err
	}
	if !readerAvailable {
		return ctx, nil
	}
	byProject := make(map[tracker.ProjectID][]operatortool.AnalyticsBlockedNight, len(perProject))
	for _, proj := range perProject {
		byProject[proj.ProjectID] = convertBlockedDays(proj.Days)
	}
	return context.WithValue(ctx, preloadedBlockedNightsKey{}, &preloadedBlockedNights{byProject: byProject}), nil
}

func (s *Service) ProjectBlockedNights(ctx context.Context, scope hubscope.NativeScope, r operatortool.AnalyticsRequest, out *reportdata.NativeAnalyticsProject) error {
	if preloaded, ok := ctx.Value(preloadedBlockedNightsKey{}).(*preloadedBlockedNights); ok && preloaded != nil {
		if preloaded.partial {
			out.Partial = true
			out.Unavailable = append(out.Unavailable, "blocked_nights_complete_population")
			return nil
		}
		if nights, found := preloaded.byProject[scope.Project]; found {
			out.BlockedNights = nights
		}
		return nil
	}
	repository, ok := s.deps.TenantRepository.(tenantstore.SnapshotRepository)
	if !ok {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	var perProject []reportstore.ProjectBlockedDays
	var readerAvailable bool
	err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
		principal, err := s.SnapshotPrincipal(ctx, reader, scope)
		if err != nil {
			return err
		}
		blockedReader, ok := reader.(reportstore.BlockedDaysReader)
		if !ok {
			return nil
		}
		readerAvailable = true
		perProject, err = blockedReader.ReadBlockedDays(ctx, reportstore.BlockedDaysQuery{
			Projects:  []tracker.ProjectID{scope.Project},
			Principal: principal,
			From:      out.Window.From,
			To:        out.Window.To,
			Filter:    analyticsReportFilter(r),
			Limit:     reportstore.MaxBlockedDaysIssueLimit,
		})
		return err
	})
	if errors.Is(err, reportstore.ErrPopulationExceeded) {
		out.Partial = true
		out.Unavailable = append(out.Unavailable, "blocked_nights_complete_population")
		return nil
	}
	if err != nil {
		return err
	}
	if !readerAvailable || len(perProject) == 0 {
		return nil
	}
	out.BlockedNights = convertBlockedDays(perProject[0].Days)
	return nil
}
