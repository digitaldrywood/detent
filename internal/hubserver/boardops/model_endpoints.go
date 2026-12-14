package boardops

import (
	"context"
	"errors"
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/searchstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) BoardModelEndpoint(c echo.Context, status bool) error {
	scope := hubscope.NativeRequestScope(c)
	params, err := s.deps.NativeReadQuery(c)
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	selection, err := RecordSelection(scope, params)
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	selection.WindowAsOf = new(s.deps.Clock())
	selection.SearchText = params.Get("q")
	selection.WorkItemIDs = nil
	ctx := c.Request().Context()
	var response any
	read := func(ctx context.Context) error {
		return s.deps.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
			if err := s.deps.AuthorizeAccessScope(ctx, reader, scope, false); err != nil {
				return err
			}
			project, err := reader.Project(ctx, scope.Project)
			if err != nil {
				return err
			}
			if project.DeletedAt != nil {
				return corestore.ErrNotFound
			}
			if status {
				for _, id := range params["item"] {
					selection.WorkItemIDs = append(selection.WorkItemIDs, tracker.NativeWorkItemID(id))
				}
				model, ok := reader.(interface {
					BoardStatusModel(context.Context, viewstore.BoardSelection) ([]viewstore.BoardStatusRecord, error)
				})
				if !ok {
					return hubapi.NativeWorkItemStorageUnavailable()
				}
				rows, readErr := model.BoardStatusModel(ctx, selection)
				if readErr != nil {
					return readErr
				}
				authorizer, ok := reader.(interface {
					BoardAuthorizedItems(context.Context, accessstore.Authority, []tracker.NativeWorkItemID, []string, string) (viewstore.BoardReadAuthority, error)
				})
				if !ok {
					return hubapi.NativeWorkItemStorageUnavailable()
				}
				ids := make([]tracker.NativeWorkItemID, 0, len(rows))
				changes := []string{}
				for _, row := range rows {
					ids = append(ids, row.WorkItemID)
					if row.Change != nil {
						changes = append(changes, row.Change.ID)
					}
				}
				reporter := ""
				if selection.Reporter {
					reporter = selection.ReporterPrincipalID
				}
				allowed, err := authorizer.BoardAuthorizedItems(ctx, s.deps.AccessAuthority(scope, false), ids, changes, reporter)
				if err != nil {
					return err
				}
				visible := make([]viewstore.BoardStatusRecord, 0, len(rows))
				for _, row := range rows {
					if allowed.Items[row.WorkItemID] != scope.Project {
						continue
					}
					if row.Change != nil && !allowed.Changes[row.Change.ID] {
						row.Change = nil
					}
					visible = append(visible, row)
				}
				response = visible
			} else {
				model, ok := reader.(interface {
					BoardSummaryModel(context.Context, viewstore.BoardSelection) ([]viewstore.BoardSummaryRecord, error)
				})
				if !ok {
					return hubapi.NativeWorkItemStorageUnavailable()
				}
				var rows []viewstore.BoardSummaryRecord
				rows, err = model.BoardSummaryModel(ctx, selection)
				response = viewstore.BoardSummaryPage{Rows: rows}
			}
			return err
		})
	}
	if repository, ok := s.deps.TenantRepository.(interface {
		ReadBoardRequest(context.Context, tracker.OrganizationID, string, func(context.Context) error) error
	}); ok {
		err = repository.ReadBoardRequest(ctx, scope.Organization, scope.Credential.ID, read)
	} else {
		err = read(ctx)
	}
	if errors.Is(err, searchstore.ErrIndexPending) && !status {
		return c.JSON(http.StatusOK, viewstore.BoardSummaryPage{ProjectionPending: true, Rows: []viewstore.BoardSummaryRecord{}})
	}
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, response)
}
