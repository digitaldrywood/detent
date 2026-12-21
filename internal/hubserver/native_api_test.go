package hubserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/searchstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workitemread"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tenantauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type nativeFixture struct {
	service *Service
	project tracker.NativeProject
	base    string
	token   string
}

func newNativeFixture(t *testing.T, service *Service, organization tracker.OrganizationID, name string) nativeFixture {
	t.Helper()
	return newNativeFixtureWithProjectID(t, service, organization, name, tracker.ProjectID(hubapi.NewID("prj")))
}

func newNativeFixtureWithProjectID(t *testing.T, service *Service, organization tracker.OrganizationID, name string, id tracker.ProjectID) nativeFixture {
	t.Helper()
	if service == nil {
		service = newPostgresNativeService(t, Config{})
	}
	if organization == "" {
		organization = service.database.hostedOrganization
		if organization == "" {
			organization = "org_first"
		}
	}
	project := tracker.NativeProject{OrganizationID: organization, ID: id, Name: name, States: nativeFixtureStates(), Profile: "native", RequireDependencies: true}
	token := hubapi.TokenResponse{ID: hubapi.NewID("credential"), Token: hubapi.NewID("token")}
	now := service.config.Clock().UTC().Truncate(time.Microsecond)
	if err := service.config.TenantRepository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		record, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: organization, ID: project.ID, Name: name, Profile: "native", RequireDependencies: project.RequireDependencies}, States: project.States})
		if err != nil {
			return err
		}
		project.Slug = record.Core.Slug
		row := accessstore.Credential{OrganizationID: organization, ID: token.ID, Name: "Example operator " + token.ID, Hash: apikey.HashToken(token.Token), Scope: "operator", NativeOnly: true, Kind: "service", ProjectAccess: "selected", CreatedAt: now, UpdatedAt: now}
		if service.config.Hosted != nil {
			member, err := w.AccessMember(t.Context(), "user_"+string(organization))
			if errors.Is(err, corestore.ErrNotFound) {
				membership, membershipErr := service.config.Hosted.Provider.CreateMembership(t.Context(), "user_"+string(organization), service.config.Hosted.WorkOSOrganizationID, "owner")
				if membershipErr != nil {
					return membershipErr
				}
				member = accessstore.Member{OrganizationID: organization, UserID: membership.UserID, MembershipID: membership.ID, Email: "operator@example.test", Role: "owner", Active: true, PrincipalID: "test_hub_admin", CreatedAt: now, UpdatedAt: now}
				err = w.CreateAccessMember(t.Context(), member)
			}
			if err != nil {
				return err
			}
			row.Kind, row.UserID, row.MembershipID, row.KeyScope = "personal", member.UserID, member.MembershipID, "write"
			if err := w.SetAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: organization, UserID: member.UserID, ProjectID: project.ID, CanWrite: true}); err != nil {
				return err
			}
			if err := w.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: organization, TokenID: member.PrincipalID, ProjectID: project.ID}); err != nil {
				return err
			}
		}
		if err := w.CreateAccessCredential(t.Context(), row); err != nil {
			return err
		}
		return w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: organization, TokenID: token.ID, ProjectID: project.ID})
	}); err != nil {
		t.Fatal(err)
	}
	credential, status, err := service.authenticateTenantAPIHash(t.Context(), organization, apikey.HashToken(token.Token), "", "")
	if err != nil {
		t.Fatalf("fixture credential status=%d: %v", status, err)
	}
	if _, err := service.readAuthorizedProjectRecord(t.Context(), hubscope.NativeScope{Organization: organization, Project: project.ID, Credential: credential}, true, false); err != nil {
		t.Fatalf("fixture project authority: %v", err)
	}
	f := nativeFixture{service: service, project: project, base: "/api/v2/organizations/" + string(organization) + "/projects/" + string(project.ID), token: token.Token}
	seedNativeFixturePolicy(t, service, string(organization)+"/"+string(project.ID))
	return f
}

