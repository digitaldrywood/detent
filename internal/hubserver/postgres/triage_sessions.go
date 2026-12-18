package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *session) LockTriageSession(ctx context.Context, project tracker.ProjectID, sessionID string) error {
	_, err := s.queries.LockTriageSession(ctx, pgquery.LockTriageSessionParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		ID:             sessionID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return corestore.ErrNotFound
	}
	if err != nil {
		return mapError(ctx, err)
	}
	return nil
}

func (s *session) ListBacklogWorkItemIDsForTriage(ctx context.Context, project tracker.ProjectID, onlyHighPriority bool, sortMode string, limit int) ([]tracker.NativeWorkItemID, error) {
	if limit <= 0 || limit > corestore.TriageSessionMaxItems {
		limit = corestore.TriageLunaSliceMax
	}
	rows, err := s.queries.ListBacklogWorkItemIDsForTriage(ctx, pgquery.ListBacklogWorkItemIDsForTriageParams{
		OrganizationID:   s.organization,
		ProjectID:        project,
		OnlyHighPriority: onlyHighPriority,
		SortMode:         sortMode,
		Limit:            int32(limit),
	})
	if err != nil {
		return nil, mapError(ctx, err)
	}
	return rows, nil
}

func (s *session) CreateTriageSession(ctx context.Context, rec corestore.TriageSession) (corestore.TriageSession, error) {
	row, err := s.queries.CreateTriageSession(ctx, pgquery.CreateTriageSessionParams{
		OrganizationID:       s.organization,
		ProjectID:            rec.ProjectID,
		ID:                   rec.ID,
		Title:                rec.Title,
		SourceKind:           rec.SourceKind,
		Status:               rec.Status,
		CreatedByPrincipalID: rec.CreatedByPrincipalID,
		CreatedAt:            rec.CreatedAt.UTC(),
		UpdatedAt:            rec.UpdatedAt.UTC(),
	})
	if err != nil {
		return corestore.TriageSession{}, mapError(ctx, err)
	}
	return triageSessionFromRow(row), nil
}

func (s *session) GetTriageSession(ctx context.Context, project tracker.ProjectID, sessionID string) (corestore.TriageSession, error) {
	row, err := s.queries.GetTriageSession(ctx, pgquery.GetTriageSessionParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		ID:             sessionID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return corestore.TriageSession{}, corestore.ErrNotFound
	}
	if err != nil {
		return corestore.TriageSession{}, mapError(ctx, err)
	}
	return corestore.TriageSession{
		OrganizationID:       row.OrganizationID,
		ProjectID:            row.ProjectID,
		ID:                   row.ID,
		Title:                row.Title,
		SourceKind:           row.SourceKind,
		Status:               row.Status,
		CreatedByPrincipalID: row.CreatedByPrincipalID,
		CreatedAt:            row.CreatedAt.UTC(),
		UpdatedAt:            row.UpdatedAt.UTC(),
		TotalItems:           int(row.TotalItems),
		PendingItems:         int(row.PendingItems),
		AppliedItems:         int(row.AppliedItems),
		DecidedItems:         int(row.DecidedItems),
		EditedItems:          int(row.EditedItems),
		FailedItems:          int(row.FailedItems),
		MovedItems:           int(row.MovedItems),
	}, nil
}

func (s *session) GetTriageSessionSummary(ctx context.Context, project tracker.ProjectID, sessionID string) (corestore.TriageSession, error) {
	row, err := s.queries.GetTriageSessionSummary(ctx, pgquery.GetTriageSessionSummaryParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		ID:             sessionID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return corestore.TriageSession{}, corestore.ErrNotFound
	}
	if err != nil {
		return corestore.TriageSession{}, mapError(ctx, err)
	}
	return corestore.TriageSession{
		OrganizationID:       row.OrganizationID,
		ProjectID:            row.ProjectID,
		ID:                   row.ID,
		Title:                row.Title,
		SourceKind:           row.SourceKind,
		Status:               row.Status,
		CreatedByPrincipalID: row.CreatedByPrincipalID,
		CreatedAt:            row.CreatedAt.UTC(),
		UpdatedAt:            row.UpdatedAt.UTC(),
		TotalItems:           int(row.TotalItems),
		PendingItems:         int(row.PendingItems),
		AppliedItems:         int(row.AppliedItems),
		DecidedItems:         int(row.DecidedItems),
		EditedItems:          int(row.EditedItems),
		FailedItems:          int(row.FailedItems),
		MovedItems:           int(row.MovedItems),
	}, nil
}

