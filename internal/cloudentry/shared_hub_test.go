package cloudentry

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/cloudentry/internal/harness"
	"github.com/digitaldrywood/detent/internal/cloudentry/platformstore"
	"github.com/digitaldrywood/detent/internal/httpratelimit"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func sharedHubTestPlans() *hostedplans.HostedPlansConfig {
	return &hostedplans.HostedPlansConfig{
		Base:              hostedplans.PlanReference{ID: "free", Version: 1},
		WindowSeconds:     3600,
		RetentionWindows:  24,
		ConnectedSeconds:  90,
		InvitationSeconds: 86400,
		Plans: []hostedplans.HostedPlan{
			{PlanReference: hostedplans.PlanReference{ID: "free", Version: 1}, Features: []string{"collaboration", "native_execution"}, Allowances: map[string]int64{"projects": 5, "api_mutations": 100, "collaboration_bytes": 1 << 20, "unarchived_issues": 100, "history_records": 1000, "ingested_events": 1000}},
		},
	}
}

func sharedHubTestKeyring(t *testing.T) *hubsecrets.Keyring {
	t.Helper()
	keys, err := hubsecrets.FromEnvironment(func(name string) string {
		switch name {
		case "DETENT_HUB_SECRET_KEYS":
			return `{"1":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="}`
		case "DETENT_HUB_SECRET_KEY_VERSION":
			return "1"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func seedSharedOrganization(t *testing.T, service *Service, provider *fakeProvider, rt *hubserver.HostedRuntime, keys *hubsecrets.Keyring, orgID, slug, name, userID, email, projectName string) *browser {
	t.Helper()
	providerID := "p" + orgID
	org := Organization{
		ID:         orgID,
		Slug:       slug,
		ProviderID: providerID,
		Name:       name,
		State:      "ready",
		Endpoint:   "unix:/unused/" + orgID + ".sock",
		Generation: 1,
		Managed:    true,
	}
	if _, err := service.Registry().Register(t.Context(), org); err != nil {
		t.Fatalf("register %s: %v", orgID, err)
	}
	provider.Member(userID, providerID, "owner")
	provider.Users[userID] = email
	pubKey := service.config.SigningKey.Public().(ed25519.PublicKey)
	hosted := &hostedplans.HostedConfig{
		OrganizationID:       orgID,
		WorkOSOrganizationID: providerID,
		PublicURL:            service.config.PublicURL,
		Provider:             provider,
		Plans:                sharedHubTestPlans(),
		SharedEntry: &hostedplans.HostedSharedEntry{
			Issuer:     service.config.Issuer,
			PublicKeys: []ed25519.PublicKey{pubKey},
			Generation: 1,
		},
	}
	cfg := hubserver.Config{
		Hosted:     hosted,
		SecretKeys: keys,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if err := rt.ProvisionTenant(t.Context(), tracker.OrganizationID(orgID), name, slug, cfg); err != nil {
		t.Fatalf("provision %s: %v", orgID, err)
	}
	status, err := service.serviceRequest(t.Context(), org, "/internal/v1/owner/bootstrap", map[string]string{"organization_name": name}, func(claims *cloudassert.Claims) {
		claims.Subject = userID
		claims.Email = email
	})
	if err != nil || status != http.StatusNoContent {
		t.Fatalf("bootstrap owner %s: status=%d err=%v", orgID, status, err)
	}
	client := newBrowser(t, service.Handler())
	client.Login("/organizations/"+orgID, userID+":"+providerID)
	resp, page := client.Get("/organizations/" + orgID + "/app/bootstrap")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /organizations/%s/app/bootstrap = %d: %s", orgID, resp.StatusCode, page)
	}
	csrf := csrfFrom(t, page)
	created := attachmentRequest(t, client, http.MethodPost, "/api/v2/organizations/"+orgID+"/projects", harness.JSONBody(t, map[string]any{"name": projectName, "grant_access": true, "idempotency_key": projectName}), map[string]string{
		"Content-Type": "application/json",
		"X-CSRF-Token": csrf,
	})
	if created.Code != http.StatusCreated {
		t.Fatalf("create project for %s = %d: %s", orgID, created.Code, created.Body.String())
	}
	return client
}

func TestSharedHubServesMultipleOrganizationsOnOnePool(t *testing.T) {
	admin := requiredSharedPostgresDatabase(t)
	platformConn := createPostgresRoleConnection(t, admin, postgres.PlatformRoleName)
	runtimeConn := createPostgresRoleConnection(t, admin, postgres.RuntimeRoleName)
	platformPoolCfg, err := platformConn.PoolConfig()
	if err != nil {
		t.Fatal(err)
	}
	objects := newSpacesFixture(t, false)
	keys := sharedHubTestKeyring(t)
	provider := newFakeProvider()
	var logs lockedBuffer
	cfg := secretEntryConfig(t, &logs)
	cfg.Transport = nil
	cfg.Provider = provider
	cfg.Now = time.Now
	cfg.Storage = StorageConfig{
		Backend:     "postgres",
		PostgresDSN: platformPoolCfg.ConnString(),
		Pool:        platformstore.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
	}
	attachments := objects.Config()
	attachments.Endpoint = "https://storage.example.test"
	cfg.Attachments, cfg.AttachmentTransport = &attachments, objects.Transport
	cfg.Allocation = &AllocationConfig{MaxConcurrent: 2, RetryLimit: 3}
	pubKey := cfg.SigningKey.Public().(ed25519.PublicKey)
	cfg.SharedHub = &SharedHubConfig{
		runMaintenance: func(_ *hubmaintenance.Scheduler, ctx context.Context, _ func(error)) error {
			<-ctx.Done()
			return ctx.Err()
		},
		Postgres: postgres.Config{
			Connection: runtimeConn,
			Pool:       postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
		},
		Configure: func(spec TenantSpec) ([]byte, error) {
			return []byte(spec.Organization.ID), nil
		},
		TenantConfig: func(_ []byte, spec TenantSpec) (hubserver.Config, error) {
			return hubserver.Config{
				Hosted: &hostedplans.HostedConfig{
					OrganizationID:       spec.Organization.ID,
					WorkOSOrganizationID: spec.Organization.ProviderID,
					PublicURL:            spec.PublicURL,
					Provider:             provider,
					Plans:                sharedHubTestPlans(),
					SharedEntry: &hostedplans.HostedSharedEntry{
						Issuer:     spec.Issuer,
						PublicKeys: []ed25519.PublicKey{pubKey},
						Generation: spec.Organization.Generation,
						ResolveKey: spec.ResolveKey,
					},
				},
				SecretKeys:    keys,
				Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
				Content:       spec.Content,
				RunDetails:    spec.RunDetails,
				Icons:         spec.Icons,
				ArchiveReader: spec.ReadArchive,
			}, nil
		},
	}
	service, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Open shared Hub entry: %v", err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Errorf("close shared Hub entry: %v", err)
		}
	})

	service.loginStartLimiter = httpratelimit.New(loginStartRatePerMinute, 64)

	alphaClient := seedSharedOrganization(t, service, provider, service.sharedHub.runtime, keys, "org_alpha", "alpha", "Alpha", "user_alpha", "alpha@example.test", "alpha-project")
	betaClient := seedSharedOrganization(t, service, provider, service.sharedHub.runtime, keys, "org_beta", "beta", "Beta", "user_beta", "beta@example.test", "beta-project")

	readProjects := func(client *browser, orgID string) []string {
		t.Helper()
		resp := client.Do(http.MethodGet, "/api/v2/organizations/"+orgID+"/projects", nil, map[string]string{"Accept": "application/json"})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET projects for %s = %d: %s", orgID, resp.StatusCode, resp.Body)
		}
		var projects []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal([]byte(resp.Body), &projects); err != nil {
			t.Fatalf("decode projects for %s: %v (%s)", orgID, err, resp.Body)
		}
		names := make([]string, 0, len(projects))
		for _, p := range projects {
			names = append(names, p.Name)
		}
		return names
	}

	// 1. Interleaved requests for two organizations on one shared Hub and one shared pool.
	for i := range 50 {
		if names := readProjects(alphaClient, "org_alpha"); len(names) != 1 || names[0] != "alpha-project" {
			t.Fatalf("iter %d org_alpha projects = %v, want [alpha-project]", i, names)
		}
		if names := readProjects(betaClient, "org_beta"); len(names) != 1 || names[0] != "beta-project" {
			t.Fatalf("iter %d org_beta projects = %v, want [beta-project]", i, names)
		}
	}
	twoOrgConns := service.SharedHubPoolStats().TotalConns()
	if twoOrgConns < 1 || twoOrgConns > 4 {
		t.Fatalf("two-org pool TotalConns = %d, want 1..4", twoOrgConns)
	}

	// 2. Authorization refusal: user_alpha cannot access org_beta.
	refused := alphaClient.Do(http.MethodGet, "/api/v2/organizations/org_beta/projects", nil, map[string]string{"Accept": "application/json"})
	if refused.StatusCode != http.StatusForbidden && refused.StatusCode != http.StatusNotFound && refused.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cross-org access status = %d, want 401/403/404; body=%s", refused.StatusCode, refused.Body)
	}
	if strings.Contains(refused.Body, "beta-project") {
		t.Fatalf("cross-org refusal leaked tenant data: %s", refused.Body)
	}

	// 3. Stopping org_alpha leaves org_beta serving on the same shared pool.
	if err := service.sharedHub.Stop("org_alpha"); err != nil {
		t.Fatalf("Stop(org_alpha): %v", err)
	}
	if names := readProjects(betaClient, "org_beta"); len(names) != 1 || names[0] != "beta-project" {
		t.Fatalf("org_beta after stopping org_alpha = %v, want [beta-project]", names)
	}

	// 4. Grow from 2 to 50 organizations and assert open connection count and goroutines do not grow.
	goroutinesBefore := runtime.NumGoroutine()
	extraOrgs := make([]string, 0, 48)
	extraClients := make([]*browser, 0, 48)
	for i := 3; i <= 50; i++ {
		orgID := fmt.Sprintf("org_scale_%02d", i)
		slug := fmt.Sprintf("scale-%02d", i)
		userID := fmt.Sprintf("user_scale_%02d", i)
		email := fmt.Sprintf("scale%02d@example.test", i)
		projName := fmt.Sprintf("scale-project-%02d", i)
		c := seedSharedOrganization(t, service, provider, service.sharedHub.runtime, keys, orgID, slug, fmt.Sprintf("Scale %02d", i), userID, email, projName)
		extraOrgs = append(extraOrgs, orgID)
		extraClients = append(extraClients, c)
	}
	for i := range 100 {
		idx := i % len(extraOrgs)
		want := fmt.Sprintf("scale-project-%02d", idx+3)
		if names := readProjects(extraClients[idx], extraOrgs[idx]); len(names) != 1 || names[0] != want {
			t.Fatalf("50-org request %d (%s) = %v, want [%s]", i, extraOrgs[idx], names, want)
		}
	}
	fiftyOrgStats := service.SharedHubPoolStats()
	if fiftyOrgStats.TotalConns() > twoOrgConns {
		t.Fatalf("pool connections grew from %d (2 orgs) to %d (50 orgs) under identical sequential load", twoOrgConns, fiftyOrgStats.TotalConns())
	}
	if fiftyOrgStats.AcquiredConns() != 0 {
		t.Fatalf("idle shared pool still holds %d acquired connections", fiftyOrgStats.AcquiredConns())
	}

	// 5. One shared scheduler runs bounded cross-tenant maintenance; idle orgs hold no goroutines or connections.
	scheduler := service.SharedHubScheduler()
	if scheduler == nil {
		t.Fatal("shared Hub scheduler is nil")
	}
	if err := scheduler.Tick(t.Context()); err != nil {
		t.Fatalf("shared scheduler Tick(): %v", err)
	}
	if acquired := service.SharedHubPoolStats().AcquiredConns(); acquired != 0 {
		t.Fatalf("post-tick pool holds %d acquired connections", acquired)
	}
	goroutinesAfter := runtime.NumGoroutine()
	if goroutinesAfter > goroutinesBefore+8 {
		t.Fatalf("goroutines grew from %d to %d across 50 organizations (expected bounded, no per-org goroutines)", goroutinesBefore, goroutinesAfter)
	}
}