func newPostgresNativeService(t *testing.T, cfg Config) *Service {
	t.Helper()
	repository, admin := projectRecordPostgresWithAdmin(t, 4)
	projectRecordDatabases.Store(repository, admin)
	if cfg.SecretKeys == nil {
		cfg.SecretKeys = secretTestKeys(t, "1", "1")
	}
	var service *Service
	primary := tracker.OrganizationID("org_first")
	if cfg.Hosted == nil {
		service = openLocalPostgresHubTestService(t, repository, cfg)
	} else {
		primary = tracker.OrganizationID(cfg.Hosted.OrganizationID)
		if err := repository.WriteTenant(t.Context(), primary, corestore.Serving, func(w tenantstore.Writer) error {
			return w.CreateAccessOrganization(t.Context(), accessstore.Organization{OrganizationID: primary, Name: string(primary), Slug: strings.ReplaceAll(string(primary), "_", "-"), CreatedAt: time.Now().UTC().Truncate(time.Microsecond)})
		}); err != nil {
			t.Fatal(err)
		}
		seedSuppliedRepositoryBinding(t, repository, cfg.Hosted, cfg.Normalized().Clock().UTC())
		service = openPostgresHubTestService(t, repository, cfg)
	}
	for _, organization := range []tracker.OrganizationID{primary + "_second", primary} {
		seedPostgresHubAdmin(t, repository, service, nativeOrganization{ID: organization, Name: string(organization), Slug: strings.ReplaceAll(string(organization), "_", "-")})
		if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
			return w.CreateHubIdentity(t.Context(), accessstore.HubIdentity{OrganizationID: organization, ID: hubapi.NewID("hub"), CursorKey: bytes.Repeat([]byte{0x5a}, 32)})
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := service.readNativeCursorKey(t.Context(), organization); err != nil {
			t.Fatal(err)
		}

	}
	service.database.hostedOrganization = primary
	service.localOrganization = string(primary)
	service.requestMetrics.Organization = primary
	return service
}

func newPostgresDefaultNativeFixture(t *testing.T, cfg Config) nativeFixture {
	t.Helper()
	return newNativeFixture(t, newPostgresNativeService(t, cfg), "", "Example project")
}

func requireNativeStatus(t *testing.T, response *httptest.ResponseRecorder, want int) {
	t.Helper()
	if response.Code != want {
		t.Fatalf("status = %d, want %d: %s", response.Code, want, response.Body.String())
	}
}

const issueContractTestSections = "\n## Acceptance criteria\nComplete the requested work.\n## Must not break\nExisting behavior.\n## How we know it worked\nRun the project checks."

func createIndependentNativeIssue(t *testing.T, request tracker.CreateIssue, send func(tracker.CreateIssue) *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	if !strings.Contains(request.Body, "## Acceptance criteria") {
		request.Body += issueContractTestSections
	}
	response := send(request)
	if response.Code == http.StatusConflict {
		var failure hubapi.APIErrorResponse
		decodeHubResponse(t, response, &failure)
		var challenge duplicateChallenge
		decodeHubResponse(t, response, &challenge)
		if failure.Code != "possible_duplicates" || challenge.ChallengeToken == "" || len(challenge.PossibleDuplicates) == 0 {
			t.Fatalf("independent fixture challenge: %s", response.Body.String())
		}
		request.ChallengeToken = challenge.ChallengeToken
		for _, match := range challenge.PossibleDuplicates {
			request.NotDuplicateOf = append(request.NotDuplicateOf, match.Number)
		}
		response = send(request)
	}
	requireNativeStatus(t, response, http.StatusOK)
	return response
}

func (f nativeFixture) createIndependent(t *testing.T, name string) tracker.NativeIssue {
	t.Helper()
	response := createIndependentNativeIssue(t, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "create-" + name}, Title: name, Body: strings.Repeat("Full issue content. ", 80) + issueContractTestSections, State: "Todo"}, func(request tracker.CreateIssue) *httptest.ResponseRecorder {
		return performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items", f.token, request)
	})
	var issue tracker.NativeIssue
	decodeHubResponse(t, response, &issue)
	return issue
}

func (f nativeFixture) create(t *testing.T, name string) tracker.NativeIssue {
	t.Helper()
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items", f.token, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "create-" + name}, Title: name, Body: strings.Repeat("Full issue content. ", 80) + issueContractTestSections, State: "Todo"})
	requireNativeStatus(t, response, http.StatusOK)
	var issue tracker.NativeIssue
	decodeHubResponse(t, response, &issue)
	return issue
}

