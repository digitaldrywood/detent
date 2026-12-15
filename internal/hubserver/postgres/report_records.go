package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/accountstore"
	"github.com/digitaldrywood/detent/internal/hubserver/activitystore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/reportrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type ReportEventProjectionImport = reportrecords.EventProjectionImport
type ReportLandingImport = reportrecords.LandingImport
type ReportUsageImportCoverage = reportrecords.UsageImportCoverage

var _ reportstore.Reader = (*session)(nil)
var _ reportstore.OpenReader = (*session)(nil)
var _ reportstore.UsageReader = (*session)(nil)
var _ reportstore.RollupReader = (*session)(nil)
var _ reportstore.RollupWriter = (*session)(nil)
var _ reportstore.BlockedDaysReader = (*session)(nil)
var _ accountstore.SummaryDeliveryRepository = (*Repository)(nil)

func (s *session) ReadOpenFacts(ctx context.Context, query reportstore.OpenQuery) ([]reportstore.OpenFact, error) {
	return reportrecords.ReadOpenFacts(ctx, s.transactionHandle(), query)
}

func (s *session) ReadOverviewFacts(ctx context.Context, query reportstore.OverviewQuery) ([]reportstore.OverviewFact, error) {
	return reportrecords.ReadOverviewFacts(ctx, s.transactionHandle(), query)
}

func (s *session) ReadFacets(ctx context.Context, projects []tracker.ProjectID, from, to time.Time, principal string, limit int) (reportstore.Facets, error) {
	now, err := s.leaseTime(ctx)
	if err != nil {
		return reportstore.Facets{}, mapError(ctx, err)
	}
	return reportrecords.ReadFacets(ctx, s.transactionHandle(), projects, from, to, principal, limit, now)
}

func (s *session) ReadAttemptFacts(ctx context.Context, query reportstore.AttemptQuery) ([]reportstore.AttemptFact, error) {
	now, err := s.leaseTime(ctx)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	return reportrecords.ReadAttemptFacts(ctx, s.transactionHandle(), query, now)
}

func (s *session) HasPriorData(ctx context.Context, projects []tracker.ProjectID, before time.Time, principal string) (bool, error) {
	return reportrecords.HasPriorData(ctx, s.transactionHandle(), projects, before, principal)
}

func (s *session) HasPriorProjects(ctx context.Context, projects []tracker.ProjectID, before time.Time) (bool, error) {
	return reportrecords.HasPriorProjects(ctx, s.transactionHandle(), projects, before)
}

func (s *session) ReadAnalyticsAttemptPage(ctx context.Context, query reportstore.AnalyticsAttemptQuery) (reportstore.AnalyticsAttemptPage, error) {
	return reportrecords.ReadAnalyticsAttemptPage(ctx, s.transactionHandle(), query)
}

func (s *session) ReadCohortWorkItems(ctx context.Context, q reportstore.OverviewQuery) ([]tracker.NativeWorkItemID, error) {
	return reportrecords.ReadCohortWorkItems(ctx, s.transactionHandle(), q)
}

func (s *session) ReadHistory(ctx context.Context, query reportstore.OverviewQuery) ([]reportstore.ProjectHistory, error) {
	return reportrecords.ReadHistory(ctx, s.transactionHandle(), query)
}

func (s *session) ReadBlockedDays(ctx context.Context, query reportstore.BlockedDaysQuery) ([]reportstore.ProjectBlockedDays, error) {
	return reportrecords.ReadBlockedDays(ctx, s.transactionHandle(), query)
}

func (s *session) ReadHistoryIssueEvents(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID, cursor reportstore.HistoryEventCursor, limit int) (reportstore.HistoryEventPage, error) {
	if err := checkPage(limit); err != nil {
		return reportstore.HistoryEventPage{}, err
	}
	if project == "" || item == "" || cursor.After < 0 || cursor.Through < 0 || cursor.After > cursor.Through {
		return reportstore.HistoryEventPage{}, corestore.ErrInvalidCursor
	}
	if _, err := s.WorkItem(ctx, project, item); err != nil {
		return reportstore.HistoryEventPage{}, err
	}
	return reportrecords.ReadHistoryIssueEvents(ctx, s.transactionHandle(), project, item, cursor, limit)
}

