package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *session) WorkItemDecisionRequest(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID) (*tracker.DecisionRequest, error) {
	row, err := s.queries.GetWorkItemDecisionRequest(ctx, pgquery.GetWorkItemDecisionRequestParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		WorkItemID:     string(item),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, corestore.ErrNotFound
	}
	if err != nil {
		return nil, mapError(ctx, err)
	}
	optionRows, err := s.queries.ListWorkItemDecisionOptions(ctx, pgquery.ListWorkItemDecisionOptionsParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		WorkItemID:     string(item),
	})
	if err != nil {
		return nil, mapError(ctx, err)
	}
	options := make([]tracker.DecisionOption, 0, len(optionRows))
	for _, opt := range optionRows {
		options = append(options, tracker.DecisionOption{
			Label:       opt.Label,
			Consequence: opt.Consequence,
			TargetState: opt.TargetState,
			Recommended: opt.Recommended,
		})
	}
	var requestedBy *tracker.Actor
	if row.RequestedByKind != "" || row.RequestedByPrincipalID != "" || row.RequestedByDisplayName != "" {
		requestedBy = &tracker.Actor{
			Kind:        row.RequestedByKind,
			PrincipalID: row.RequestedByPrincipalID,
			DisplayName: row.RequestedByDisplayName,
		}
	}
	return &tracker.DecisionRequest{
		Summary:       row.Summary,
		Question:      row.Question,
		Options:       options,
		CustomAllowed: row.CustomAllowed,
		RequestedBy:   requestedBy,
		RequestedAt:   row.RequestedAt.UTC(),
		SourceLane:    row.SourceLane,
		AttemptID:     row.AttemptID,
	}, nil
}

func (s *session) UpsertWorkItemDecisionRequest(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID, request tracker.DecisionRequest) error {
	var kind, principalID, displayName string
	if request.RequestedBy != nil {
		kind = request.RequestedBy.Kind
		principalID = request.RequestedBy.PrincipalID
		displayName = request.RequestedBy.DisplayName
	}
	if err := s.queries.UpsertWorkItemDecisionRequest(ctx, pgquery.UpsertWorkItemDecisionRequestParams{
		OrganizationID:         s.organization,
		ProjectID:              project,
		WorkItemID:             string(item),
		Summary:                request.Summary,
		Question:               request.Question,
		CustomAllowed:          request.CustomAllowed,
		RequestedByKind:        kind,
		RequestedByPrincipalID: principalID,
		RequestedByDisplayName: displayName,
		SourceLane:             request.SourceLane,
		AttemptID:              request.AttemptID,
		RequestedAt:            request.RequestedAt.UTC(),
	}); err != nil {
		return mapError(ctx, err)
	}
	if err := s.queries.DeleteWorkItemDecisionOptions(ctx, pgquery.DeleteWorkItemDecisionOptionsParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		WorkItemID:     string(item),
	}); err != nil {
		return mapError(ctx, err)
	}
	for i, opt := range request.Options {
		if err := s.queries.InsertWorkItemDecisionOption(ctx, pgquery.InsertWorkItemDecisionOptionParams{
			OrganizationID: s.organization,
			ProjectID:      project,
			WorkItemID:     string(item),
			Position:       int16(i),
			Label:          opt.Label,
			Consequence:    opt.Consequence,
			TargetState:    opt.TargetState,
			Recommended:    opt.Recommended,
		}); err != nil {
			return mapError(ctx, err)
		}
	}
	return nil
}

func (s *session) DeleteWorkItemDecisionRequest(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID) error {
	return mapError(ctx, s.queries.DeleteWorkItemDecisionRequest(ctx, pgquery.DeleteWorkItemDecisionRequestParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		WorkItemID:     string(item),
	}))
}
