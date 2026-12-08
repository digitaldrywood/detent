package healthrecords

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/healthstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func checkPage(limit int) error {
	if limit < 1 || limit > corestore.MaxPageSize {
		return corestore.ErrInvalidPage
	}
	return nil
}

func healthRecord(row pgquery.HealthFinding) healthstore.Finding {
	return healthstore.Finding{Sequence: row.Sequence.Int64, ID: row.ID, Fingerprint: row.Fingerprint, Signal: row.Signal, Class: row.Class, SubjectKind: row.SubjectKind, SubjectID: row.SubjectID, OpenedAt: row.OpenedAt, LastSeenAt: row.LastSeenAt, ResolvedAt: row.ResolvedAt, Severity: row.Severity, Summary: row.Summary, NextAction: row.NextAction, Evidence: eventstore.Reference(row.EvidenceObjectKey, row.EvidenceSha256, row.EvidenceBytes, row.EvidenceContentBytes), EmailUnavailable: row.EmailUnavailable, SlackUnavailableAt: row.SlackUnavailableAt, SlackStatusCode: int(row.SlackStatusCode)}
}

func healthRecords(ctx context.Context, tx pgcore.Transaction, rows []pgquery.HealthFinding) ([]healthstore.Finding, error) {
	result := make([]healthstore.Finding, len(rows))
	ids := make([]string, len(rows))
	positions := make(map[string]int, len(rows))
	for i, row := range rows {
		result[i] = healthRecord(row)
		ids[i] = row.ID
		positions[row.ID] = i
	}
	projects, err := tx.Queries.HealthFindingProjects(ctx, pgquery.HealthFindingProjectsParams{OrganizationID: tx.Organization, FindingIds: ids})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	if len(projects) > 10000 {
		return nil, corestore.ErrInvalidPage
	}
	for _, project := range projects {
		i := positions[project.FindingID]
		result[i].Projects = append(result[i].Projects, project.ProjectID)
	}
	return result, nil
}

func SummaryFindings(ctx context.Context, tx pgcore.Transaction, limit int) ([]healthstore.Finding, error) {
	if limit < 1 || limit > 100 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := tx.Queries.HealthSummaryFindings(ctx, pgquery.HealthSummaryFindingsParams{OrganizationID: tx.Organization, Limit: int32(limit)})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	return healthRecords(ctx, tx, rows)
}

func OpenFindingsByFingerprints(ctx context.Context, tx pgcore.Transaction, fingerprints []string) ([]healthstore.Finding, error) {
	if len(fingerprints) == 0 {
		return nil, nil
	}
	if len(fingerprints) > 10000 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := tx.Queries.OpenHealthFindingsByFingerprints(ctx, pgquery.OpenHealthFindingsByFingerprintsParams{OrganizationID: tx.Organization, Fingerprints: fingerprints})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	if len(rows) > 10000 {
		return nil, corestore.ErrInvalidPage
	}
	return healthRecords(ctx, tx, rows)
}

func Findings(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, state string, since *time.Time, after int64, reporter string, limit int) (healthstore.Page, error) {
	return findings(ctx, tx, project, state, since, after, reporter, limit, true)
}