func (s *session) ListTriageSessions(ctx context.Context, project tracker.ProjectID, status string, limit int) ([]corestore.TriageSession, error) {
	if limit <= 0 || limit > corestore.TriageSessionListLimit {
		limit = corestore.TriageSessionListLimit
	}
	var statusFilter *string
	if status != "" {
		statusFilter = &status
	}
	rows, err := s.queries.ListTriageSessions(ctx, pgquery.ListTriageSessionsParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		Status:         statusFilter,
		Limit:          int32(limit),
	})
	if err != nil {
		return nil, mapError(ctx, err)
	}
	result := make([]corestore.TriageSession, 0, len(rows))
	for _, row := range rows {
		result = append(result, corestore.TriageSession{
			OrganizationID:       row.OrganizationID,
			ProjectID:            row.ProjectID,
			ID:                   row.ID,
			Title:                row.Title,
			SourceKind:           row.SourceKind,
			Status:               row.Status,
			CreatedByPrincipalID: row.CreatedByPrincipalID,
			CreatedAt:            row.CreatedAt.UTC(),
			UpdatedAt:            row.UpdatedAt.UTC(),
			TotalItems:           int(row.TotalItems),
			PendingItems:         int(row.PendingItems),
			AppliedItems:         int(row.AppliedItems),
			DecidedItems:         int(row.DecidedItems),
			EditedItems:          int(row.EditedItems),
			FailedItems:          int(row.FailedItems),
			MovedItems:           int(row.MovedItems),
		})
	}
	return result, nil
}

func (s *session) UpdateTriageSession(ctx context.Context, project tracker.ProjectID, sessionID, title, status string, updatedAt time.Time) (corestore.TriageSession, error) {
	row, err := s.queries.UpdateTriageSession(ctx, pgquery.UpdateTriageSessionParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		ID:             sessionID,
		Column4:        title,
		Column5:        status,
		UpdatedAt:      updatedAt.UTC(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return corestore.TriageSession{}, corestore.ErrNotFound
	}
	if err != nil {
		return corestore.TriageSession{}, mapError(ctx, err)
	}
	return triageSessionFromRow(row), nil
}

func (s *session) TouchTriageSessionOnUpsert(ctx context.Context, project tracker.ProjectID, sessionID string, updatedAt time.Time) error {
	if err := s.queries.TouchTriageSessionOnUpsert(ctx, pgquery.TouchTriageSessionOnUpsertParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		ID:             sessionID,
		UpdatedAt:      updatedAt.UTC(),
	}); err != nil {
		return mapError(ctx, err)
	}
	return nil
}

func (s *session) CountTriageSessionItems(ctx context.Context, project tracker.ProjectID, sessionID string) (int, error) {
	count, err := s.queries.CountTriageSessionItems(ctx, pgquery.CountTriageSessionItemsParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		SessionID:      sessionID,
	})
	if err != nil {
		return 0, mapError(ctx, err)
	}
	return int(count), nil
}

func (s *session) UpsertTriageSessionItemAI(ctx context.Context, item corestore.TriageSessionItem) (corestore.TriageSessionItem, error) {
	row, err := s.queries.UpsertTriageSessionItemAI(ctx, pgquery.UpsertTriageSessionItemAIParams{
		OrganizationID:        s.organization,
		ProjectID:             item.ProjectID,
		SessionID:             item.SessionID,
		WorkItemID:            item.WorkItemID,
		BucketKey:             item.BucketKey,
		BucketLabel:           item.BucketLabel,
		BucketOrder:           int32(item.BucketOrder),
		ItemOrder:             int32(item.ItemOrder),
		AiSummary:             item.AISummary,
		AiRecommendation:      item.AIRecommendation,
		AiRationale:           item.AIRationale,
		AiTargetProjectID:     item.AITargetProjectID,
		StagedAction:          item.StagedAction,
		StagedTargetProjectID: item.StagedTargetProjectID,
		StagedPriority:        item.StagedPriority,
		StagedNote:            item.StagedNote,
		DecisionOrigin:        item.DecisionOrigin,
		UpdatedAt:             item.UpdatedAt.UTC(),
	})
	if err != nil {
		return corestore.TriageSessionItem{}, mapError(ctx, err)
	}
	return triageSessionItemFromRow(row), nil
}