func (s *session) ReadAnalyticsResidencePage(ctx context.Context, query eventstore.AnalyticsResidenceQuery) (eventstore.AnalyticsResidencePage, error) {
	return reportrecords.ReadAnalyticsResidencePage(ctx, s.transactionHandle(), query)
}

func (s *session) ReadLandingFacts(ctx context.Context, query reportstore.OverviewQuery) ([]reportstore.LandingFact, error) {
	return reportrecords.ReadLandingFacts(ctx, s.transactionHandle(), query)
}

func (s *session) ReadEscapeFacts(ctx context.Context, query reportstore.OverviewQuery) ([]reportstore.EscapeFact, error) {
	return reportrecords.ReadEscapeFacts(ctx, s.transactionHandle(), query)
}

func (s *session) ReadAnalyticsWorkflowPage(ctx context.Context, q eventstore.AnalyticsWorkflowQuery) (eventstore.AnalyticsWorkflowPage, error) {
	return reportrecords.ReadAnalyticsWorkflowPage(ctx, s.transactionHandle(), q)
}

func (s *session) ReadAnalyticsLandingPage(ctx context.Context, q eventstore.AnalyticsLandingQuery) (eventstore.AnalyticsLandingPage, error) {
	return reportrecords.ReadAnalyticsLandingPage(ctx, s.transactionHandle(), q)
}

func (s *session) ReadAnalyticsEvidencePage(ctx context.Context, q eventstore.AnalyticsEvidenceQuery) (eventstore.AnalyticsEvidencePage, error) {
	return reportrecords.ReadAnalyticsEvidencePage(ctx, s.transactionHandle(), q)
}

func (s *session) QualityEscapeOccurrence(ctx context.Context, change, version, occurrence string) (eventstore.Evidence, error) {
	return reportrecords.QualityEscapeOccurrence(ctx, s.transactionHandle(), change, version, occurrence)
}

func (s *session) ReadReportUsage(ctx context.Context, query reportstore.OverviewQuery) ([]reportstore.UsageFact, error) {
	now, err := s.leaseTime(ctx)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	return reportrecords.ReadReportUsage(ctx, s.transactionHandle(), query, now)
}

func (s *session) RefreshReportUsage(ctx context.Context, records []billingstore.CostObservation) error {
	return reportrecords.RefreshReportUsage(ctx, s.transactionHandle(), records, s.validateBillingCost)
}

func (s *session) ReadReportUsageCoverage(ctx context.Context, query reportstore.OverviewQuery) (bool, error) {
	now, err := s.leaseTime(ctx)
	if err != nil {
		return false, mapError(ctx, err)
	}
	return reportrecords.ReadReportUsageCoverage(ctx, s.transactionHandle(), query, now)
}

func (s *session) ReadAnalyticsUsagePage(ctx context.Context, query reportstore.AnalyticsUsageQuery) (reportstore.AnalyticsUsagePage, error) {
	return reportrecords.ReadAnalyticsUsagePage(ctx, s.transactionHandle(), query)
}

func (s *session) RecordAttemptUsage(ctx context.Context, report reportstore.AttemptUsage) error {
	return reportrecords.RecordAttemptUsage(ctx, s.transactionHandle(), report, s.readOnly, s.leaseClock, s.validateStoredBillingCost)
}

func (s *session) ReplayAttemptUsage(ctx context.Context, replay reportstore.UsageReplay) (bool, error) {
	return reportrecords.ReplayAttemptUsage(ctx, s.transactionHandle(), replay, s.readOnly, s.leaseClock, s.validateStoredBillingCost)
}

func (s *session) NextPendingUsageAttempt(ctx context.Context, afterProject tracker.ProjectID, afterAttempt string) (reportstore.PendingUsageAttempt, error) {
	return reportrecords.NextPendingUsageAttempt(ctx, s.transactionHandle(), afterProject, afterAttempt)
}

