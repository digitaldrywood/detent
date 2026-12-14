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
	"io"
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

	signedRequestOn := func(target *hubserver.Service, method, path string, body any) *httptest.ResponseRecorder {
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
		target.Handler().ServeHTTP(rec, req)
		return rec
	}
	signedRequest := func(method, path string, body any) *httptest.ResponseRecorder {
		return signedRequestOn(service, method, path, body)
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

	// Corrupt the legacy tenant.yaml after initial import and reopen the tenant;
	// OpenTenant must consult PostgreSQL first and ignore the malformed legacy file.
	if err := os.WriteFile(filepath.Join(tenantDir, "tenant.yaml"), []byte(":::not valid yaml [[\n"), 0o600); err != nil {
		t.Fatalf("corrupt legacy tenant.yaml: %v", err)
	}
	malformedRaw, err := tenantConfiguration(cfgFile)(spec)
	if err != nil {
		t.Fatalf("tenantConfiguration with malformed legacy file: %v", err)
	}
	malformedBuilt, err := sharedHubTenantConfig(func(name string) string { return envValues[name] })(malformedRaw, spec)
	if err != nil {
		t.Fatalf("sharedHubTenantConfig with malformed legacy file: %v", err)
	}
	malformedService, err := rt.OpenTenant(t.Context(), tracker.OrganizationID(orgID), malformedBuilt)
	if err != nil {
		t.Fatalf("OpenTenant with malformed legacy tenant.yaml after import: %v", err)
	}
	t.Cleanup(func() {
		if err := malformedService.Close(); err != nil {
			t.Errorf("close malformed-legacy tenant service: %v", err)
		}
	})
	malformedRec := signedRequestOn(malformedService, http.MethodPost, "/internal/v1/keys/call", map[string]any{
		"name":          "list_workspaces",
		"connection_id": "conn_example",
		"arguments": map[string]any{
			"project_id": projectID,
		},
	})
	if malformedRec.Code != http.StatusOK || !strings.Contains(malformedRec.Body.String(), `"workspaces"`) {
		t.Fatalf("reopened list_workspaces with malformed legacy tenant.yaml status = %d body = %s, want 200 with workspaces", malformedRec.Code, malformedRec.Body.String())
	}

	// Remove the legacy tenant.yaml and reopen the tenant; PostgreSQL-persisted
	// workspace policy must preserve the organization's workspace settings.
	if err := os.Remove(filepath.Join(tenantDir, "tenant.yaml")); err != nil {
		t.Fatalf("remove legacy tenant.yaml: %v", err)
	}
	reopenedRaw, err := tenantConfiguration(cfgFile)(spec)
	if err != nil {
		t.Fatalf("tenantConfiguration without legacy file: %v", err)
	}
	reopenedBuilt, err := sharedHubTenantConfig(func(name string) string { return envValues[name] })(reopenedRaw, spec)
	if err != nil {
		t.Fatalf("sharedHubTenantConfig without legacy file: %v", err)
	}
	if reopenedBuilt.Workspace != nil {
		t.Fatalf("expected file-derived Workspace to be nil after removing tenant.yaml, got %+v", reopenedBuilt.Workspace)
	}
	reopenedService, err := rt.OpenTenant(t.Context(), tracker.OrganizationID(orgID), reopenedBuilt)
	if err != nil {
		t.Fatalf("OpenTenant after removing legacy tenant.yaml: %v", err)
	}
	t.Cleanup(func() {
		if err := reopenedService.Close(); err != nil {
			t.Errorf("close reopened tenant service: %v", err)
		}
	})
	var storedEnabled bool
	var storedPersonMaxOpen int
	var storedIdleTimeoutNS int64
	if err := admin.QueryRowContext(t.Context(), `SELECT enabled, person_max_open, idle_timeout_ns FROM organization_workspace_policies WHERE organization_id=$1`, orgID).Scan(&storedEnabled, &storedPersonMaxOpen, &storedIdleTimeoutNS); err != nil {
		t.Fatalf("read persisted workspace policy: %v", err)
	}
	if !storedEnabled || storedPersonMaxOpen != 3 || storedIdleTimeoutNS != int64(15*time.Minute) {
		t.Fatalf("persisted workspace policy = enabled:%v person_max_open:%d idle_timeout_ns:%d, want true/3/%d", storedEnabled, storedPersonMaxOpen, storedIdleTimeoutNS, int64(15*time.Minute))
	}
	reopenedRec := signedRequestOn(reopenedService, http.MethodPost, "/internal/v1/keys/call", map[string]any{
		"name":          "list_workspaces",
		"connection_id": "conn_example",
		"arguments": map[string]any{
			"project_id": projectID,
		},
	})
	if reopenedRec.Code != http.StatusOK || !strings.Contains(reopenedRec.Body.String(), `"workspaces"`) {
		t.Fatalf("reopened list_workspaces status = %d body = %s, want 200 with workspaces after legacy tenant.yaml removal", reopenedRec.Code, reopenedRec.Body.String())
	}

	// Verify an organization whose legacy tenant.yaml has workspaces disabled persists
	// that disabled state in PostgreSQL and survives a malformed legacy file on reopen.
	const (
		disabledOrgID      = "org_disabled_ws"
		disabledProviderID = "workos_org_disabled_ws"
	)
	if _, err := admin.ExecContext(t.Context(),
		`INSERT INTO platform.organizations(id,provider_id,name,state,endpoint,generation,created_at,updated_at) VALUES($1,$2,'disabled-ws','ready','shared:in-process',$3,$4,$4)`,
		disabledOrgID, disabledProviderID, generation, now,
	); err != nil {
		t.Fatalf("register disabled organization: %v", err)
	}
	disabledTenantDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(disabledTenantDir, "tenant.yaml"), []byte("organization_id: org_disabled_ws\nworkos_organization_id: workos_org_disabled_ws\nworkspaces:\n  enabled: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	disabledSpec := cloudentry.TenantSpec{
		Organization: cloudentry.Organization{
			ID:         disabledOrgID,
			Slug:       "disabled-ws",
			ProviderID: disabledProviderID,
			Name:       "Disabled WS",
			State:      "ready",
			Generation: generation,
			Managed:    true,
		},
		Directory:  disabledTenantDir,
		PublicURL:  cfgFile.PublicURL,
		Issuer:     cfgFile.Assertion.Issuer,
		PublicKey:  base64.StdEncoding.EncodeToString(pub),
		RunDetails: &cliMemoryDetailStore{},
	}
	disabledRaw, err := tenantConfiguration(cfgFile)(disabledSpec)
	if err != nil {
		t.Fatalf("tenantConfiguration disabled org: %v", err)
	}
	disabledBuilt, err := sharedHubTenantConfig(func(name string) string { return envValues[name] })(disabledRaw, disabledSpec)
	if err != nil {
		t.Fatalf("sharedHubTenantConfig disabled org: %v", err)
	}
	if err := rt.ProvisionTenant(t.Context(), tracker.OrganizationID(disabledOrgID), "Disabled WS", "disabled-ws", disabledBuilt); err != nil {
		t.Fatalf("ProvisionTenant disabled org: %v", err)
	}
	// Delete the row seeded by ProvisionTenant to also exercise OpenTenant's cold-open import path.
	if _, err := admin.ExecContext(t.Context(), `DELETE FROM organization_workspace_policies WHERE organization_id=$1`, disabledOrgID); err != nil {
		t.Fatalf("delete provisioned disabled policy row: %v", err)
	}
	disabledSvc, err := rt.OpenTenant(t.Context(), tracker.OrganizationID(disabledOrgID), disabledBuilt)
	if err != nil {
		t.Fatalf("OpenTenant disabled org: %v", err)
	}
	if err := disabledSvc.Close(); err != nil {
		t.Fatalf("close disabled org service: %v", err)
	}
	var disabledStored bool
	if err := admin.QueryRowContext(t.Context(), `SELECT enabled FROM organization_workspace_policies WHERE organization_id=$1`, disabledOrgID).Scan(&disabledStored); err != nil {
		t.Fatalf("read persisted disabled workspace policy: %v", err)
	}
	if disabledStored {
		t.Fatal("persisted disabled workspace policy enabled = true, want false")
	}
	if err := os.WriteFile(filepath.Join(disabledTenantDir, "tenant.yaml"), []byte(":::not valid yaml [[\n"), 0o600); err != nil {
		t.Fatalf("corrupt disabled org tenant.yaml: %v", err)
	}
	disabledReopenRaw, err := tenantConfiguration(cfgFile)(disabledSpec)
	if err != nil {
		t.Fatalf("tenantConfiguration disabled org with malformed legacy file: %v", err)
	}
	disabledReopenBuilt, err := sharedHubTenantConfig(func(name string) string { return envValues[name] })(disabledReopenRaw, disabledSpec)
	if err != nil {
		t.Fatalf("sharedHubTenantConfig disabled org with malformed legacy file: %v", err)
	}
	disabledReopenSvc, err := rt.OpenTenant(t.Context(), tracker.OrganizationID(disabledOrgID), disabledReopenBuilt)
	if err != nil {
		t.Fatalf("OpenTenant disabled org with malformed legacy tenant.yaml after import: %v", err)
	}
	if err := disabledReopenSvc.Close(); err != nil {
		t.Fatalf("close reopened disabled org service: %v", err)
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

	signedRequestOn := func(target *hubserver.Service, method, path string, body any) *httptest.ResponseRecorder {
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
		target.Handler().ServeHTTP(rec, req)
		return rec
	}
	signedRequest := func(method, path string, body any) *httptest.ResponseRecorder {
		return signedRequestOn(service, method, path, body)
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

func TestSharedHubServesExistingOrganizationsWithoutAllocation(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Postgres shared Hub without allocation test in -short mode")
	}

	admin := clihangHubTemplate.Database(t)
	var dbName, address, directory string
	var port uint16
	if err := admin.QueryRowContext(t.Context(), `SELECT current_database(), current_setting('port')::integer,
		COALESCE(host(inet_server_addr()), current_setting('unix_socket_directories')), current_setting('data_directory')`).Scan(
		&dbName, &port, &address, &directory); err != nil {
		t.Fatal(err)
	}
	host := address
	if address == "." {
		host = directory
	}

	makeRole := func(prefix, roleGroup string) pgtransport.Connection {
		t.Helper()
		conn := pgtransport.Connection{
			Host:     host,
			Port:     port,
			Database: dbName,
			User:     prefix + strings.ReplaceAll(uuid.NewString(), "-", ""),
			Password: uuid.NewString(),
			SSLMode:  "disable",
		}
		role := pgx.Identifier{conn.User}.Sanitize()
		if _, err := admin.ExecContext(t.Context(), "CREATE ROLE "+role+" LOGIN PASSWORD "+pgtransport.QuoteLiteral(conn.Password)+" IN ROLE "+roleGroup); err != nil {
			t.Fatalf("create role %s: %v", roleGroup, err)
		}
		return conn
	}

	platformConn := makeRole("shared_plat_", "detent_platform_v2")
	runtimeConn := makeRole("shared_rt_", "detent_runtime_v2")
	if _, err := admin.ExecContext(t.Context(), "ALTER DATABASE "+pgx.Identifier{dbName}.Sanitize()+" CONNECTION LIMIT 12"); err != nil {
		t.Fatal(err)
	}
	platformPoolCfg, err := platformConn.PoolConfig()
	if err != nil {
		t.Fatal(err)
	}

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	assertionKey := base64.StdEncoding.EncodeToString(priv.Seed())
	secretKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32))

	stateDir := t.TempDir()
	configPath := filepath.Join(stateDir, "cloud.yaml")
	cloudYAML := fmt.Sprintf(`storage:
  backend: postgres
  postgres_dsn_env: PLATFORM_POSTGRES_DSN
  max_connections: 3
  serving_connections: 1
  background_connections: 1
tenant_postgres:
  host: %s
  port: %d
  database: %s
  user: %s
  password_env: TENANT_DATABASE_PASSWORD
  sslmode: disable
  max_connections: 3
  serving_connections: 1
  background_connections: 1
public_url: https://hub.example.test
listen: 127.0.0.1:8017
state_directory: %s
platform:
  bootstrap_admin_email: operator@example.test
assertion:
  issuer: detent-cloud
workos:
  client_id: client_example
attachments:
  endpoint: https://storage.example.test
  bucket: example-bucket
  region: us-east-1
`, host, port, dbName, runtimeConn.User, stateDir)
	if err := os.WriteFile(configPath, []byte(cloudYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"PLATFORM_POSTGRES_DSN":                platformPoolCfg.ConnString(),
		"TENANT_DATABASE_PASSWORD":             runtimeConn.Password,
		"WORKOS_API_KEY":                       "sk_test",
		"DETENT_CLOUD_ASSERTION_KEY":           assertionKey,
		"DETENT_HUB_SECRET_KEYS":               fmt.Sprintf(`{"1":%q}`, secretKey),
		"DETENT_HUB_SECRET_KEY_VERSION":        "1",
		"DETENT_ATTACHMENTS_ACCESS_KEY_ID":     "access_example",
		"DETENT_ATTACHMENTS_SECRET_ACCESS_KEY": "secret_example",
	}
	lookupEnv := func(name string) string { return env[name] }

	cfg, err := readCloudConfig(configPath, lookupEnv)
	if err != nil {
		t.Fatalf("readCloudConfig without allocation: %v", err)
	}
	if cfg.Allocation != nil {
		t.Fatalf("expected Allocation to be nil when omitted, got %+v", cfg.Allocation)
	}
	if cfg.SharedHub == nil {
		t.Fatal("expected SharedHub to be configured when tenant_postgres is set and allocation is omitted")
	}
	attachmentTransport := newCLIMemoryAttachmentTransport()
	cfg.AttachmentTransport = attachmentTransport
	seedStorage, err := attachment.NewStorage(t.Context(), *cfg.Attachments, attachmentTransport)
	if err != nil {
		t.Fatalf("seed attachment.NewStorage: %v", err)
	}
	seedArchives, ok := seedStorage.(attachment.ArchiveStorage)
	if !ok {
		t.Fatal("seed attachment storage does not implement ArchiveStorage")
	}
	seedDetails := cliArchiveDetailStore{storage: seedArchives}

	now := time.Now().UTC().Truncate(time.Second)
	type orgFixture struct {
		id          string
		slug        string
		providerID  string
		name        string
		projectID   string
		projectName string
		token       string
	}
	orgs := []orgFixture{
		{id: "org_alpha", slug: "alpha", providerID: "porg_alpha", name: "Alpha", projectID: "prj_alpha", projectName: "alpha-project"},
		{id: "org_beta", slug: "beta", providerID: "porg_beta", name: "Beta", projectID: "prj_beta", projectName: "beta-project"},
	}

	rt, err := hubserver.OpenHostedRuntime(t.Context(), cfg.SharedHub.Postgres)
	if err != nil {
		t.Fatalf("OpenHostedRuntime for seeding: %v", err)
	}
	for i := range orgs {
		org := &orgs[i]
		// Pre-seed existing ready organizations with legacy Unix socket endpoints (no listeners exist).
		if _, err := admin.ExecContext(t.Context(),
			`INSERT INTO platform.organizations(id,slug,provider_id,name,state,endpoint,generation,managed,created_at,updated_at) VALUES($1,$2,$3,$4,'ready',$5,1,true,$6,$6)`,
			org.id, org.slug, org.providerID, org.name, "unix:/nonexistent/no-listener-"+org.id+".sock", now,
		); err != nil {
			t.Fatalf("seed organization %s: %v", org.id, err)
		}
		spec := cloudentry.TenantSpec{
			Organization: cloudentry.Organization{
				ID: org.id, Slug: org.slug, ProviderID: org.providerID, Name: org.name, State: "ready", Generation: 1,
			},
			PublicURL:       cfg.PublicURL,
			Issuer:          cfg.Issuer,
			PublicKey:       cloudassert.PublicKeyOf(cfg.SigningKey),
			ArchiveContents: attachment.ArchiveContents{Storage: seedArchives},
			RunDetails:      seedDetails,
		}
		raw, err := cfg.SharedHub.Configure(spec)
		if err != nil {
			t.Fatalf("configure %s: %v", org.id, err)
		}
		hubCfg, err := cfg.SharedHub.TenantConfig(raw, spec)
		if err != nil {
			t.Fatalf("tenant config %s: %v", org.id, err)
		}
		if err := rt.ProvisionTenant(t.Context(), tracker.OrganizationID(org.id), org.name, org.slug, hubCfg); err != nil {
			t.Fatalf("provision %s: %v", org.id, err)
		}
		principalID := "tok_owner_" + org.slug
		userID := "usr_owner_" + org.slug
		if _, err := admin.ExecContext(t.Context(),
			`INSERT INTO public.api_tokens(organization_id,id,name,token_hash,token_fingerprint,scope,native_only,operator_project_access,hosted_user_id,hosted_membership_id,key_kind,created_at,updated_at) VALUES($1,$2,'Owner',$3,'','admin',false,'all','','','service',$4,$4)`,
			org.id, principalID, apikey.HashToken("owner-token-"+org.slug), now,
		); err != nil {
			t.Fatalf("seed api_token %s: %v", org.id, err)
		}
		if _, err := admin.ExecContext(t.Context(),
			`INSERT INTO public.hosted_members(organization_id,user_id,email,membership_id,role,active,principal_id,notify_issues,created_at,updated_at) VALUES($1,$2,$3,$4,'owner',true,$5,true,$6,$6)`,
			org.id, userID, org.slug+"@example.test", "om_"+org.slug, principalID, now,
		); err != nil {
			t.Fatalf("seed hosted_member %s: %v", org.id, err)
		}
		tenantSvc, err := rt.OpenTenant(t.Context(), tracker.OrganizationID(org.id), hubCfg)
		if err != nil {
			t.Fatalf("OpenTenant %s: %v", org.id, err)
		}
		rawBody, err := json.Marshal(map[string]any{
			"name":          "create_hosted_project",
			"connection_id": "conn_" + org.slug,
			"arguments": map[string]any{
				"request_id": "create-proj-" + org.slug,
				"input": map[string]any{
					"name":         org.projectName,
					"grant_access": true,
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		claimID, err := cloudassert.NewID()
		if err != nil {
			t.Fatal(err)
		}
		issued := time.Now().UTC()
		assertion, err := cloudassert.Sign(priv, cloudassert.Claims{
			Issuer:               cfg.Issuer,
			Audience:             org.id,
			ProviderOrganization: org.providerID,
			Subject:              userID,
			Role:                 "owner",
			Generation:           1,
			Kind:                 cloudassert.KindKey,
			Method:               http.MethodPost,
			Path:                 "/internal/v1/keys/call",
			BodyDigest:           cloudassert.BodyDigest(rawBody),
			IssuedAt:             issued,
			ExpiresAt:            issued.Add(30 * time.Second),
			ID:                   claimID,
			Key: &apikey.KeyAuthority{
				ID:                "key_owner_" + org.slug,
				CredentialBinding: strings.Repeat("b", 64),
				Kind:              "personal",
				Permission:        apikey.ScopeAdmin,
				ProjectContext:    apikey.ProjectContext{Access: "all"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		seedReq := httptest.NewRequest(http.MethodPost, "/internal/v1/keys/call", bytes.NewReader(rawBody))
		seedReq.Header.Set("Content-Type", "application/json")
		seedReq.Header.Set(cloudassert.Header, assertion)
		seedRec := httptest.NewRecorder()
		tenantSvc.Handler().ServeHTTP(seedRec, seedReq)
		_ = tenantSvc.Close()
		if seedRec.Code != http.StatusOK {
			t.Fatalf("seed project for %s = %d body=%s", org.id, seedRec.Code, seedRec.Body.String())
		}
		if err := admin.QueryRowContext(t.Context(), `SELECT id FROM public.projects WHERE organization_id=$1 ORDER BY created_at DESC LIMIT 1`, org.id).Scan(&org.projectID); err != nil {
			t.Fatalf("lookup seeded project %s: %v", org.id, err)
		}
		token, err := apikey.GenerateToken()
		if err != nil {
			t.Fatal(err)
		}
		org.token = token
		keyID := "key_" + org.slug
		if _, err := admin.ExecContext(t.Context(),
			`INSERT INTO platform.access_keys(id,token_hash,name,kind,owner_subject,owner_email,permission,access_context,service_organization_id,created_at) VALUES($1,$2,$3,'service',$4,$5,'write','selected',$6,$7)`,
			keyID, apikey.HashToken(token), org.name+" Service", "svc_"+org.slug, org.slug+"@example.test", org.id, now,
		); err != nil {
			t.Fatalf("insert service key %s: %v", org.id, err)
		}
		if _, err := admin.ExecContext(t.Context(),
			`INSERT INTO platform.access_key_organizations(organization_id,key_id,project_access,selected) VALUES($1,$2,'all',true)`,
			org.id, keyID,
		); err != nil {
			t.Fatalf("insert service key org %s: %v", org.id, err)
		}
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("close seeding HostedRuntime: %v", err)
	}

	service, err := cloudentry.Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("cloudentry.Open without allocation: %v", err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Errorf("close cloudentry service: %v", err)
		}
	})

	for _, org := range orgs {
		req := httptest.NewRequest(http.MethodGet, "https://hub.example.test/api/v2/organizations/"+org.id+"/projects/"+org.projectID, nil)
		req.Header.Set("Authorization", "Bearer "+org.token)
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		service.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET project for %s without allocation = %d body=%s", org.id, rec.Code, rec.Body.String())
		}
		var project struct {
			ID   string `json:"project_id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &project); err != nil {
			t.Fatalf("decode project for %s: %v (%s)", org.id, err, rec.Body.String())
		}
		if project.ID != org.projectID || project.Name != org.projectName {
			t.Fatalf("project for %s = %+v, want {ID:%s Name:%s}", org.id, project, org.projectID, org.projectName)
		}
	}

	// Cross-organization request with alpha's key against beta's project is refused.
	crossReq := httptest.NewRequest(http.MethodGet, "https://hub.example.test/api/v2/organizations/org_beta/projects/"+orgs[1].projectID, nil)
	crossReq.Header.Set("Authorization", "Bearer "+orgs[0].token)
	crossReq.Header.Set("Accept", "application/json")
	crossRec := httptest.NewRecorder()
	service.Handler().ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusForbidden && crossRec.Code != http.StatusUnauthorized {
		t.Fatalf("cross-organization GET = %d body=%s, want 401 or 403", crossRec.Code, crossRec.Body.String())
	}
}

type cliArchiveDetailStore struct {
	storage attachment.ArchiveStorage
}

func (s cliArchiveDetailStore) StoreDetail(ctx context.Context, organization string, content []byte) (attachment.ArchiveReference, error) {
	ref, compressed, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(content))
	if err != nil {
		return ref, err
	}
	if err := s.storage.PutArchive(ctx, ref, compressed); err != nil {
		return ref, err
	}
	if err := attachment.StoreArchive(ctx, s.storage, organization, ref, compressed); err != nil {
		return ref, err
	}
	return ref, nil
}

func (s cliArchiveDetailStore) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	return attachment.ReadArchive(ctx, s.storage, organization, ref)
}

type cliMemoryAttachmentTransport struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newCLIMemoryAttachmentTransport() *cliMemoryAttachmentTransport {
	return &cliMemoryAttachmentTransport{objects: make(map[string][]byte)}
}

func (t *cliMemoryAttachmentTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Authorization") == "" {
		return &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	key := r.URL.Path
	switch r.Method {
	case http.MethodPut:
		var body []byte
		if r.Body != nil {
			var err error
			body, err = io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
		}
		t.objects[key] = body
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
	case http.MethodGet:
		data, ok := t.objects[key]
		if !ok {
			return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data)), Request: r}, nil
	case http.MethodDelete:
		delete(t.objects, key)
		return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
	default:
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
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
