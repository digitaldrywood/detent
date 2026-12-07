package hubserver

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hubserver/changeapi"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type changeColumnCursor = changeapi.ColumnCursor

func (s *Service) populateChangeColumns(ctx context.Context) error {
	var cursor changeColumnCursor
	s.changeColumnMu.Lock()
	prior := s.changeColumnAfter
	s.changeColumnMu.Unlock()
	switch prior := prior.(type) {
	case changeColumnCursor:
		cursor = prior
	case string:
		cursor.Review = prior
	}
	defer func() {
		s.changeColumnMu.Lock()
		s.changeColumnAfter = cursor
		s.changeColumnMu.Unlock()
	}()
	return changeapi.PopulateChangeColumns(ctx, &cursor, changeapi.ColumnDeps{
		Repository:               s.config.TenantRepository,
		Organization:             func() tracker.OrganizationID { return tracker.OrganizationID(s.appOrganizationID()) },
		RunDetailStore:           s.RunDetailStore,
		PopulateCheckpointSource: s.populateCheckpointSource,
	})
}