func TestNativeIssueWebURL(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		prefix string
	}{
		{"local", ""},
		{"hosted", "http://127.0.0.1:7777/local-organization/private-project-sentinel/issues/"},
		{"shared", "https://hub.example.test/local-organization/private-project-sentinel/issues/"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var base string
			var service *Service
			var request func(string, string, any) *httptest.ResponseRecorder
			switch test.name {
			case "local":
				f := newDefaultNativeFixture(t, Config{})
				base, service = f.base, f.service
				request = func(method, path string, body any) *httptest.ResponseRecorder {
					return performHubAPIRequest(t, f.service, method, "https://untrusted.example"+path, f.token, body)
				}
			case "hosted":
				f := newHostedSecurityFixture(t)
				owner := f.user(t, "owner", "owner", "owner@example.test", "write", "")
				base, service = f.base, f.service
				request = func(method, path string, body any) *httptest.ResponseRecorder {
					return f.request(t, owner, method, "https://untrusted.example"+path, body)
				}
			case "shared":
				f := newHostedSharedFixture(t)
				owner := f.member(t, "owner", "owner", "write")
				base, service = f.base, f.service
				request = func(method, path string, body any) *httptest.ResponseRecorder {
					var encoded []byte
					if body != nil {
						var err error
						encoded, err = json.Marshal(body)
						if err != nil {
							t.Fatal(err)
						}
					}
					return f.serve(t, hostedSharedRequest{user: &owner, method: method, target: "https://untrusted.example" + path, body: string(encoded), csrf: cloudassert.CSRFToken("shared-user_owner", "org_security"), headers: map[string]string{
						"X-Forwarded-Host": "forwarded.example", "X-Forwarded-Proto": "http", "Forwarded": "host=forwarded.example;proto=http",
					}})
				}
			}
			assertURL := func(t *testing.T, body []byte) tracker.NativeIssue {
				t.Helper()
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(body, &fields); err != nil {
					t.Fatal(err)
				}
				if _, ok := fields["web_url"]; !ok {
					t.Fatal("work item response is missing web_url")
				}
				var issue tracker.NativeIssue
				if err := json.Unmarshal(body, &issue); err != nil {
					t.Fatal(err)
				}
				want := ""
				if test.prefix != "" {
					want = test.prefix + strconv.Itoa(issue.Number)
				}
				if issue.WebURL != want {
					t.Fatalf("web_url = %q, want %q", issue.WebURL, want)
				}
				return issue
			}
			create := tracker.CreateIssue{Body: nativeContractTestBody, Mutation: tracker.Mutation{IdempotencyKey: "create-url"}, Title: "Linked work item", State: "Todo"}
			response := request(http.MethodPost, base+"/work-items", create)
			requireNativeStatus(t, response, http.StatusOK)
			issue := assertURL(t, response.Body.Bytes())
			path := base + "/work-items/" + string(issue.WorkItemID)
			title := "Edited work item"
			update := tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "update-url"}, ExpectedRevision: issue.Revision, Title: &title}
			for _, endpoint := range []struct {
				name, method, path string
				body               any
				list               bool
			}{
				{"create retry", http.MethodPost, base + "/work-items", create, false},
				{"get", http.MethodGet, path, nil, false},
				{"list", http.MethodGet, base + "/work-items", nil, true},
				{"update", http.MethodPatch, path, update, false},
				{"update retry", http.MethodPatch, path, update, false},
				{"version", http.MethodGet, path + "/versions/1", nil, false},
			} {
				t.Run(endpoint.name, func(t *testing.T) {
					if endpoint.list {
						drainTestNativeBoard(t, service)
					}
					response := request(endpoint.method, endpoint.path, endpoint.body)
					requireNativeStatus(t, response, http.StatusOK)
					if endpoint.list {
						var page tracker.Page[json.RawMessage]
						decodeHubResponse(t, response, &page)
						if len(page.Items) != 1 {
							t.Fatalf("list contains %d items, want 1", len(page.Items))
						}
						assertURL(t, page.Items[0])
					} else {
						got := assertURL(t, response.Body.Bytes())
						if got.WorkItemID != issue.WorkItemID {
							t.Fatalf("work_item_id = %q, want %q", got.WorkItemID, issue.WorkItemID)
						}
					}
				})
			}
		})
	}
}