func TestSharedHubPooledConnectionReuseAndGenerationFence(t *testing.T) {
	t.Parallel()
	admin := requiredSharedPostgresDatabase(t)
	platformConn := createPostgresRoleConnection(t, admin, postgres.PlatformRoleName)
	runtimeConn := createPostgresRoleConnection(t, admin, postgres.RuntimeRoleName)
	platformPoolCfg, err := platformConn.PoolConfig()
	if err != nil {
		t.Fatal(err)
	}
	objects := newSpacesFixture(t, false)
	keys := sharedHubTestKeyring(t)
	provider := newFakeProvider()
	var logs lockedBuffer
	cfg := secretEntryConfig(t, &logs)
	cfg.Transport = nil
	cfg.Provider = provider
	cfg.Now = time.Now
	cfg.Storage = StorageConfig{
		Backend:     "postgres",
		PostgresDSN: platformPoolCfg.ConnString(),
		Pool:        platformstore.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
	}
	attachments := objects.Config()
	attachments.Endpoint = "https://storage.example.test"
	cfg.Attachments, cfg.AttachmentTransport = &attachments, objects.Transport
	pubKey := cfg.SigningKey.Public().(ed25519.PublicKey)
	cfg.SharedHub = &SharedHubConfig{
		runMaintenance: func(_ *hubmaintenance.Scheduler, ctx context.Context, _ func(error)) error {
			<-ctx.Done()
			return ctx.Err()
		},
		Postgres: postgres.Config{
			Connection: runtimeConn,
			Pool:       postgres.PoolConfig{MaxConnections: 3, ServingConnections: 1, BackgroundConnections: 1},
		},
		Configure: func(spec TenantSpec) ([]byte, error) { return []byte(spec.Organization.ID), nil },
		TenantConfig: func(_ []byte, spec TenantSpec) (hubserver.Config, error) {
			return hubserver.Config{
				Hosted: &hostedplans.HostedConfig{
					OrganizationID:       spec.Organization.ID,
					WorkOSOrganizationID: spec.Organization.ProviderID,
					PublicURL:            spec.PublicURL,
					Provider:             provider,
					Plans:                sharedHubTestPlans(),
					SharedEntry: &hostedplans.HostedSharedEntry{
						Issuer:     spec.Issuer,
						PublicKeys: []ed25519.PublicKey{pubKey},
						Generation: spec.Organization.Generation,
						ResolveKey: spec.ResolveKey,
					},
				},
				SecretKeys:    keys,
				Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
				Content:       spec.Content,
				RunDetails:    spec.RunDetails,
				Icons:         spec.Icons,
				ArchiveReader: spec.ReadArchive,
			}, nil
		},
	}
	service, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("entry logs:\n%s", logs.String())
		}
	})

	seedSharedOrganization(t, service, provider, service.sharedHub.runtime, keys, "org_reuse_a", "reuse-a", "Reuse A", "user_ra", "ra@example.test", "proj-a")
	seedSharedOrganization(t, service, provider, service.sharedHub.runtime, keys, "org_reuse_b", "reuse-b", "Reuse B", "user_rb", "rb@example.test", "proj-b")

	rtCfg, err := runtimeConn.PoolConfig()
	if err != nil {
		t.Fatal(err)
	}
	rtCfg.MaxConns = 1
	pools, err := pgtransport.Open(t.Context(), rtCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pools.Close()

	viewA, err := pools.ForOrganization("org_reuse_a", 1, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	viewB, err := pools.ForOrganization("org_reuse_b", 1, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	readOrgAndPID := func(view *pgtransport.Pools, org tracker.OrganizationID) (int32, string) {
		t.Helper()
		tx, err := view.Begin(t.Context(), pgtransport.Scope{Organization: org}, pgtransport.Options{ReadOnly: true})
		if err != nil {
			t.Fatalf("Begin(%s): %v", org, err)
		}
		defer func() { _ = tx.Rollback(t.Context()) }()
		var pid int32
		var setting string
		if err := tx.QueryRow(t.Context(), "SELECT pg_backend_pid(), current_setting('detent.organization_id', true)").Scan(&pid, &setting); err != nil {
			t.Fatalf("query(%s): %v", org, err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatalf("Commit(%s): %v", org, err)
		}
		return pid, setting
	}

	pidA, boundA := readOrgAndPID(viewA, "org_reuse_a")
	pidB, boundB := readOrgAndPID(viewB, "org_reuse_b")
	if pidA != pidB {
		t.Fatalf("expected same pooled connection PID, got %d vs %d", pidA, pidB)
	}
	if boundA != "org_reuse_a" || boundB != "org_reuse_b" {
		t.Fatalf("organization bindings = %q / %q, want org_reuse_a / org_reuse_b", boundA, boundB)
	}
	if _, err := viewA.Begin(t.Context(), pgtransport.Scope{Organization: "org_reuse_b"}, pgtransport.Options{ReadOnly: true}); !errors.Is(err, pgtransport.ErrUnbound) {
		t.Fatalf("mismatched org Begin = %v, want ErrUnbound", err)
	}
	viewA.Close()
	if _, boundB2 := readOrgAndPID(viewB, "org_reuse_b"); boundB2 != "org_reuse_b" {
		t.Fatalf("viewB after viewA.Close() bound = %q, want org_reuse_b", boundB2)
	}

	txWrite, err := viewB.Begin(t.Context(), pgtransport.Scope{Organization: "org_reuse_b"}, pgtransport.Options{ReadOnly: false})
	if err != nil {
		t.Fatalf("Begin write: %v", err)
	}
	if _, err := service.registry.store.db.ExecContext(t.Context(), "UPDATE platform.organizations SET generation = 2 WHERE id = 'org_reuse_b'"); err != nil {
		t.Fatalf("advance generation: %v", err)
	}
	if err := txWrite.Commit(t.Context()); !errors.Is(err, pgtransport.ErrStaleGeneration) {
		t.Fatalf("Commit after generation change = %v, want ErrStaleGeneration", err)
	}
}

func TestSharedHubSchedulerPagesWhileServingSlotsOccupied(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Postgres shared Hub scheduler paging test in -short mode")
	}

	admin := requiredSharedPostgresDatabase(t)
	platformConn := createPostgresRoleConnection(t, admin, postgres.PlatformRoleName)
	runtimeConn := createPostgresRoleConnection(t, admin, postgres.RuntimeRoleName)
	platformPoolCfg, err := platformConn.PoolConfig()
	if err != nil {
		t.Fatal(err)
	}
	objects := newSpacesFixture(t, false)
	keys := sharedHubTestKeyring(t)
	provider := newFakeProvider()
	var logs lockedBuffer
	cfg := secretEntryConfig(t, &logs)
	cfg.Transport = nil
	cfg.Provider = provider
	cfg.Now = time.Now
	cfg.Storage = StorageConfig{
		Backend:     "postgres",
		PostgresDSN: platformPoolCfg.ConnString(),
		Pool:        platformstore.PoolConfig{MaxConnections: 3, ServingConnections: 1, BackgroundConnections: 1},
	}
	attachments := objects.Config()
	attachments.Endpoint = "https://storage.example.test"
	cfg.Attachments, cfg.AttachmentTransport = &attachments, objects.Transport
	pubKey := cfg.SigningKey.Public().(ed25519.PublicKey)
	cfg.SharedHub = &SharedHubConfig{
		runMaintenance: func(_ *hubmaintenance.Scheduler, ctx context.Context, _ func(error)) error {
			<-ctx.Done()
			return ctx.Err()
		},
		Postgres: postgres.Config{
			Connection: runtimeConn,
			Pool:       postgres.PoolConfig{MaxConnections: 3, ServingConnections: 1, BackgroundConnections: 1},
		},
		Configure: func(spec TenantSpec) ([]byte, error) { return []byte(spec.Organization.ID), nil },
		TenantConfig: func(_ []byte, spec TenantSpec) (hubserver.Config, error) {
			return hubserver.Config{
				Hosted: &hostedplans.HostedConfig{
					OrganizationID:       spec.Organization.ID,
					WorkOSOrganizationID: spec.Organization.ProviderID,
					PublicURL:            spec.PublicURL,
					Provider:             provider,
					Plans:                sharedHubTestPlans(),
					SharedEntry: &hostedplans.HostedSharedEntry{
						Issuer:     spec.Issuer,
						PublicKeys: []ed25519.PublicKey{pubKey},
						Generation: spec.Organization.Generation,
						ResolveKey: spec.ResolveKey,
					},
				},
				SecretKeys:    keys,
				Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
				Content:       spec.Content,
				RunDetails:    spec.RunDetails,
				Icons:         spec.Icons,
				ArchiveReader: spec.ReadArchive,
			}, nil
		},
	}
	service, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	clientA := seedSharedOrganization(t, service, provider, service.sharedHub.runtime, keys, "org_page_a", "page-a", "Page A", "user_pa", "pa@example.test", "proj-a")
	clientB := seedSharedOrganization(t, service, provider, service.sharedHub.runtime, keys, "org_page_b", "page-b", "Page B", "user_pb", "pb@example.test", "proj-b")

	var projectA, projectB string
	if err := admin.QueryRowContext(t.Context(), `SELECT id FROM public.projects WHERE organization_id = $1`, "org_page_a").Scan(&projectA); err != nil {
		t.Fatalf("lookup org_page_a project: %v", err)
	}
	if err := admin.QueryRowContext(t.Context(), `SELECT id FROM public.projects WHERE organization_id = $1`, "org_page_b").Scan(&projectB); err != nil {
		t.Fatalf("lookup org_page_b project: %v", err)
	}
	_, pageB := clientB.Get("/organizations/org_page_b/app/bootstrap")
	createdB := attachmentRequest(t, clientB, http.MethodPost, "/api/v2/organizations/org_page_b/projects/"+projectB+"/work-items", harness.JSONBody(t, map[string]any{
		"title":           "Uncached maintenance under saturation",
		"body":            "Body",
		"state":           "Backlog",
		"idempotency_key": "sat-b-1",
	}), map[string]string{
		"Content-Type": "application/json",
		"X-CSRF-Token": csrfFrom(t, pageB),
	})
	if createdB.Code != http.StatusOK && createdB.Code != http.StatusCreated {
		t.Fatalf("create work item for org_page_b = %d: %s", createdB.Code, createdB.Body.String())
	}
	var projectedBefore int
	if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM public.native_board_items WHERE organization_id = $1`, "org_page_b").Scan(&projectedBefore); err != nil {
		t.Fatalf("count org_page_b board items before maintenance: %v", err)
	}
	if projectedBefore != 0 {
		t.Fatalf("org_page_b board items before maintenance = %d, want 0", projectedBefore)
	}
	if err := service.sharedHub.Stop("org_page_b"); err != nil {
		t.Fatalf("evict org_page_b from sharedHub cache: %v", err)
	}
	service.sharedHub.mu.Lock()
	_, stillCached := service.sharedHub.tenants["org_page_b"]
	service.sharedHub.mu.Unlock()
	if stillCached {
		t.Fatal("org_page_b remained cached after Stop")
	}

	// Occupy the sole runtime serving slot by blocking a serving write for org_page_a on a row lock.
	_, pageA := clientA.Get("/organizations/org_page_a/app/bootstrap")
	csrfA := csrfFrom(t, pageA)
	lockTx, err := admin.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("begin admin lock tx: %v", err)
	}
	var lockedProject string
	if err := lockTx.QueryRowContext(t.Context(), `SELECT id FROM public.projects WHERE organization_id = $1 AND id = $2 FOR UPDATE`, "org_page_a", projectA).Scan(&lockedProject); err != nil {
		_ = lockTx.Rollback()
		t.Fatalf("lock org_page_a project row: %v", err)
	}
	blockedDone := make(chan struct{})
	var blockedRec *httptest.ResponseRecorder
	var releaseLockOnce sync.Once
	releaseLock := func() {
		releaseLockOnce.Do(func() {
			_ = lockTx.Rollback()
			<-blockedDone
		})
	}
	t.Cleanup(releaseLock)
	go func() {
		defer close(blockedDone)
		blockedRec = attachmentRequest(t, clientA, http.MethodPost, "/api/v2/organizations/org_page_a/projects/"+projectA+"/work-items", harness.JSONBody(t, map[string]any{
			"title":           "Hold runtime serving slot",
			"body":            "Body",
			"state":           "Backlog",
			"idempotency_key": "sat-a-hold",
		}), map[string]string{
			"Content-Type": "application/json",
			"X-CSRF-Token": csrfA,
		})
	}()
	waitLockCtx, cancelWaitLock := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelWaitLock()
	testenv.WaitUntil(t, waitLockCtx, func() error {
		select {
		case <-blockedDone:
			t.Fatalf("org_page_a write did not block on project row lock: status=%d body=%s", blockedRec.Code, blockedRec.Body.String())
		default:
		}
		var waiting int
		if err := lockTx.QueryRowContext(waitLockCtx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND usename = $1 AND wait_event_type = 'Lock'`, runtimeConn.User).Scan(&waiting); err != nil {
			return err
		}
		if waiting == 0 {
			return errors.New("waiting for runtime serving slot to be occupied by blocked write")
		}
		return nil
	})

	// Occupy the sole serving slot on the platform registry pool with an open serving transaction.
	tx, err := service.registry.store.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("BeginTx serving slot: %v", err)
	}
	var releasePlatformOnce sync.Once
	releasePlatform := func() {
		releasePlatformOnce.Do(func() {
			_ = tx.Rollback(t.Context())
		})
	}
	t.Cleanup(releasePlatform)

	// Page must use background admission so it succeeds even while all serving slots are occupied.
	tenants, err := service.sharedHub.Page(t.Context(), "", 10)
	if err != nil {
		t.Fatalf("sharedHub.Page while serving slot occupied: %v", err)
	}
	if len(tenants) != 2 || tenants[0].Organization != "org_page_a" || tenants[1].Organization != "org_page_b" {
		t.Fatalf("sharedHub.Page = %+v, want [org_page_a, org_page_b]", tenants)
	}

	// Opening an uncached tenant for a scheduled step must also use background admission
	// and complete observable maintenance while the runtime serving slot remains saturated.
	stepCtx, cancelStep := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelStep()
	var stepItems int
	boardScheduler, err := hubmaintenance.New(staticTenantPage{{Organization: "org_page_b", Generation: 1}}, []hubmaintenance.Feature{{
		Name:  "board-dirty",
		Bytes: hubmaintenance.ByteLimit / hubmaintenance.TenantLimit,
		Step: func(ctx context.Context, tenant hubmaintenance.Tenant, budget hubmaintenance.Budget) (hubmaintenance.Outcome, error) {
			outcome, err := service.sharedHub.step(ctx, tenant, budget, "board-dirty")
			stepItems += outcome.Items
			return outcome, err
		},
	}})
	if err != nil {
		t.Fatalf("new board scheduler: %v", err)
	}
	if err := boardScheduler.Tick(stepCtx); err != nil {
		t.Fatalf("boardScheduler.Tick(board-dirty) for uncached org_page_b while runtime serving slot occupied: %v", err)
	}
	if stepItems == 0 {
		t.Fatalf("sharedHub.step(board-dirty) outcome.Items = 0, want > 0")
	}
	var projectedAfter int
	if err := lockTx.QueryRowContext(t.Context(), `SELECT count(*) FROM public.native_board_items WHERE organization_id = $1`, "org_page_b").Scan(&projectedAfter); err != nil {
		t.Fatalf("count org_page_b board items after maintenance: %v", err)
	}
	if projectedAfter != 1 {
		t.Fatalf("org_page_b board items after maintenance = %d, want 1", projectedAfter)
	}

	// A real background internal service call across the shared Hub HTTP hop must preserve
	// background admission on both the platform registry lookup and tenant runtime query.
	orgB, err := service.registry.Organization(entryBackground(stepCtx), "org_page_b")
	if err != nil {
		t.Fatalf("lookup org_page_b under background admission: %v", err)
	}
	receiptStatus, receiptBody, err := service.serviceCall(entryBackground(stepCtx), orgB, "/internal/v1/github/receipt", struct{}{}, nil)
	if err != nil || receiptStatus != http.StatusOK {
		t.Fatalf("background internal service call while serving slots occupied: status=%d err=%v body=%s", receiptStatus, err, string(receiptBody))
	}

	releasePlatform()
	releaseLock()
	if blockedRec.Code != http.StatusOK && blockedRec.Code != http.StatusCreated {
		t.Errorf("unblocked org_page_a write status = %d: %s", blockedRec.Code, blockedRec.Body.String())
	}
}

