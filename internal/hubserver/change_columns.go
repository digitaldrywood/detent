package hubserver

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hubserver/changeapi"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type changeColumnCursor = changeapi.ColumnCursor

func (s *Service) changeColumnDeps() changeapi.ColumnDeps {
	return changeapi.ColumnDeps{
		Repository:               s.config.TenantRepository,
		Organization:             func() tracker.OrganizationID { return tracker.OrganizationID(s.appOrganizationID()) },
		RunDetailStore:           s.RunDetailStore,
		PopulateCheckpointSource: s.populateCheckpointSource,
	}
}

func (s *Service) loadChangeColumnCursor() changeColumnCursor {
	s.changeColumnMu.Lock()
	defer s.changeColumnMu.Unlock()
	return s.changeColumnCursorLocked()
}

func (s *Service) populateChangeColumns(ctx context.Context) error {
	cursor := s.loadChangeColumnCursor()
	defer func() {
		s.changeColumnMu.Lock()
		s.changeColumnAfter = cursor
		s.changeColumnMu.Unlock()
	}()
	return changeapi.PopulateChangeColumns(ctx, &cursor, s.changeColumnDeps())
}

func (s *Service) populateChangeReviewColumnsBudget(ctx context.Context, limit int) (int, bool, error) {
	cursor := s.loadChangeColumnCursor()
	count, progressed, err := changeapi.PopulateChangeReviewsBudget(ctx, &cursor, s.changeColumnDeps(), limit)
	s.changeColumnMu.Lock()
	current := s.changeColumnCursorLocked()
	current.Review = cursor.Review
	s.changeColumnAfter = current
	s.changeColumnMu.Unlock()
	return count, progressed, err
}

func (s *Service) populateCheckpointColumns(ctx context.Context) (bool, error) {
	cursor := s.loadChangeColumnCursor()
	progressed, err := changeapi.PopulateCheckpointSource(ctx, &cursor, s.changeColumnDeps())
	s.changeColumnMu.Lock()
	current := s.changeColumnCursorLocked()
	current.Checkpoint = cursor.Checkpoint
	s.changeColumnAfter = current
	s.changeColumnMu.Unlock()
	return progressed, err
}

func (s *Service) changeColumnCursorLocked() changeColumnCursor {
	var cursor changeColumnCursor
	switch prior := s.changeColumnAfter.(type) {
	case changeColumnCursor:
		cursor = prior
	case string:
		cursor.Review = prior
	}
	return cursor
}
