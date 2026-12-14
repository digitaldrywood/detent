package healthrecords

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/healthstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type HealthRecord = pgquery.HealthFinding
type HealthProjectLink = pgquery.HealthFindingProject
type HealthIssueLink = pgquery.HealthFindingIssue
type HealthRecordInput = pgquery.HealthRecordParams
type RecentHealthFingerprintInput = pgquery.RecentHealthFingerprintParams
type HealthRecordProjectsInput = pgquery.HealthRecordProjectsParams
type HealthRecordIssuesInput = pgquery.HealthRecordIssuesParams
type CreateHealthRecordInput = pgquery.CreateHealthRecordParams
type UpdateHealthRecordInput = pgquery.UpdateHealthRecordParams
type LinkHealthProjectInput = pgquery.LinkHealthProjectParams
type LinkHealthIssueInput = pgquery.LinkHealthIssueParams
type PutHealthBaselineInput = pgquery.PutHealthBaselineParams
type ClearHealthBaselineInput = pgquery.ClearHealthBaselineParams
type PutHealthTickInput = pgquery.PutHealthTickParams
type HealthEvaluationRecordsInput = pgquery.HealthEvaluationRecordsParams
type RecordHealthSlackStatusInput = pgquery.RecordHealthSlackStatusParams
type ReplaceHealthProjectLinksInput struct {
	OrganizationID tracker.OrganizationID
	FindingID      string
	ProjectIds     []string
}

type HealthReader interface {
	HealthEvaluationRecords(context.Context, HealthEvaluationRecordsInput) ([]HealthRecord, error)
	healthstore.Reader
	HealthTick(context.Context) (time.Time, error)
	HealthRecord(context.Context, HealthRecordInput) (HealthRecord, error)
	RecentHealthFingerprint(context.Context, RecentHealthFingerprintInput) (HealthRecord, error)
	HealthRecordProjects(context.Context, HealthRecordProjectsInput) ([]HealthProjectLink, error)
	HealthRecordIssues(context.Context, HealthRecordIssuesInput) ([]HealthIssueLink, error)
}

type HealthWriter interface {
	ReplaceHealthProjectLinks(context.Context, ReplaceHealthProjectLinksInput) error
	HealthReader
	healthstore.PageMaintainer
	CreateHealthRecord(context.Context, CreateHealthRecordInput) (HealthRecord, error)
	UpdateHealthRecord(context.Context, UpdateHealthRecordInput) (HealthRecord, error)
	LinkHealthProject(context.Context, LinkHealthProjectInput) error
	LinkHealthIssue(context.Context, LinkHealthIssueInput) error
	PutHealthBaseline(context.Context, PutHealthBaselineInput) error
	ClearHealthBaseline(context.Context, ClearHealthBaselineInput) error
	PutHealthTick(context.Context, PutHealthTickInput) error
	RecordHealthSlackStatus(context.Context, RecordHealthSlackStatusInput) error
}

func Record(ctx context.Context, tx pgcore.Transaction, arg HealthRecordInput) (HealthRecord, error) {
	if err := tx.CheckOrganization(arg.OrganizationID); err != nil {
		return HealthRecord{}, err
	}

	row, err := tx.Queries.HealthRecord(ctx, arg)

	return row, pgcore.MapError(ctx, err)
}

func RecentFingerprint(ctx context.Context, tx pgcore.Transaction, arg RecentHealthFingerprintInput) (HealthRecord, error) {
	if err := tx.CheckOrganization(arg.OrganizationID); err != nil {
		return HealthRecord{}, err
	}
	if arg.ResolvedAt == nil || arg.ResolvedAt.IsZero() {
		return HealthRecord{}, corestore.ErrInvalidPage
	}
	row, err := tx.Queries.RecentHealthFingerprint(ctx, arg)

	return row, pgcore.MapError(ctx, err)
}

func RecordProjects(ctx context.Context, tx pgcore.Transaction, arg HealthRecordProjectsInput) ([]HealthProjectLink, error) {
	if err := tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if err := checkPage(int(arg.Limit)); err != nil {
		return nil, err
	}
	row, err := tx.Queries.HealthRecordProjects(ctx, arg)

	return row, pgcore.MapError(ctx, err)
}