func TestNativeRunnerVersionErrorResponse(t *testing.T) {
	t.Parallel()
	for _, hosted := range []bool{false, true} {
		t.Run(fmt.Sprintf("hosted=%t", hosted), func(t *testing.T) {
			t.Parallel()
			service := &Service{config: Config{Logger: discardLogger()}}
			if hosted {
				service.config.Hosted = &hostedplans.HostedConfig{}
			}
			recorded := httptest.NewRecorder()
			context := echo.New().NewContext(httptest.NewRequest(http.MethodPost, "/claim", nil), recorded)
			if err := service.NativeAPIError(context, fmt.Errorf("private-context: %w", runnerVersionError("0.117.56", "0.117.55"))); err != nil {
				t.Fatal(err)
			}
			failure := requireNativeCode(t, recorded, http.StatusUpgradeRequired, "unavailable")
			if failure.Message != "Too old to take work, needs 0.117.56" {
				t.Fatalf("claim refusal = %#v", failure)
			}
		})
	}
}

func TestNativeErrorResponses(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, code string
		err        error
		status     int
	}{
		{"validation", "invalid_request", &hubapi.NativeError{Code: "invalid_request", Message: "This runner has active work. Drain it and wait for its leases to finish or expire before removing it.", Status: http.StatusUnprocessableEntity, PublicMessage: true}, http.StatusUnprocessableEntity},
		{"key refusal", "scope_required", &apikey.Refusal{Code: "scope_required", Message: "Write access is required"}, http.StatusForbidden},
		{"access denied", "access_denied", operatortool.ErrAccessDenied, http.StatusForbidden},
		{"aborted transaction", "service_unavailable", corestore.ErrSerializationFailure, http.StatusServiceUnavailable},
		{"expired session", "access_denied", auth.ErrInvalidSession, http.StatusForbidden},
		{"session lookup outage", "service_unavailable", errors.Join(tenantauth.ErrUnavailable, auth.ErrInvalidSession), http.StatusServiceUnavailable},
		{"grant storage lookup", "service_unavailable", errors.Join(tenantauth.ErrUnavailable, &accessstore.LookupError{Step: "project_grant", Cause: fmt.Errorf("private-context: %w", &pgconn.PgError{Code: "42501", Message: "private-context", Detail: "query-secret"})}), http.StatusServiceUnavailable},
		{"invalid provider response", "service_unavailable", &auth.HostedIdentityError{Reason: auth.HostedReasonProviderInvalid}, http.StatusServiceUnavailable},
		{"allowance", "allowance_exhausted", &hostedplans.LimitError{Resource: "active_runners", Allowance: 2, Consumption: 2}, http.StatusTooManyRequests},
		{"request refusal", "invalid_request", &operatortool.RequestError{Code: "invalid_request", Message: "A project is required"}, http.StatusUnprocessableEntity},
		{"private validation", "invalid_request", hubapi.NativeInvalid("private-context"), http.StatusUnprocessableEntity},
		{"publication rejection", "invalid_request", nativeRejection(hubapi.NativeInvalid("private-context"), "version_validation", "source"), http.StatusUnprocessableEntity},
		{"lease conflict", "lease_conflict", tracker.ErrLeaseConflict, http.StatusConflict},
		{"invalid claim", "invalid_request", tracker.ErrInvalidClaimRequest, http.StatusUnprocessableEntity},
		{"revision conflict", "revision_conflict", hubapi.NativeConflict(7), http.StatusConflict},
		{"typed attempt conflict", "revision_conflict", leasestore.ErrAttemptConflict, http.StatusConflict},
		{"retry key conflict", "idempotency_conflict", corestore.ErrUniqueViolation, http.StatusConflict},
		{"domain not found", "not_found", corestore.ErrNotFound, http.StatusNotFound},
		{"authorization missing resource", "access_denied", &operatortool.AuthorizationError{Stage: "check", Cause: corestore.ErrNotFound}, http.StatusForbidden},
		{"search refresh pending", "not_ready", searchstore.ErrIndexPending, http.StatusServiceUnavailable},
		{"search budget", "service_unavailable", hubapi.ProjectRecordError(fmt.Errorf("board search: %w", errors.Join(searchstore.ErrBusy, context.DeadlineExceeded))), http.StatusServiceUnavailable},
		{"service unavailable", "storage_owner_unavailable", &hubapi.NativeError{Code: "storage_owner_unavailable", Message: "Dependency is temporarily unavailable", Status: http.StatusServiceUnavailable, PublicMessage: true, LogAttributes: []any{"private_detail", "private-context"}}, http.StatusServiceUnavailable},
		{"internal error", "native_operation_failed", errors.New("database unavailable"), http.StatusInternalServerError},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			service := &Service{config: Config{Hosted: &hostedplans.HostedConfig{}, Logger: slog.New(hostedLogHandler{output: slog.NewJSONHandler(&logs, nil)})}}
			request := httptest.NewRequest(http.MethodDelete, "/private-target?token=query-secret", strings.NewReader("body-secret"))
			request.Header.Set("Authorization", "Bearer header-secret")
			recorded := httptest.NewRecorder()
			c := echo.New().NewContext(request, recorded)
			c.SetPath(hubapi.NativeBase + "/runners/:runner")
			c.Set("native_scope", hubscope.NativeScope{Organization: "org_example", Project: "prj_example"})
			if err := service.NativeAPIError(c, fmt.Errorf("render native response: %w", test.err)); err != nil {
				t.Fatal(err)
			}
			failure := requireNativeCode(t, recorded, test.status, test.code)
			if test.name == "search budget" && recorded.Header().Get("Retry-After") != "1" {
				t.Fatal("busy response omitted Retry-After")
			}
			if test.name == "publication rejection" && failure.Details["rejection"] == nil {
				t.Fatal("publication response omitted rejection details")
			}
			for _, private := range []string{"private-context", "private-target", "query-secret", "header-secret", "body-secret"} {
				if strings.Contains(logs.String()+recorded.Body.String(), private) {
					t.Fatal("hosted error exposed private request or storage details")
				}
			}
		})
	}
	t.Run("local conflict reports current revision", func(t *testing.T) {
		service := &Service{config: Config{Logger: discardLogger()}}
		response := httptest.NewRecorder()
		c := echo.New().NewContext(httptest.NewRequest(http.MethodPatch, "/", nil), response)
		if err := service.NativeAPIError(c, hubapi.NativeConflict(7)); err != nil {
			t.Fatal(err)
		}
		if failure := requireNativeCode(t, response, http.StatusConflict, "revision_conflict"); failure.CurrentRevision != 7 {
			t.Fatalf("current revision = %d, want 7", failure.CurrentRevision)
		}
	})
}

