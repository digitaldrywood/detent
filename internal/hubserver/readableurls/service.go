package readableurls

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectadmin"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/readableurl"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type Deps struct {
	Repository                   func() tenantstore.Repository
	AccessRepository             func() tenantstore.Repository
	HostedPublicURL              func() (string, bool)
	HostedBase                   func() string
	HostedShared                 func() bool
	AppOrganizationID            func() string
	AppCredential                func(echo.Context) (hubapi.APICredential, int, error)
	AccessRead                   func(context.Context, tracker.OrganizationID, func(tenantstore.Reader) error) error
	AuthorizeAccessScope         func(context.Context, accessstore.Reader, hubscope.NativeScope, bool) error
	RecheckProjectRecordMutation func(context.Context, hubscope.NativeScope) error
	ProjectRecordSlugSettings    func(echo.Context, hubscope.NativeScope) error
	ReadIssueBrowserPath         func(context.Context, tracker.OrganizationID, string) (string, error)
	NativeAPIError               func(echo.Context, error) error
	InvalidAPIRequest            func(echo.Context, error) error
}

type Service struct {
	deps Deps
}

func New(deps Deps) *Service {
	return &Service{deps: deps}
}

func (s *Service) SyncOrganizationSlug(ctx context.Context, slug string) error {
	if slug == "" {
		return nil
	}
	repository := s.deps.Repository()
	if repository == nil {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	current, err := s.OrganizationSlug(ctx)
	if err != nil || current == slug {
		return err
	}
	return repository.WriteTenant(ctx, tracker.OrganizationID(s.deps.AppOrganizationID()), corestore.Serving, func(w tenantstore.Writer) error {
		return w.SetAccessOrganizationSlug(ctx, nil, slug)
	})
}

func (s *Service) SlugSettings(c echo.Context) error {
	credential, _, err := s.deps.AppCredential(c)
	if err != nil {
		return s.deps.NativeAPIError(c, hubapi.NativeNotFound())
	}
	project := c.Param("project")
	scope := hubscope.NativeScope{Organization: tracker.OrganizationID(s.deps.AppOrganizationID()), Project: tracker.ProjectID(project), Credential: credential}
	if s.deps.Repository() == nil {
		return s.deps.NativeAPIError(c, hubapi.NativeWorkItemStorageUnavailable())
	}
	if project != "" {
		return s.deps.ProjectRecordSlugSettings(c, scope)
	}
	return s.organizationSlugRecordSettings(c, scope)
}

func (s *Service) Reference(ctx context.Context, scope hubscope.NativeScope, reference string) (string, error) {
	parsed, err := url.Parse(reference)
	if err != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", hubapi.NativeNotFound()
	}
	if parsed.IsAbs() {
		rawPublicURL, ok := s.deps.HostedPublicURL()
		if !ok {
			return "", hubapi.NativeNotFound()
		}
		public, err := url.Parse(rawPublicURL)
		if err != nil || parsed.Scheme != public.Scheme || parsed.Host != public.Host {
			return "", hubapi.NativeNotFound()
		}
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 4 || parts[2] != "issues" {
		return "", hubapi.NativeNotFound()
	}
	if s.deps.Repository() == nil {
		return "", hubapi.NativeWorkItemStorageUnavailable()
	}
	return s.recordReference(ctx, scope, parts, true)
}

func (s *Service) Links() projectadmin.ReadableLinks {
	var publicURL *string
	if rawPublicURL, ok := s.deps.HostedPublicURL(); ok {
		publicURL = &rawPublicURL
	}
	return projectadmin.ReadableLinks{
		PublicURL:  publicURL,
		HostedBase: s.deps.HostedBase,
		IssuePath: func(ctx context.Context, id string) (string, error) {
			return s.deps.ReadIssueBrowserPath(ctx, tracker.OrganizationID(s.deps.AppOrganizationID()), id)
		},
		IssueAliasPath: func(ctx context.Context, parts []string) (string, bool, error) {
			if s.deps.Repository() == nil {
				return "", false, hubapi.NativeWorkItemStorageUnavailable()
			}
			id, err := s.recordReference(ctx, hubscope.NativeScope{Organization: tracker.OrganizationID(s.deps.AppOrganizationID())}, parts, false)
			if hubapi.IsNativeNotFound(err) {
				return "", false, nil
			}
			if err != nil {
				return "", false, err
			}
			path, err := s.deps.ReadIssueBrowserPath(ctx, tracker.OrganizationID(s.deps.AppOrganizationID()), id)
			return path, true, err
		},
		ProjectPath:      s.projectBrowserPath,
		OrganizationSlug: s.OrganizationSlug,
	}
}

func (s *Service) CanonicalToolResult(ctx context.Context, result operatortool.Result, name string) (operatortool.Result, error) {
	return s.Links().ToolResult(ctx, result, name)
}

func (s *Service) CanonicalBrowserLink(ctx context.Context, link string) (string, error) {
	return s.Links().BrowserLink(ctx, link)
}

func (s *Service) ResolvePage(c echo.Context) error {
	credential, _, err := s.deps.AppCredential(c)
	if err != nil {
		return s.deps.NativeAPIError(c, hubapi.NativeNotFound())
	}
	path := "/" + c.Param("project_slug")
	if number := c.Param("number"); number != "" {
		path += "/issues/" + number
	}
	project, id, _, err := s.page(c.Request().Context(), credential, path)
	if err != nil {
		return s.deps.NativeAPIError(c, hubapi.NativeNotFound())
	}
	return c.JSON(http.StatusOK, map[string]string{"project_id": project, "work_item_id": id})
}

func (s *Service) page(ctx context.Context, credential hubapi.APICredential, path string) (string, string, string, error) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	valid := len(parts) == 1 || len(parts) == 3 && (parts[1] == "issues" || parts[1] == "triage") || len(parts) == 5 && parts[1] == "issues" && parts[3] == "changes"
	if !valid {
		return "", "", "", hubapi.NativeNotFound()
	}
	return s.pageRecord(ctx, credential, parts)
}

