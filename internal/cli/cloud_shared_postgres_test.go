package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/cloudentry"
	connectorgithub "github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/entryauthority"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestSharedHubTenantConfigRevalidatesWaitForChangesAndPreservesWorkspaces(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Postgres shared Hub tenant config test in -short mode")
	}

	admin := clihangHubTemplate.Database(t)
	conn := pgtransport.Connection{
		User:     "shared_cli_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		Password: uuid.NewString(),
		SSLMode:  "disable",
	}
	var address, directory string
	if err := admin.QueryRowContext(t.Context(), `SELECT current_database(), current_setting('port')::integer,
		COALESCE(host(inet_server_addr()), current_setting('unix_socket_directories')), current_setting('data_directory')`).Scan(
		&conn.Database, &conn.Port, &address, &directory); err != nil {
		t.Fatal(err)
	}
	conn.Host = address
	if address == "." {
		conn.Host = directory
	}
	role := pgx.Identifier{conn.User}.Sanitize()
	if _, err := admin.ExecContext(t.Context(), "CREATE ROLE "+role+" LOGIN PASSWORD "+pgtransport.QuoteLiteral(conn.Password)+" IN ROLE detent_runtime_v2"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(t.Context(), "ALTER DATABASE "+pgx.Identifier{conn.Database}.Sanitize()+" CONNECTION LIMIT 6"); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	const (
		orgID      = "org_example"
		providerID = "provider_example"
		generation = int64(2)
	)
	if _, err := admin.ExecContext(t.Context(),
		`INSERT INTO platform.organizations(id,provider_id,name,state,endpoint,generation,created_at,updated_at) VALUES($1,$2,'example','ready','shared:in-process',$3,$4,$4)`,
		orgID, providerID, generation, now,
	); err != nil {
		t.Fatalf("register organization: %v", err)
	}

	rt, err := hubserver.OpenHostedRuntime(t.Context(), postgres.Config{
		Connection: conn,
		Pool:       postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
	})
	if err != nil {
		t.Fatalf("OpenHostedRuntime: %v", err)
	}
	t.Cleanup(func() {
		if err := rt.Close(); err != nil {
			t.Errorf("close HostedRuntime: %v", err)
		}
	})

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tenantDir := t.TempDir()
	existingTenantYAML := "organization_id: org_example\nworkos_organization_id: provider_example\nworkspaces:\n  enabled: true\n  person_max_open: 3\n  idle_timeout: 15m\n"
	if err := os.WriteFile(filepath.Join(tenantDir, "tenant.yaml"), []byte(existingTenantYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgFile := cloudFileConfig{
		Allocation: &cloudAllocationFileConfig{},
		TenantPostgres: &hubPostgresFileConfig{
			Host: conn.Host, Port: int(conn.Port), Database: conn.Database, User: conn.User,
			PasswordEnv: "TENANT_DATABASE_PASSWORD", SSLMode: "disable",
			MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1,
		},
	}
	cfgFile.PublicURL = "https://hub.example.test"
	cfgFile.WorkOS.APIKeyEnv = "WORKOS_API_KEY"
	cfgFile.WorkOS.ClientID = "client_example"
	cfgFile.Assertion.Issuer = "detent-cloud"
	cfgFile.Storage.Backend = "postgres"

	var narrowed atomic.Bool
	var waitResolveCalls atomic.Int32
	waitResolveSeen := make(chan struct{}, 1)
	var trackWait atomic.Bool

	spec := cloudentry.TenantSpec{
		Organization: cloudentry.Organization{ID: orgID, ProviderID: providerID, Generation: generation},
		Directory:    tenantDir,
		PublicURL:    cfgFile.PublicURL,
		Issuer:       cfgFile.Assertion.Issuer,
		PublicKey:    base64.StdEncoding.EncodeToString(pub),
		RunDetails:   &cliMemoryDetailStore{},
		ResolveKey: func(_ context.Context, origin entryauthority.Origin) (cloudassert.Claims, error) {
			ctxProjects := apikey.ProjectContext{Access: "all"}
			if narrowed.Load() {
				ctxProjects = apikey.ProjectContext{Access: "selected", Projects: []string{"prj_other"}}
			}
			if trackWait.Load() {
				if waitResolveCalls.Add(1) == 2 {
					select {
					case waitResolveSeen <- struct{}{}:
					default:
					}
				}
			}
			return cloudassert.Claims{
				Issuer:               origin.Issuer,
				Generation:           origin.Generation,
				Audience:             orgID,
				ProviderOrganization: providerID,
				Subject:              origin.Subject,
				Role:                 "owner",
				Kind:                 cloudassert.KindKey,
				ExpiresAt:            time.Now().UTC().Add(time.Minute),
				Key: &apikey.KeyAuthority{
					ID:                origin.KeyID,
					CredentialBinding: origin.CredentialBinding,
					Kind:              "personal",
					Permission:        apikey.ScopeAdmin,
					ProjectContext:    ctxProjects,
				},
			}, nil
		},
	}

	raw, err := tenantConfiguration(cfgFile)(spec)
	if err != nil {
		t.Fatalf("tenantConfiguration: %v", err)
	}
	envValues := map[string]string{
		"WORKOS_API_KEY":                "workos-fixture",
		"TENANT_DATABASE_PASSWORD":      conn.Password,
		"DETENT_HUB_SECRET_KEYS":        fmt.Sprintf(`{"1":%q}`, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x5a}, 32))),
		"DETENT_HUB_SECRET_KEY_VERSION": "1",
	}
	built, err := sharedHubTenantConfig(func(name string) string { return envValues[name] })(raw, spec)
	if err != nil {
		t.Fatalf("sharedHubTenantConfig: %v", err)
	}
	if err := rt.ProvisionTenant(t.Context(), tracker.OrganizationID(orgID), "Example", "example", built); err != nil {
		t.Fatalf("ProvisionTenant: %v", err)
	}
	service, err := rt.OpenTenant(t.Context(), tracker.OrganizationID(orgID), built)
	if err != nil {
		t.Fatalf("OpenTenant: %v", err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Errorf("close tenant service: %v", err)
		}
	})

	const (
		principalID = "hosted_owner_example"
		userID      = "user_owner"
	)
	if _, err := admin.ExecContext(t.Context(),
		`INSERT INTO public.api_tokens(organization_id,id,name,token_hash,token_fingerprint,scope,native_only,operator_project_access,hosted_user_id,hosted_membership_id,key_kind,created_at,updated_at) VALUES($1,$2,'Owner',$3,'','operator',true,'all',$4,'om_owner','personal',$5,$5)`,
		orgID, principalID, apikey.HashToken("owner-token"), userID, now,
	); err != nil {
		t.Fatalf("seed api_token: %v", err)
	}
	if _, err := admin.ExecContext(t.Context(),
		`INSERT INTO public.hosted_members(organization_id,user_id,email,membership_id,role,active,principal_id,notify_issues,created_at,updated_at) VALUES($1,$2,'owner@example.test','om_owner','owner',true,$3,true,$4,$4)`,
		orgID, userID, principalID, now,
	); err != nil {
		t.Fatalf("seed hosted_member: %v", err)
	}

	signedRequest := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var rawBody []byte
		if body != nil {
			var err error
			rawBody, err = json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
		}
		id, err := cloudassert.NewID()
		if err != nil {
			t.Fatal(err)
		}
		issued := time.Now().UTC()
		claims := cloudassert.Claims{
			Issuer:               cfgFile.Assertion.Issuer,
			Audience:             orgID,
			ProviderOrganization: providerID,
			Subject:              userID,
			Role:                 "owner",
			Generation:           generation,
			Kind:                 cloudassert.KindKey,
			Method:               method,
			Path:                 path,
			BodyDigest:           cloudassert.BodyDigest(rawBody),
			IssuedAt:             issued,
			ExpiresAt:            issued.Add(30 * time.Second),
			ID:                   id,
			Key: &apikey.KeyAuthority{
				ID:                "key_owner",
				CredentialBinding: strings.Repeat("a", 64),
				Kind:              "personal",
				Permission:        apikey.ScopeAdmin,
				ProjectContext:    apikey.ProjectContext{Access: "all"},
			},
		}
		assertion, err := cloudassert.Sign(priv, claims)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(rawBody))
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set(cloudassert.Header, assertion)
		rec := httptest.NewRecorder()
		service.Handler().ServeHTTP(rec, req)
		return rec
	}

	createProjRec := signedRequest(http.MethodPost, "/internal/v1/keys/call", map[string]any{
		"name":          "create_hosted_project",
		"connection_id": "conn_example",
		"arguments": map[string]any{
			"request_id": "create-proj-1",
			"input": map[string]any{
				"name":         "Example Project",
				"grant_access": true,
			},
		},
	})
	if createProjRec.Code != http.StatusOK {
		t.Fatalf("create_hosted_project status = %d body = %s", createProjRec.Code, createProjRec.Body.String())
	}
	var projectID string
	if err := admin.QueryRowContext(t.Context(), `SELECT id FROM public.projects WHERE organization_id=$1 ORDER BY created_at DESC LIMIT 1`, orgID).Scan(&projectID); err != nil {
		t.Fatalf("lookup created project: %v", err)
	}

	fileRec := signedRequest(http.MethodPost, "/internal/v1/keys/call", map[string]any{
		"name":          operatortool.FileIssue,
		"connection_id": "conn_example",
		"arguments": map[string]any{
			"project_id":  projectID,
			"title":       "Example issue for wait revalidation",
			"description": "Body",
			"state":       "Backlog",
			"request_id":  "file-issue-1",
		},
	})
	if fileRec.Code != http.StatusOK {
		t.Fatalf("file_issue status = %d body = %s", fileRec.Code, fileRec.Body.String())
	}
	var filed struct {
		Data struct {
			WorkItemID string `json:"work_item_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(fileRec.Body.Bytes(), &filed); err != nil || filed.Data.WorkItemID == "" {
		t.Fatalf("decode file_issue: %v body=%s", err, fileRec.Body.String())
	}
	workItemID := filed.Data.WorkItemID

	wsRec := signedRequest(http.MethodPost, "/internal/v1/keys/call", map[string]any{
		"name":          "list_workspaces",
		"connection_id": "conn_example",
		"arguments": map[string]any{
			"project_id": projectID,
		},
	})
	if wsRec.Code != http.StatusOK || !strings.Contains(wsRec.Body.String(), `"workspaces"`) {
		t.Fatalf("list_workspaces status = %d body = %s, want 200 with workspaces (preserved workspaces config must stay enabled)", wsRec.Code, wsRec.Body.String())
	}

	bootstrapRec := signedRequest(http.MethodPost, "/internal/v1/keys/call", map[string]any{
		"name":          operatortool.WaitForChanges,
		"connection_id": "conn_example",
		"arguments": map[string]any{
			"project_id":      projectID,
			"work_item_ids":   []string{workItemID},
			"timeout_seconds": 0,
		},
	})
	if bootstrapRec.Code != http.StatusOK {
		t.Fatalf("bootstrap wait_for_changes status = %d body = %s", bootstrapRec.Code, bootstrapRec.Body.String())
	}
	var bootstrap operatortool.WaitForChangesResult
	if err := json.Unmarshal(bootstrapRec.Body.Bytes(), &bootstrap); err != nil || bootstrap.Cursor == "" {
		t.Fatalf("decode bootstrap cursor=%q err=%v body=%s", bootstrap.Cursor, err, bootstrapRec.Body.String())
	}

	trackWait.Store(true)
	waitDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		waitDone <- signedRequest(http.MethodPost, "/internal/v1/keys/call", map[string]any{
			"name":          operatortool.WaitForChanges,
			"connection_id": "conn_example",
			"arguments": map[string]any{
				"project_id":      projectID,
				"work_item_ids":   []string{workItemID},
				"cursor":          bootstrap.Cursor,
				"timeout_seconds": 1,
			},
		})
	}()

	select {
	case <-waitResolveSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for wait_for_changes to invoke ResolveKey")
	}
	narrowed.Store(true)

	waitRec := <-waitDone
	if waitRec.Code == http.StatusOK {
		t.Fatalf("wait_for_changes succeeded after entry-key scope was narrowed during wait: body=%s", waitRec.Body.String())
	}
	if !strings.Contains(waitRec.Body.String(), "key_project_denied") {
		t.Fatalf("wait_for_changes status=%d body=%s, want key_project_denied", waitRec.Code, waitRec.Body.String())
	}
	if calls := waitResolveCalls.Load(); calls < 3 {
		t.Fatalf("wait ResolveKey calls = %d, want at least 3 (middleware + AuthorizeCurrent + in-wait revalidation)", calls)
	}
}

func TestSharedHubGitHubAppBackendsAdvanceQueuedIntake(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Postgres shared Hub GitHub App intake test in -short mode")
	}

	admin := clihangHubTemplate.Database(t)
	conn := pgtransport.Connection{
		User:     "shared_cli_gh_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		Password: uuid.NewString(),
		SSLMode:  "disable",
	}
	var address, directory string
	if err := admin.QueryRowContext(t.Context(), `SELECT current_database(), current_setting('port')::integer,
		COALESCE(host(inet_server_addr()), current_setting('unix_socket_directories')), current_setting('data_directory')`).Scan(
		&conn.Database, &conn.Port, &address, &directory); err != nil {
		t.Fatal(err)
	}
	conn.Host = address
	if address == "." {
		conn.Host = directory
	}
	role := pgx.Identifier{conn.User}.Sanitize()
	if _, err := admin.ExecContext(t.Context(), "CREATE ROLE "+role+" LOGIN PASSWORD "+pgtransport.QuoteLiteral(conn.Password)+" IN ROLE detent_runtime_v2"); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	const (
		orgID      = "org_github_intake"
		providerID = "provider_github_intake"
		generation = int64(1)
	)
	if _, err := admin.ExecContext(t.Context(),
		`INSERT INTO platform.organizations(id,provider_id,name,state,endpoint,generation,created_at,updated_at) VALUES($1,$2,'github-intake','ready','shared:in-process',$3,$4,$4)`,
		orgID, providerID, generation, now,
	); err != nil {
		t.Fatalf("register organization: %v", err)
	}

	rt, err := hubserver.OpenHostedRuntime(t.Context(), postgres.Config{
		Connection: conn,
		Pool:       postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
	})
	if err != nil {
		t.Fatalf("OpenHostedRuntime: %v", err)
	}
	t.Cleanup(func() {
		if err := rt.Close(); err != nil {
			t.Errorf("close HostedRuntime: %v", err)
		}
	})

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	rsaPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}))

	var graphqlCalls atomic.Int32
	fakeGitHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/example-org/example-project/installation":
			_, _ = w.Write([]byte(`{"id":42}`))
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
			_, _ = w.Write([]byte(`{"token":"ghs_fixture_token","expires_at":"2030-01-01T00:00:00Z"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			graphqlCalls.Add(1)
			_, _ = w.Write([]byte(`{"data":{"repository":{"nameWithOwner":"example-org/example-project","issues":{"totalCount":0,"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`))
		default:
			http.Error(w, "unexpected github path: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(fakeGitHub.Close)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfgFile := cloudFileConfig{
		Allocation: &cloudAllocationFileConfig{},
		TenantPostgres: &hubPostgresFileConfig{
			Host: conn.Host, Port: int(conn.Port), Database: conn.Database, User: conn.User,
			PasswordEnv: "TENANT_DATABASE_PASSWORD", SSLMode: "disable",
			MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1,
		},
	}
	cfgFile.PublicURL = "https://hub.example.test"
	cfgFile.WorkOS.APIKeyEnv = "WORKOS_API_KEY"
	cfgFile.WorkOS.ClientID = "client_example"
	cfgFile.Assertion.Issuer = "detent-cloud"
	cfgFile.Storage.Backend = "postgres"

	spec := cloudentry.TenantSpec{
		Organization: cloudentry.Organization{ID: orgID, ProviderID: providerID, Generation: generation},
		PublicURL:    cfgFile.PublicURL,
		Issuer:       cfgFile.Assertion.Issuer,
		PublicKey:    base64.StdEncoding.EncodeToString(pub),
		RunDetails:   &cliMemoryDetailStore{},
		ResolveKey: func(_ context.Context, origin entryauthority.Origin) (cloudassert.Claims, error) {
			return cloudassert.Claims{
				Issuer:               origin.Issuer,
				Generation:           origin.Generation,
				Audience:             orgID,
				ProviderOrganization: providerID,
				Subject:              origin.Subject,
				Role:                 "owner",
				Kind:                 cloudassert.KindKey,
				ExpiresAt:            time.Now().UTC().Add(time.Minute),
				Key: &apikey.KeyAuthority{
					ID:                origin.KeyID,
					CredentialBinding: origin.CredentialBinding,
					Kind:              "personal",
					Permission:        apikey.ScopeAdmin,
					ProjectContext:    apikey.ProjectContext{Access: "all"},
				},
			}, nil
		},
	}
	raw, err := tenantConfiguration(cfgFile)(spec)
	if err != nil {
		t.Fatalf("tenantConfiguration: %v", err)
	}
	envValues := map[string]string{
		"WORKOS_API_KEY":                    "workos-fixture",
		"TENANT_DATABASE_PASSWORD":          conn.Password,
		"DETENT_HUB_SECRET_KEYS":            fmt.Sprintf(`{"1":%q}`, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x5a}, 32))),
		"DETENT_HUB_SECRET_KEY_VERSION":     "1",
		"DETENT_HUB_GITHUB_APP_ID":          "12345",
		"DETENT_HUB_GITHUB_APP_PRIVATE_KEY": rsaPEM,
	}
	lookupEnv := func(name string) string { return envValues[name] }

	// Verify default sharedHubTenantConfig installs all GitHub App backends from env.
	defaultBuilt, err := sharedHubTenantConfig(lookupEnv)(raw, spec)
	if err != nil {
		t.Fatalf("sharedHubTenantConfig: %v", err)
	}
	if defaultBuilt.ImportBackend == nil || defaultBuilt.ReconcileBackend == nil || defaultBuilt.OutboxBackend == nil || defaultBuilt.GitHubAppInstallation == nil || defaultBuilt.GitHubRequestCounts == nil {
		t.Fatalf("sharedHubTenantConfig omitted GitHub App backends: import=%v reconcile=%v outbox=%v install=%v counts=%v",
			defaultBuilt.ImportBackend != nil, defaultBuilt.ReconcileBackend != nil, defaultBuilt.OutboxBackend != nil,
			defaultBuilt.GitHubAppInstallation != nil, defaultBuilt.GitHubRequestCounts != nil)
	}

	appCfg := &connectorgithub.InstallationTokenConfig{
		AppID:      "12345",
		PrivateKey: rsaPEM,
		Endpoint:   fakeGitHub.URL + "/graphql",
		HTTPClient: fakeGitHub.Client(),
		LookupEnv:  lookupEnv,
	}
	built, err := sharedHubTenantConfigWithGitHubApp(lookupEnv, appCfg)(raw, spec)
	if err != nil {
		t.Fatalf("sharedHubTenantConfigWithGitHubApp: %v", err)
	}
	const (
		principalID = "hosted_owner_github"
		userID      = "user_owner_github"
	)
	hostedProvider, err := auth.NewHostedProvider(auth.IdentityProviderWorkOS, auth.WorkOSConfig{
		APIURL:      "https://identity.example.test",
		ClientID:    "client_example",
		APIKey:      "fixture-key",
		RedirectURL: "https://hub.example.test/auth/callback",
		HTTPClient: &http.Client{Transport: readinessRoundTripper(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			switch r.URL.Path {
			case "/user_management/organization_memberships":
				membership := auth.Membership{ID: "om_owner", UserID: userID, OrganizationID: providerID, Status: "active"}
				membership.Role.Slug = "owner"
				if err := json.NewEncoder(rec).Encode(map[string]any{"data": []auth.Membership{membership}}); err != nil {
					return nil, err
				}
			case "/user_management/organization_memberships/om_owner":
				membership := auth.Membership{ID: "om_owner", UserID: userID, OrganizationID: providerID, Status: "active"}
				membership.Role.Slug = "owner"
				if err := json.NewEncoder(rec).Encode(membership); err != nil {
					return nil, err
				}
			case "/user_management/users/" + userID + "/sessions":
				if err := json.NewEncoder(rec).Encode(map[string]any{"data": []map[string]any{{
					"id":              "session_owner_gh",
					"user_id":         userID,
					"organization_id": providerID,
					"status":          "active",
					"created_at":      now.Add(-time.Minute).Format(time.RFC3339),
					"expires_at":      now.Add(time.Hour).Format(time.RFC3339),
				}}}); err != nil {
					return nil, err
				}
			default:
				return nil, fmt.Errorf("unexpected identity provider request: %s", r.URL.Path)
			}
			return rec.Result(), nil
		})},
	})
	if err != nil {
		t.Fatalf("NewHostedProvider: %v", err)
	}
	built.Hosted.Provider = hostedProvider
	if err := rt.ProvisionTenant(t.Context(), tracker.OrganizationID(orgID), "GitHub Intake", "github-intake", built); err != nil {
		t.Fatalf("ProvisionTenant: %v", err)
	}
	service, err := rt.OpenTenant(t.Context(), tracker.OrganizationID(orgID), built)
	if err != nil {
		t.Fatalf("OpenTenant: %v", err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Errorf("close tenant service: %v", err)
		}
	})
	if _, err := admin.ExecContext(t.Context(),
		`INSERT INTO public.api_tokens(organization_id,id,name,token_hash,token_fingerprint,scope,native_only,operator_project_access,hosted_user_id,hosted_membership_id,key_kind,created_at,updated_at) VALUES($1,$2,'Owner',$3,'','admin',false,'all','','','service',$4,$4)`,
		orgID, principalID, apikey.HashToken("owner-token"), now,
	); err != nil {
		t.Fatalf("seed api_token: %v", err)
	}
	if _, err := admin.ExecContext(t.Context(),
		`INSERT INTO public.hosted_members(organization_id,user_id,email,membership_id,role,active,principal_id,notify_issues,created_at,updated_at) VALUES($1,$2,'owner@example.test','om_owner','owner',true,$3,true,$4,$4)`,
		orgID, userID, principalID, now,
	); err != nil {
		t.Fatalf("seed hosted_member: %v", err)
	}

	signedRequest := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var rawBody []byte
		if body != nil {
			var err error
			rawBody, err = json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
		}
		id, err := cloudassert.NewID()
		if err != nil {
			t.Fatal(err)
		}
		issued := time.Now().UTC()
		claims := cloudassert.Claims{
			Issuer:               cfgFile.Assertion.Issuer,
			Audience:             orgID,
			ProviderOrganization: providerID,
			Subject:              userID,
			Role:                 "owner",
			Generation:           generation,
			Kind:                 cloudassert.KindKey,
			Method:               method,
			Path:                 path,
			BodyDigest:           cloudassert.BodyDigest(rawBody),
			IssuedAt:             issued,
			ExpiresAt:            issued.Add(30 * time.Second),
			ID:                   id,
			Key: &apikey.KeyAuthority{
				ID:                "key_owner_gh",
				CredentialBinding: strings.Repeat("b", 64),
				Kind:              "personal",
				Permission:        apikey.ScopeAdmin,
				ProjectContext:    apikey.ProjectContext{Access: "all"},
			},
		}
		assertion, err := cloudassert.Sign(priv, claims)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(rawBody))
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set(cloudassert.Header, assertion)
		rec := httptest.NewRecorder()
		service.Handler().ServeHTTP(rec, req)
		return rec
	}

	createProjRec := signedRequest(http.MethodPost, "/internal/v1/keys/call", map[string]any{
		"name":          "create_hosted_project",
		"connection_id": "conn_example",
		"arguments": map[string]any{
			"request_id": "create-gh-proj-1",
			"input": map[string]any{
				"name":         "GitHub Intake Project",
				"grant_access": true,
			},
		},
	})
	if createProjRec.Code != http.StatusOK {
		t.Fatalf("create_hosted_project status = %d body = %s", createProjRec.Code, createProjRec.Body.String())
	}
	var projectID string
	if err := admin.QueryRowContext(t.Context(), `SELECT id FROM public.projects WHERE organization_id=$1 ORDER BY created_at DESC LIMIT 1`, orgID).Scan(&projectID); err != nil {
		t.Fatalf("lookup created project: %v", err)
	}
	if _, err := admin.ExecContext(t.Context(),
		`UPDATE public.project_settings SET repository_enabled=true, repository='example-org/example-project', checkout_repository='example-org/example-project', intake='manual' WHERE organization_id=$1 AND project_id=$2`,
		orgID, projectID,
	); err != nil {
		t.Fatalf("configure project repository: %v", err)
	}

	discoverRec := signedRequest(http.MethodPost, "/internal/v1/keys/call", map[string]any{
		"name":          "command_git_hub_batch",
		"connection_id": "conn_example",
		"arguments": map[string]any{
			"project_id": projectID,
			"request_id": "discover-shared-1",
			"input": map[string]any{
				"action": "discover",
			},
		},
	})
	if discoverRec.Code != http.StatusOK {
		t.Fatalf("start github intake discovery = %d body = %s", discoverRec.Code, discoverRec.Body.String())
	}

	var statusBefore string
	if err := admin.QueryRowContext(t.Context(), `SELECT batch_status FROM public.onboarding_issue_intake WHERE organization_id=$1 AND project_id=$2`, orgID, projectID).Scan(&statusBefore); err != nil {
		t.Fatalf("read batch_status before maintenance: %v", err)
	}
	if statusBefore != "discovering" {
		t.Fatalf("batch_status before maintenance = %q, want discovering", statusBefore)
	}

	var intakeFeature hubmaintenance.Feature
	var found bool
	for _, f := range service.SharedMaintenanceFeatures() {
		if f.Name == "github-intake" {
			intakeFeature = f
			found = true
			break
		}
	}
	if !found {
		t.Fatal("SharedMaintenanceFeatures missing github-intake")
	}
	tenant := service.MaintenanceTenant()
	budget := hubmaintenance.Budget{Items: 10, Bytes: 64 << 20}
	outcome, err := service.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, intakeFeature)
	if err != nil {
		t.Fatalf("RunSharedMaintenanceStep(github-intake): %v", err)
	}
	if !outcome.Progress {
		t.Fatalf("github-intake outcome = %+v, want Progress=true", outcome)
	}

	var statusAfter string
	if err := admin.QueryRowContext(t.Context(), `SELECT batch_status FROM public.onboarding_issue_intake WHERE organization_id=$1 AND project_id=$2`, orgID, projectID).Scan(&statusAfter); err != nil {
		t.Fatalf("read batch_status after maintenance: %v", err)
	}
	if statusAfter != "preview" {
		t.Fatalf("batch_status after github-intake = %q, want preview (discovery completed)", statusAfter)
	}
	if calls := graphqlCalls.Load(); calls < 1 {
		t.Fatalf("GitHub GraphQL discovery calls = %d, want >= 1", calls)
	}
}

type cliMemoryDetailStore struct {
	mu    sync.Mutex
	items map[string][]byte
}

func (s *cliMemoryDetailStore) StoreDetail(_ context.Context, organization string, content []byte) (attachment.ArchiveReference, error) {
	ref, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(content))
	if err != nil {
		return ref, err
	}
	s.mu.Lock()
	if s.items == nil {
		s.items = make(map[string][]byte)
	}
	s.items[ref.Key] = bytes.Clone(content)
	s.mu.Unlock()
	return ref, nil
}

func (s *cliMemoryDetailStore) ReadDetail(_ context.Context, _ string, ref attachment.ArchiveReference) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.items[ref.Key]
	if !ok {
		return nil, errors.New("not found")
	}
	return append([]byte(nil), data...), nil
}
