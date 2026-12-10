package cloudentry

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/mcp"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/operatoradmin"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tenantauth"
)

type accessKeyConnection struct{ hash string }
type accessKeyContext struct{}
type accessKeyExecutor struct{ service *Service }

type tenantPendingError struct {
	status  int
	refusal apikey.Refusal
}

func (e *tenantPendingError) Error() string { return e.refusal.Error() }

func (e *tenantPendingError) Unwrap() error { return &e.refusal }

func (s *Service) registerKeyMCP() {
	s.keyMCP = mcp.NewHTTPHandler(accessKeyExecutor{s}, s.config.Build.Version, mcp.HTTPConfig{Logger: s.config.Logger, Principal: func(request *http.Request) operatortool.Identity {
		return operatortool.ConnectionIdentity(request.Context())
	}})
	s.echo.Any("/mcp", echo.WrapHandler(s.keyMCP), s.accessKeyAuthority)
	s.echo.GET("/api/v2/organizations", s.keyOrganizationsJSON, s.accessKeyAuthority)
	s.echo.Any("/api/v2/*", s.keyAPI)
}

func (s *Service) accessKeyAuthority(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		hash, err := keyBearer(c)
		if err != nil {
			if c.Path() == "/mcp" {
				return s.oauthChallenge(c)
			}
			return keyError(c, err)
		}
		var key accessKey
		if c.Path() == "/mcp" {
			key, err = s.ActiveMCPKey(c.Request().Context(), hash)
		} else {
			key, err = s.activeAccessKey(c.Request().Context(), hash)
		}
		if err != nil {
			if c.Path() == "/mcp" && !errors.Is(err, tenantauth.ErrUnavailable) && (errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNoSession)) {
				return s.oauthChallenge(c)
			}
			return keyError(c, err)
		}
		identity := operatortool.Identity{PrincipalID: key.Owner, OrganizationID: "account:" + key.Owner, CredentialID: key.ID}
		if key.Kind == "service" {
			identity.PrincipalID, identity.OrganizationID = "service:"+key.ID, key.ServiceOrganization
		}
		ctx := context.WithValue(c.Request().Context(), accessKeyContext{}, accessKeyConnection{hash: hash})
		ctx = operatortool.WithConnection(ctx, operatortool.Connection{Identity: identity, DashboardURL: s.config.PublicURL})
		c.SetRequest(c.Request().WithContext(ctx))
		return next(c)
	}
}

func (e accessKeyExecutor) current(ctx context.Context) (accessKey, error) {
	connection, ok := ctx.Value(accessKeyContext{}).(accessKeyConnection)
	if !ok {
		return accessKey{}, operatortool.ErrAccessDenied
	}
	return e.service.ActiveMCPKey(ctx, connection.hash)
}

func (s *Service) keyOrganizations(ctx context.Context, key accessKey) ([]Organization, error) {
	organizations := []Organization{}
	if key.Kind == "service" {
		org, err := s.readyOrganization(ctx, key.ServiceOrganization)
		return []Organization{org}, err
	}
	items, err := s.config.Provider.Memberships(ctx, key.Owner, "")
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if item.UserID != key.Owner || item.Status != "active" {
			continue
		}
		org, err := s.registry.ByProvider(ctx, item.OrganizationID)
		if errors.Is(err, ErrOrganizationNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if org.State != "ready" {
			continue
		}
		if _, err := s.keyTenantCall(ctx, key, org, "/internal/v1/keys/catalog", struct{}{}); err != nil {
			var refusal *apikey.Refusal
			var pending *tenantPendingError
			if !errors.As(err, &pending) && !errors.Is(err, tenantauth.ErrUnavailable) && errors.As(err, &refusal) {
				continue
			}
			return nil, err
		}
		if !slices.ContainsFunc(organizations, func(existing Organization) bool { return existing.ID == org.ID }) {
			organizations = append(organizations, org)
		}
	}
	slices.SortFunc(organizations, func(a, b Organization) int { return strings.Compare(a.ID, b.ID) })
	return organizations, nil
}

func (s *Service) keyTenantCall(ctx context.Context, key accessKey, org Organization, path string, payload any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	claims, err := s.prepareKeyClaims(ctx, key, org, http.MethodPost, path, body, true)
	if err != nil {
		return nil, err
	}
	status, raw, err := s.signedCall(ctx, org, claims, body, "")
	if err != nil {
		return nil, err
	}
	if status >= http.StatusInternalServerError {
		var refusal apikey.Refusal
		if json.Unmarshal(raw, &refusal) == nil && (refusal.Code == "pending" || refusal.Code == "not_ready") {
			return nil, &tenantPendingError{status: status, refusal: apikey.Refusal{Code: refusal.Code, Message: "The requested tenant data is not ready; retry this call"}}
		}
		return nil, tenantauth.ErrUnavailable
	}
	if status == http.StatusUnprocessableEntity {
		var request operatortool.RequestError
		if json.Unmarshal(raw, &request) == nil && request.Code != "" && request.Message != "" {
			return nil, &request
		}
	}
	if status != http.StatusOK {
		var refusal apikey.Refusal
		if json.Unmarshal(raw, &refusal) == nil && refusal.Code != "" {
			return nil, &refusal
		}
		return nil, &apikey.Refusal{Code: "tenant_unavailable", Message: "The target organization could not execute this call"}
	}
	return raw, nil
}

