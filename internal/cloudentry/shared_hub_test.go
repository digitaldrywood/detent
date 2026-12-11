package cloudentry

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/cloudentry/internal/harness"
	"github.com/digitaldrywood/detent/internal/cloudentry/platformstore"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/pgtransport"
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
			{PlanReference: hostedplans.PlanReference{ID: "free", Version: 1}, Features: []string{"collaboration", "native_execution"}, Allowances: map[string]int64{"projects": 5, "api_mutations": 100}},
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

	seedSharedOrganization(t, service, provider, service.sharedHub.runtime, keys, "org_page_a", "page-a", "Page A", "user_pa", "pa@example.test", "proj-a")
	seedSharedOrganization(t, service, provider, service.sharedHub.runtime, keys, "org_page_b", "page-b", "Page B", "user_pb", "pb@example.test", "proj-b")

	// Occupy the sole serving slot on the platform registry pool with an open serving transaction.
	tx, err := service.registry.store.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("BeginTx serving slot: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(t.Context()) })

	// Page must use background admission so it succeeds even while all serving slots are occupied.
	tenants, err := service.sharedHub.Page(t.Context(), "", 10)
	if err != nil {
		t.Fatalf("sharedHub.Page while serving slot occupied: %v", err)
	}
	if len(tenants) != 2 || tenants[0].Organization != "org_page_a" || tenants[1].Organization != "org_page_b" {
		t.Fatalf("sharedHub.Page = %+v, want [org_page_a, org_page_b]", tenants)
	}
}