func TestSharedHubAttachmentSweepBoundedWithCursor(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Postgres attachment sweep budget test in -short mode")
	}

	var mu sync.Mutex
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var visited []string
	var logs lockedBuffer
	cfg := secretEntryConfig(t, &logs)
	cfg.Provider = newFakeProvider()
	cfg.Now = getNow
	cfg.attachmentSweepMaxOrgs = 2
	cfg.attachmentSweepWorkBudget = 10
	cfg.Transport = func(organization Organization) (http.RoundTripper, error) {
		return handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/internal/v1/attachments/expired":
				mu.Lock()
				visited = append(visited, organization.ID)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[]`))
			case "/internal/v1/diff-bodies/prune":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"pruned":0}`))
			default:
				w.WriteHeader(http.StatusOK)
			}
		})}, nil
	}
	entryPostgresConfig(t)(&cfg)

	service, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	// Stop the background allocator goroutine so this test drives sweepAttachments deterministically.
	if err := service.closeAllocator(); err != nil {
		t.Fatalf("closeAllocator: %v", err)
	}
	// Reset sweep state and register 5 ready organizations.
	service.attachmentSweepCursor = ""
	service.diffSweepCursor = ""
	service.attachmentSweepAt = getNow().Add(time.Hour)

	orgIDs := []string{"org_sweep_01", "org_sweep_02", "org_sweep_03", "org_sweep_04", "org_sweep_05"}
	for _, id := range orgIDs {
		if _, err := service.Registry().Register(t.Context(), Organization{
			ID: id, Slug: id, ProviderID: "p" + id, Name: id, State: "ready", Endpoint: testSocketEndpoint(id + ".sock"), Generation: 1,
		}); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}

	// Advance past the hourly sweep deadline.
	advance(2 * time.Hour)
	takeVisited := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := append([]string(nil), visited...)
		visited = nil
		return out
	}

	// Pass 1: bounded to 2 organizations.
	service.sweepAttachments(t.Context())
	if got := takeVisited(); !slices.Equal(got, []string{"org_sweep_01", "org_sweep_02"}) {
		t.Fatalf("pass 1 visited = %v, want [org_sweep_01 org_sweep_02]", got)
	}
	if service.attachmentSweepCursor != "org_sweep_02" {
		t.Fatalf("pass 1 cursor = %q, want org_sweep_02", service.attachmentSweepCursor)
	}

	// Pass 2: continues from cursor without waiting another hour.
	service.sweepAttachments(t.Context())
	if got := takeVisited(); !slices.Equal(got, []string{"org_sweep_03", "org_sweep_04"}) {
		t.Fatalf("pass 2 visited = %v, want [org_sweep_03 org_sweep_04]", got)
	}
	if service.attachmentSweepCursor != "org_sweep_04" {
		t.Fatalf("pass 2 cursor = %q, want org_sweep_04", service.attachmentSweepCursor)
	}

	// Pass 3: reaches the remaining organization and resets cursor for the next hour.
	service.sweepAttachments(t.Context())
	if got := takeVisited(); !slices.Equal(got, []string{"org_sweep_05"}) {
		t.Fatalf("pass 3 visited = %v, want [org_sweep_05]", got)
	}
	if service.attachmentSweepCursor != "" {
		t.Fatalf("pass 3 cursor = %q, want empty", service.attachmentSweepCursor)
	}

	// Pass 4 (same clock): nothing runs until the next hourly window.
	service.sweepAttachments(t.Context())
	if got := takeVisited(); len(got) != 0 {
		t.Fatalf("pass 4 before next hour visited = %v, want none", got)
	}

	// Verify work budget also bounds a single pass when maxOrgs is larger.
	service.config.attachmentSweepMaxOrgs = 5
	service.config.attachmentSweepWorkBudget = 2
	advance(2 * time.Hour)
	service.sweepAttachments(t.Context())
	if got := takeVisited(); len(got) > 2 || len(got) == 0 {
		t.Fatalf("work-budgeted pass visited = %v, want 1..2 organizations", got)
	}
	if service.attachmentSweepCursor == "" && service.attachmentSweepContinuations.len() == 0 && !service.attachmentSweepRoundReachedEnd {
		t.Fatal("expected continuation cursor or state after work-budgeted pass")
	}

	// Verify multi-page object orphan walk respects the per-tick work budget and completes across ticks.
	objects := newSpacesFixture(t, false)
	objects.ListPageSize = 3
	attachmentsCfg := objects.Config()
	attachmentsCfg.Endpoint = "https://storage.example.test"
	storage, err := attachment.NewStorage(t.Context(), attachmentsCfg, objects.Transport)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}

	var deletedMu sync.Mutex
	var deletedInTick []string
	var lookupCallsInTick int
	var checkedIDsInTick int
	orgsTouchedInTick := map[string]struct{}{}
	referencedIDs := map[string]bool{}
	service.attachments = storage
	service.config.Transport = func(organization Organization) (http.RoundTripper, error) {
		return handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/internal/v1/attachments/expired":
				mu.Lock()
				visited = append(visited, organization.ID)
				mu.Unlock()
				deletedMu.Lock()
				orgsTouchedInTick[organization.ID] = struct{}{}
				deletedMu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[]`))
			case "/internal/v1/diff-bodies/prune":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"pruned":0}`))
			case "/internal/v1/attachments/exists":
				var input attachment.ObjectLookup
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				deletedMu.Lock()
				lookupCallsInTick++
				checkedIDsInTick += len(input.IDs)
				orgsTouchedInTick[organization.ID] = struct{}{}
				if len(input.IDs) > 0 {
					out := make([]bool, len(input.IDs))
					for i, id := range input.IDs {
						out[i] = referencedIDs[id]
					}
					deletedMu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(out)
					return
				}
				if len(input.Keys) > 0 {
					out := make([]bool, len(input.Keys))
					deletedMu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(out)
					return
				}
				exists := referencedIDs[input.ID]
				if !exists && input.ID != "" {
					deletedInTick = append(deletedInTick, organization.ID+":"+input.ID)
				}
				deletedMu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if exists {
					_, _ = w.Write([]byte(`{"exists":true}`))
					return
				}
				_, _ = w.Write([]byte(`{"exists":false}`))
			case "/internal/v1/diff-bodies/exists":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"exists":true}`))
			default:
				w.WriteHeader(http.StatusOK)
			}
		})}, nil
	}

	expiredAt := getNow().Add(-2 * attachment.OrphanTTL)
	objects.Mu.Lock()
	for i := range 8 {
		id := fmt.Sprintf("att_%032x", i+1)
		key, err := attachment.Key("org_sweep_01", id)
		if err != nil {
			objects.Mu.Unlock()
			t.Fatalf("Key: %v", err)
		}
		objects.Objects[key] = harness.SpacesObject{Content: []byte("orphan"), Created: expiredAt}
	}
	for i := range 2 {
		id := fmt.Sprintf("att_%032x", i+101)
		key, err := attachment.Key("org_sweep_02", id)
		if err != nil {
			objects.Mu.Unlock()
			t.Fatalf("Key: %v", err)
		}
		objects.Objects[key] = harness.SpacesObject{Content: []byte("orphan"), Created: expiredAt}
	}
	objects.ListCalls = 0
	objects.Mu.Unlock()

	service.attachmentSweepCursor = ""
	service.attachmentSweepContinuations.clear()
	service.attachmentSweepRoundReachedEnd = false
	service.diffSweepCursor = ""
	service.config.attachmentSweepMaxOrgs = 5
	service.config.attachmentSweepWorkBudget = 4
	advance(2 * time.Hour)
	takeVisited()

	// Tick 1 must stop within the per-tick budget (1 expired scan + 3 orphan objects = 4),
	// retain continuation state for org_sweep_01, and advance the cursor so org_sweep_02 gets the next turn.
	service.sweepAttachments(t.Context())
	deletedMu.Lock()
	tick1Deleted := append([]string(nil), deletedInTick...)
	deletedInTick = nil
	deletedMu.Unlock()
	if len(tick1Deleted) == 0 || len(tick1Deleted) > 3 {
		t.Fatalf("tick 1 deleted %d orphans (%v), want 1..3 within budget 4", len(tick1Deleted), tick1Deleted)
	}
	contA, okA := service.attachmentSweepContinuations.peek("org_sweep_01")
	if !okA || contA.organizationID != "org_sweep_01" || contA.afterKey == "" {
		t.Fatalf("tick 1 continuation state = %+v (ok=%v), want org_sweep_01 with non-empty afterKey", contA, okA)
	}
	if service.attachmentSweepCursor != "org_sweep_01" {
		t.Fatalf("tick 1 cursor = %q, want org_sweep_01 to rotate tenant turns", service.attachmentSweepCursor)
	}
	if got := takeVisited(); !slices.Equal(got, []string{"org_sweep_01"}) {
		t.Fatalf("tick 1 visited = %v, want [org_sweep_01]", got)
	}

	// Tick 2 must give org_sweep_02 a turn and delete its expired objects while org_sweep_01 still has pages pending.
	service.sweepAttachments(t.Context())
	deletedMu.Lock()
	tick2Deleted := append([]string(nil), deletedInTick...)
	deletedInTick = nil
	deletedMu.Unlock()
	if len(tick2Deleted) != 2 {
		t.Fatalf("tick 2 deleted %d objects (%v), want 2 for org_sweep_02 while org_sweep_01 has pages pending", len(tick2Deleted), tick2Deleted)
	}
	for _, key := range tick2Deleted {
		if !strings.Contains(key, "org_sweep_02") {
			t.Fatalf("tick 2 deleted %q, want org_sweep_02 object", key)
		}
	}
	if _, stillPendingA := service.attachmentSweepContinuations.peek("org_sweep_01"); !stillPendingA {
		t.Fatal("org_sweep_01 continuation was lost while org_sweep_02 took its turn")
	}
	if got := takeVisited(); len(got) == 0 || got[0] != "org_sweep_02" {
		t.Fatalf("tick 2 visited = %v, want org_sweep_02 first", got)
	}

	// Continue ticking until the sweep finishes all organizations and resets its cursors.
	totalDeleted := len(tick1Deleted) + len(tick2Deleted)
	for tick := 3; tick <= 40; tick++ {
		if service.attachmentSweepCursor == "" && service.attachmentSweepContinuations.len() == 0 && !service.attachmentSweepRoundReachedEnd {
			break
		}
		service.sweepAttachments(t.Context())
		deletedMu.Lock()
		n := len(deletedInTick)
		deletedInTick = nil
		deletedMu.Unlock()
		if n > service.config.attachmentSweepWorkBudget {
			t.Fatalf("tick %d deleted %d orphans, exceeds work budget %d", tick, n, service.config.attachmentSweepWorkBudget)
		}
		totalDeleted += n
	}
	if service.attachmentSweepCursor != "" || service.attachmentSweepContinuations.len() != 0 || service.attachmentSweepRoundReachedEnd {
		t.Fatalf("sweep did not complete within bounded ticks: cursor=%q continuations=%d incomplete=%v", service.attachmentSweepCursor, service.attachmentSweepContinuations.len(), service.attachmentSweepRoundReachedEnd)
	}
	if totalDeleted != 10 {
		t.Fatalf("total deleted orphans = %d, want 10", totalDeleted)
	}
	objects.Mu.Lock()
	remainingObjects := len(objects.Objects)
	listCalls := objects.ListCalls
	objects.Mu.Unlock()
	if remainingObjects != 0 {
		t.Fatalf("remaining orphan objects = %d, want 0", remainingObjects)
	}
	if listCalls < 3 {
		t.Fatalf("S3 list calls = %d, want >= 3 across multiple pages", listCalls)
	}

	// Verify that when a tenant leaves the ready set while holding continuation state
	// at the end of the page, completing the next round clears the obsolete continuation
	// and revisits earlier ready tenants.
	if _, err := service.registry.store.db.ExecContext(t.Context(), `UPDATE platform.organizations SET state='failed' WHERE id IN ('org_sweep_03','org_sweep_04','org_sweep_05')`); err != nil {
		t.Fatal(err)
	}
	objects.Mu.Lock()
	for i := range 6 {
		key := fmt.Sprintf("tenants/org_sweep_02/attachments/att_leave_%02d", i)
		objects.Objects[key] = harness.SpacesObject{Content: []byte("orphan"), Created: expiredAt}
	}
	objects.Mu.Unlock()
	service.attachmentSweepCursor = ""
	service.attachmentSweepContinuations.clear()
	service.attachmentSweepRoundReachedEnd = false
	service.diffSweepCursor = ""
	service.config.attachmentSweepMaxOrgs = 5
	service.config.attachmentSweepWorkBudget = 6
	advance(2 * time.Hour)
	takeVisited()

	// Tick 1 finishes org_sweep_01 and pauses mid-sweep on org_sweep_02 (cursor=org_sweep_02).
	service.sweepAttachments(t.Context())
	if _, ok := service.attachmentSweepContinuations.peek("org_sweep_02"); service.attachmentSweepCursor != "org_sweep_02" || !ok {
		t.Fatalf("after partial sweep on org_sweep_02: cursor=%q has_continuation=%v, want cursor=org_sweep_02 has_continuation=true", service.attachmentSweepCursor, ok)
	}
	// org_sweep_02 leaves the ready set with no ready tenant after org_sweep_01.
	if _, err := service.registry.store.db.ExecContext(t.Context(), `UPDATE platform.organizations SET state='failed' WHERE id='org_sweep_02'`); err != nil {
		t.Fatal(err)
	}
	takeVisited()
	// Tick 2 observes an empty terminal page and marks the round ready to drain remaining continuations.
	service.sweepAttachments(t.Context())
	if !service.attachmentSweepRoundReachedEnd {
		t.Fatalf("after empty terminal page: reached_end=%v, want true", service.attachmentSweepRoundReachedEnd)
	}
	// Tick 3 drains the obsolete org_sweep_02 continuation, sees it is no longer ready, and completes the round.
	service.sweepAttachments(t.Context())
	if service.attachmentSweepCursor != "" || service.attachmentSweepContinuations.len() != 0 || service.attachmentSweepRoundReachedEnd {
		t.Fatalf("after draining obsolete continuation: cursor=%q continuations=%d reached_end=%v, want all cleared", service.attachmentSweepCursor, service.attachmentSweepContinuations.len(), service.attachmentSweepRoundReachedEnd)
	}
	// Next hourly round visits org_sweep_01 cleanly.
	advance(2 * time.Hour)
	service.sweepAttachments(t.Context())
	if got := takeVisited(); !slices.Equal(got, []string{"org_sweep_01"}) {
		t.Fatalf("next round visited = %v, want [org_sweep_01]", got)
	}

	// Verify 65 organizations (> attachmentSweepContinuationLimit) each with a full first page
	// of referenced objects and an orphan on the second page preserve progress within fixed work
	// and memory budgets and delete all 65 page-2 orphans.
	if _, err := service.registry.store.db.ExecContext(t.Context(), `UPDATE platform.organizations SET state='failed' WHERE id='org_sweep_01'`); err != nil {
		t.Fatal(err)
	}
	const rotationOrgCount = attachmentSweepContinuationLimit + 1
	refIDs := []string{
		fmt.Sprintf("att_%032x", 1),
		fmt.Sprintf("att_%032x", 2),
		fmt.Sprintf("att_%032x", 3),
	}
	orphanID := fmt.Sprintf("att_%032x", 0xffff)
	deletedMu.Lock()
	for _, id := range refIDs {
		referencedIDs[id] = true
	}
	deletedInTick = nil
	checkedIDsInTick = 0
	clear(orgsTouchedInTick)
	deletedMu.Unlock()

	objects.Mu.Lock()
	clear(objects.Objects)
	for i := range rotationOrgCount {
		orgID := fmt.Sprintf("org_rot_%03d", i+1)
		if _, err := service.Registry().Register(t.Context(), Organization{
			ID: orgID, Slug: orgID, ProviderID: "p" + orgID, Name: orgID, State: "ready", Endpoint: testSocketEndpoint(orgID + ".sock"), Generation: 1,
		}); err != nil {
			objects.Mu.Unlock()
			t.Fatalf("register %s: %v", orgID, err)
		}
		for _, id := range refIDs {
			key, err := attachment.Key(orgID, id)
			if err != nil {
				objects.Mu.Unlock()
				t.Fatalf("Key: %v", err)
			}
			objects.Objects[key] = harness.SpacesObject{Content: []byte("referenced"), Created: expiredAt}
		}
		orphanKey, err := attachment.Key(orgID, orphanID)
		if err != nil {
			objects.Mu.Unlock()
			t.Fatalf("Key: %v", err)
		}
		objects.Objects[orphanKey] = harness.SpacesObject{Content: []byte("orphan"), Created: expiredAt}
	}
	objects.Mu.Unlock()

	service.attachmentSweepCursor = ""
	service.attachmentSweepContinuations.clear()
	service.attachmentSweepRoundReachedEnd = false
	service.diffSweepCursor = ""
	service.config.attachmentSweepMaxOrgs = 5
	service.config.attachmentSweepWorkBudget = 4
	advance(2 * time.Hour)
	takeVisited()

	rotationDeleted := make(map[string]bool, rotationOrgCount)
	completedRotation := false
	for tick := 1; tick <= 400; tick++ {
		service.sweepAttachments(t.Context())
		deletedMu.Lock()
		tickDeleted := append([]string(nil), deletedInTick...)
		tickChecked := checkedIDsInTick
		tickOrgsTouched := len(orgsTouchedInTick)
		deletedInTick = nil
		checkedIDsInTick = 0
		clear(orgsTouchedInTick)
		deletedMu.Unlock()
		tickExpiredScans := len(takeVisited())
		if len(tickDeleted) > service.config.attachmentSweepWorkBudget {
			t.Fatalf("rotation tick %d deleted %d orphans, exceeds work budget %d", tick, len(tickDeleted), service.config.attachmentSweepWorkBudget)
		}
		if tickExpiredScans+tickChecked > service.config.attachmentSweepWorkBudget {
			t.Fatalf("rotation tick %d performed %d work units (expired=%d checked=%d), exceeds work budget %d", tick, tickExpiredScans+tickChecked, tickExpiredScans, tickChecked, service.config.attachmentSweepWorkBudget)
		}
		if got := service.attachmentSweepContinuations.len(); got > attachmentSweepContinuationLimit {
			t.Fatalf("rotation tick %d continuations = %d, exceeds limit %d", tick, got, attachmentSweepContinuationLimit)
		}
		if tickOrgsTouched > service.config.attachmentSweepMaxOrgs {
			t.Fatalf("rotation tick %d touched %d orgs, exceeds maxOrgs %d", tick, tickOrgsTouched, service.config.attachmentSweepMaxOrgs)
		}
		for _, item := range tickDeleted {
			rotationDeleted[item] = true
		}
		if service.attachmentSweepCursor == "" && service.attachmentSweepContinuations.len() == 0 && !service.attachmentSweepRoundReachedEnd {
			completedRotation = true
			break
		}
	}
	if !completedRotation {
		t.Fatalf("65-org rotation sweep did not complete within 400 ticks: deleted=%d/%d cursor=%q continuations=%d", len(rotationDeleted), rotationOrgCount, service.attachmentSweepCursor, service.attachmentSweepContinuations.len())
	}
	if len(rotationDeleted) != rotationOrgCount {
		t.Fatalf("65-org rotation deleted %d orphans, want %d", len(rotationDeleted), rotationOrgCount)
	}
	objects.Mu.Lock()
	remainingAfterRotation := len(objects.Objects)
	for i := range rotationOrgCount {
		orgID := fmt.Sprintf("org_rot_%03d", i+1)
		orphanKey, _ := attachment.Key(orgID, orphanID)
		if _, exists := objects.Objects[orphanKey]; exists {
			objects.Mu.Unlock()
			t.Fatalf("orphan %s was not deleted", orphanKey)
		}
	}
	objects.Mu.Unlock()
	if remainingAfterRotation != rotationOrgCount*len(refIDs) {
		t.Fatalf("remaining objects after 65-org rotation = %d, want %d referenced objects", remainingAfterRotation, rotationOrgCount*len(refIDs))
	}
}

func TestSharedHubGitHubRouteDiscoveryDoesNotBlockServing(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Postgres webhook route discovery test in -short mode")
	}

	admin := requiredSharedPostgresDatabase(t)
	platformConn := createPostgresRoleConnection(t, admin, postgres.PlatformRoleName)
	platformPoolCfg, err := platformConn.PoolConfig()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, id := range []string{"org_wh_1", "org_wh_2", "org_wh_3"} {
		if _, err := admin.ExecContext(t.Context(),
			`INSERT INTO platform.organizations(id,slug,provider_id,name,state,endpoint,generation,managed,created_at,updated_at) VALUES($1,$1,$2,$1,'ready',$3,1,false,$4,$4)`,
			id, "p"+id, testSocketEndpoint(id+".sock"), now,
		); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	blocked := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	var refreshed sync.Map
	var deliveredTo atomic.Value
	secret := []byte("example-webhook-secret")
	objects := newSpacesFixture(t, false)
	attachments := objects.Config()
	attachments.Endpoint = "https://storage.example.test"

	var logs lockedBuffer
	cfg := secretEntryConfig(t, &logs)
	cfg.Provider = newFakeProvider()
	cfg.Now = time.Now
	cfg.Storage = StorageConfig{
		Backend:     "postgres",
		PostgresDSN: platformPoolCfg.ConnString(),
		Pool:        platformstore.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
	}
	cfg.Attachments, cfg.AttachmentTransport = &attachments, objects.Transport
	cfg.GitHubWebhookSecret = secret
	cfg.githubRouteDiscoveryPageSize = 1
	cfg.Transport = func(organization Organization) (http.RoundTripper, error) {
		return handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/internal/v1/github/repositories":
				if organization.ID == "org_wh_2" {
					close(blocked)
					select {
					case <-release:
					case <-r.Context().Done():
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
				}
				refreshed.Store(organization.ID, true)
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `["example-org/%s"]`, organization.ID)
			case "/internal/v1/github/webhook":
				deliveredTo.Store(organization.ID)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"duplicate":false}`))
			default:
				w.WriteHeader(http.StatusOK)
			}
		})}, nil
	}

	// Open must return immediately without blocking on org_wh_2's slow route refresh.
	service, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		if err := service.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	// Wait until background discovery is actively blocked on org_wh_2.
	select {
	case <-blocked:
	case <-t.Context().Done():
		t.Fatal("background discovery did not reach org_wh_2")
	}

	// While org_wh_2 is blocked and org_wh_3 awaits route refresh, the entry still serves requests.
	if _, ok := refreshed.Load("org_wh_3"); ok {
		t.Fatal("org_wh_3 should still await route refresh while org_wh_2 is blocked")
	}
	loginRec := httptest.NewRecorder()
	service.Handler().ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, "https://hub.example.test/login", nil))
	if loginRec.Code != http.StatusOK && loginRec.Code != http.StatusSeeOther {
		t.Fatalf("GET /login while discovery pending = %d, want 200 or 303", loginRec.Code)
	}

	// A webhook arriving before discovery finishes returns 503 so GitHub retries safely.
	sendWebhook := func(repo string) *httptest.ResponseRecorder {
		t.Helper()
		payload := fmt.Sprintf(`{"repository":{"full_name":%q}}`, repo)
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(payload))
		req := httptest.NewRequest(http.MethodPost, "https://hub.example.test/api/v1/webhooks/github", strings.NewReader(payload))
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("X-GitHub-Delivery", "delivery-1")
		req.Header.Set("X-GitHub-Event", "issues")
		rec := httptest.NewRecorder()
		service.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := sendWebhook("example-org/org_wh_3"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("webhook while discovery pending = %d, want 503", rec.Code)
	}

	// Unblock org_wh_2 and wait for bounded discovery to complete.
	releaseOnce.Do(func() { close(release) })
	select {
	case <-service.webhookDiscoveryDone:
	case <-t.Context().Done():
		t.Fatal("background discovery did not finish after release")
	}

	// Now org_wh_3 is routed and accepts webhooks.
	if rec := sendWebhook("example-org/org_wh_3"); rec.Code != http.StatusAccepted {
		t.Fatalf("webhook after discovery = %d body=%s, want 202", rec.Code, rec.Body.String())
	}
	if got, _ := deliveredTo.Load().(string); got != "org_wh_3" {
		t.Fatalf("webhook delivered to %q, want org_wh_3", got)
	}

	// Verify a transient second-page registry failure resumes through the discovery owner without restarting the entry.
	t.Run("resumes after transient second page failure", func(t *testing.T) {
		retryBlocked := make(chan struct{})
		releaseRetry := make(chan struct{})
		var releaseRetryOnce sync.Once
		t.Cleanup(func() { releaseRetryOnce.Do(func() { close(releaseRetry) }) })

		var failedSecondPage atomic.Bool
		var retryDelivered atomic.Value

		var retryLogs lockedBuffer
		retryCfg := secretEntryConfig(t, &retryLogs)
		retryCfg.Provider = newFakeProvider()
		retryCfg.Now = time.Now
		retryCfg.Storage = StorageConfig{
			Backend:     "postgres",
			PostgresDSN: platformPoolCfg.ConnString(),
			Pool:        platformstore.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
		}
		retryCfg.Attachments, retryCfg.AttachmentTransport = &attachments, objects.Transport
		retryCfg.GitHubWebhookSecret = secret
		retryCfg.githubRouteDiscoveryPageSize = 1
		retryCfg.readyOrganizationsPage = func(ctx context.Context, afterID string, limit int, next func(context.Context, string, int) ([]Organization, error)) ([]Organization, error) {
			if afterID == "org_wh_1" && failedSecondPage.CompareAndSwap(false, true) {
				return nil, errors.New("transient registry page failure")
			}
			return next(ctx, afterID, limit)
		}
		retryCfg.githubRouteDiscoveryRetry = func(ctx context.Context, _ time.Duration) error {
			select {
			case <-retryBlocked:
			default:
				close(retryBlocked)
			}
			select {
			case <-releaseRetry:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		retryCfg.Transport = func(organization Organization) (http.RoundTripper, error) {
			return handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/internal/v1/github/repositories":
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `["example-org/%s"]`, organization.ID)
				case "/internal/v1/github/webhook":
					retryDelivered.Store(organization.ID)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte(`{"duplicate":false}`))
				default:
					w.WriteHeader(http.StatusOK)
				}
			})}, nil
		}

		retryService, openErr := Open(t.Context(), retryCfg)
		if openErr != nil {
			t.Fatalf("Open: %v", openErr)
		}
		t.Cleanup(func() {
			releaseRetryOnce.Do(func() { close(releaseRetry) })
			if err := retryService.Close(); err != nil {
				t.Errorf("close: %v", err)
			}
		})

		// Wait until the transient second-page error triggers the owner's retry wait.
		select {
		case <-retryBlocked:
		case <-t.Context().Done():
			t.Fatal("discovery did not hit transient second-page failure")
		}
		select {
		case <-retryService.webhookDiscoveryDone:
			t.Fatal("discovery goroutine exited after transient second-page failure")
		default:
		}

		postWebhook := func(repo string) *httptest.ResponseRecorder {
			t.Helper()
			payload := fmt.Sprintf(`{"repository":{"full_name":%q}}`, repo)
			mac := hmac.New(sha256.New, secret)
			_, _ = mac.Write([]byte(payload))
			req := httptest.NewRequest(http.MethodPost, "https://hub.example.test/api/v1/webhooks/github", strings.NewReader(payload))
			req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
			req.Header.Set("X-GitHub-Delivery", "delivery-retry")
			req.Header.Set("X-GitHub-Event", "issues")
			rec := httptest.NewRecorder()
			retryService.Handler().ServeHTTP(rec, req)
			return rec
		}

		if rec := postWebhook("example-org/org_wh_1"); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("webhook during discovery retry = %d, want 503", rec.Code)
		}

		// Release the retry wait so discovery resumes without restarting the entry.
		releaseRetryOnce.Do(func() { close(releaseRetry) })
		select {
		case <-retryService.webhookDiscoveryDone:
		case <-t.Context().Done():
			t.Fatal("discovery did not complete after retry release")
		}

		for _, orgID := range []string{"org_wh_1", "org_wh_3"} {
			if rec := postWebhook("example-org/" + orgID); rec.Code != http.StatusAccepted {
				t.Fatalf("webhook for %s after resumed discovery = %d body=%s, want 202", orgID, rec.Code, rec.Body.String())
			}
			if got, _ := retryDelivered.Load().(string); got != orgID {
				t.Fatalf("webhook delivered to %q, want %s", got, orgID)
			}
		}
	})
}

