package hubserver

import (
	"context"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/detailbatch"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) RunDetailStore() attachment.DetailStore {
	if s.config.RunDetails != nil {
		return s.config.RunDetails
	}
	if s.config.Hosted != nil && s.config.Hosted.SharedEntry != nil {
		return s.config.Hosted.SharedEntry.RunDetails
	}
	return nil
}

func (s *Service) runDetailContext(ctx context.Context) context.Context {
	ctx = s.ContentContext(ctx)
	if ctx.Value(hubcontent.RunDetailContextKey{}) != nil {
		return ctx
	}
	owner := s.RunDetailStore()
	if owner == nil && s.storageArchiveContent() == nil {
		return ctx
	}
	organization := ""
	if s.config.Hosted != nil {
		organization = s.config.Hosted.OrganizationID
	}
	return context.WithValue(ctx, hubcontent.RunDetailContextKey{}, &hubcontent.RunDetailContext{Store: owner, Organization: organization, Cache: make(map[string]map[string]tracker.NativeRunData)})
}

func (s *Service) runDetailMiddleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		c.SetRequest(c.Request().WithContext(s.withRequestDetails(s.runDetailContext(c.Request().Context()))))
		return next(c)
	}
}

type storedRunCheckpoint = hubrecords.StoredRunCheckpoint

type checkpointPayload = hubrecords.CheckpointPayload

func (s *Service) freshRunDetailContext(ctx context.Context) context.Context {
	return s.runDetailContext(detailbatch.Clear(context.WithValue(context.WithValue(ctx, hubcontent.RunDetailContextKey{}, nil), hubcontent.ChangeContentKey{}, nil)))
}
