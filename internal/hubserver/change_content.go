package hubserver

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hubserver/changefiles"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) ContentContext(ctx context.Context) context.Context {
	if ctx.Value(hubcontent.ChangeContentKey{}) != nil {
		return ctx
	}
	call := s.storageArchiveContent()
	store := s.RunDetailStore()
	if call == nil && store == nil {
		return ctx
	}
	organization := s.accessOrganization()
	readReference := func(ctx context.Context, key string) (attachment.ArchiveReference, error) {
		return changefiles.ReadContentReference(ctx, s.config.TenantRepository, organization, key)
	}
	return context.WithValue(ctx, hubcontent.ChangeContentKey{}, &hubcontent.ChangeContent{Encoder: &s.archiveEncoder, Call: call, Store: store, Register: s.registerChangeContent, ReadOrganization: string(organization), ReadReference: readReference})
}

func (s *Service) tenantContentContext(ctx context.Context, organization tracker.OrganizationID) context.Context {
	ctx = s.ContentContext(ctx)
	if organization == "" {
		return ctx
	}
	current, ok := ctx.Value(hubcontent.ChangeContentKey{}).(*hubcontent.ChangeContent)
	if !ok || current == nil || current.ReadOrganization == string(organization) {
		return ctx
	}
	scoped := &hubcontent.ChangeContent{
		Encoder:          current.Encoder,
		Call:             current.Call,
		Store:            current.Store,
		Register:         current.Register,
		ReadOrganization: string(organization),
		ReadReference: func(ctx context.Context, key string) (attachment.ArchiveReference, error) {
			return changefiles.ReadContentReference(ctx, s.config.TenantRepository, organization, key)
		},
		Query: current.Query,
	}
	return context.WithValue(ctx, hubcontent.ChangeContentKey{}, scoped)
}

func (s *Service) changeContentMiddleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		c.SetRequest(c.Request().WithContext(s.ContentContext(c.Request().Context())))
		return next(c)
	}
}