func TestNativeWorkflowRefusalCode(t *testing.T) {
	t.Parallel()
	for _, hosted := range []bool{false, true} {
		name := "local"
		if hosted {
			name = "hosted"
		}
		t.Run(name, func(t *testing.T) {
			f := newDefaultNativeFixture(t, Config{})
			issue := f.create(t, "workflow-refusal")
			response := performHubAPIRequest(t, f.service, http.MethodPost,
				f.base+"/work-items/"+string(issue.WorkItemID)+"/workflow", f.token,
				tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "disallowed-move"}, ExpectedRevision: issue.Revision, State: "Todo", Reason: "user_requested"})
			failure := requireNativeCode(t, response, http.StatusUnprocessableEntity, "transition_not_allowed")
			if failure.Message != "Workflow transition is not allowed" {
				t.Fatalf("message = %q", failure.Message)
			}
			if got := readWorkItem(t, f, issue.WorkItemID, ""); got.State != issue.State || got.Revision != issue.Revision {
				t.Fatalf("issue changed after refused move: %#v", got)
			}
			if !hosted {
				return
			}
			recorded := httptest.NewRecorder()
			context := echo.New().NewContext(httptest.NewRequest(http.MethodPost, "/workflow", nil), recorded)
			service := &Service{config: Config{Hosted: &hostedplans.HostedConfig{}, Logger: discardLogger()}}
			if err := service.NativeAPIError(context, &hubapi.NativeError{Code: failure.Code, Message: failure.Message, Status: http.StatusUnprocessableEntity, PublicMessage: true}); err != nil {
				t.Fatal(err)
			}
			redacted := requireNativeCode(t, recorded, http.StatusUnprocessableEntity, "transition_not_allowed")
			if redacted.Message != "Workflow transition is not allowed" {
				t.Fatalf("hosted message = %q", redacted.Message)
			}
			recorded = httptest.NewRecorder()
			context = echo.New().NewContext(httptest.NewRequest(http.MethodPost, "/work-items", nil), recorded)
			credential, status, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(f.token), "", "")
			if err != nil || status != http.StatusOK {
				t.Fatalf("fixture authentication=%d %v", status, err)
			}
			_, intakeErr := f.service.CreateNativeIssueCommand(t.Context(), hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: credential}, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "unlinked-triage"}, Title: "Unlinked draft", Body: nativeContractTestBody, State: "Triage"})
			if intakeErr == nil {
				t.Fatal("unlinked Triage creation accepted")
			}
			if err := service.NativeAPIError(context, intakeErr); err != nil {
				t.Fatal(err)
			}
			public := requireNativeCode(t, recorded, http.StatusUnprocessableEntity, "invalid_request")
			if public.Message != "Triage is reserved for linked GitHub issue intake" {
				t.Fatalf("hosted lane message = %q", public.Message)
			}
		})
	}
}

