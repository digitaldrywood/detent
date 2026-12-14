package hostedbilling

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/mutation"
)

func TestAuthorizeOwner(t *testing.T) {
	t.Parallel()
	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/organization/billing/checkout", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	for _, tc := range []struct {
		name    string
		resolve func(context.Context, echo.Context) (hubapi.APICredential, int, error)
		wantErr bool
	}{
		{
			name: "owner allowed",
			resolve: func(context.Context, echo.Context) (hubapi.APICredential, int, error) {
				return hubapi.APICredential{HostedRole: "owner", Hosted: &auth.HostedIdentity{Subject: "user_1"}}, http.StatusOK, nil
			},
		},
		{
			name: "admin denied",
			resolve: func(context.Context, echo.Context) (hubapi.APICredential, int, error) {
				return hubapi.APICredential{HostedRole: "admin", Hosted: &auth.HostedIdentity{Subject: "user_1"}}, http.StatusOK, nil
			},
			wantErr: true,
		},
		{
			name: "support impersonation denied",
			resolve: func(context.Context, echo.Context) (hubapi.APICredential, int, error) {
				return hubapi.APICredential{HostedRole: "owner", Hosted: &auth.HostedIdentity{Subject: "user_1", SupportActor: "staff"}}, http.StatusOK, nil
			},
			wantErr: true,
		},
		{
			name: "nil hosted identity denied",
			resolve: func(context.Context, echo.Context) (hubapi.APICredential, int, error) {
				return hubapi.APICredential{HostedRole: "owner"}, http.StatusOK, nil
			},
			wantErr: true,
		},
		{
			name:    "nil resolver denied",
			resolve: nil,
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := AuthorizeOwner(t.Context(), c, tc.resolve)
			if tc.wantErr && !errors.Is(err, auth.ErrHostedIdentity) {
				t.Fatalf("error = %v, want ErrHostedIdentity", err)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestReturnURLAndFailureCode(t *testing.T) {
	t.Parallel()
	path := func(p string) string { return "/org/example" + p }
	withShell := fstest.MapFS{"app/index.html": {Data: []byte("ok")}}
	if got := ReturnURL(withShell, "app/index.html", "https://cloud.example.test", path); got != "https://cloud.example.test/org/example/settings/billing" {
		t.Fatalf("ReturnURL with shell = %q", got)
	}
	if got := ReturnURL(fstest.MapFS{}, "app/index.html", "https://cloud.example.test", path); got != "https://cloud.example.test/org/example/organization/billing" {
		t.Fatalf("ReturnURL without shell = %q", got)
	}

	for _, tc := range []struct {
		status int
		want   string
	}{
		{http.StatusForbidden, "forbidden"},
		{http.StatusConflict, "billing_conflict"},
		{http.StatusBadRequest, "invalid_price"},
		{http.StatusServiceUnavailable, "billing_unavailable"},
		{http.StatusBadGateway, "billing_failed"},
	} {
		if got := FailureCode(tc.status); got != tc.want {
			t.Errorf("FailureCode(%d) = %q, want %q", tc.status, got, tc.want)
		}
	}
}

func TestHTTPCommandErrorMapping(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		path       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{name: "api forbidden", path: "/api/v2/organizations/:organization/billing/checkout", err: auth.ErrHostedIdentity, wantStatus: http.StatusForbidden, wantCode: "forbidden"},
		{name: "api conflict", path: "/api/v2/organizations/:organization/billing/checkout", err: mutation.ErrConflict, wantStatus: http.StatusConflict, wantCode: "billing_conflict"},
		{name: "api uncertain", path: "/api/v2/organizations/:organization/billing/portal", err: mutation.ErrUncertain, wantStatus: http.StatusConflict, wantCode: "billing_conflict"},
		{name: "api bad request", path: "/api/v2/organizations/:organization/billing/checkout", err: Failure(http.StatusBadRequest, "bad price"), wantStatus: http.StatusBadRequest, wantCode: "invalid_price"},
		{name: "form forbidden", path: "/organization/billing/checkout", err: auth.ErrHostedIdentity, wantStatus: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := echo.New()
			req := httptest.NewRequest(http.MethodPost, tc.path, nil)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetPath(tc.path)
			var logged bool
			h := NewHTTP(HTTPDeps{
				LogFailure: func(context.Context, error) { logged = true },
				RefusedError: func(c echo.Context, status int, _ string, _ string, body any) error {
					return c.JSON(status, body)
				},
				HostedError: func(c echo.Context, status int, message string) error {
					return c.String(status, message)
				},
				NativeError: func(c echo.Context, err error) error {
					return c.String(http.StatusInternalServerError, err.Error())
				},
			})
			if err := h.handleCommandError(c, IsAPIRequest(c), tc.err); err != nil {
				t.Fatalf("handleCommandError: %v", err)
			}
			if !logged {
				t.Error("expected LogFailure to be called")
			}
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if tc.wantCode != "" {
				var resp hubapi.APIErrorResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatalf("decode response: %v", err)
				}
				if resp.Code != tc.wantCode {
					t.Fatalf("code = %q, want %q", resp.Code, tc.wantCode)
				}
			}
		})
	}
}