func findings(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, state string, since *time.Time, after int64, reporter string, limit int, projected bool) (healthstore.Page, error) {
	page := healthstore.Page{Findings: []healthstore.Finding{}, Baselines: []healthstore.Baseline{}}
	if project == "" || limit < 1 || limit > 101 || after < 0 || (state != "all" && state != "open" && state != "resolved") {
		return page, corestore.ErrInvalidPage
	}
	header, err := tx.DB.Query(ctx, `SELECT COALESCE(c.sequence,0),t.last_tick_at,b.signal,b.lane,EXISTS(SELECT 1 FROM health_finding_projects cold WHERE cold.organization_id=p.organization_id AND cold.project_id=p.id AND cold.page_sequence=0)
 FROM projects p LEFT JOIN native_board_sequences c ON c.organization_id=p.organization_id AND c.project_id=p.id
 LEFT JOIN health_detector_ticks t ON t.organization_id=p.organization_id
 LEFT JOIN health_baseline_unavailable b ON b.organization_id=p.organization_id AND b.project_id=p.id
 WHERE p.organization_id=$1 AND p.id=$2 AND p.deleted_at IS NULL ORDER BY b.signal,b.lane LIMIT 10001`, tx.Organization, project)
	if err != nil {
		return page, pgcore.MapError(ctx, err)
	}
	found := false
	for header.Next() {
		found = true
		var signal, lane *string
		var pending bool
		if err := header.Scan(&page.ChangeSequence, &page.LastTickAt, &signal, &lane, &pending); err != nil {
			header.Close()
			return page, pgcore.MapError(ctx, err)
		}
		if pending && projected {
			header.Close()
			return page, healthstore.ErrPagePending
		}
		if signal != nil {
			page.Baselines = append(page.Baselines, healthstore.Baseline{ProjectID: project, Signal: *signal, Lane: *lane})
		}
	}
	err = header.Err()
	header.Close()
	if err != nil {
		return page, pgcore.MapError(ctx, err)
	}
	if !found {
		return page, corestore.ErrNotFound
	}
	if len(page.Baselines) > 10000 {
		return page, corestore.ErrInvalidPage
	}
	candidates := `SELECT p.finding_id,p.page_sequence FROM health_finding_projects p
 WHERE p.organization_id=$1 AND p.project_id=$2 AND p.page_sequence>$5
 ORDER BY p.page_sequence LIMIT ($7::int+1)`
	if !projected {
		candidates = `SELECT id AS finding_id,sequence AS page_sequence FROM health_findings
 WHERE organization_id=$1 AND sequence>$5 ORDER BY sequence LIMIT ($7::int+1)`
	}
	rows, err := tx.DB.Query(ctx, `WITH candidates AS MATERIALIZED (`+candidates+`
 ), selected AS MATERIALIZED (
 SELECT f.* FROM candidates p CROSS JOIN LATERAL (
 SELECT * FROM health_findings WHERE organization_id=$1 AND id=p.finding_id OFFSET 0
 ) f ORDER BY p.page_sequence LIMIT $7
 ), links AS MATERIALIZED (
 SELECT l.finding_id,l.work_item_id FROM selected f CROSS JOIN LATERAL (
 SELECT finding_id,work_item_id FROM health_finding_issues
 WHERE organization_id=$1 AND finding_id=f.id AND project_id=$2 ORDER BY work_item_id LIMIT 10001
 ) l LIMIT 10001
 ), authorized AS MATERIALIZED (
 SELECT l.* FROM links l CROSS JOIN LATERAL (
 SELECT actor_principal_id FROM issues WHERE organization_id=$1 AND project_id=$2 AND native_id=l.work_item_id OFFSET 0
 ) i WHERE $6='' OR i.actor_principal_id=$6
 ) SELECT `+healthPageColumns+`,l.work_item_id,
 COALESCE(EXISTS(SELECT 1 FROM health_finding_projects p WHERE p.organization_id=$1 AND p.project_id=$2 AND p.finding_id=f.id OFFSET 0)
 AND ($3='all' OR (f.resolved_at IS NOT NULL)=($3='resolved'))
 AND (($3='all' AND f.resolved_at IS NULL) OR $4::timestamptz IS NULL OR f.last_seen_at>=$4 OR f.resolved_at>=$4)
 AND ($6='' OR EXISTS(SELECT 1 FROM authorized a WHERE a.finding_id=f.id)),false),
 (SELECT count(*)>10000 FROM links),(SELECT count(*)>$7 FROM candidates)
 FROM selected f LEFT JOIN authorized l ON l.finding_id=f.id
 ORDER BY f.sequence,l.work_item_id LIMIT 10102`, tx.Organization, project, state, since, after, reporter, limit)
	if err != nil {
		return page, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > 10101 {
			return page, corestore.ErrInvalidPage
		}
		var item *string
		var matches, overflow, more bool
		row, checkpoint, err := scanHealthPage(rows, &item, &matches, &overflow, &more)
		if err != nil {
			return page, pgcore.MapError(ctx, err)
		}
		if overflow {
			return page, corestore.ErrInvalidPage
		}
		if more {
			page.NextSequence = row.Sequence
		}
		if !matches {
			continue
		}
		if projected && checkpoint != row.Generation {
			return page, healthstore.ErrPagePending
		}
		if !projected {
			row.DisplayEvidence = healthstore.Evidence{}
		}
		if len(page.Findings) == 0 || page.Findings[len(page.Findings)-1].ID != row.ID {
			page.Findings = append(page.Findings, row)
		}
		if item != nil {
			last := &page.Findings[len(page.Findings)-1]
			last.Issues = append(last.Issues, healthstore.Issue{ProjectID: project, WorkItemID: tracker.NativeWorkItemID(*item)})
		}
	}
	return page, pgcore.MapError(ctx, rows.Err())
}