func (s *session) UpdateTriageSessionItemStage(ctx context.Context, item corestore.TriageSessionItem) (corestore.TriageSessionItem, error) {
	row, err := s.queries.UpdateTriageSessionItemStage(ctx, pgquery.UpdateTriageSessionItemStageParams{
		OrganizationID:        s.organization,
		ProjectID:             item.ProjectID,
		SessionID:             item.SessionID,
		WorkItemID:            item.WorkItemID,
		StagedAction:          item.StagedAction,
		StagedTargetProjectID: item.StagedTargetProjectID,
		StagedPriority:        item.StagedPriority,
		StagedNote:            item.StagedNote,
		DecisionOrigin:        item.DecisionOrigin,
		UpdatedAt:             item.UpdatedAt.UTC(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return corestore.TriageSessionItem{}, corestore.ErrNotFound
	}
	if err != nil {
		return corestore.TriageSessionItem{}, mapError(ctx, err)
	}
	return triageSessionItemFromRow(row), nil
}

func (s *session) ClearTriageBucketMarks(ctx context.Context, project tracker.ProjectID, sessionID, bucketKey string, updatedAt time.Time) error {
	if err := s.queries.ClearTriageBucketMarks(ctx, pgquery.ClearTriageBucketMarksParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		SessionID:      sessionID,
		BucketKey:      bucketKey,
		UpdatedAt:      updatedAt.UTC(),
	}); err != nil {
		return mapError(ctx, err)
	}
	return nil
}

func (s *session) MarkTriageSessionItemApplied(ctx context.Context, project tracker.ProjectID, sessionID string, workItemID tracker.NativeWorkItemID, appliedAt time.Time) error {
	if err := s.queries.MarkTriageSessionItemApplied(ctx, pgquery.MarkTriageSessionItemAppliedParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		SessionID:      sessionID,
		WorkItemID:     workItemID,
		AppliedAt:      new(appliedAt.UTC()),
	}); err != nil {
		return mapError(ctx, err)
	}
	return nil
}

func (s *session) MarkTriageSessionItemError(ctx context.Context, project tracker.ProjectID, sessionID string, workItemID tracker.NativeWorkItemID, code, message string, updatedAt time.Time) error {
	if err := s.queries.MarkTriageSessionItemError(ctx, pgquery.MarkTriageSessionItemErrorParams{
		OrganizationID:   s.organization,
		ProjectID:        project,
		SessionID:        sessionID,
		WorkItemID:       workItemID,
		LastErrorCode:    code,
		LastErrorMessage: message,
		UpdatedAt:        updatedAt.UTC(),
	}); err != nil {
		return mapError(ctx, err)
	}
	return nil
}

func (s *session) ListTriageSessionItems(ctx context.Context, project tracker.ProjectID, sessionID string, limit int) ([]corestore.TriageSessionItem, error) {
	if limit <= 0 || limit > corestore.TriageSessionMaxItems {
		limit = corestore.TriageSessionMaxItems
	}
	rows, err := s.queries.ListTriageSessionItems(ctx, pgquery.ListTriageSessionItemsParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		SessionID:      sessionID,
		Limit:          int32(limit),
	})
	if err != nil {
		return nil, mapError(ctx, err)
	}
	result := make([]corestore.TriageSessionItem, 0, len(rows))
	for _, row := range rows {
		result = append(result, triageSessionItemFromRow(row))
	}
	return result, nil
}

func (s *session) ListTriageSessionItemsPage(ctx context.Context, project tracker.ProjectID, sessionID string, filter corestore.TriageSessionItemPageFilter) ([]corestore.TriageSessionItem, error) {
	limit := filter.Limit
	if limit <= 0 || limit > corestore.TriageSessionMaxItems+1 {
		limit = corestore.TriageSessionMaxItems
	}
	params := pgquery.ListTriageSessionItemsPageParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		SessionID:      sessionID,
		Limit:          int32(limit),
	}
	if filter.BucketKey != "" {
		bk := filter.BucketKey
		params.BucketKey = &bk
	}
	if filter.After != nil {
		params.HasCursor = true
		params.CursorBucketOrder = int32(filter.After.BucketOrder)
		params.CursorBucketKey = filter.After.BucketKey
		params.CursorItemOrder = int32(filter.After.ItemOrder)
		params.CursorWorkItemID = string(filter.After.WorkItemID)
	}
	rows, err := s.queries.ListTriageSessionItemsPage(ctx, params)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	result := make([]corestore.TriageSessionItem, 0, len(rows))
	for _, row := range rows {
		result = append(result, triageSessionItemFromRow(row))
	}
	return result, nil
}

