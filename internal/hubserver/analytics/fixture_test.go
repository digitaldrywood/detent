package analytics

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubauth"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workpage"
	"github.com/digitaldrywood/detent/internal/mcp"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const testContractBody = "## Current behavior\nCurrent behavior.\n\n## Desired behavior\nDesired behavior.\n\n## Acceptance criteria\n- Acceptance criterion.\n\n## Must not break\nExisting behavior."

type testOperatorResolverKey struct{}

var errTestOperatorUnavailable = errors.New("operator unavailable")

func testCurrentOperator(ctx context.Context) (hubapi.APICredential, error) {
	resolve, ok := ctx.Value(testOperatorResolverKey{}).(func(context.Context) (hubapi.APICredential, error))
	if !ok {
		return hubapi.APICredential{}, operatortool.ErrAccessDenied
	}
	return resolve(ctx)
}

func testOperatorResult(value any) (operatortool.Result, error) {
	raw, err := json.Marshal(value)
	if err != nil || len(raw) > operatortool.MaxResultBytes {
		return operatortool.Result{}, errTestOperatorUnavailable
	}
	return operatortool.Result{Content: raw}, nil
}

type hookedDetails struct {
	*hubtest.Details
	mu         sync.Mutex
	beforeRead func(context.Context) error
}

func newHookedDetails() *hookedDetails {
	return &hookedDetails{Details: hubtest.NewDetails()}
}

func (d *hookedDetails) setBeforeRead(fn func(context.Context) error) {
	d.mu.Lock()
	d.beforeRead = fn
	d.mu.Unlock()
}

func (d *hookedDetails) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	d.mu.Lock()
	hook := d.beforeRead
	d.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return nil, err
		}
	}
	return d.Details.ReadDetail(ctx, organization, ref)
}

func testSecretKeys(t *testing.T, active string, versions ...string) *hubsecrets.Keyring {
	t.Helper()
	encoded := map[string]string{}
	for _, v := range versions {
		encoded[v] = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte(v), 32))
	}
	raw, err := json.Marshal(encoded)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := hubsecrets.FromEnvironment(func(name string) string {
		if name == "DETENT_HUB_SECRET_KEYS" {
			return string(raw)
		}
		return active
	})
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

type analyticsTestFixture struct {
	db         *sql.DB
	repo       *postgres.Repository
	details    *hookedDetails
	clock      *hubtest.Clock
	keys       *hubsecrets.Keyring
	org        tracker.OrganizationID
	project    tracker.NativeProject
	credential hubapi.APICredential
	service    *Service
}

func newAnalyticsTestFixture(t *testing.T, now time.Time, keys *hubsecrets.Keyring, states []tracker.NativeState) *analyticsTestFixture {
	t.Helper()
	if now.IsZero() {
		now = time.Date(2026, 10, 6, 14, 0, 0, 0, time.UTC)
	}
	if keys == nil {
		keys = testSecretKeys(t, "1", "1")
	}
	clock := hubtest.NewClock(now)
	db := hubtest.Database(t)
	repo := hubtest.RepositoryOn(t, db)
	details := newHookedDetails()
	org := hubtest.Organization(t, repo, hubtest.OrganizationOptions{Now: now})
	if len(states) == 0 {
		states = []tracker.NativeState{
			{Name: "Backlog"},
			{Name: "Triage"},
			{Name: "Todo", Dispatchable: true},
			{Name: "In Progress", Dispatchable: true},
			{Name: "Blocked"},
			{Name: "Rework", Dispatchable: true},
			{Name: "Human Review"},
			{Name: "Merging", Dispatchable: true},
			{Name: "Done", Terminal: true},
		}
	}
	project := hubtest.Project(t, repo, org.OrganizationID, hubtest.ProjectOptions{States: states})
	seededCred := hubtest.Credential(t, repo, org.OrganizationID, hubtest.CredentialOptions{
		Now:      now,
		Scope:    "operator",
		Projects: []tracker.ProjectID{project.ID},
	})
	cred := hubapi.APICredential{
		ID:    seededCred.ID,
		Hash:  seededCred.Hash,
		Scope: "operator",
	}
	f := &analyticsTestFixture{
		db:         db,
		repo:       repo,
		details:    details,
		clock:      clock,
		keys:       keys,
		org:        org.OrganizationID,
		project:    project,
		credential: cred,
	}
	f.service = f.buildService(repo, keys)
	return f
}

func (f *analyticsTestFixture) scope() hubscope.NativeScope {
	return hubscope.NativeScope{Organization: f.org, Project: f.project.ID, Credential: f.credential}
}