func (s *session) ReadSummaryAttention(ctx context.Context, query reportstore.SummaryAttentionQuery) ([]reportstore.SummaryAttentionCandidate, error) {
	return reportrecords.ReadSummaryAttention(ctx, s.transactionHandle(), query)
}

func (s *session) SummaryProjects(ctx context.Context, user string, limit int) ([]accountstore.SummaryProject, error) {
	return reportrecords.SummaryProjects(ctx, s.transactionHandle(), user, limit)
}

func (s *session) ReadSummaryUsage(ctx context.Context, project tracker.ProjectID, principal string, from, to time.Time, lifetime []tracker.NativeWorkItemID) ([]reportstore.UsageFact, error) {
	return reportrecords.ReadSummaryUsage(ctx, s.transactionHandle(), project, principal, from, to, lifetime)
}

func (s *session) ReadCompletionCosts(ctx context.Context, query reportstore.CompletionCostQuery) ([]reportstore.CompletionCostFact, error) {
	return reportrecords.ReadCompletionCosts(ctx, s.transactionHandle(), query)
}

func (r *Repository) ImportReportEventProjection(ctx context.Context, event eventstore.Event) error {
	_, err := r.ImportReportEventProjections(ctx, []ReportEventProjectionImport{{Event: event}})
	return err
}

func (r *Repository) ImportReportEventProjections(ctx context.Context, records []ReportEventProjectionImport) (int, error) {
	organization, err := reportrecords.ValidateEventProjectionImports(records)
	if err != nil {
		return 0, err
	}
	legacyAnchors := 0
	err = r.internalWrite(ctx, organization, func(s *session) error {
		var err error
		legacyAnchors, err = reportrecords.ImportEvents(ctx, s.transactionHandle(), records)
		return err
	})
	if err != nil {
		return 0, err
	}
	return legacyAnchors, nil
}

func (r *Repository) ImportReportEscapeProjection(ctx context.Context, evidence eventstore.Evidence) error {
	return r.ImportReportEscapeProjections(ctx, []eventstore.Evidence{evidence})
}

func (r *Repository) ImportReportEscapeProjections(ctx context.Context, records []eventstore.Evidence) error {
	organization, err := reportrecords.ValidateEscapeProjectionImports(records)
	if err != nil {
		return err
	}
	return r.internalWrite(ctx, organization, func(s *session) error {
		return reportrecords.ImportEscapes(ctx, s.transactionHandle(), records)
	})
}

func (r *Repository) ImportReportChangeLanding(ctx context.Context, record eventstore.Change, proof eventstore.LandingReceipt) error {
	frozen, err := eventstore.VersionLandingFromChange(record)
	if err != nil {
		return err
	}
	return r.ImportReportChangeLandings(ctx, []ReportLandingImport{{Change: record, Receipt: proof, Frozen: frozen}})
}

func (r *Repository) ImportReportChangeLandings(ctx context.Context, records []ReportLandingImport) error {
	organization, err := reportrecords.ValidateLandingImports(records)
	if err != nil {
		return err
	}
	return r.internalWrite(ctx, organization, func(s *session) error {
		return reportrecords.ImportLandings(ctx, s.transactionHandle(), records)
	})
}

func (r *Repository) ImportReportUsageFact(ctx context.Context, record reportstore.UsageRecord) error {
	return r.ImportReportUsageFacts(ctx, []reportstore.UsageRecord{record})
}

func (r *Repository) ImportReportUsageFacts(ctx context.Context, records []reportstore.UsageRecord) error {
	organization, err := reportrecords.ValidateUsageImports(records)
	if err != nil {
		return err
	}
	return r.internalWrite(ctx, organization, func(s *session) error {
		return reportrecords.ImportUsage(ctx, s.transactionHandle(), records)
	})
}

func (r *Repository) VerifyReportUsageImport(ctx context.Context, organization tracker.OrganizationID, attempt, sha string, expected int64) error {
	return r.VerifyReportUsageImports(ctx, organization, sha, []ReportUsageImportCoverage{{AttemptID: attempt, RowCount: expected}})
}

