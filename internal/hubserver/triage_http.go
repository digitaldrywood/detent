package hubserver

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) registerTriageRoutes(e *echo.Echo, middleware echo.MiddlewareFunc) {
	base := hostedOrganizationBase + "/projects/:project/triage-sessions"
	e.GET(base, s.listTriageSessionsHTTP, middleware)
	e.POST(base, s.createTriageSessionHTTP, middleware)
	e.GET(base+"/:session", s.getTriageSessionHTTP, middleware)
	e.PATCH(base+"/:session", s.updateTriageSessionHTTP, middleware)
	e.POST(base+"/:session/items", s.upsertTriageItemsHTTP, middleware)
	e.PATCH(base+"/:session/items/:item", s.updateTriageItemStageHTTP, middleware)
	e.POST(base+"/:session/clear-bucket", s.clearTriageBucketHTTP, middleware)
	e.POST(base+"/:session/apply", s.applyTriageSessionHTTP, middleware)
	e.POST(base+"/:session/analyze", s.analyzeTriageSessionHTTP, middleware)
}

func (s *Service) triageHTTPScope(c echo.Context) (hubscope.NativeScope, error) {
	credential, _, err := s.appCredential(c)
	if err != nil {
		return hubscope.NativeScope{}, err
	}
	if credential.HostedRole == "reporter" {
		return hubscope.NativeScope{}, operatortool.ErrAccessDenied
	}
	orgParam := strings.TrimSpace(c.Param("organization"))
	projectParam := strings.TrimSpace(c.Param("project"))
	if orgParam != s.appOrganizationID() || projectParam == "" {
		return hubscope.NativeScope{}, hubapi.NativeNotFound()
	}
	return hubscope.NativeScope{
		Organization: tracker.OrganizationID(s.appOrganizationID()),
		Project:      tracker.ProjectID(projectParam),
		Credential:   credential,
	}, nil
}

func (s *Service) listTriageSessionsHTTP(c echo.Context) error {
	scope, err := s.triageHTTPScope(c)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	status := strings.TrimSpace(c.QueryParam("status"))
	limit := 0
	if rawLimit := strings.TrimSpace(c.QueryParam("limit")); rawLimit != "" {
		parsed, parseErr := strconv.Atoi(rawLimit)
		if parseErr != nil || parsed <= 0 {
			return s.NativeAPIError(c, hubapi.NativePublicInvalid("limit must be a positive integer"))
		}
		limit = parsed
	}
	resp, err := s.listTriageSessionsCommand(c.Request().Context(), scope, status, limit)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, resp)
}

func (s *Service) createTriageSessionHTTP(c echo.Context) error {
	scope, err := s.triageHTTPScope(c)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	var req TriageCreateRequest
	if err := hubapi.DecodeAPIJSON(c, &req); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	resp, err := s.createTriageSessionCommand(c.Request().Context(), scope, req)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusCreated, resp)
}

func (s *Service) getTriageSessionHTTP(c echo.Context) error {
	scope, err := s.triageHTTPScope(c)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	resp, err := s.getTriageSessionCommand(c.Request().Context(), scope, c.Param("session"))
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, resp)
}

func (s *Service) updateTriageSessionHTTP(c echo.Context) error {
	scope, err := s.triageHTTPScope(c)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	var req TriageUpdateRequest
	if err := hubapi.DecodeAPIJSON(c, &req); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	session, err := s.updateTriageSessionCommand(c.Request().Context(), scope, c.Param("session"), req)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{"session": session})
}

func (s *Service) upsertTriageItemsHTTP(c echo.Context) error {
	scope, err := s.triageHTTPScope(c)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	var req TriageUpsertItemsRequest
	if err := hubapi.DecodeAPIJSON(c, &req); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	resp, err := s.upsertTriageItemsCommand(c.Request().Context(), scope, c.Param("session"), req)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, resp)
}

func (s *Service) updateTriageItemStageHTTP(c echo.Context) error {
	scope, err := s.triageHTTPScope(c)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	var req TriageStageEditRequest
	if err := hubapi.DecodeAPIJSON(c, &req); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	item, err := s.updateTriageSessionItemStageCommand(c.Request().Context(), scope, c.Param("session"), c.Param("item"), req)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{"item": item})
}

func (s *Service) clearTriageBucketHTTP(c echo.Context) error {
	scope, err := s.triageHTTPScope(c)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	var req TriageClearBucketRequest
	if err := hubapi.DecodeAPIJSON(c, &req); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	if err := s.clearTriageBucketCommand(c.Request().Context(), scope, c.Param("session"), req.BucketKey); err != nil {
		return s.NativeAPIError(c, err)
	}
	resp, err := s.getTriageSessionCommand(c.Request().Context(), scope, c.Param("session"))
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, resp)
}

func (s *Service) applyTriageSessionHTTP(c echo.Context) error {
	scope, err := s.triageHTTPScope(c)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	var req TriageApplyRequest
	if err := hubapi.DecodeAPIJSON(c, &req); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	resp, err := s.applyTriageSessionCommand(c.Request().Context(), scope, c.Param("session"), req)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, resp)
}

func (s *Service) analyzeTriageSessionHTTP(c echo.Context) error {
	scope, err := s.triageHTTPScope(c)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	var req TriageAnalyzeRequest
	if err := hubapi.DecodeAPIJSON(c, &req); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	resp, err := s.analyzeTriageSessionWithLuna(c.Request().Context(), scope, c.Param("session"), req)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, resp)
}