func (accessKeyExecutor) OrganizationSelectors() bool { return true }

func (e accessKeyExecutor) ListTools(ctx context.Context) ([]operatortool.Definition, error) {
	key, err := e.current(ctx)
	if err != nil {
		return nil, err
	}
	organizations, err := e.service.keyOrganizations(ctx, key)
	if err != nil {
		return nil, err
	}
	byName := map[string]operatortool.Definition{}
	for _, org := range organizations {
		raw, err := e.service.keyTenantCall(ctx, key, org, "/internal/v1/keys/catalog", struct{}{})
		if err != nil {
			var refusal *apikey.Refusal
			if !errors.Is(err, tenantauth.ErrUnavailable) && errors.As(err, &refusal) && (refusal.Code == "membership_denied" || refusal.Code == "access_denied") {
				continue
			}
			return nil, err
		}
		var definitions []operatortool.Definition
		if err := json.Unmarshal(raw, &definitions); err != nil {
			return nil, err
		}
		for _, definition := range definitions {
			if definition.Name == operatortool.OrganizationList || definition.Name == operatortool.ConnectionInfo {
				continue
			}
			byName[definition.Name] = definition
		}
	}
	if key.Kind == "personal" {
		for _, definition := range operatortool.OAuthGrantCatalog() {
			if definition.Name != operatortool.OAuthGrantRevoke || apikey.HasScope([]string{string(key.Permission)}, apikey.ScopeWrite) {
				byName[definition.Name] = definition
			}
		}
	}
	for _, name := range []string{operatortool.OrganizationList, operatortool.ConnectionInfo} {
		definition, _ := operatortool.Lookup(name)
		byName[name] = definition
	}
	result := make([]operatortool.Definition, 0, len(byName))
	for _, definition := range byName {
		result = append(result, definition)
	}
	slices.SortFunc(result, func(a, b operatortool.Definition) int { return strings.Compare(a.Name, b.Name) })
	return result, nil
}

