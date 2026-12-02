package projectops

import (
	"context"
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/projectsettings"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type DeleteCloudProjectRequest struct {
	tracker.Mutation
	ConfirmName string `json:"confirm_name"`
}

type AdminDeps struct {
	HostedEnabled          bool
	AppOrganizationID      func() string
	AppCredential          func(c echo.Context) (hubapi.APICredential, int, error)
	AppAdministrator       func(c echo.Context) (hubapi.APICredential, error)
	HostedAPIError         func(c echo.Context, err error) error
	InvalidAPIRequest      func(c echo.Context, err error) error
	NativeAPIError         func(c echo.Context, err error, attributes ...any) error
	NativeMutationStatus   func(c echo.Context, status int, mutation tracker.Mutation, input any) error
	ReadOrganizationRank   func(ctx context.Context, scope hubscope.NativeScope) (projectsettings.Rank, error)
	UpdateOrganizationRank func(ctx context.Context, scope hubscope.NativeScope, change projectsettings.RankChange) (any, error)
}

type Admin struct {
	deps AdminDeps
}

func NewAdmin(deps AdminDeps) *Admin {
	return &Admin{deps: deps}
}

func (a *Admin) DeleteCloudProject(c echo.Context) error {
	scope := hubscope.NativeRequestScope(c)
	if !a.deps.HostedEnabled || scope.Credential.Hosted == nil {
		return a.deps.NativeAPIError(c, hubapi.NativeNotFound())
	}
	scope.RequireHostedAdmin = true
	c.Set("native_scope", scope)
	var request DeleteCloudProjectRequest
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return a.deps.InvalidAPIRequest(c, err)
	}
	return a.deps.NativeMutationStatus(c, http.StatusOK, request.Mutation, request)
}

func (a *Admin) HostedProjectRank(c echo.Context) error {
	ctx := c.Request().Context()
	credential, _, err := a.deps.AppCredential(c)
	if err != nil {
		return a.deps.HostedAPIError(c, err)
	}
	value, err := a.deps.ReadOrganizationRank(ctx, hubscope.NativeScope{Organization: tracker.OrganizationID(a.deps.AppOrganizationID()), Credential: credential})
	if err != nil {
		return a.deps.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

func (a *Admin) UpdateHostedProjectRank(c echo.Context) error {
	credential, err := a.deps.AppAdministrator(c)
	if err != nil {
		return a.deps.HostedAPIError(c, err)
	}
	var change projectsettings.RankChange
	if err := hubapi.DecodeAPIJSON(c, &change); err != nil {
		return a.deps.InvalidAPIRequest(c, err)
	}
	value, err := a.updateOrganizationProjectRankCommand(c.Request().Context(), credential, change)
	if err != nil {
		return a.deps.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, value)
}

func (a *Admin) updateOrganizationProjectRankCommand(ctx context.Context, credential hubapi.APICredential, change projectsettings.RankChange) (any, error) {
	scope := hubscope.NativeScope{Organization: tracker.OrganizationID(a.deps.AppOrganizationID()), Credential: credential, RequireHostedAdmin: true}
	return a.deps.UpdateOrganizationRank(ctx, scope, change)
}