func TestNativeDependenciesDoNotLeakThroughCompatibility(t *testing.T) {
	t.Parallel()
	f := newDefaultNativeFixture(t, Config{})
	native := f.create(t, "private-native-title")
	other := f.create(t, "current dependency owner")
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(native.WorkItemID)+"/dependencies", f.token, tracker.DependencyMutation{Mutation: tracker.Mutation{IdempotencyKey: "private-graph"}, ExpectedRevision: native.Revision, RelatedWorkItemID: other.WorkItemID, Operation: "add"})
	requireNativeStatus(t, response, http.StatusOK)
	current := readWorkItem(t, f, native.WorkItemID, "")
	if current.WorkItemID != native.WorkItemID || current.Title != native.Title {
		t.Fatalf("current v2 work item = %#v", current)
	}
	credential, _, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(f.token), "", "")
	if err != nil {
		t.Fatal(err)
	}
	current, err = f.service.resolveOperatorRecordReadItem(t.Context(), hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: credential}, string(native.WorkItemID))
	if err != nil || len(current.Dependencies) != 1 || current.Dependencies[0] != other.WorkItemID {
		t.Fatalf("current dependency graph = %#v error=%v", current.Dependencies, err)
	}
	var nativeID, legacyID int64
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		item, err := r.WorkItem(t.Context(), f.project.ID, native.WorkItemID)
		if err != nil {
			return err
		}
		nativeID = item.ID
		item, err = r.WorkItem(t.Context(), f.project.ID, other.WorkItemID)
		legacyID = item.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	response = performHubAPIRequest(t, f.service, http.MethodGet, fmt.Sprintf("/api/v1/work-items/%d", legacyID), testHubAdminToken, nil)
	requireNativeStatus(t, response, http.StatusNotFound)
	if strings.Contains(response.Body.String(), "private-native-title") {
		t.Fatal("v1 exposed native graph content")
	}
	response = performHubAPIRequest(t, f.service, http.MethodPost, fmt.Sprintf("/api/v1/work-items/%d/dependencies", legacyID), testHubAdminToken, map[string]any{"blocker_work_item_id": nativeID, "action": "add"})
	requireNativeStatus(t, response, http.StatusNotFound)
}