func (s *Service) ShellPath(c echo.Context) (string, bool, error) {
	repository := s.deps.Repository()
	if repository == nil {
		return "", false, hubapi.NativeWorkItemStorageUnavailable()
	}
	path := c.Request().URL.Path
	parts := strings.Split(strings.Trim(path, "/"), "/")
	orgSlug, err := s.OrganizationSlug(c.Request().Context())
	if err != nil {
		return "", false, err
	}
	requestedOrgSlug := ""
	if requested, ok := c.Get("readable_organization_slug").(string); ok {
		requestedOrgSlug = requested
	}
	if requestedOrgSlug == "" && !s.deps.HostedShared() && len(parts) >= 2 {
		owned := false
		if err := repository.ReadTenant(c.Request().Context(), tracker.OrganizationID(s.deps.AppOrganizationID()), corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			owned, err = r.AccessOrganizationSlug(c.Request().Context(), parts[0])
			return err
		}); err != nil {
			return "", false, err
		}
		if owned {
			requestedOrgSlug = parts[0]
			path = "/" + strings.Join(parts[1:], "/")
			parts = parts[1:]
		}
	}
	legacyIssue := len(parts) >= 3 && (parts[0] == "work" && parts[1] == "i" || parts[0] == "chat" && parts[1] == "issues")
	legacyProjectIssue := len(parts) >= 4 && parts[0] == "projects" && parts[2] == "issues"
	legacyProject := len(parts) == 3 && parts[0] == "work" && parts[1] == "p"
	if !legacyIssue && !legacyProjectIssue && !legacyProject && readableurl.Validate(parts[0]) != nil {
		if requestedOrgSlug != "" && requestedOrgSlug != orgSlug {
			return "/" + orgSlug + path, true, nil
		}
		if requestedOrgSlug == "" && orgSlug != "" && s.deps.HostedShared() {
			if path == "/" {
				path = "/work"
			}
			return "/" + orgSlug + path, true, nil
		}
		return "", false, nil
	}
	credential, _, err := s.deps.AppCredential(c)
	if err != nil {
		if classified := hubscope.OperatorAuthorizationError(err); !errors.Is(classified, operatortool.ErrAccessDenied) {
			return "", false, classified
		}
		return "", false, hubapi.NativeNotFound()
	}
	if legacyIssue || legacyProjectIssue || legacyProject {
		kind := "project"
		if legacyIssue {
			kind = "issue"
		} else if legacyProjectIssue {
			kind = "project_issue"
		}
		target, err := s.legacyRecordPath(c.Request().Context(), credential, parts, kind)
		return target, true, err
	}
	if len(parts) > 0 && readableurl.Validate(parts[0]) == nil {
		_, _, target, err := s.page(c.Request().Context(), credential, path)
		return target, true, err
	}
	return "", false, nil
}