func TestSharedHubHealthUsesBoundedAggregates(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Postgres shared Hub health aggregate test in -short mode")
	}

	admin := requiredSharedPostgresDatabase(t)
	platformConn := createPostgresRoleConnection(t, admin, postgres.PlatformRoleName)
	runtimeConn := createPostgresRoleConnection(t, admin, postgres.RuntimeRoleName)
	platformPoolCfg, err := platformConn.PoolConfig()
	if err != nil {
		t.Fatal(err)
	}
	pgtransport.Configure(platformPoolCfg)
	platformPoolCfg.MaxConns = 4
	platformPool, err := pgxpool.NewWithConfig(t.Context(), platformPoolCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(platformPool.Close)
	objects := newSpacesFixture(t, false)
	keys := sharedHubTestKeyring(t)
	provider := newFakeProvider()
	var logs lockedBuffer
	cfg := secretEntryConfig(t, &logs)
	var nowUnixNano atomic.Int64
	nowUnixNano.Store(time.Now().UTC().UnixNano())
	cfg.Transport = nil
	cfg.Provider = provider
	cfg.Now = func() time.Time {
		return time.Unix(0, nowUnixNano.Load()).UTC()
	}
	cfg.Storage = StorageConfig{
		Backend:      "postgres",
		PostgresPool: platformPool,
		Pool:         platformstore.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
	}
	attachments := objects.Config()
	attachments.Endpoint = "https://storage.example.test"
	cfg.Attachments, cfg.AttachmentTransport = &attachments, objects.Transport
	pubKey := cfg.SigningKey.Public().(ed25519.PublicKey)
	cfg.SharedHub = &SharedHubConfig{
		runMaintenance: func(_ *hubmaintenance.Scheduler, ctx context.Context, _ func(error)) error {
			<-ctx.Done()
			return ctx.Err()
		},
		Postgres: postgres.Config{
			Connection: runtimeConn,
			Pool:       postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
		},
		Configure: func(spec TenantSpec) ([]byte, error) { return []byte(spec.Organization.ID), nil },
		TenantConfig: func(_ []byte, spec TenantSpec) (hubserver.Config, error) {
			return hubserver.Config{
				Hosted: &hostedplans.HostedConfig{
					OrganizationID:       spec.Organization.ID,
					WorkOSOrganizationID: spec.Organization.ProviderID,
					PublicURL:            spec.PublicURL,
					Provider:             provider,
					Plans:                sharedHubTestPlans(),
					SharedEntry: &hostedplans.HostedSharedEntry{
						Issuer:     spec.Issuer,
						PublicKeys: []ed25519.PublicKey{pubKey},
						Generation: spec.Organization.Generation,
						ResolveKey: spec.ResolveKey,
					},
				},
				SecretKeys:    keys,
				Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
				Content:       spec.Content,
				RunDetails:    spec.RunDetails,
				Icons:         spec.Icons,
				ArchiveReader: spec.ReadArchive,
			}, nil
		},
	}
	service, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	waitEntryStartupBackground(t, service)

	var tenantHealthCalls atomic.Int64
	baseTransport := service.config.Transport
	service.config.Transport = func(org Organization) (http.RoundTripper, error) {
		rt, err := baseTransport(org)
		if err != nil {
			return nil, err
		}
		return runtimeTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/internal/v1/health" {
				tenantHealthCalls.Add(1)
			}
			return rt.RoundTrip(r)
		}), nil
	}

	probe := func() (int, struct {
		Status              string `json:"status"`
		SchemaVersion       int64  `json:"schema_version"`
		SchemaFingerprint   string `json:"schema_fingerprint"`
		HubSchemaApplicable bool   `json:"hub_schema_applicable"`
		SchemaFactsComplete bool   `json:"schema_facts_complete"`
	}) {
		t.Helper()
		rec := httptest.NewRecorder()
		service.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://hub.example.test/health", nil))
		var body struct {
			Status              string `json:"status"`
			SchemaVersion       int64  `json:"schema_version"`
			SchemaFingerprint   string `json:"schema_fingerprint"`
			HubSchemaApplicable bool   `json:"hub_schema_applicable"`
			SchemaFactsComplete bool   `json:"schema_facts_complete"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode /health: %v (%s)", err, rec.Body.String())
		}
		return rec.Code, body
	}

	for i := 1; i <= 2; i++ {
		id := fmt.Sprintf("org_health_%02d", i)
		if _, err := service.Registry().Register(t.Context(), Organization{
			ID: id, Slug: id, ProviderID: "p" + id, Name: id, State: "ready", Endpoint: testSocketEndpoint(id + ".sock"), Generation: 1,
		}); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}
	code, body := probe()
	if code != http.StatusOK || body.Status != "ok" || !body.HubSchemaApplicable || !body.SchemaFactsComplete || body.SchemaVersion == 0 || body.SchemaFingerprint == "" {
		t.Fatalf("health with 2 orgs = %d %+v", code, body)
	}
	if calls := tenantHealthCalls.Load(); calls != 0 {
		t.Fatalf("per-tenant health calls with 2 orgs = %d, want 0", calls)
	}

	// Grow the fleet to 22 ready organizations and verify /health still makes 0 per-tenant calls.
	for i := 3; i <= 22; i++ {
		id := fmt.Sprintf("org_health_%02d", i)
		if _, err := service.Registry().Register(t.Context(), Organization{
			ID: id, Slug: id, ProviderID: "p" + id, Name: id, State: "ready", Endpoint: testSocketEndpoint(id + ".sock"), Generation: 1,
		}); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}
	nowUnixNano.Add(int64(defaultHealthCacheTTL))
	code, body = probe()
	if code != http.StatusOK || body.Status != "ok" || !body.HubSchemaApplicable || !body.SchemaFactsComplete {
		t.Fatalf("health with 22 orgs = %d %+v", code, body)
	}
	if calls := tenantHealthCalls.Load(); calls != 0 {
		t.Fatalf("per-tenant health calls with 22 orgs = %d, want 0", calls)
	}

	// A pending allocating organization keeps schema_facts_complete false without per-tenant calls.
	if _, err := admin.ExecContext(t.Context(),
		`INSERT INTO platform.organizations(id,slug,provider_id,name,state,endpoint,generation,managed,created_at,updated_at) VALUES('org_health_pending','org_health_pending','p_pending','Pending','allocating','unix:/unused/pending.sock',1,true,now(),now())`,
	); err != nil {
		t.Fatalf("insert pending org: %v", err)
	}
	nowUnixNano.Add(int64(defaultHealthCacheTTL))
	platformBeforeSingle := platformPool.Stat().AcquireCount()
	hubBeforeSingle := service.SharedHubPoolStats().AcquireCount()
	code, body = probe()
	if code != http.StatusOK || !body.HubSchemaApplicable || body.SchemaFactsComplete {
		t.Fatalf("health with pending org = %d %+v, want 200 with schema_facts_complete=false", code, body)
	}
	if calls := tenantHealthCalls.Load(); calls != 0 {
		t.Fatalf("per-tenant health calls with pending org = %d, want 0", calls)
	}
	singlePlatformAcquires := platformPool.Stat().AcquireCount() - platformBeforeSingle
	singleHubAcquires := service.SharedHubPoolStats().AcquireCount() - hubBeforeSingle
	if singlePlatformAcquires <= 0 || singleHubAcquires <= 0 {
		t.Fatalf("expected single expired probe to query both pools: platform=%d hub=%d", singlePlatformAcquires, singleHubAcquires)
	}

	const concurrentCallers = 16
	nowUnixNano.Add(int64(defaultHealthCacheTTL))
	platformBeforeMiss := platformPool.Stat().AcquireCount()
	hubBeforeMiss := service.SharedHubPoolStats().AcquireCount()
	missStart := make(chan struct{})
	var missWG sync.WaitGroup
	for range concurrentCallers {
		missWG.Add(1)
		go func() {
			defer missWG.Done()
			<-missStart
			c, b := probe()
			if c != http.StatusOK || !b.HubSchemaApplicable || b.SchemaFactsComplete {
				t.Errorf("concurrent miss shared-Hub health = %d %+v", c, b)
			}
		}()
	}
	close(missStart)
	missWG.Wait()
	if calls := tenantHealthCalls.Load(); calls != 0 {
		t.Fatalf("concurrent miss per-tenant health calls = %d, want 0", calls)
	}
	missPlatformAcquires := platformPool.Stat().AcquireCount() - platformBeforeMiss
	missHubAcquires := service.SharedHubPoolStats().AcquireCount() - hubBeforeMiss
	if missPlatformAcquires != singlePlatformAcquires {
		t.Fatalf("concurrent miss platform pool acquisitions = %d, want %d", missPlatformAcquires, singlePlatformAcquires)
	}
	if missHubAcquires != singleHubAcquires {
		t.Fatalf("concurrent miss shared-Hub pool acquisitions = %d, want %d", missHubAcquires, singleHubAcquires)
	}

	platformBeforeCached := platformPool.Stat().AcquireCount()
	acquiresBeforeCached := service.SharedHubPoolStats().AcquireCount()
	nowUnixNano.Add(int64(defaultHealthCacheTTL - time.Millisecond))
	var cachedWG sync.WaitGroup
	for range concurrentCallers {
		cachedWG.Add(1)
		go func() {
			defer cachedWG.Done()
			c, b := probe()
			if c != http.StatusOK || !b.HubSchemaApplicable || b.SchemaFactsComplete {
				t.Errorf("cached shared-Hub health = %d %+v", c, b)
			}
		}()
	}
	cachedWG.Wait()
	if got := platformPool.Stat().AcquireCount(); got != platformBeforeCached {
		t.Fatalf("cached shared-Hub /health acquired platform pool connections: got %d, want %d", got, platformBeforeCached)
	}
	if got := service.SharedHubPoolStats().AcquireCount(); got != acquiresBeforeCached {
		t.Fatalf("cached shared-Hub /health acquired pool connections: got %d, want %d", got, acquiresBeforeCached)
	}
}

func TestSharedHubReclaimsIdleTenantWhenAtCapacity(t *testing.T) {
	admin := requiredSharedPostgresDatabase(t)
	platformConn := createPostgresRoleConnection(t, admin, postgres.PlatformRoleName)
	runtimeConn := createPostgresRoleConnection(t, admin, postgres.RuntimeRoleName)
	platformPoolCfg, err := platformConn.PoolConfig()
	if err != nil {
		t.Fatal(err)
	}
	objects := newSpacesFixture(t, false)
	keys := sharedHubTestKeyring(t)
	provider := newFakeProvider()
	var logs lockedBuffer
	cfg := secretEntryConfig(t, &logs)
	cfg.Transport = nil
	cfg.Provider = provider
	cfg.Now = time.Now
	cfg.Storage = StorageConfig{
		Backend:     "postgres",
		PostgresDSN: platformPoolCfg.ConnString(),
		Pool:        platformstore.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
	}
	attachments := objects.Config()
	attachments.Endpoint = "https://storage.example.test"
	cfg.Attachments, cfg.AttachmentTransport = &attachments, objects.Transport
	pubKey := cfg.SigningKey.Public().(ed25519.PublicKey)
	cfg.SharedHub = &SharedHubConfig{
		runMaintenance: func(_ *hubmaintenance.Scheduler, ctx context.Context, _ func(error)) error {
			<-ctx.Done()
			return ctx.Err()
		},
		Postgres: postgres.Config{
			Connection: runtimeConn,
			Pool:       postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
		},
		Configure: func(spec TenantSpec) ([]byte, error) {
			return []byte(spec.Organization.ID), nil
		},
		TenantConfig: func(_ []byte, spec TenantSpec) (hubserver.Config, error) {
			return hubserver.Config{
				Hosted: &hostedplans.HostedConfig{
					OrganizationID:       spec.Organization.ID,
					WorkOSOrganizationID: spec.Organization.ProviderID,
					PublicURL:            spec.PublicURL,
					Provider:             provider,
					Plans:                sharedHubTestPlans(),
					SharedEntry: &hostedplans.HostedSharedEntry{
						Issuer:     spec.Issuer,
						PublicKeys: []ed25519.PublicKey{pubKey},
						Generation: spec.Organization.Generation,
						ResolveKey: spec.ResolveKey,
					},
				},
				SecretKeys:    keys,
				Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
				Content:       spec.Content,
				RunDetails:    spec.RunDetails,
				Icons:         spec.Icons,
				ArchiveReader: spec.ReadArchive,
			}, nil
		},
	}
	service, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Open shared Hub entry: %v", err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Errorf("close shared Hub entry: %v", err)
		}
	})

	extraClient := seedSharedOrganization(t, service, provider, service.sharedHub.runtime, keys, "org_extra", "extra", "Extra", "user_extra", "extra@example.test", "extra-project")
	var extraProjectID string
	if err := admin.QueryRowContext(t.Context(), `SELECT id FROM public.projects WHERE organization_id = $1`, "org_extra").Scan(&extraProjectID); err != nil {
		t.Fatalf("lookup org_extra project: %v", err)
	}
	_, extraPage := extraClient.Get("/organizations/org_extra/app/bootstrap")
	createdExtra := attachmentRequest(t, extraClient, http.MethodPost, "/api/v2/organizations/org_extra/projects/"+extraProjectID+"/work-items", harness.JSONBody(t, map[string]any{
		"title":           "Project while cache is full",
		"body":            "Body",
		"state":           "Backlog",
		"idempotency_key": "reclaim-extra-1",
	}), map[string]string{
		"Content-Type": "application/json",
		"X-CSRF-Token": csrfFrom(t, extraPage),
	})
	if createdExtra.Code != http.StatusOK && createdExtra.Code != http.StatusCreated {
		t.Fatalf("create work item for org_extra = %d: %s", createdExtra.Code, createdExtra.Body.String())
	}
	var projectedBefore int
	if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM public.native_board_items WHERE organization_id = $1`, "org_extra").Scan(&projectedBefore); err != nil {
		t.Fatalf("count org_extra board items before maintenance: %v", err)
	}
	if projectedBefore != 0 {
		t.Fatalf("org_extra board items before maintenance = %d, want 0", projectedBefore)
	}
	if err := service.sharedHub.Stop("org_extra"); err != nil {
		t.Fatalf("stop org_extra before capacity test: %v", err)
	}

	provisionMinimal := func(id string) Organization {
		t.Helper()
		org := Organization{
			ID:         id,
			Slug:       id,
			ProviderID: "p_" + id,
			Name:       id,
			State:      "ready",
			Endpoint:   "unix:/unused/" + id + ".sock",
			Generation: 1,
			Managed:    true,
		}
		if _, err := service.Registry().Register(t.Context(), org); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
		if err := service.sharedHub.ProvisionTenant(t.Context(), org); err != nil {
			t.Fatalf("provision %s: %v", id, err)
		}
		return org
	}

	activeTenants := make([]*servedTenant, 0, hubmaintenance.TenantLimit)
	t.Cleanup(func() {
		for _, tenant := range activeTenants {
			service.sharedHub.release(context.Background(), tenant)
		}
	})
	for i := range hubmaintenance.TenantLimit {
		org := provisionMinimal(fmt.Sprintf("org_active_%02d", i))
		tenant, err := service.sharedHub.acquireTenant(t.Context(), org)
		if err != nil {
			t.Fatalf("acquire active %s: %v", org.ID, err)
		}
		activeTenants = append(activeTenants, tenant)
	}
	for i := range hubmaintenance.TenantLimit {
		org := provisionMinimal(fmt.Sprintf("org_idle_%02d", i))
		if err := service.sharedHub.ensureTenant(t.Context(), org); err != nil {
			t.Fatalf("ensure idle %s: %v", org.ID, err)
		}
	}

	service.sharedHub.mu.Lock()
	totalBefore := len(service.sharedHub.tenants)
	idleBefore := service.sharedHub.idle.Len()
	service.sharedHub.mu.Unlock()
	wantCapacity := service.sharedHub.idleLimit + hubmaintenance.TenantLimit
	if totalBefore != wantCapacity || idleBefore != service.sharedHub.idleLimit {
		t.Fatalf("cache before extra = %d total / %d idle, want %d total / %d idle", totalBefore, idleBefore, wantCapacity, service.sharedHub.idleLimit)
	}

	// While all 32 active tenants remain held open and 32 idle tenants fill the cache,
	// an uncached organization must reclaim an idle slot to serve a request and run maintenance.
	resp := extraClient.Do(http.MethodGet, "/api/v2/organizations/org_extra/projects", nil, map[string]string{"Accept": "application/json"})
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Body, "extra-project") {
		t.Fatalf("GET projects for org_extra at full cache = %d: %s", resp.StatusCode, resp.Body)
	}
	if err := service.sharedHub.Stop("org_extra"); err != nil {
		t.Fatalf("stop org_extra before maintenance check: %v", err)
	}
	if err := service.sharedHub.ensureTenant(t.Context(), Organization{ID: "org_idle_00", ProviderID: "p_org_idle_00", Generation: 1}); err != nil {
		t.Fatalf("refill idle cache: %v", err)
	}
	var stepItems int
	extraScheduler, err := hubmaintenance.New(staticTenantPage([]hubmaintenance.Tenant{{Organization: "org_extra", Generation: 1}}), []hubmaintenance.Feature{{
		Name:  "board-dirty",
		Bytes: hubmaintenance.ByteLimit / hubmaintenance.TenantLimit,
		Step: func(ctx context.Context, tenant hubmaintenance.Tenant, budget hubmaintenance.Budget) (hubmaintenance.Outcome, error) {
			outcome, err := service.sharedHub.step(ctx, tenant, budget, "board-dirty")
			stepItems += outcome.Items
			return outcome, err
		},
	}})
	if err != nil {
		t.Fatalf("new extra scheduler: %v", err)
	}
	if err := extraScheduler.Tick(t.Context()); err != nil {
		t.Fatalf("maintenance tick for org_extra at full cache: %v", err)
	}
	if stepItems == 0 {
		t.Fatal("board-dirty maintenance for org_extra processed 0 items")
	}
	var projectedAfter int
	if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM public.native_board_items WHERE organization_id = $1`, "org_extra").Scan(&projectedAfter); err != nil {
		t.Fatalf("count org_extra board items after maintenance: %v", err)
	}
	if projectedAfter != 1 {
		t.Fatalf("org_extra board items after maintenance = %d, want 1", projectedAfter)
	}
	service.sharedHub.mu.Lock()
	for i := range hubmaintenance.TenantLimit {
		id := fmt.Sprintf("org_active_%02d", i)
		entry, ok := service.sharedHub.tenants[id]
		if !ok || entry.users <= 0 {
			service.sharedHub.mu.Unlock()
			t.Fatalf("active tenant %s was not kept pinned: present=%t entry=%v", id, ok, entry)
		}
	}
	service.sharedHub.mu.Unlock()
}

func TestSharedHubAllocatorBoundsProvisioningAndDeletionTicks(t *testing.T) {
	admin := requiredSharedPostgresDatabase(t)
	platformConn := createPostgresRoleConnection(t, admin, postgres.PlatformRoleName)
	runtimeConn := createPostgresRoleConnection(t, admin, postgres.RuntimeRoleName)
	platformPoolCfg, err := platformConn.PoolConfig()
	if err != nil {
		t.Fatal(err)
	}
	objects := newSpacesFixture(t, false)
	keys := sharedHubTestKeyring(t)
	provider := newFakeProvider()
	var logs lockedBuffer
	cfg := secretEntryConfig(t, &logs)
	cfg.Transport = nil
	cfg.Provider = provider
	cfg.Now = time.Now
	cfg.allocatorPageSize = 2
	cfg.Storage = StorageConfig{
		Backend:     "postgres",
		PostgresDSN: platformPoolCfg.ConnString(),
		Pool:        platformstore.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
	}
	attachments := objects.Config()
	attachments.Endpoint = "https://storage.example.test"
	cfg.Attachments, cfg.AttachmentTransport = &attachments, objects.Transport
	pubKey := cfg.SigningKey.Public().(ed25519.PublicKey)
	cfg.Allocation = &AllocationConfig{
		MaxConcurrent: 10,
		RetryLimit:    3,
	}
	cfg.SharedHub = &SharedHubConfig{
		runMaintenance: func(_ *hubmaintenance.Scheduler, ctx context.Context, _ func(error)) error {
			<-ctx.Done()
			return ctx.Err()
		},
		Postgres: postgres.Config{
			Connection: runtimeConn,
			Pool:       postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
		},
		Configure: func(spec TenantSpec) ([]byte, error) {
			return []byte(spec.Organization.ID), nil
		},
		TenantConfig: func(_ []byte, spec TenantSpec) (hubserver.Config, error) {
			return hubserver.Config{
				Hosted: &hostedplans.HostedConfig{
					OrganizationID:       spec.Organization.ID,
					WorkOSOrganizationID: spec.Organization.ProviderID,
					PublicURL:            spec.PublicURL,
					Provider:             provider,
					Plans:                sharedHubTestPlans(),
					SharedEntry: &hostedplans.HostedSharedEntry{
						Issuer:     spec.Issuer,
						PublicKeys: []ed25519.PublicKey{pubKey},
						Generation: spec.Organization.Generation,
						ResolveKey: spec.ResolveKey,
					},
				},
				SecretKeys:    keys,
				Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
				Content:       spec.Content,
				RunDetails:    spec.RunDetails,
				Icons:         spec.Icons,
				ArchiveReader: spec.ReadArchive,
			}, nil
		},
	}
	service, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Open shared Hub entry: %v", err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Errorf("close shared Hub entry: %v", err)
		}
	})
	service.stopAllocator()
	<-service.allocatorDone

	now := time.Now().UTC()
	insertRequested := func(id string, nextAttempt *time.Time) {
		t.Helper()
		_, err := admin.ExecContext(t.Context(),
			`INSERT INTO platform.organizations(id,slug,provider_id,name,state,endpoint,generation,managed,creator_subject,creator_email,step,attempts,next_attempt_at,created_at,updated_at) VALUES($1,$1,'',$1,'requested',$2,1,true,'user_creator','creator@example.test','',0,$3,$4,$4)`,
			id, "unix:/unused/"+id+".sock", nextAttempt, now,
		)
		if err != nil {
			t.Fatalf("insert requested org %s: %v", id, err)
		}
	}
	future := now.Add(10 * time.Minute)
	insertRequested("org_alloc_01", &future)
	insertRequested("org_alloc_02", &future)
	insertRequested("org_alloc_03", nil)
	insertRequested("org_alloc_04", nil)
	insertRequested("org_alloc_05", nil)
	insertRequested("org_alloc_06", nil)

	orgState := func(id string) string {
		t.Helper()
		var state string
		if err := admin.QueryRowContext(t.Context(), `SELECT state FROM platform.organizations WHERE id=$1`, id).Scan(&state); err != nil {
			t.Fatalf("query state %s: %v", id, err)
		}
		return state
	}

	bgCtx := entryBackground(t.Context())
	service.provisionDue(bgCtx)
	for _, want := range []struct {
		id, state string
	}{
		{"org_alloc_01", "requested"},
		{"org_alloc_02", "requested"},
		{"org_alloc_03", "ready"},
		{"org_alloc_04", "ready"},
		{"org_alloc_05", "requested"},
		{"org_alloc_06", "requested"},
	} {
		if got := orgState(want.id); got != want.state {
			t.Fatalf("after tick 1 %s state = %q, want %q", want.id, got, want.state)
		}
	}

	service.provisionDue(bgCtx)
	for _, want := range []struct {
		id, state string
	}{
		{"org_alloc_01", "requested"},
		{"org_alloc_02", "requested"},
		{"org_alloc_05", "ready"},
		{"org_alloc_06", "ready"},
	} {
		if got := orgState(want.id); got != want.state {
			t.Fatalf("after tick 2 %s state = %q, want %q", want.id, got, want.state)
		}
	}

	if _, err := admin.ExecContext(t.Context(), `UPDATE platform.organizations SET next_attempt_at = $1 WHERE id IN ('org_alloc_01', 'org_alloc_02')`, now.Add(-time.Second)); err != nil {
		t.Fatalf("make retry orgs due: %v", err)
	}
	service.provisionDue(bgCtx)
	for _, id := range []string{"org_alloc_01", "org_alloc_02"} {
		if got := orgState(id); got != "ready" {
			t.Fatalf("after retry window %s state = %q, want ready", id, got)
		}
	}

	for _, id := range []string{"org_del_01", "org_del_02", "org_del_03"} {
		if _, err := admin.ExecContext(t.Context(),
			`INSERT INTO platform.organizations(id,slug,provider_id,name,state,endpoint,generation,managed,created_at,updated_at) VALUES($1,$1,$2,$1,'deleting',$3,1,true,$4,$4)`,
			id, "p_"+id, "unix:/unused/"+id+".sock", now,
		); err != nil {
			t.Fatalf("insert deleting org %s: %v", id, err)
		}
	}

	service.resumeDeletions(bgCtx)
	for _, want := range []struct {
		id, state string
	}{
		{"org_del_01", "deleted"},
		{"org_del_02", "deleted"},
		{"org_del_03", "deleting"},
	} {
		if got := orgState(want.id); got != want.state {
			t.Fatalf("after deletion tick 1 %s state = %q, want %q", want.id, got, want.state)
		}
	}

	service.resumeDeletions(bgCtx)
	if got := orgState("org_del_03"); got != "deleted" {
		t.Fatalf("after deletion tick 2 org_del_03 state = %q, want deleted", got)
	}
}

type staticTenantPage []hubmaintenance.Tenant

func (p staticTenantPage) Page(_ context.Context, after string, limit int) ([]hubmaintenance.Tenant, error) {
	if after != "" || limit <= 0 {
		return nil, nil
	}
	return p, nil
}

func TestSharedHubPreservesRunnerAdmissionWindowAcrossTenantEviction(t *testing.T) {
	admin := requiredSharedPostgresDatabase(t)
	platformConn := createPostgresRoleConnection(t, admin, postgres.PlatformRoleName)
	runtimeConn := createPostgresRoleConnection(t, admin, postgres.RuntimeRoleName)
	platformPoolCfg, err := platformConn.PoolConfig()
	if err != nil {
		t.Fatal(err)
	}
	objects := newSpacesFixture(t, false)
	keys := sharedHubTestKeyring(t)
	provider := newFakeProvider()
	var logs lockedBuffer
	var clockMu sync.Mutex
	currentTime := time.Now().UTC()
	now := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		currentTime = currentTime.Add(d)
		clockMu.Unlock()
	}

	cfg := secretEntryConfig(t, &logs)
	cfg.Transport = nil
	cfg.Provider = provider
	cfg.Now = time.Now
	cfg.Storage = StorageConfig{
		Backend:     "postgres",
		PostgresDSN: platformPoolCfg.ConnString(),
		Pool:        platformstore.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
	}
	attachments := objects.Config()
	attachments.Endpoint = "https://storage.example.test"
	cfg.Attachments, cfg.AttachmentTransport = &attachments, objects.Transport
	pubKey := cfg.SigningKey.Public().(ed25519.PublicKey)
	cfg.SharedHub = &SharedHubConfig{
		runMaintenance: func(_ *hubmaintenance.Scheduler, ctx context.Context, _ func(error)) error {
			<-ctx.Done()
			return ctx.Err()
		},
		Postgres: postgres.Config{
			Connection: runtimeConn,
			Pool:       postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
		},
		Configure: func(spec TenantSpec) ([]byte, error) {
			return []byte(spec.Organization.ID), nil
		},
		TenantConfig: func(_ []byte, spec TenantSpec) (hubserver.Config, error) {
			return hubserver.Config{
				Hosted: &hostedplans.HostedConfig{
					OrganizationID:       spec.Organization.ID,
					WorkOSOrganizationID: spec.Organization.ProviderID,
					PublicURL:            spec.PublicURL,
					Provider:             provider,
					Plans:                sharedHubTestPlans(),
					SharedEntry: &hostedplans.HostedSharedEntry{
						Issuer:     spec.Issuer,
						PublicKeys: []ed25519.PublicKey{pubKey},
						Generation: spec.Organization.Generation,
						ResolveKey: spec.ResolveKey,
					},
				},
				SecretKeys:    keys,
				Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
				Clock:         now,
				Content:       spec.Content,
				RunDetails:    spec.RunDetails,
				Icons:         spec.Icons,
				ArchiveReader: spec.ReadArchive,
			}, nil
		},
	}
	service, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Open shared Hub entry: %v", err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Errorf("close shared Hub entry: %v", err)
		}
	})
	service.sharedHub.mu.Lock()
	service.sharedHub.idleLimit = 1
	service.sharedHub.mu.Unlock()

	ownerClient := seedSharedOrganization(t, service, provider, service.sharedHub.runtime, keys, "org_runner_evict", "runner-evict", "Runner Evict", "user_runner_evict", "runner-evict@example.test", "runner-project")
	other1 := seedSharedOrganization(t, service, provider, service.sharedHub.runtime, keys, "org_evict_one", "evict-one", "Evict One", "user_evict_one", "evict1@example.test", "evict-one-proj")
	other2 := seedSharedOrganization(t, service, provider, service.sharedHub.runtime, keys, "org_evict_two", "evict-two", "Evict Two", "user_evict_two", "evict2@example.test", "evict-two-proj")
	var projectID string
	if err := admin.QueryRowContext(t.Context(), `SELECT id FROM public.projects WHERE organization_id = $1`, "org_runner_evict").Scan(&projectID); err != nil {
		t.Fatalf("lookup org_runner_evict project: %v", err)
	}
	_, ownerPage := ownerClient.Get("/organizations/org_runner_evict/app/bootstrap")
	binding := runnerauth.NewBinding()
	enrollBody, err := json.Marshal(runnerauth.EnrollmentRequest{
		Binding:    binding,
		ProjectIDs: []tracker.ProjectID{tracker.ProjectID(projectID)},
		Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat},
		TTLSeconds: 900,
	})
	if err != nil {
		t.Fatal(err)
	}
	enrollRec := attachmentRequest(t, ownerClient, http.MethodPost, "/api/v2/organizations/org_runner_evict/runner-enrollments", bytes.NewReader(enrollBody), map[string]string{
		"Content-Type": "application/json",
		"X-CSRF-Token": csrfFrom(t, ownerPage),
	})
	if enrollRec.Code != http.StatusCreated {
		t.Fatalf("runner enrollment = %d: %s", enrollRec.Code, enrollRec.Body.String())
	}
	var issued runnerauth.Enrollment
	if err := json.Unmarshal(enrollRec.Body.Bytes(), &issued); err != nil {
		t.Fatalf("decode enrollment: %v", err)
	}
	runnerToken, err := apikey.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	redeemBody, err := json.Marshal(runnerauth.Redemption{
		BackendIsolation: isolation.Report{"codex": {isolation.Sandbox, isolation.NativeTrusted}},
		Binding:          binding,
		Credential:       runnerToken,
		Hostname:         "evict-runner-host",
		DisplayName:      "evict-runner-host",
		Capacity:         0,
		Version:          "test",
		OS:               "linux",
		Architecture:     "amd64",
	})
	if err != nil {
		t.Fatal(err)
	}
	redeemReq := httptest.NewRequest(http.MethodPost, testPublicURL+"/organizations/org_runner_evict/api/v2/organizations/org_runner_evict/runner-enrollments/redeem", bytes.NewReader(redeemBody))
	redeemReq.Header.Set("Authorization", "Bearer "+issued.Token)
	redeemReq.Header.Set("Content-Type", "application/json")
	redeemRec := httptest.NewRecorder()
	service.Handler().ServeHTTP(redeemRec, redeemReq)
	if redeemRec.Code != http.StatusCreated {
		t.Fatalf("runner redemption = %d: %s", redeemRec.Code, redeemRec.Body.String())
	}

	runnerGet := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, testPublicURL+"/organizations/org_runner_evict/api/v2/organizations/org_runner_evict/projects/"+projectID+"/work-items", nil)
		req.Header.Set("Authorization", "Bearer "+runnerToken)
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		service.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Capacity 0 gives 240 requests per minute. Exhaust the allowance and verify HTTP 429.
	for i := range 240 {
		rec := runnerGet()
		if rec.Code != http.StatusOK {
			t.Fatalf("runner request %d = %d: %s", i+1, rec.Code, rec.Body.String())
		}
	}
	if rec := runnerGet(); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("runner request 241 before eviction = %d, want 429: %s", rec.Code, rec.Body.String())
	}

	// Trigger ordinary idle cache eviction by serving two other organizations with idleLimit=1.
	if resp := other1.Do(http.MethodGet, "/api/v2/organizations/org_evict_one/projects", nil, map[string]string{"Accept": "application/json"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET org_evict_one projects = %d: %s", resp.StatusCode, resp.Body)
	}
	if resp := other2.Do(http.MethodGet, "/api/v2/organizations/org_evict_two/projects", nil, map[string]string{"Accept": "application/json"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET org_evict_two projects = %d: %s", resp.StatusCode, resp.Body)
	}
	service.sharedHub.mu.Lock()
	_, stillCached := service.sharedHub.tenants["org_runner_evict"]
	service.sharedHub.mu.Unlock()
	if stillCached {
		t.Fatal("org_runner_evict was not evicted from idle cache")
	}

	// Reopening the evicted tenant in the same minute must still reject the runner with HTTP 429.
	if rec := runnerGet(); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("runner request after eviction in same minute = %d, want 429: %s", rec.Code, rec.Body.String())
	}

	// Once the minute window expires, the runner is admitted again.
	advance(time.Minute)
	if rec := runnerGet(); rec.Code != http.StatusOK {
		t.Fatalf("runner request after window expiry = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}