func TestNativeDependencyReadPermissions(t *testing.T) {
	t.Parallel()
	f := newDefaultNativeFixture(t, Config{})
	other := newNativeFixture(t, f.service, f.project.OrganizationID, "private-dependency")
	issue := f.create(t, "visible")
	blocker := other.create(t, "private")
	path := f.base + "/work-items/" + string(issue.WorkItemID)
	request := tracker.DependencyMutation{Mutation: tracker.Mutation{IdempotencyKey: "cross-project"}, ExpectedRevision: 1, RelatedWorkItemID: blocker.WorkItemID, Operation: "add"}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/dependencies", f.token, request), http.StatusNotFound)
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/dependencies", testHubAdminToken, request), http.StatusOK)
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		owner := w.(corestore.DependencyReasonWriter)
		return owner.CompareAndSwapDependencyReason(t.Context(), corestore.DependencyReason{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: issue.WorkItemID, Kind: "blocked", Reason: tracker.DependencyReason{Text: "Private dependency details.", Basis: workitemread.DependencyBasis([]string{string(blocker.WorkItemID)}), Revision: 1}}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		reasons, err := r.(corestore.DependencyReasonReader).DependencyReasonRecords(t.Context(), f.project.ID, []tracker.NativeWorkItemID{issue.WorkItemID})
		if err == nil && (len(reasons) != 1 || reasons[0].Reason.Text != "Private dependency details.") {
			t.Fatalf("private dependency reason fixture = %#v", reasons)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	drainTestNativeBoard(t, f.service)
	for _, test := range []struct {
		name, suffix string
	}{
		{"detail", ""},
		{"history", "/history"},
		{"version", "/versions/2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, token := range []string{f.token, testHubAdminToken} {
				response := performHubAPIRequest(t, f.service, http.MethodGet, path+test.suffix, token, nil)
				requireNativeStatus(t, response, http.StatusOK)
				if test.suffix == "" {
					var got tracker.NativeIssue
					decodeHubResponse(t, response, &got)
					if got.DependencyReady || !slices.Contains(got.OmittedFields, "dependency_ready") {
						t.Fatalf("basic item read claimed scheduling readiness: %#v", got)
					}
					credential, _, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(token), "", "")
					if err != nil {
						t.Fatal(err)
					}
					got, err = f.service.resolveOperatorRecordReadItem(t.Context(), hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: credential}, string(issue.WorkItemID))
					if err != nil {
						t.Fatal(err)
					}
					if got.DependencyReady != (token != testHubAdminToken) {
						t.Fatalf("public readiness includes hidden blocker: ready=%v administrator=%v", got.DependencyReady, token == testHubAdminToken)
					}
					board := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items?include=board", token, nil)
					requireNativeStatus(t, board, http.StatusOK)
					var page tracker.NativeIssuePage
					decodeHubResponse(t, board, &page)
					if len(page.Cards) != 1 || page.Cards[0].Issue.DependencyReady != got.DependencyReady || len(page.Cards[0].Issue.Blockers) != len(got.Blockers) {
						t.Fatalf("board readiness differs from visible blockers: %+v", page.Cards)
					}
				}
				if strings.Contains(response.Body.String(), "Private dependency details.") {
					t.Fatal("cross-project reason leaked")
				}
				if visible := strings.Contains(response.Body.String(), string(blocker.WorkItemID)); visible != (token == testHubAdminToken) {
					t.Fatalf("dependency visibility = %v for administrator %v", visible, token == testHubAdminToken)
				}
			}
		})
	}
	credential, _, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(f.token), "", "")
	if err != nil {
		t.Fatal(err)
	}
	scope := hubscope.NativeScope{Organization: f.project.OrganizationID, Project: other.project.ID, Credential: credential}
	reference := fmt.Sprintf("%s#%d", other.project.ID, blocker.Number)
	if _, err := f.service.resolveOperatorRecordReadItem(t.Context(), scope, reference); err == nil {
		t.Fatal("recorded predicate resolved without its project grant")
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, "/api/v2/tokens/"+credential.ID+"/grants", testHubAdminToken, map[string]any{"organization_id": f.project.OrganizationID, "project_id": other.project.ID}), http.StatusNoContent)
	resolved, err := f.service.resolveOperatorRecordReadItem(t.Context(), scope, reference)
	if err != nil || resolved.WorkItemID != blocker.WorkItemID || resolved.Terminal {
		t.Fatalf("granted native predicate resolution = %+v, %v", resolved, err)
	}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		return w.DeleteAccessTokenGrant(t.Context(), credential.ID, other.project.ID)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.resolveOperatorRecordReadItem(t.Context(), scope, reference); err == nil {
		t.Fatal("recorded predicate retained removed project authority")
	}
}