func (f *analyticsTestFixture) buildService(repo tenantstore.Repository, keys *hubsecrets.Keyring) *Service {
	authenticator := hubauth.New(hubauth.Deps{Repository: repo, Now: f.clock.Now})
	wp := workpage.New(workpage.Deps{Repository: repo, Keys: keys, Now: f.clock.Now})
	authInput := func(scope hubscope.NativeScope) hubauth.Input {
		return hubscope.AuthInput(scope, nil, nil, f.clock.Now)
	}
	return New(Deps{
		TenantRepository: repo,
		SecretKeys:       keys,
		Clock:            f.clock.Now,
		OrganizationID:   string(f.org),
		Available:        func() bool { return true },
		UnavailableError: errTestOperatorUnavailable,
		CurrentOperator:  testCurrentOperator,
		OperatorResult:   testOperatorResult,
		AuthorizeAccessScope: func(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope, write bool) error {
			return hubapi.FromFeatureError(authenticator.Authorize(ctx, r, authInput(scope), write))
		},
		AccessAuthority: func(scope hubscope.NativeScope, write bool) accessstore.Authority {
			return hubauth.Authority(authInput(scope), write)
		},
		ReadPageLimit: func(ctx context.Context, scope hubscope.NativeScope, path string, params url.Values, maximum, defaultLimit int) (int, workpage.Cursor, []byte, error) {
			caller := workpage.Caller{Organization: scope.Organization, CredentialID: scope.Credential.ID, HostedRole: scope.Credential.HostedRole, PrincipalID: scope.Actor().PrincipalID, Hosted: scope.Credential.Hosted != nil}
			if scope.Credential.Hosted != nil {
				caller.SessionID = scope.Credential.Hosted.SessionID
			}
			limit, cursor, key, err := wp.ReadLimit(ctx, caller, path, params, maximum, defaultLimit)
			return limit, cursor, key, hubapi.FromFeatureError(err)
		},
		RunDetailContext:  func(ctx context.Context) context.Context { return ctx },
		RunDetailStoreFor: func(context.Context) attachment.DetailStore { return f.details },
		UsageReadableProjects: func(ctx context.Context, credential hubapi.APICredential) ([]string, error) {
			return readableProjects(ctx, repo, f.org, credential, f.clock.Now())
		},
	})
}

func readableProjects(ctx context.Context, repo tenantstore.Repository, org tracker.OrganizationID, credential hubapi.APICredential, now time.Time) ([]string, error) {
	if repo == nil {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	var ids []string
	err := repo.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
		projects, err := r.Projects(ctx, "", 200)
		if err != nil {
			return err
		}
		for _, p := range projects {
			scope := hubscope.NativeScope{Organization: org, Project: p.ID, Credential: credential}
			authority := hubauth.Authority(hubscope.AuthInput(scope, nil, nil, func() time.Time { return now }), false)
			if _, err := r.AuthorizeAccess(ctx, authority, now); err == nil {
				ids = append(ids, string(p.ID))
			}
		}
		return nil
	})
	return ids, err
}

func (f *analyticsTestFixture) addProject(t *testing.T, name string) (tracker.NativeProject, hubscope.NativeScope) {
	t.Helper()
	project := hubtest.Project(t, f.repo, f.org, hubtest.ProjectOptions{Name: name, States: f.project.States})
	seededCred := hubtest.Credential(t, f.repo, f.org, hubtest.CredentialOptions{
		Now:      f.clock.Now(),
		Scope:    "operator",
		Projects: []tracker.ProjectID{project.ID},
	})
	cred := hubapi.APICredential{
		ID:    seededCred.ID,
		Hash:  seededCred.Hash,
		Scope: "operator",
	}
	return project, hubscope.NativeScope{Organization: f.org, Project: project.ID, Credential: cred}
}

func (f *analyticsTestFixture) operatorContext(ctx context.Context, credential hubapi.APICredential, allowed func(projectID string) bool) context.Context {
	identity := operatortool.Identity{PrincipalID: credential.ID, OrganizationID: string(f.org), CredentialID: credential.ID}
	conn := operatortool.Connection{
		Identity: identity,
		Resolve: func(context.Context) (operatortool.Authority, error) {
			return operatortool.Authority{
				Identity: identity,
				Check: func(_ context.Context, req operatortool.Requirement) error {
					if req.ProjectID != "" && allowed != nil && !allowed(req.ProjectID) {
						return operatortool.ErrAccessDenied
					}
					return nil
				},
			}, nil
		},
	}
	ctx = operatortool.WithConnection(ctx, conn)
	return context.WithValue(ctx, testOperatorResolverKey{}, func(context.Context) (hubapi.APICredential, error) {
		return credential, nil
	})
}

type testMCPExecutor struct {
	svc *Service
}

func (e testMCPExecutor) Execute(ctx context.Context, call operatortool.Call) (operatortool.Result, error) {
	return e.svc.ExecuteRead(ctx, call)
}

const analyticsProtocolMeta = `{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"analytics-test","version":"1"}}`

func analyticsStdioCall(t *testing.T, ctx context.Context, executor mcp.Executor, name string) json.RawMessage {
	t.Helper()
	input, inputWriter := io.Pipe()
	output, outputWriter := io.Pipe()
	done := make(chan error, 1)
	t.Cleanup(func() { input.Close(); inputWriter.Close(); output.Close(); outputWriter.Close() })
	go func() { done <- mcp.NewServer(executor, "test").Serve(ctx, input, outputWriter) }()
	request := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":{},"_meta":` + analyticsProtocolMeta + `}}` + "\n"
	if _, err := io.WriteString(inputWriter, request); err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Result struct {
			Data json.RawMessage `json:"structuredContent"`
		} `json:"result"`
	}
	var frame json.RawMessage
	if err := json.NewDecoder(output).Decode(&frame); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(frame, &envelope); err != nil {
		t.Fatal(err)
	}
	if err := inputWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(envelope.Result.Data) == 0 || string(envelope.Result.Data) == "null" {
		t.Fatalf("stdio frame=%s", frame)
	}
	return envelope.Result.Data
}