func RecordIssues(ctx context.Context, tx pgcore.Transaction, arg HealthRecordIssuesInput) ([]HealthIssueLink, error) {
	if err := tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if err := checkPage(int(arg.Limit)); err != nil {
		return nil, err
	}
	row, err := tx.Queries.HealthRecordIssues(ctx, arg)

	return row, pgcore.MapError(ctx, err)
}

func CreateRecord(ctx context.Context, tx pgcore.Transaction, arg CreateHealthRecordInput) (HealthRecord, error) {
	if err := tx.CheckOrganization(arg.OrganizationID); err != nil {
		return HealthRecord{}, err
	}
	if arg.ID == "" || arg.Fingerprint == "" || arg.OpenedAt.IsZero() || arg.LastSeenAt.Before(arg.OpenedAt) || eventstore.Reference(arg.EvidenceObjectKey, arg.EvidenceSha256, arg.EvidenceBytes, arg.EvidenceContentBytes).Validate(string(tx.Organization)) != nil {
		return HealthRecord{}, corestore.ErrInvalidPage
	}
	row, err := tx.Queries.CreateHealthRecord(ctx, arg)

	return row, pgcore.MapError(ctx, err)
}

func UpdateRecord(ctx context.Context, tx pgcore.Transaction, arg UpdateHealthRecordInput, recordDelta func(tracker.ProjectID, viewstore.BoardDelta) error) (HealthRecord, error) {
	if err := tx.CheckOrganization(arg.OrganizationID); err != nil {
		return HealthRecord{}, err
	}
	if arg.ExpectedRevision < 1 || arg.LastSeenAt.IsZero() || arg.ResolvedAt != nil && arg.ResolvedAt.Before(arg.LastSeenAt) || eventstore.Reference(arg.EvidenceObjectKey, arg.EvidenceSha256, arg.EvidenceBytes, arg.EvidenceContentBytes).Validate(string(tx.Organization)) != nil {
		return HealthRecord{}, corestore.ErrInvalidPage
	}
	row, err := tx.Queries.UpdateHealthRecord(ctx, arg)
	if err := pgcore.Updated(ctx, err); err != nil {
		return HealthRecord{}, err
	}
	after := tracker.ProjectID("")
	for {
		projects, err := tx.Queries.HealthRecordProjects(ctx, pgquery.HealthRecordProjectsParams{OrganizationID: arg.OrganizationID, FindingID: arg.ID, AfterProjectID: after, Limit: corestore.MaxPageSize})
		if err != nil {
			return HealthRecord{}, pgcore.MapError(ctx, err)
		}
		for _, project := range projects {
			if err := recordHealthProjectDelta(recordDelta, project.ProjectID, row, "upsert"); err != nil {
				return HealthRecord{}, err
			}
		}
		if len(projects) < corestore.MaxPageSize {
			return row, nil
		}
		after = projects[len(projects)-1].ProjectID
	}
}

func LinkProject(ctx context.Context, tx pgcore.Transaction, arg LinkHealthProjectInput, recordDelta func(tracker.ProjectID, viewstore.BoardDelta) error) error {
	if err := tx.CheckOrganization(arg.OrganizationID); err != nil {
		return err
	}

	count, err := tx.Queries.LinkHealthProject(ctx, arg)
	if err != nil || count == 0 {
		return pgcore.MapError(ctx, err)
	}
	row, err := tx.Queries.HealthRecord(ctx, pgquery.HealthRecordParams{OrganizationID: arg.OrganizationID, ID: arg.FindingID})
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	return recordHealthProjectDelta(recordDelta, arg.ProjectID, row, "upsert")
}

func LinkIssue(ctx context.Context, tx pgcore.Transaction, arg LinkHealthIssueInput) error {
	if err := tx.CheckOrganization(arg.OrganizationID); err != nil {
		return err
	}

	err := tx.Queries.LinkHealthIssue(ctx, arg)
	return pgcore.MapError(ctx, err)
}

func PutBaseline(ctx context.Context, tx pgcore.Transaction, arg PutHealthBaselineInput) error {
	if err := tx.CheckOrganization(arg.OrganizationID); err != nil {
		return err
	}

	err := tx.Queries.PutHealthBaseline(ctx, arg)
	return pgcore.MapError(ctx, err)
}