func (s *Service) NormalizeToolReferences(ctx context.Context, call operatortool.Call) (operatortool.Call, error) {
	if len(call.Arguments) > operatortool.ArgumentByteLimit(call.Name) {
		return call, operatortool.ErrInvalidArguments
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(call.Arguments, &fields) != nil || fields == nil {
		return call, nil
	}
	changed := false
	var project string
	if value := fields["project_id"]; value != nil {
		if err := json.Unmarshal(value, &project); err != nil {
			return call, operatortool.ErrInvalidArguments
		}
	}
	for _, key := range []string{"reference", "identifier", "work_item_id", "related", "subject_work_item_id"} {
		var reference string
		if value := fields[key]; value == nil || json.Unmarshal(value, &reference) != nil || !strings.Contains(reference, "/") {
			continue
		}
		authorized, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeRead, ProjectID: project})
		if err != nil {
			return call, err
		}
		resolver, ok := authorized.Value(hubscope.NativeOperatorScopeKey{}).(func(context.Context) (hubscope.NativeScope, error))
		if !ok {
			return call, operatortool.ErrAccessDenied
		}
		scope, err := resolver(authorized)
		if err != nil {
			return call, err
		}
		scope.Project = tracker.ProjectID(project)
		id, err := s.Reference(authorized, scope, reference)
		if err != nil {
			return call, hubapi.SafeWorkReadError(err)
		}
		fields[key], err = json.Marshal(id)
		if err != nil {
			return call, err
		}
		changed = true
	}
	if input := fields["input"]; input != nil {
		var nested map[string]json.RawMessage
		if json.Unmarshal(input, &nested) == nil && nested != nil {
			originalProject, hadProject := nested["project_id"]
			nested["project_id"] = fields["project_id"]
			raw, err := json.Marshal(nested)
			if err != nil {
				return call, err
			}
			normalized, err := s.NormalizeToolReferences(ctx, operatortool.Call{Name: call.Name, Arguments: raw})
			if err != nil {
				return call, err
			}
			if err := json.Unmarshal(normalized.Arguments, &nested); err != nil {
				return call, err
			}
			if hadProject {
				nested["project_id"] = originalProject
			} else {
				delete(nested, "project_id")
			}
			fields["input"], err = json.Marshal(nested)
			if err != nil {
				return call, err
			}
			changed = true
		}
	}
	if changed {
		raw, err := json.Marshal(fields)
		if err != nil {
			return call, err
		}
		call.Arguments = raw
	}
	return call, nil
}

func (s *Service) recordReference(ctx context.Context, scope hubscope.NativeScope, parts []string, authorize bool) (string, error) {
	if len(parts) < 4 || parts[2] != "issues" || scope.Organization != tracker.OrganizationID(s.deps.AppOrganizationID()) {
		return "", hubapi.NativeNotFound()
	}
	number, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil || number < 1 {
		return "", hubapi.NativeNotFound()
	}
	var id string
	err = s.deps.Repository().ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		owned, err := r.AccessOrganizationSlug(ctx, parts[0])
		if err != nil {
			return err
		}
		if !owned {
			return corestore.ErrNotFound
		}
		projectID, _, err := r.ProjectAddressBySlug(ctx, parts[1])
		if err != nil {
			return err
		}
		if scope.Project != "" && scope.Project != projectID {
			return corestore.ErrNotFound
		}
		scope.Project = projectID
		if authorize {
			if err := s.deps.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
				return err
			}
		}
		row, err := r.WorkItemByNumber(ctx, scope.Project, number)
		if err != nil {
			return err
		}
		if authorize && !scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(row.ActorPrincipalID)}) {
			return corestore.ErrNotFound
		}
		id = string(row.NativeID)
		return nil
	})
	return id, hubapi.ProjectRecordError(err)
}