func (r *Repository) VerifyReportUsageImports(ctx context.Context, organization tracker.OrganizationID, sha string, records []ReportUsageImportCoverage) error {
	if err := reportrecords.ValidateUsageImportCoverage(organization, sha, records); err != nil {
		return err
	}
	return r.internalWrite(ctx, organization, func(s *session) error {
		return reportrecords.VerifyUsageBatch(ctx, s.transactionHandle(), sha, records)
	})
}

func (r *Repository) RefreshReportUsagePage(ctx context.Context, organization tracker.OrganizationID, objects attachment.DetailStore, after string, limit int) (string, int, error) {
	if organization == "" || objects == nil || limit < 1 || limit > 100 {
		return after, 0, errors.New("invalid report usage refresh page")
	}
	if count, err := r.refreshHistoricalReportUsage(ctx, organization, limit, ""); err != nil || count > 0 {
		return after, count, err
	}
	var page []reportrecords.UsageRefreshCandidate
	err := r.transaction(ctx, organization, corestore.Background, true, func(s *session) error {
		var err error
		page, err = reportrecords.ReadUsageRefreshCandidates(ctx, s.transactionHandle(), after, limit)
		return err
	})
	if err != nil {
		return after, 0, err
	}
	prepared, err := reportrecords.PrepareUsageRefresh(ctx, organization, objects, page)
	if err != nil {
		return after, 0, err
	}
	if len(prepared) > 0 {
		if err := r.internalWrite(ctx, organization, func(s *session) error {
			return reportrecords.RefreshReportUsage(ctx, s.transactionHandle(), prepared, s.validateStoredBillingCost)
		}); err != nil {
			return after, 0, err
		}
	}
	if len(page) > 0 {
		after = page[len(page)-1].Key
	}
	return after, len(page), nil
}

func (r *Repository) refreshHistoricalReportUsage(ctx context.Context, organization tracker.OrganizationID, limit int, attempt string) (int, error) {
	count := 0
	err := r.transaction(ctx, organization, corestore.Background, false, func(s *session) error {
		var err error
		count, err = reportrecords.RefreshHistoricalUsage(ctx, s.transactionHandle(), limit, attempt)
		return err
	})
	return count, err
}

func (r *Repository) RefreshAttemptReportUsage(ctx context.Context, organization tracker.OrganizationID, attempt string, limit int) (bool, error) {
	if organization == "" || attempt == "" || limit < 1 || limit > 100 {
		return false, corestore.ErrInvalidPage
	}
	if _, err := r.refreshHistoricalReportUsage(ctx, organization, limit, attempt); err != nil {
		return false, err
	}
	var unknown bool
	err := r.transaction(ctx, organization, corestore.Background, true, func(s *session) error {
		var err error
		unknown, err = reportrecords.HasUnknownAttemptUsage(ctx, s.transactionHandle(), attempt)
		return err
	})
	return !unknown, err
}

func (r *Repository) DueSummaries(ctx context.Context, org tracker.OrganizationID, now time.Time) ([]accountstore.SummaryRecipient, error) {
	out := []accountstore.SummaryRecipient{}
	err := r.transaction(ctx, org, corestore.Background, true, func(s *session) error {
		var err error
		out, err = reportrecords.DueSummaries(ctx, s.transactionHandle(), now)
		return err
	})
	return out, err
}

func (r *Repository) SummaryStatus(ctx context.Context, org tracker.OrganizationID, user string, end time.Time) (string, error) {
	var status string
	err := r.transaction(ctx, org, corestore.Background, true, func(s *session) error {
		var err error
		status, err = reportrecords.SummaryStatus(ctx, s.transactionHandle(), user, end)
		return err
	})
	return status, err
}

func (r *Repository) ClaimSummary(ctx context.Context, org tracker.OrganizationID, receipt accountstore.SummaryReceipt) (bool, error) {
	var claimed bool
	err := r.transaction(ctx, org, corestore.Background, false, func(s *session) error {
		var err error
		claimed, err = reportrecords.ClaimSummary(ctx, s.transactionHandle(), receipt)
		return err
	})
	return claimed, err
}