func SourceItems(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, state string, after int64, limit int) ([]healthstore.ItemSource, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.Queries.HealthSourceItems(ctx, pgquery.HealthSourceItemsParams{OrganizationID: tx.Organization, ProjectID: project, StateName: new(state), AfterID: after, Limit: int32(limit)})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	out := make([]healthstore.ItemSource, len(rows))
	for index, row := range rows {
		out[index] = healthstore.ItemSource{WorkItemReference: corestore.WorkItemReference{ProjectID: row.ProjectID, WorkItemID: row.NativeID}, ID: row.ID}
	}
	return out, nil
}

func SourceQuestions(ctx context.Context, tx pgcore.Transaction, afterConversation, afterQuestion string, limit int) ([]healthstore.QuestionSource, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.Queries.HealthSourceQuestions(ctx, pgquery.HealthSourceQuestionsParams{OrganizationID: tx.Organization, AfterConversationID: afterConversation, AfterQuestionID: afterQuestion, Limit: int32(limit)})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	out := make([]healthstore.QuestionSource, len(rows))
	for index, row := range rows {
		value := healthstore.QuestionSource{ProjectID: row.ProjectID, ConversationID: row.ConversationID, ID: row.ID, AttemptID: row.AttemptID, Status: row.Status, ConversationStatus: row.ConversationStatus, CreatedAt: row.CreatedAt, ExpiresAt: row.ExpiresAt, ConversationDeleted: row.ConversationDeletedAt != nil, ConversationArchived: row.ConversationArchived}
		if row.WorkItemID != nil {
			value.WorkItemID = tracker.NativeWorkItemID(*row.WorkItemID)
		}
		out[index] = value
	}
	return out, nil
}

func SourceConversationQuestions(ctx context.Context, tx pgcore.Transaction, conversation, afterQuestion string, limit int) ([]healthstore.QuestionSource, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.Queries.HealthSourceConversationQuestions(ctx, pgquery.HealthSourceConversationQuestionsParams{OrganizationID: tx.Organization, ConversationID: conversation, AfterQuestionID: afterQuestion, Limit: int32(limit)})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	out := make([]healthstore.QuestionSource, len(rows))
	for index, row := range rows {
		value := healthstore.QuestionSource{ProjectID: row.ProjectID, ConversationID: row.ConversationID, ID: row.ID, AttemptID: row.AttemptID, Status: row.Status, ConversationStatus: row.ConversationStatus, CreatedAt: row.CreatedAt, ExpiresAt: row.ExpiresAt, ConversationDeleted: row.ConversationDeletedAt != nil, ConversationArchived: row.ConversationArchived}
		if row.WorkItemID != nil {
			value.WorkItemID = tracker.NativeWorkItemID(*row.WorkItemID)
		}
		out[index] = value
	}
	return out, nil
}

func SourceBaselines(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID) ([]healthstore.Baseline, error) {
	rows, err := tx.Queries.HealthBaselines(ctx, pgquery.HealthBaselinesParams{OrganizationID: tx.Organization, ProjectID: project})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	if len(rows) > 10000 {
		return nil, corestore.ErrInvalidPage
	}
	out := make([]healthstore.Baseline, len(rows))
	for index, row := range rows {
		out[index] = healthstore.Baseline{ProjectID: row.ProjectID, Signal: row.Signal, Lane: row.Lane}
	}
	return out, nil
}
