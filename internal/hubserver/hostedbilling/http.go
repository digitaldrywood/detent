package hostedbilling

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type HTTPDeps struct {
	Service          func() *Service
	Scope            func(ctx context.Context, c echo.Context) (Scope, error)
	HostedCredential func(ctx context.Context, c echo.Context) (hubapi.APICredential, int, error)
	ValidateKey      func(key string) error
	InvalidRequest   func(c echo.Context, err error) error
	NativeError      func(c echo.Context, err error) error
	RefusedError     func(c echo.Context, status int, code, message string, body any) error
	HostedError      func(c echo.Context, status int, message string) error
	LogFailure       func(ctx context.Context, err error)
	Session          echo.MiddlewareFunc
}

type HTTPService struct {
	deps HTTPDeps
}

func NewHTTP(deps HTTPDeps) *HTTPService {
	return &HTTPService{deps: deps}
}

func RegisterRoutes(group *echo.Group, deps HTTPDeps) {
	h := NewHTTP(deps)
	var session []echo.MiddlewareFunc
	if deps.Session != nil {
		session = append(session, deps.Session)
	}
	group.POST("/organization/billing/checkout", h.Checkout)
	group.POST("/organization/billing/portal", h.Portal)
	group.POST("/api/v2/organizations/:organization/billing/checkout", h.Checkout, session...)
	group.POST("/api/v2/organizations/:organization/billing/portal", h.Portal, session...)
}

func AuthorizeOwner(ctx context.Context, c echo.Context, resolve func(context.Context, echo.Context) (hubapi.APICredential, int, error)) (hubapi.APICredential, error) {
	if resolve == nil {
		return hubapi.APICredential{}, auth.ErrHostedIdentity
	}
	credential, _, err := resolve(ctx, c)
	if err != nil || credential.Hosted == nil || credential.HostedRole != "owner" || credential.Hosted.SupportActor != "" {
		return hubapi.APICredential{}, auth.ErrHostedIdentity
	}
	return credential, nil
}

func IsAPIRequest(c echo.Context) bool {
	return strings.HasPrefix(c.Path(), "/api/v2/")
}

func ReturnURL(staticFS fs.FS, clientShell, publicURL string, path func(string) string) string {
	if staticFS != nil {
		if _, err := fs.Stat(staticFS, clientShell); err == nil {
			return publicURL + path("/settings/billing")
		}
	}
	return publicURL + path("/organization/billing")
}

func FailureCode(status int) string {
	code := map[int]string{
		http.StatusForbidden:          "forbidden",
		http.StatusConflict:           "billing_conflict",
		http.StatusBadRequest:         "invalid_price",
		http.StatusServiceUnavailable: "billing_unavailable",
	}[status]
	if code == "" {
		return "billing_failed"
	}
	return code
}

func WriteDestination(c echo.Context, api bool, url string) error {
	if api {
		return c.JSON(http.StatusOK, map[string]string{"url": url})
	}
	return c.Redirect(http.StatusSeeOther, url)
}

func (h *HTTPService) WriteFailure(c echo.Context, api bool, status int, message string) error {
	if !api {
		return h.deps.HostedError(c, status, message)
	}
	code := FailureCode(status)
	return h.deps.RefusedError(c, status, code, message, hubapi.APIErrorResponse{Code: code, Message: message})
}

func (h *HTTPService) handleCommandError(c echo.Context, api bool, err error) error {
	if h.deps.LogFailure != nil {
		h.deps.LogFailure(c.Request().Context(), err)
	}
	var failure *hubapi.NativeError
	switch {
	case errors.Is(err, auth.ErrHostedIdentity):
		return h.WriteFailure(c, api, http.StatusForbidden, "Billing requires an organization owner without support impersonation")
	case errors.Is(err, mutation.ErrConflict):
		return h.WriteFailure(c, api, http.StatusConflict, mutation.ErrConflict.Error())
	case errors.Is(err, mutation.ErrUncertain):
		return h.WriteFailure(c, api, http.StatusConflict, mutation.ErrUncertain.Error())
	case errors.As(err, &failure):
		return h.WriteFailure(c, api, failure.Status, failure.Message)
	default:
		return h.deps.NativeError(c, err)
	}
}

func (h *HTTPService) requestScope(c echo.Context) (Scope, error) {
	var scope Scope
	if h.deps.Scope != nil {
		var err error
		scope, err = h.deps.Scope(c.Request().Context(), c)
		if err != nil {
			return Scope{}, err
		}
	}
	if orgParam := c.Param("organization"); orgParam != "" && tracker.OrganizationID(orgParam) != scope.Organization {
		return Scope{}, hubapi.NativeNotFound()
	}
	return scope, nil
}

func (h *HTTPService) Checkout(c echo.Context) error {
	api := IsAPIRequest(c)
	scope, err := h.requestScope(c)
	if err != nil {
		return h.deps.NativeError(c, err)
	}
	var request struct {
		IdempotencyKey string `json:"idempotency_key"`
		Price          string `json:"price"`
	}
	if api {
		if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
			return h.deps.InvalidRequest(c, err)
		}
		if h.deps.ValidateKey != nil {
			if err := h.deps.ValidateKey(request.IdempotencyKey); err != nil {
				return h.deps.NativeError(c, err)
			}
		}
	} else {
		request.Price = c.FormValue("price")
	}
	authorize := func(ctx context.Context) (hubapi.APICredential, error) {
		return AuthorizeOwner(ctx, c, h.deps.HostedCredential)
	}
	result, err := h.deps.Service().Checkout(c.Request().Context(), scope, authorize, request.Price, request.IdempotencyKey)
	if err != nil {
		return h.handleCommandError(c, api, err)
	}
	if api {
		return c.JSON(http.StatusOK, result)
	}
	return WriteDestination(c, api, result.URL)
}

func (h *HTTPService) Portal(c echo.Context) error {
	api := IsAPIRequest(c)
	scope, err := h.requestScope(c)
	if err != nil {
		return h.deps.NativeError(c, err)
	}
	var request struct {
		IdempotencyKey string `json:"idempotency_key"`
	}
	if api {
		if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
			return h.deps.InvalidRequest(c, err)
		}
		if h.deps.ValidateKey != nil {
			if err := h.deps.ValidateKey(request.IdempotencyKey); err != nil {
				return h.deps.NativeError(c, err)
			}
		}
	}
	authorize := func(ctx context.Context) (hubapi.APICredential, error) {
		return AuthorizeOwner(ctx, c, h.deps.HostedCredential)
	}
	result, err := h.deps.Service().Portal(c.Request().Context(), scope, authorize, request.IdempotencyKey)
	if err != nil {
		return h.handleCommandError(c, api, err)
	}
	if api {
		return c.JSON(http.StatusOK, result)
	}
	return WriteDestination(c, api, result.URL)
}