func (e accessKeyExecutor) Execute(ctx context.Context, call operatortool.Call) (operatortool.Result, error) {
	key, err := e.current(ctx)
	if err != nil {
		return operatortool.Result{}, err
	}
	if call.Name == operatortool.OAuthGrantList || call.Name == operatortool.OAuthGrantRevoke {
		return e.executeOAuthGrant(ctx, key, call)
	}
	if call.Name == operatortool.OrganizationList {
		var input operatoradmin.Input
		if err := operatortool.DecodeArguments(call.Arguments, &input); err != nil {
			return operatortool.Result{}, err
		}
		organizations, err := e.service.keyOrganizations(ctx, key)
		if err != nil {
			return operatortool.Result{}, err
		}
		type choice struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		choices := make([]choice, 0, len(organizations))
		for _, org := range organizations {
			choices = append(choices, choice{org.ID, org.Name})
		}
		return operatortool.EncodeResult(struct {
			Organizations operatoradmin.PageResult[choice] `json:"organizations"`
		}{operatoradmin.Page(choices, input)})
	}
	if call.Name == operatortool.ConnectionInfo {
		return operatortool.EncodeResult(struct {
			Key accessKey `json:"key"`
			URL string    `json:"url"`
		}{key, e.service.config.PublicURL + "/mcp"})
	}
	var args map[string]json.RawMessage
	if err := operatortool.DecodeArguments(call.Arguments, &args); err != nil {
		return operatortool.Result{}, err
	}
	var organization string
	if json.Unmarshal(args["organization_id"], &organization) != nil || !safeID(organization) {
		return operatortool.Result{}, &apikey.Refusal{Code: "organization_required", Message: "Select organization_id for this call"}
	}
	org, err := e.service.readyOrganization(ctx, organization)
	if err != nil {
		if errors.Is(err, ErrOrganizationNotFound) {
			return operatortool.Result{}, &apikey.Refusal{Code: "key_organization_denied", Message: "The target organization is unavailable to this key"}
		}
		return operatortool.Result{}, errors.Join(tenantauth.ErrUnavailable, err)
	}
	definition, found := operatortool.Lookup(call.Name)
	if !found {
		return operatortool.Result{}, operatortool.ErrUnknownTool
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(definition.InputSchema, &schema); err != nil {
		return operatortool.Result{}, err
	}
	if _, needsOrg := schema.Properties["organization_id"]; !needsOrg {
		delete(args, "organization_id")
	}
	arguments, err := json.Marshal(args)
	if err != nil {
		return operatortool.Result{}, err
	}
	connection := operatortool.CurrentConnection(ctx)
	clientName := ""
	if operatortool.IsThreadTool(call.Name) {
		clientName = connection.Client
		if clientName == "" {
			clientName = key.Name
		}
	}
	raw, err := e.service.keyTenantCall(ctx, key, org, "/internal/v1/keys/call", struct {
		Name         string          `json:"name"`
		Arguments    json.RawMessage `json:"arguments"`
		ConnectionID string          `json:"connection_id"`
		ClientName   string          `json:"client_name,omitempty"`
	}{call.Name, arguments, key.ID + ":" + connection.ID, clientName})
	if err != nil {
		return operatortool.Result{}, err
	}
	if call.Name == operatortool.WaitForChanges {
		if err := e.revalidateWaitAccess(ctx, org, args); err != nil {
			return operatortool.Result{}, err
		}
	}
	if call.Name == operatortool.UploadAttachment || call.Name == operatortool.ReadAttachment || call.Name == operatortool.ReadAttachmentMetadata {
		var authorized struct {
			EntryUpload     bool              `json:"entry_upload"`
			EntryAttachment string            `json:"entry_attachment"`
			Mutation        mutation.Metadata `json:"mutation"`
		}
		if err := json.Unmarshal(raw, &authorized); err != nil {
			return operatortool.Result{}, errors.Join(tenantauth.ErrUnavailable, err)
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, e.service.config.PublicURL+"/mcp", nil)
		if err != nil {
			return operatortool.Result{}, err
		}
		var response *attachmentResponse
		if call.Name == operatortool.UploadAttachment {
			if !authorized.EntryUpload {
				return operatortool.Result{}, operatortool.ErrAccessDenied
			}
			response, err = e.service.uploadAttachmentMCP(ctx, request, org.ID, arguments, authorized.Mutation)
		} else {
			if authorized.EntryAttachment != call.Name {
				return operatortool.Result{}, operatortool.ErrAccessDenied
			}
			response, err = e.service.readAttachmentMCP(ctx, request, org.ID, call.Name, arguments)
		}
		if err != nil {
			return operatortool.Result{}, err
		}
		if response.status >= http.StatusInternalServerError {
			var refusal apikey.Refusal
			if response.status == http.StatusBadGateway && json.Unmarshal(response.body.Bytes(), &refusal) == nil && refusal.Code == "attachment_unavailable" {
				return operatortool.Result{}, &refusal
			}
			return operatortool.Result{}, tenantauth.ErrUnavailable
		}
		if response.status != http.StatusCreated && response.status != http.StatusOK {
			var refusal apikey.Refusal
			if json.Unmarshal(response.body.Bytes(), &refusal) != nil || refusal.Code == "" {
				return operatortool.Result{}, operatortool.ErrAccessDenied
			}
			return operatortool.Result{}, &refusal
		}
		raw = response.body.Bytes()
	}
	return operatortool.Result{Content: raw}, nil
}

func (e accessKeyExecutor) revalidateWaitAccess(ctx context.Context, org Organization, args map[string]json.RawMessage) error {
	currentKey, err := e.current(ctx)
	if err != nil {
		if errors.Is(err, ErrNoSession) || errors.Is(err, sql.ErrNoRows) {
			return operatortool.ErrAccessDenied
		}
		return err
	}
	claims, err := e.service.keyClaims(ctx, currentKey, org, http.MethodPost, "/internal/v1/keys/call", nil)
	if err != nil {
		return err
	}
	if claims.Key == nil || !apikey.HasScope([]string{string(claims.Key.Permission)}, apikey.ScopeRead) {
		return &apikey.Refusal{Code: "key_permission_denied", Message: "The key permission does not allow this call"}
	}
	var projectID string
	if rawProject, ok := args["project_id"]; ok {
		if err := json.Unmarshal(rawProject, &projectID); err != nil {
			return operatortool.ErrInvalidArguments
		}
	}
	if projectID != "" && !claims.Key.Allows(projectID) {
		return &apikey.Refusal{Code: "key_project_denied", Message: "The project is outside this key's access context"}
	}
	return nil
}

func (s *Service) keyOrganizationsJSON(c echo.Context) error {
	result, err := (accessKeyExecutor{s}).Execute(c.Request().Context(), operatortool.Call{Name: operatortool.OrganizationList, Arguments: json.RawMessage(`{}`)})
	if err != nil {
		return keyError(c, err)
	}
	return c.Blob(http.StatusOK, echo.MIMEApplicationJSON, result.Content)
}

func (s *Service) keyAPI(c echo.Context) error {
	organization := c.Request().Header.Get("X-Detent-Organization")
	if !safeID(organization) {
		return keyError(c, &apikey.Refusal{Code: "organization_required", Message: "Select X-Detent-Organization for this call"})
	}
	request := c.Request()
	request.URL.Path = "/api/v2/organizations/" + organization + strings.TrimPrefix(request.URL.Path, "/api/v2")
	request.URL.RawPath = ""
	s.echo.ServeHTTP(c.Response(), request)
	return nil
}
