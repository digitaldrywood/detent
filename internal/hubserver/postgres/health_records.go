package postgres

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/healthstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/healthrecords"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type HealthRecord = healthrecords.HealthRecord
type HealthProjectLink = healthrecords.HealthProjectLink
type HealthIssueLink = healthrecords.HealthIssueLink
type HealthRecordInput = healthrecords.HealthRecordInput
type RecentHealthFingerprintInput = healthrecords.RecentHealthFingerprintInput
type HealthRecordProjectsInput = healthrecords.HealthRecordProjectsInput
type HealthRecordIssuesInput = healthrecords.HealthRecordIssuesInput
type CreateHealthRecordInput = healthrecords.CreateHealthRecordInput
type UpdateHealthRecordInput = healthrecords.UpdateHealthRecordInput
type LinkHealthProjectInput = healthrecords.LinkHealthProjectInput
type LinkHealthIssueInput = healthrecords.LinkHealthIssueInput
type PutHealthBaselineInput = healthrecords.PutHealthBaselineInput
type ClearHealthBaselineInput = healthrecords.ClearHealthBaselineInput
type PutHealthTickInput = healthrecords.PutHealthTickInput
type HealthEvaluationRecordsInput = healthrecords.HealthEvaluationRecordsInput
type RecordHealthSlackStatusInput = healthrecords.RecordHealthSlackStatusInput
type ReplaceHealthProjectLinksInput = healthrecords.ReplaceHealthProjectLinksInput
type HealthReader = healthrecords.HealthReader
type HealthWriter = healthrecords.HealthWriter

func (r *Repository) ReadHealth(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, run func(HealthReader) error) error {
	return r.transaction(ctx, org, workload, true, func(s *session) error { return run(s) })
}

func (r *Repository) WriteHealth(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, run func(HealthWriter) error) error {
	return r.transaction(ctx, org, workload, false, func(s *session) error { return run(s) })
}

func (s *session) HealthSummaryFindings(ctx context.Context, limit int) ([]healthstore.Finding, error) {
	return healthrecords.SummaryFindings(ctx, s.transactionHandle(), limit)
}

func (s *session) OpenHealthFindingsByFingerprints(ctx context.Context, fingerprints []string) ([]healthstore.Finding, error) {
	return healthrecords.OpenFindingsByFingerprints(ctx, s.transactionHandle(), fingerprints)
}

func (s *session) HealthFindings(ctx context.Context, project tracker.ProjectID, state string, since *time.Time, after int64, reporter string, limit int) (healthstore.Page, error) {
	return healthrecords.Findings(ctx, s.transactionHandle(), project, state, since, after, reporter, limit)
}

func (s *session) LegacyHealthFindings(ctx context.Context, project tracker.ProjectID, state string, since *time.Time, after int64, reporter string, limit int) (healthstore.Page, error) {
	return healthrecords.LegacyFindings(ctx, s.transactionHandle(), project, state, since, after, reporter, limit)
}

func (s *session) HealthSourceItems(ctx context.Context, project tracker.ProjectID, state string, after int64, limit int) ([]healthstore.ItemSource, error) {
	return healthrecords.SourceItems(ctx, s.transactionHandle(), project, state, after, limit)
}

func (s *session) HealthSourceQuestions(ctx context.Context, afterConversation, afterQuestion string, limit int) ([]healthstore.QuestionSource, error) {
	return healthrecords.SourceQuestions(ctx, s.transactionHandle(), afterConversation, afterQuestion, limit)
}

func (s *session) HealthSourceConversationQuestions(ctx context.Context, conversation, afterQuestion string, limit int) ([]healthstore.QuestionSource, error) {
	return healthrecords.SourceConversationQuestions(ctx, s.transactionHandle(), conversation, afterQuestion, limit)
}

func (s *session) HealthSourceBaselines(ctx context.Context, project tracker.ProjectID) ([]healthstore.Baseline, error) {
	return healthrecords.SourceBaselines(ctx, s.transactionHandle(), project)
}

func (s *session) NextHealthPage(ctx context.Context) (healthstore.Finding, error) {
	return healthrecords.NextPage(ctx, s.transactionHandle())
}