func (r *Repository) FinishSummary(ctx context.Context, org tracker.OrganizationID, receipt accountstore.SummaryReceipt) error {
	return r.transaction(ctx, org, corestore.Background, false, func(s *session) error {
		return reportrecords.FinishSummary(ctx, s.transactionHandle(), receipt)
	})
}

func (r *Repository) AdvanceSummary(ctx context.Context, org tracker.OrganizationID, receipt accountstore.SummaryReceipt) error {
	return r.transaction(ctx, org, corestore.Background, false, func(s *session) error {
		return reportrecords.AdvanceSummary(ctx, s.transactionHandle(), receipt)
	})
}

func (s *session) ListReportShippedRollups(ctx context.Context, projects []tracker.ProjectID) ([]reportstore.ShippedRollup, error) {
	return reportrecords.ListReportShippedRollups(ctx, s.transactionHandle(), projects)
}

func (s *session) ListActiveReportProjects(ctx context.Context, limit int) ([]tracker.ProjectID, error) {
	return reportrecords.ListActiveReportProjects(ctx, s.transactionHandle(), limit)
}

func (s *session) ListActiveReportProjectMeta(ctx context.Context, limit int) ([]reportstore.ReportProjectMeta, error) {
	return reportrecords.ListActiveReportProjectMeta(ctx, s.transactionHandle(), limit)
}

func (s *session) ListReportRollupCoverage(ctx context.Context, projects []tracker.ProjectID) ([]reportstore.RollupCoverage, error) {
	return reportrecords.ListReportRollupCoverage(ctx, s.transactionHandle(), projects)
}

func (s *session) QueryReportRollups(ctx context.Context, projects []tracker.ProjectID, from, to, origin time.Time, bucket time.Duration) ([]reportstore.HourlyRollup, error) {
	return reportrecords.QueryReportRollups(ctx, s.transactionHandle(), projects, from, to, origin, bucket)
}

func (s *session) QueryReportActorsSummary(ctx context.Context, projects []tracker.ProjectID, from, split, to time.Time) ([]reportstore.ActorSummary, error) {
	return reportrecords.QueryReportActorsSummary(ctx, s.transactionHandle(), projects, from, split, to)
}

func (s *session) RefreshReportShippedRollup(ctx context.Context, project tracker.ProjectID, now time.Time) error {
	return reportrecords.RefreshReportShippedRollup(ctx, s.transactionHandle(), project, now)
}

func (s *session) ReplaceReportHourlyRollups(ctx context.Context, project tracker.ProjectID, rangeFrom, rangeTo time.Time, rollups []reportstore.HourlyRollup, actors []reportstore.HourlyActor, coveredFrom, coveredTo, refreshedAt time.Time) (bool, error) {
	return reportrecords.ReplaceReportHourlyRollups(ctx, s.transactionHandle(), project, rangeFrom, rangeTo, rollups, actors, coveredFrom, coveredTo, refreshedAt)
}

func (s *session) ListActivityTypicalRollups(ctx context.Context, projects []tracker.ProjectID, windowDays int) ([]activitystore.IssueTypicalRow, error) {
	return reportrecords.ListActivityTypicalRollups(ctx, s.transactionHandle(), projects, windowDays)
}

func (s *session) ReplaceActivityTypicalRollups(ctx context.Context, project tracker.ProjectID, windowDays int, rows []activitystore.IssueTypicalRow, refreshedAt time.Time) error {
	return reportrecords.ReplaceActivityTypicalRollups(ctx, s.transactionHandle(), project, windowDays, rows, refreshedAt)
}

func (s *session) PruneSupersededReportEventFacts(ctx context.Context, cutoff time.Time, attemptLimit, eventLimit int) (int64, error) {
	return reportrecords.PruneSupersededReportEventFacts(ctx, s.transactionHandle(), cutoff, attemptLimit, eventLimit)
}