func TestRegisterRoutesHandlesAPIAndFormRequests(t *testing.T) {
	t.Parallel()
	e := echo.New()
	RegisterRoutes(e.Group(""), HTTPDeps{
		Service: func() *Service { return New(Deps{}) },
		Scope:   func(context.Context, echo.Context) (Scope, error) { return Scope{Organization: "org_example"}, nil },
		HostedCredential: func(context.Context, echo.Context) (hubapi.APICredential, int, error) {
			return hubapi.APICredential{}, http.StatusForbidden, auth.ErrHostedIdentity
		},
		ValidateKey: func(key string) error {
			if strings.TrimSpace(key) == "" {
				return hubapi.NativePublicInvalid("key required")
			}
			return nil
		},
		InvalidRequest: func(c echo.Context, err error) error { return c.String(http.StatusBadRequest, err.Error()) },
		NativeError: func(c echo.Context, err error) error {
			var failure *hubapi.NativeError
			if errors.As(err, &failure) && failure.Status != 0 {
				return c.String(failure.Status, failure.Message)
			}
			return c.String(http.StatusBadRequest, err.Error())
		},
		RefusedError: func(c echo.Context, status int, _, _ string, body any) error { return c.JSON(status, body) },
		HostedError:  func(c echo.Context, status int, message string) error { return c.String(status, message) },
	})

	for _, tc := range []struct {
		path       string
		body       string
		wantStatus int
	}{
		{path: "/organization/billing/checkout", wantStatus: http.StatusForbidden},
		{path: "/organization/billing/portal", wantStatus: http.StatusForbidden},
		{path: "/api/v2/organizations/org_example/billing/checkout", body: `{"idempotency_key":"k1","price":"price_pro"}`, wantStatus: http.StatusForbidden},
		{path: "/api/v2/organizations/org_example/billing/portal", body: `{"idempotency_key":"k2"}`, wantStatus: http.StatusForbidden},
		{path: "/api/v2/organizations/org_example/billing/checkout", body: `{"price":"price_pro"}`, wantStatus: http.StatusUnprocessableEntity},
		{path: "/api/v2/organizations/org_other/billing/checkout", body: `{"idempotency_key":"k3","price":"price_pro"}`, wantStatus: http.StatusNotFound},
		{path: "/api/v2/organizations/org_other/billing/portal", body: `{"idempotency_key":"k4"}`, wantStatus: http.StatusNotFound},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		if tc.body != "" {
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code != tc.wantStatus {
			t.Errorf("POST %s status = %d, want %d (body: %s)", tc.path, rec.Code, tc.wantStatus, rec.Body.String())
		}
	}

	eMismatch := echo.New()
	RegisterRoutes(eMismatch.Group(""), HTTPDeps{
		Service: func() *Service { return New(Deps{}) },
		Scope:   func(context.Context, echo.Context) (Scope, error) { return Scope{Organization: "org_example"}, nil },
		HostedCredential: func(context.Context, echo.Context) (hubapi.APICredential, int, error) {
			return hubapi.APICredential{
				HostedRole: "owner",
				Hosted:     &auth.HostedIdentity{Subject: "owner_other", OrganizationID: "org_other"},
			}, http.StatusOK, nil
		},
		ValidateKey:    func(string) error { return nil },
		InvalidRequest: func(c echo.Context, err error) error { return c.String(http.StatusBadRequest, err.Error()) },
		NativeError:    func(c echo.Context, err error) error { return c.String(http.StatusInternalServerError, err.Error()) },
		RefusedError:   func(c echo.Context, status int, _, _ string, body any) error { return c.JSON(status, body) },
		HostedError:    func(c echo.Context, status int, message string) error { return c.String(status, message) },
	})
	for _, tc := range []struct {
		path string
		body string
	}{
		{path: "/organization/billing/checkout"},
		{path: "/organization/billing/portal"},
		{path: "/api/v2/organizations/org_example/billing/checkout", body: `{"idempotency_key":"k5","price":"price_pro"}`},
		{path: "/api/v2/organizations/org_example/billing/portal", body: `{"idempotency_key":"k6"}`},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		if tc.body != "" {
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		}
		rec := httptest.NewRecorder()
		eMismatch.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("mismatched credential POST %s status = %d, want %d (body: %s)", tc.path, rec.Code, http.StatusForbidden, rec.Body.String())
		}
	}

	eScopeErr := echo.New()
	RegisterRoutes(eScopeErr.Group(""), HTTPDeps{
		Service: func() *Service { return New(Deps{}) },
		Scope: func(context.Context, echo.Context) (Scope, error) {
			return Scope{}, &hubapi.NativeError{Status: http.StatusServiceUnavailable, Code: "scope_unavailable", Message: "scope lookup failed"}
		},
		NativeError: func(c echo.Context, err error) error {
			var failure *hubapi.NativeError
			if errors.As(err, &failure) && failure.Status != 0 {
				return c.String(failure.Status, failure.Message)
			}
			return c.String(http.StatusInternalServerError, err.Error())
		},
	})
	for _, path := range []string{
		"/organization/billing/checkout",
		"/organization/billing/portal",
		"/api/v2/organizations/org_example/billing/checkout",
		"/api/v2/organizations/org_example/billing/portal",
	} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		rec := httptest.NewRecorder()
		eScopeErr.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("scope error POST %s status = %d, want %d (body: %s)", path, rec.Code, http.StatusServiceUnavailable, rec.Body.String())
		}
	}
}