func (s *session) ListTriageApplyCandidates(ctx context.Context, project tracker.ProjectID, sessionID string, filter corestore.TriageApplyCandidateFilter) ([]corestore.TriageApplyCandidate, int, error) {
	limit := filter.Limit
	if limit <= 0 || limit > corestore.TriageApplyBatchMax {
		limit = corestore.TriageApplyBatchMax
	}
	workItemIDs := filter.WorkItemIDs
	if workItemIDs == nil {
		workItemIDs = []string{}
	}
	rows, err := s.queries.ListTriageApplyCandidates(ctx, pgquery.ListTriageApplyCandidatesParams{
		OrganizationID:  s.organization,
		ProjectID:       project,
		SessionID:       sessionID,
		Limit:           int32(limit),
		BucketKey:       filter.BucketKey,
		RetryFailedOnly: filter.RetryFailedOnly,
		WorkItemIds:     workItemIDs,
	})
	if err != nil {
		return nil, 0, mapError(ctx, err)
	}
	result := make([]corestore.TriageApplyCandidate, 0, len(rows))
	totalMatching := 0
	for _, row := range rows {
		totalMatching = int(row.TotalMatching)
		var appliedAt *time.Time
		if row.AppliedAt != nil {
			t := row.AppliedAt.UTC()
			appliedAt = &t
		}
		candidate := corestore.TriageApplyCandidate{
			Item: corestore.TriageSessionItem{
				OrganizationID:        row.OrganizationID,
				ProjectID:             row.ProjectID,
				SessionID:             row.SessionID,
				WorkItemID:            row.WorkItemID,
				BucketKey:             row.BucketKey,
				BucketLabel:           row.BucketLabel,
				BucketOrder:           int(row.BucketOrder),
				ItemOrder:             int(row.ItemOrder),
				AISummary:             row.AiSummary,
				AIRecommendation:      row.AiRecommendation,
				AIRationale:           row.AiRationale,
				AITargetProjectID:     row.AiTargetProjectID,
				StagedAction:          row.StagedAction,
				StagedTargetProjectID: row.StagedTargetProjectID,
				StagedPriority:        row.StagedPriority,
				StagedNote:            row.StagedNote,
				DecisionOrigin:        row.DecisionOrigin,
				AppliedAt:             appliedAt,
				LastErrorCode:         row.LastErrorCode,
				LastErrorMessage:      row.LastErrorMessage,
				UpdatedAt:             row.UpdatedAt.UTC(),
			},
			HasIssue: row.IssueNativeID != "",
		}
		if candidate.HasIssue {
			if row.IssueNumber.Valid {
				candidate.IssueNumber = int(row.IssueNumber.Int64)
			}
			if row.IssueWorkflowStateName != nil {
				candidate.IssueState = *row.IssueWorkflowStateName
			}
			if row.IssueRevision.Valid {
				candidate.IssueRevision = tracker.Revision(row.IssueRevision.Int64)
			}
		}
		result = append(result, candidate)
	}
	return result, totalMatching, nil
}

func triageSessionFromRow(row pgquery.TriageSession) corestore.TriageSession {
	return corestore.TriageSession{
		OrganizationID:       row.OrganizationID,
		ProjectID:            row.ProjectID,
		ID:                   row.ID,
		Title:                row.Title,
		SourceKind:           row.SourceKind,
		Status:               row.Status,
		CreatedByPrincipalID: row.CreatedByPrincipalID,
		CreatedAt:            row.CreatedAt.UTC(),
		UpdatedAt:            row.UpdatedAt.UTC(),
	}
}

func triageSessionItemFromRow(row pgquery.TriageSessionItem) corestore.TriageSessionItem {
	var appliedAt *time.Time
	if row.AppliedAt != nil {
		t := row.AppliedAt.UTC()
		appliedAt = &t
	}
	return corestore.TriageSessionItem{
		OrganizationID:        row.OrganizationID,
		ProjectID:             row.ProjectID,
		SessionID:             row.SessionID,
		WorkItemID:            row.WorkItemID,
		BucketKey:             row.BucketKey,
		BucketLabel:           row.BucketLabel,
		BucketOrder:           int(row.BucketOrder),
		ItemOrder:             int(row.ItemOrder),
		AISummary:             row.AiSummary,
		AIRecommendation:      row.AiRecommendation,
		AIRationale:           row.AiRationale,
		AITargetProjectID:     row.AiTargetProjectID,
		StagedAction:          row.StagedAction,
		StagedTargetProjectID: row.StagedTargetProjectID,
		StagedPriority:        row.StagedPriority,
		StagedNote:            row.StagedNote,
		DecisionOrigin:        row.DecisionOrigin,
		AppliedAt:             appliedAt,
		LastErrorCode:         row.LastErrorCode,
		LastErrorMessage:      row.LastErrorMessage,
		UpdatedAt:             row.UpdatedAt.UTC(),
	}
}