func TestNativeRunEventErrorLogsSequenceConflictDiagnostics(t *testing.T) {
	t.Parallel()
	const attemptID = "attempt_a60d168feb31a01710f9f03d75e980bf"
	const itemID = "wi_1c5e9d56d1f047469649de72dd915ab3"
	now := time.Now().UTC()

	for _, tc := range []struct {
		name           string
		itemParam      string
		request        tracker.NativeRunEvent
		wantWorkItem   string
		wantEventType  string
		wantSeq        float64
		wantPriorCount float64
		wantFirstPrior float64
		wantRuntime    bool
		wantHeartbeat  bool
	}{
		{
			name:      "valid checkpoint batch logs sequence and runtime presence",
			itemParam: itemID,
			request: tracker.NativeRunEvent{
				Type: "run.checkpointed",
				Data: tracker.NativeRunData{
					AttemptID: attemptID,
					Sequence:  4,
					Runtime:   &tracker.NativeRuntimeObservation{HeartbeatAt: now},
				},
				PriorEvents: []tracker.NativeRunEvent{
					{Type: "run.observed", Data: tracker.NativeRunData{Sequence: 3}},
				},
			},
			wantWorkItem:   itemID,
			wantEventType:  "run.checkpointed",
			wantSeq:        4,
			wantPriorCount: 1,
			wantFirstPrior: 3,
			wantRuntime:    true,
			wantHeartbeat:  true,
		},
		{
			name:      "invalid ids and unknown event type are omitted",
			itemParam: "private-item-secret",
			request: tracker.NativeRunEvent{
				Type: "private-event-secret",
				Data: tracker.NativeRunData{
					AttemptID: "private-attempt-secret",
					Sequence:  2,
					Runtime:   &tracker.NativeRuntimeObservation{},
				},
			},
			wantSeq:     2,
			wantRuntime: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			service := &Service{config: Config{Hosted: &hostedplans.HostedConfig{}, Logger: slog.New(hostedLogHandler{output: slog.NewJSONHandler(&logs, nil)})}}
			req := httptest.NewRequest(http.MethodPost, "/", nil)
			rec := httptest.NewRecorder()
			c := echo.New().NewContext(req, rec)
			c.SetPath(hubapi.NativeBase + "/work-items/:item/events")
			c.SetParamNames("item")
			c.SetParamValues(tc.itemParam)
			c.Set("native_scope", hubscope.NativeScope{Organization: "org_example", Project: "prj_example"})

			err := nativeExecutionConflict("Run event sequence conflicts with the persisted attempt")
			var nativeErr *hubapi.NativeError
			if errors.As(err, &nativeErr) {
				nativeErr.LogAttributes = append(nativeErr.LogAttributes, "conflict_check", "publication_runtime_heartbeat")
			}
			if handleErr := service.nativeRunEventError(c, tc.request, err); handleErr != nil {
				t.Fatal(handleErr)
			}
			requireNativeCode(t, rec, http.StatusConflict, "run_sequence_conflict")
			if strings.Contains(rec.Body.String(), "publication_runtime_heartbeat") {
				t.Fatalf("HTTP response exposed conflict_check: %s", rec.Body.String())
			}

			var entry map[string]any
			if unmarshalErr := json.Unmarshal(logs.Bytes(), &entry); unmarshalErr != nil {
				t.Fatalf("unmarshal log entry: %v (raw=%s)", unmarshalErr, logs.String())
			}
			if got, _ := entry["conflict_check"].(string); got != "publication_runtime_heartbeat" {
				t.Fatalf("conflict_check = %q, want %q", got, "publication_runtime_heartbeat")
			}
			if got, _ := entry["work_item"].(string); got != tc.wantWorkItem {
				t.Fatalf("work_item = %q, want %q", got, tc.wantWorkItem)
			}
			if got, _ := entry["event_type"].(string); got != tc.wantEventType {
				t.Fatalf("event_type = %q, want %q", got, tc.wantEventType)
			}
			if got, _ := entry["sequence"].(float64); got != tc.wantSeq {
				t.Fatalf("sequence = %v, want %v", got, tc.wantSeq)
			}
			if got, _ := entry["prior_count"].(float64); got != tc.wantPriorCount {
				t.Fatalf("prior_count = %v, want %v", got, tc.wantPriorCount)
			}
			if got, _ := entry["first_prior_sequence"].(float64); got != tc.wantFirstPrior {
				t.Fatalf("first_prior_sequence = %v, want %v", got, tc.wantFirstPrior)
			}
			if got, _ := entry["has_runtime"].(bool); got != tc.wantRuntime {
				t.Fatalf("has_runtime = %v, want %v", got, tc.wantRuntime)
			}
			if got, _ := entry["has_runtime_heartbeat"].(bool); got != tc.wantHeartbeat {
				t.Fatalf("has_runtime_heartbeat = %v, want %v", got, tc.wantHeartbeat)
			}
			if got, _ := entry["conflict_reason"].(string); got != "Run event sequence conflicts with the persisted attempt" {
				t.Fatalf("conflict_reason = %q, want persisted attempt conflict message", got)
			}
			for _, secret := range []string{"private-item-secret", "private-event-secret", "private-attempt-secret"} {
				if strings.Contains(logs.String()+rec.Body.String(), secret) {
					t.Fatalf("hosted response or log exposed %q", secret)
				}
			}
		})
	}
}