func ClearBaseline(ctx context.Context, tx pgcore.Transaction, arg ClearHealthBaselineInput) error {
	if err := tx.CheckOrganization(arg.OrganizationID); err != nil {
		return err
	}

	err := tx.Queries.ClearHealthBaseline(ctx, arg)
	return pgcore.MapError(ctx, err)
}

func PutTick(ctx context.Context, tx pgcore.Transaction, arg PutHealthTickInput) error {
	if err := tx.CheckOrganization(arg.OrganizationID); err != nil {
		return err
	}
	if arg.LastTickAt.IsZero() {
		return corestore.ErrInvalidPage
	}
	err := tx.Queries.PutHealthTick(ctx, arg)
	return pgcore.MapError(ctx, err)
}

func Tick(ctx context.Context, tx pgcore.Transaction) (time.Time, error) {
	row, err := tx.Queries.HealthTick(ctx, tx.Organization)
	return row, pgcore.MapError(ctx, err)
}

func EvaluationRecords(ctx context.Context, tx pgcore.Transaction, arg HealthEvaluationRecordsInput) ([]HealthRecord, error) {
	if err := tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if err := checkPage(int(arg.Limit)); err != nil {
		return nil, err
	}
	rows, err := tx.Queries.HealthEvaluationRecords(ctx, arg)
	return rows, pgcore.MapError(ctx, err)
}

func ReplaceProjectLinks(ctx context.Context, tx pgcore.Transaction, arg ReplaceHealthProjectLinksInput, recordDelta func(tracker.ProjectID, viewstore.BoardDelta) error) error {
	if err := tx.CheckOrganization(arg.OrganizationID); err != nil {
		return err
	}
	finding, err := tx.Queries.HealthRecord(ctx, pgquery.HealthRecordParams{OrganizationID: arg.OrganizationID, ID: arg.FindingID})
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	wanted := make(map[tracker.ProjectID]bool, len(arg.ProjectIds))
	for _, project := range arg.ProjectIds {
		wanted[tracker.ProjectID(project)] = true
	}
	after := tracker.ProjectID("")
	for {
		rows, err := tx.Queries.HealthRecordProjects(ctx, pgquery.HealthRecordProjectsParams{OrganizationID: arg.OrganizationID, FindingID: arg.FindingID, AfterProjectID: after, Limit: corestore.MaxPageSize})
		if err != nil {
			return pgcore.MapError(ctx, err)
		}
		for _, row := range rows {
			if !wanted[row.ProjectID] {
				count, err := tx.Queries.UnlinkHealthProject(ctx, pgquery.UnlinkHealthProjectParams{OrganizationID: arg.OrganizationID, FindingID: arg.FindingID, ProjectID: row.ProjectID})
				if err != nil {
					return pgcore.MapError(ctx, err)
				}
				if count != 0 {
					if err := recordHealthProjectDelta(recordDelta, row.ProjectID, finding, "delete"); err != nil {
						return err
					}
				}
			}
		}
		if len(rows) < corestore.MaxPageSize {
			return nil
		}
		after = rows[len(rows)-1].ProjectID
	}
}

func recordHealthProjectDelta(recordDelta func(tracker.ProjectID, viewstore.BoardDelta) error, project tracker.ProjectID, finding HealthRecord, kind string) error {
	status := finding.Severity
	if finding.ResolvedAt != nil {
		status = "resolved"
	}
	return recordDelta(project, viewstore.BoardDelta{Topic: "health", EntityID: finding.ID, EntityRevision: new(finding.Revision), Kind: kind, Status: status})
}

func RecordSlackStatus(ctx context.Context, tx pgcore.Transaction, arg RecordHealthSlackStatusInput) error {
	if err := tx.CheckOrganization(arg.OrganizationID); err != nil {
		return err
	}
	if arg.ID == "" || arg.At.IsZero() || arg.StatusCode < 0 || arg.StatusCode > 599 {
		return corestore.ErrInvalidPage
	}
	count, err := tx.Queries.RecordHealthSlackStatus(ctx, arg)
	return pgcore.Affected(ctx, count, err)
}
