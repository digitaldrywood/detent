package healthrecords

import (
	"context"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/healthstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func RecordScheduledReport(ctx context.Context, tx pgcore.Transaction, readOnly bool, report healthstore.ScheduledReport) (healthstore.ScheduledReport, error) {
	if err := tx.CheckOrganization(report.OrganizationID); err != nil {
		return healthstore.ScheduledReport{}, err
	}
	if readOnly {
		return healthstore.ScheduledReport{}, corestore.ErrInvalidRelationship
	}
	if !report.Valid() || report.RecordedAt.IsZero() || report.ProjectID == "" {
		return healthstore.ScheduledReport{}, corestore.ErrInvalidRelationship
	}
	if _, err := tx.Queries.LockActiveProject(ctx, pgquery.LockActiveProjectParams{OrganizationID: tx.Organization, ID: report.ProjectID}); err != nil {
		return healthstore.ScheduledReport{}, pgcore.MapError(ctx, err)
	}
	var repository, profile string
	err := tx.DB.QueryRow(ctx, `SELECT COALESCE(NULLIF(settings.checkout_repository,''),settings.repository),project.profile
FROM projects project JOIN project_settings settings ON settings.organization_id=project.organization_id AND settings.project_id=project.id
WHERE project.organization_id=$1 AND project.id=$2 AND project.deleted_at IS NULL`, tx.Organization, report.ProjectID).Scan(&repository, &profile)
	if err != nil {
		return healthstore.ScheduledReport{}, pgcore.MapError(ctx, err)
	}
	if profile != "native" || !strings.EqualFold(repository, report.Repository) {
		return healthstore.ScheduledReport{}, corestore.ErrInvalidRelationship
	}
	_, err = tx.DB.Exec(ctx, `INSERT INTO health_scheduled_reports(organization_id,project_id,repository,run_id,run_attempt,run_url,head_sha,conclusion,recorded_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (organization_id,project_id,repository,run_id,run_attempt) DO NOTHING`, tx.Organization, report.ProjectID, report.Repository, report.RunID, report.RunAttempt, report.RunURL, report.HeadSHA, report.Conclusion, report.RecordedAt)
	if err != nil {
		return healthstore.ScheduledReport{}, pgcore.MapError(ctx, err)
	}
	retained, err := ScheduledReport(ctx, tx, report.ProjectID, report.Repository, report.RunID, report.RunAttempt)
	if err != nil {
		return healthstore.ScheduledReport{}, err
	}
	if retained.ScheduledValidationReport != report.ScheduledValidationReport {
		return healthstore.ScheduledReport{}, corestore.ErrRevisionConflict
	}
	return retained, nil
}

func ScheduledReport(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, repository, runID, runAttempt string) (healthstore.ScheduledReport, error) {
	report := healthstore.ScheduledReport{OrganizationID: tx.Organization, ProjectID: project}
	report.Repository, report.RunID, report.RunAttempt = repository, runID, runAttempt
	err := tx.DB.QueryRow(ctx, `SELECT run_url,head_sha,conclusion,recorded_at FROM health_scheduled_reports WHERE organization_id=$1 AND project_id=$2 AND repository=$3 AND run_id=$4 AND run_attempt=$5`, tx.Organization, project, repository, runID, runAttempt).Scan(&report.RunURL, &report.HeadSHA, &report.Conclusion, &report.RecordedAt)
	if err != nil {
		return report, pgcore.MapError(ctx, err)
	}
	if !report.Valid() {
		return report, corestore.ErrInvalidRelationship
	}
	return report, nil
}

func ScheduledHistory(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, now time.Time) (healthstore.ScheduledHistory, error) {
	var result healthstore.ScheduledHistory
	var first, green *time.Time
	err := tx.DB.QueryRow(ctx, `SELECT (SELECT recorded_at FROM health_scheduled_reports WHERE organization_id=$1 AND project_id=$2 AND recorded_at<=$3 ORDER BY recorded_at,run_id,run_attempt LIMIT 1),(SELECT recorded_at FROM health_scheduled_reports WHERE organization_id=$1 AND project_id=$2 AND conclusion='success' AND recorded_at<=$3 ORDER BY recorded_at DESC,run_id DESC,run_attempt DESC LIMIT 1)`, tx.Organization, project, now).Scan(&first, &green)
	if first != nil {
		result.FirstReport = *first
	}
	if green != nil {
		result.LastGreen = *green
	}
	if err != nil {
		return result, pgcore.MapError(ctx, err)
	}
	rows, err := tx.DB.Query(ctx, `(SELECT repository,run_id,run_attempt,run_url,head_sha,conclusion,recorded_at FROM health_scheduled_reports WHERE organization_id=$1 AND project_id=$2 AND recorded_at<=$3 ORDER BY recorded_at DESC,run_id DESC,run_attempt DESC LIMIT 21) UNION (SELECT repository,run_id,run_attempt,run_url,head_sha,conclusion,recorded_at FROM health_scheduled_reports WHERE organization_id=$1 AND project_id=$2 AND conclusion='failure' AND recorded_at<=$3 ORDER BY recorded_at DESC,run_id DESC,run_attempt DESC LIMIT 2) ORDER BY recorded_at DESC,run_id DESC,run_attempt DESC`, tx.Organization, project, now)
	if err != nil {
		return result, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		report := healthstore.ScheduledReport{OrganizationID: tx.Organization, ProjectID: project}
		if err := rows.Scan(&report.Repository, &report.RunID, &report.RunAttempt, &report.RunURL, &report.HeadSHA, &report.Conclusion, &report.RecordedAt); err != nil {
			return result, pgcore.MapError(ctx, err)
		}
		if !report.Valid() {
			return result, corestore.ErrInvalidRelationship
		}
		result.Reports = append(result.Reports, report)
	}
	return result, pgcore.MapError(ctx, rows.Err())
}