func (s *Service) organizationSlugRecordSettings(c echo.Context, scope hubscope.NativeScope) error {
	ctx := c.Request().Context()
	if s.deps.AccessRepository() == nil {
		return s.deps.NativeAPIError(c, hubapi.NativeWorkItemStorageUnavailable())
	}
	if err := s.deps.AccessRead(ctx, scope.Organization, func(r tenantstore.Reader) error { return s.deps.AuthorizeAccessScope(ctx, r, scope, false) }); err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	if c.Request().Method == http.MethodGet {
		slug, err := s.OrganizationSlug(ctx)
		if err != nil {
			return s.deps.NativeAPIError(c, err)
		}
		return c.JSON(http.StatusOK, map[string]string{"slug": slug})
	}
	if s.deps.HostedShared() {
		return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid("Edit the organization slug through the shared entry"))
	}
	scope.RequireHostedAdmin = true
	if err := s.deps.RecheckProjectRecordMutation(ctx, scope); err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	var input struct {
		Slug         string `json:"slug"`
		ExpectedSlug string `json:"expected_slug"`
	}
	if err := hubapi.DecodeAPIJSON(c, &input); err != nil {
		return s.deps.InvalidAPIRequest(c, err)
	}
	if err := readableurl.Validate(input.Slug); err != nil {
		return s.deps.NativeAPIError(c, hubapi.NativeInvalid(err.Error()))
	}
	err := s.deps.Repository().WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(ctx); err != nil {
			return err
		}
		if err := s.deps.AuthorizeAccessScope(ctx, w, scope, true); err != nil {
			return err
		}
		return w.SetAccessOrganizationSlug(ctx, &input.ExpectedSlug, input.Slug)
	})
	if errors.Is(err, corestore.ErrRevisionConflict) {
		err = hubapi.NativePublicInvalid("The slug changed; reload and try again")
	}
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]string{"slug": input.Slug})
}

func (s *Service) legacyRecordPath(ctx context.Context, credential hubapi.APICredential, parts []string, kind string) (string, error) {
	scope := hubscope.NativeScope{Organization: tracker.OrganizationID(s.deps.AppOrganizationID()), Credential: credential}
	var item corestore.WorkItem
	var projectSlug string
	err := s.deps.Repository().ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		switch kind {
		case "issue":
			item, err = r.WorkItemByNativeID(ctx, tracker.NativeWorkItemID(parts[2]))
			scope.Project = item.ProjectID
		case "project_issue":
			scope.Project = tracker.ProjectID(parts[1])
			if number, parseErr := strconv.ParseInt(parts[3], 10, 64); parseErr == nil {
				item, err = r.WorkItemByNumber(ctx, scope.Project, number)
			} else {
				item, err = r.WorkItem(ctx, scope.Project, tracker.NativeWorkItemID(parts[3]))
			}
		case "project":
			scope.Project = tracker.ProjectID(parts[2])
		}
		if err != nil {
			return err
		}
		project, err := r.Project(ctx, scope.Project)
		if err != nil {
			return err
		}
		if project.DeletedAt != nil {
			return corestore.ErrNotFound
		}
		if err := s.deps.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
			return err
		}
		if kind != "project" && !scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(item.ActorPrincipalID)}) {
			return corestore.ErrNotFound
		}
		projectSlug = project.Slug
		return nil
	})
	if err != nil {
		return "", hubapi.ProjectRecordError(err)
	}
	orgSlug, err := s.OrganizationSlug(ctx)
	if err != nil {
		return "", err
	}
	path := "/" + orgSlug + "/" + projectSlug
	if kind != "project" {
		path = hubrecords.IssueBrowserPath(orgSlug, projectSlug, int(item.Number))
		start := 3
		if kind == "project_issue" {
			start = 4
		}
		if len(parts) > start {
			path += "/" + strings.Join(parts[start:], "/")
		}
		if rawPublicURL, ok := s.deps.HostedPublicURL(); ok {
			path = strings.TrimRight(rawPublicURL, "/") + path
		}
	}
	return path, nil
}