func (s *session) PublishHealthPage(ctx context.Context, r healthstore.Finding, e healthstore.Evidence) (bool, error) {
	return healthrecords.PublishPage(ctx, s.transactionHandle(), r, e)
}

func (s *session) AdvanceHealthPage(ctx context.Context, r healthstore.Finding) error {
	return healthrecords.AdvancePage(ctx, s.transactionHandle(), r)
}

func (s *session) RecordHealthScheduledReport(ctx context.Context, report healthstore.ScheduledReport) (healthstore.ScheduledReport, error) {
	return healthrecords.RecordScheduledReport(ctx, s.transactionHandle(), s.readOnly, report)
}

func (s *session) HealthScheduledReport(ctx context.Context, project tracker.ProjectID, repository, runID, runAttempt string) (healthstore.ScheduledReport, error) {
	return healthrecords.ScheduledReport(ctx, s.transactionHandle(), project, repository, runID, runAttempt)
}

func (s *session) HealthScheduledHistory(ctx context.Context, project tracker.ProjectID, now time.Time) (healthstore.ScheduledHistory, error) {
	return healthrecords.ScheduledHistory(ctx, s.transactionHandle(), project, now)
}

func (s *session) HealthRecord(ctx context.Context, arg HealthRecordInput) (HealthRecord, error) {
	return healthrecords.Record(ctx, s.transactionHandle(), arg)
}

func (s *session) RecentHealthFingerprint(ctx context.Context, arg RecentHealthFingerprintInput) (HealthRecord, error) {
	return healthrecords.RecentFingerprint(ctx, s.transactionHandle(), arg)
}

func (s *session) HealthRecordProjects(ctx context.Context, arg HealthRecordProjectsInput) ([]HealthProjectLink, error) {
	return healthrecords.RecordProjects(ctx, s.transactionHandle(), arg)
}

func (s *session) HealthRecordIssues(ctx context.Context, arg HealthRecordIssuesInput) ([]HealthIssueLink, error) {
	return healthrecords.RecordIssues(ctx, s.transactionHandle(), arg)
}

func (s *session) CreateHealthRecord(ctx context.Context, arg CreateHealthRecordInput) (HealthRecord, error) {
	return healthrecords.CreateRecord(ctx, s.transactionHandle(), arg)
}

func (s *session) UpdateHealthRecord(ctx context.Context, arg UpdateHealthRecordInput) (HealthRecord, error) {
	return healthrecords.UpdateRecord(ctx, s.transactionHandle(), arg, s.recordBoardDelta)
}

func (s *session) LinkHealthProject(ctx context.Context, arg LinkHealthProjectInput) error {
	return healthrecords.LinkProject(ctx, s.transactionHandle(), arg, s.recordBoardDelta)
}

func (s *session) LinkHealthIssue(ctx context.Context, arg LinkHealthIssueInput) error {
	return healthrecords.LinkIssue(ctx, s.transactionHandle(), arg)
}

func (s *session) PutHealthBaseline(ctx context.Context, arg PutHealthBaselineInput) error {
	return healthrecords.PutBaseline(ctx, s.transactionHandle(), arg)
}

func (s *session) ClearHealthBaseline(ctx context.Context, arg ClearHealthBaselineInput) error {
	return healthrecords.ClearBaseline(ctx, s.transactionHandle(), arg)
}

func (s *session) PutHealthTick(ctx context.Context, arg PutHealthTickInput) error {
	return healthrecords.PutTick(ctx, s.transactionHandle(), arg)
}

func (s *session) HealthTick(ctx context.Context) (time.Time, error) {
	return healthrecords.Tick(ctx, s.transactionHandle())
}

func (s *session) HealthEvaluationRecords(ctx context.Context, arg HealthEvaluationRecordsInput) ([]HealthRecord, error) {
	return healthrecords.EvaluationRecords(ctx, s.transactionHandle(), arg)
}

func (s *session) ReplaceHealthProjectLinks(ctx context.Context, arg ReplaceHealthProjectLinksInput) error {
	return healthrecords.ReplaceProjectLinks(ctx, s.transactionHandle(), arg, s.recordBoardDelta)
}

func (s *session) RecordHealthSlackStatus(ctx context.Context, arg RecordHealthSlackStatusInput) error {
	return healthrecords.RecordSlackStatus(ctx, s.transactionHandle(), arg)
}