func (s *Service) OrganizationSlug(ctx context.Context) (string, error) {
	var slug string
	if s.deps.AccessRepository() == nil {
		return "", hubapi.NativeWorkItemStorageUnavailable()
	}
	err := s.deps.AccessRead(ctx, tracker.OrganizationID(s.deps.AppOrganizationID()), func(r tenantstore.Reader) error {
		organization, err := r.AccessOrganization(ctx)
		slug = organization.Slug
		return err
	})
	return slug, err
}

func (s *Service) pageRecord(ctx context.Context, credential hubapi.APICredential, parts []string) (string, string, string, error) {
	if s.deps.Repository() == nil {
		return "", "", "", hubapi.NativeWorkItemStorageUnavailable()
	}
	scope := hubscope.NativeScope{Organization: tracker.OrganizationID(s.deps.AppOrganizationID()), Credential: credential}
	var projectSlug, item string
	var number int64
	triage := len(parts) == 3 && parts[1] == "triage"
	if triage && url.PathEscape(parts[2]) != parts[2] {
		return "", "", "", hubapi.NativeNotFound()
	}
	if len(parts) > 1 && !triage {
		parsed, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || parsed < 1 {
			return "", "", "", hubapi.NativeNotFound()
		}
		number = parsed
	}
	err := s.deps.Repository().ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		id, canonical, err := r.ProjectAddressBySlug(ctx, parts[0])
		if err != nil {
			return err
		}
		scope.Project = id
		projectSlug = canonical
		return nil
	})
	if err != nil {
		return "", "", "", hubapi.ProjectRecordError(err)
	}
	if s.deps.AccessRepository() == nil {
		return "", "", "", hubapi.NativeWorkItemStorageUnavailable()
	}
	if err := s.deps.AccessRead(ctx, scope.Organization, func(r tenantstore.Reader) error { return s.deps.AuthorizeAccessScope(ctx, r, scope, false) }); err != nil {
		return "", "", "", err
	}
	orgSlug, err := s.OrganizationSlug(ctx)
	if err != nil {
		return "", "", "", err
	}
	canonical := "/" + orgSlug + "/" + projectSlug
	if len(parts) == 1 {
		return string(scope.Project), "", canonical, nil
	}
	if triage {
		return string(scope.Project), "", canonical + "/triage/" + parts[2], nil
	}
	err = s.deps.Repository().ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		row, err := r.WorkItemByNumber(ctx, scope.Project, number)
		if err != nil {
			return err
		}
		if !scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(row.ActorPrincipalID)}) {
			return corestore.ErrNotFound
		}
		item = string(row.NativeID)
		if len(parts) == 5 {
			change, err := r.Change(ctx, parts[4])
			if err != nil {
				return err
			}
			if change.ProjectID != scope.Project {
				return corestore.ErrNotFound
			}
			links, err := r.Links(ctx, change.ID, "", 33)
			if err != nil {
				return err
			}
			for _, link := range links {
				if link.WorkItemID == row.NativeID && link.ProjectID == scope.Project {
					return nil
				}
			}
			return corestore.ErrNotFound
		}
		return nil
	})
	if err != nil {
		return "", "", "", hubapi.ProjectRecordError(err)
	}
	canonical = "/" + orgSlug + "/" + projectSlug + "/issues/" + strconv.FormatInt(number, 10)
	if len(parts) == 5 {
		canonical += "/changes/" + url.PathEscape(parts[4])
	}
	return string(scope.Project), item, canonical, nil
}

func (s *Service) projectBrowserPath(ctx context.Context, id tracker.ProjectID) (string, error) {
	if s.deps.Repository() == nil {
		return "", hubapi.NativeWorkItemStorageUnavailable()
	}
	var projectSlug string
	err := s.deps.Repository().ReadTenant(ctx, tracker.OrganizationID(s.deps.AppOrganizationID()), corestore.Serving, func(r tenantstore.Reader) error {
		project, err := r.Project(ctx, id)
		if err != nil {
			return err
		}
		if project.DeletedAt != nil {
			return corestore.ErrNotFound
		}
		projectSlug = project.Slug
		return nil
	})
	if err != nil {
		return "", hubapi.ProjectRecordError(err)
	}
	orgSlug, err := s.OrganizationSlug(ctx)
	if err != nil {
		return "", err
	}
	return "/" + orgSlug + "/" + projectSlug, nil
}
