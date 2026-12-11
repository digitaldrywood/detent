package hubserver

import (
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type sharedRuntimeRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn sharedRuntimeRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func openSharedRuntimeTestHost(t *testing.T) (*HostedRuntime, *sql.DB) {
	t.Helper()
	admin := postgresStartupTemplate.Database(t)
	conn := startupConnection(t, admin, postgres.RuntimeRoleName, "NOSUPERUSER NOBYPASSRLS")
	rt, err := OpenHostedRuntime(t.Context(), postgres.Config{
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
	return rt, admin
}

func sharedRuntimeFeature(t *testing.T, s *Service, name string) hubmaintenance.Feature {
	t.Helper()
	for _, f := range s.SharedMaintenanceFeatures() {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("shared maintenance feature %q not found", name)
	return hubmaintenance.Feature{}
}

func sharedRuntimeHostedConfig(t *testing.T, orgID tracker.OrganizationID, slug string) *hostedplans.HostedConfig {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	plans := hostedplans.PilotPlans()
	return &hostedplans.HostedConfig{
		OrganizationID:       string(orgID),
		WorkOSOrganizationID: "workos_" + string(orgID),
		PublicURL:            "https://" + slug + ".example.test",
		Provider:             newHostedSecurityProvider(),
		Plans:                &plans,
		SharedEntry: &hostedplans.HostedSharedEntry{
			Issuer:     "detent-cloud-test",
			PublicKeys: []ed25519.PublicKey{pub},
			Generation: 1,
		},
	}
}

func registerSharedRuntimeOrg(t *testing.T, admin *sql.DB, orgID tracker.OrganizationID, slug string, now time.Time) {
	t.Helper()
	if _, err := admin.ExecContext(t.Context(),
		`INSERT INTO platform.organizations(id,provider_id,name,state,endpoint,generation,created_at,updated_at) VALUES($1,$2,$3,'ready','shared:in-process',1,$4,$4) ON CONFLICT (id) DO NOTHING`,
		string(orgID), "workos_"+string(orgID), slug, now,
	); err != nil {
		t.Fatalf("register platform.organizations(%s): %v", orgID, err)
	}
}

func seedSharedRuntimeOrganization(t *testing.T, rt *HostedRuntime, admin *sql.DB, orgID tracker.OrganizationID, slug string, cfg Config) (*Service, tracker.ProjectID) {
	t.Helper()
	if cfg.Hosted == nil {
		cfg.Hosted = sharedRuntimeHostedConfig(t, orgID, slug)
	}
	if cfg.SecretKeys == nil {
		cfg.SecretKeys = secretTestKeys(t, "1", "1")
	}
	if cfg.Logger == nil {
		cfg.Logger = discardLogger()
	}
	if cfg.RunDetails == nil {
		cfg.RunDetails = &memoryRunDetails{}
	}
	now := time.Now().UTC()
	if cfg.Clock != nil {
		now = cfg.Clock().UTC()
	}
	registerSharedRuntimeOrg(t, admin, orgID, slug, now)
	if err := rt.ProvisionTenant(t.Context(), orgID, slug, slug, cfg); err != nil {
		t.Fatalf("ProvisionTenant(%s): %v", orgID, err)
	}
	service, err := rt.OpenTenant(t.Context(), orgID, cfg)
	if err != nil {
		t.Fatalf("OpenTenant(%s): %v", orgID, err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Errorf("close tenant service %s: %v", orgID, err)
		}
	})
	var projectID tracker.ProjectID
	if err := service.config.TenantRepository.WriteTenant(t.Context(), orgID, corestore.Background, func(w tenantstore.Writer) error {
		project, err := w.CreateProject(t.Context(), corestore.Project{
			OrganizationID: orgID,
			ID:             tracker.ProjectID("prj_" + slug),
			Name:           slug + "-project",
			Slug:           slug + "-project",
			Profile:        "native",
			WorkflowSource: "example",
			CreatedAt:      service.config.Clock(),
		})
		if err != nil {
			return err
		}
		projectID = project.ID
		return nil
	}); err != nil {
		t.Fatalf("create project for %s: %v", orgID, err)
	}
	return service, projectID
}

func TestSharedRuntimeSpriteWakeRunsAfterStartup(t *testing.T) {
	rt, admin := openSharedRuntimeTestHost(t)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	keys := secretTestKeys(t, "1", "1")
	woke := make(chan string, 1)
	var hits atomic.Int32
	client := &http.Client{Transport: sharedRuntimeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hits.Add(1)
		select {
		case woke <- req.URL.Path:
		default:
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{}`)),
		}, nil
	})}
	orgID := tracker.OrganizationID("org_sprite_shared")
	service, projectID := seedSharedRuntimeOrganization(t, rt, admin, orgID, "sprite-shared", Config{
		SecretKeys:        keys,
		SpritesHTTPClient: client,
		Clock:             func() time.Time { return now },
	})
	envelope, err := keys.Seal([]byte("sprites-token-fixture"), secretAAD(string(orgID), string(projectID), flySpritesToken))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(t.Context(), `INSERT INTO machines(organization_id,id,hostname,sprite_name,capacity,version,last_heartbeat_at,registered_at,updated_at) VALUES($1,'machine_sprite_1','sprite-1','sprite-1',1,'fixture',$2,$2,$2)`, string(orgID), now.Add(-time.Hour)); err != nil {
		t.Fatalf("seed machine: %v", err)
	}
	if err := service.config.TenantRepository.WriteTenant(t.Context(), orgID, corestore.Background, func(w tenantstore.Writer) error {
		if err := w.StoreAccessSecret(t.Context(), accessstore.Secret{
			OrganizationID:   orgID,
			ProjectID:        projectID,
			Kind:             flySpritesToken,
			OrganizationSlug: "sprite-shared",
			Envelope:         envelope,
			UpdatedAt:        now,
		}, accessstore.SecretAudit{
			OrganizationID: orgID,
			ProjectID:      projectID,
			Kind:           flySpritesToken,
			Actor:          "admin",
			Event:          "set",
			KeyVersion:     envelope.Version,
			RecordedAt:     now,
		}); err != nil {
			return err
		}
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{
			OrganizationID: orgID,
			ID:             "tok_sprite_1",
			Name:           "sprite-1",
			Hash:           apikey.HashToken("sprite-runner-token-1"),
			Scope:          "worker",
			NativeOnly:     true,
			Kind:           "service",
			ProjectAccess:  "all",
			CreatedAt:      now.Add(-time.Hour),
			UpdatedAt:      now.Add(-time.Hour),
		}); err != nil {
			return err
		}
		if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{
			OrganizationID: orgID,
			ID:             "enr_sprite_1",
			Scope:          "organization",
			TokenHash:      apikey.HashToken("enr-sprite-1"),
			Operations:     []string{"claim"},
			CreatedBy:      "admin",
			CreatedAt:      now.Add(-time.Hour),
			ExpiresAt:      now.Add(24 * time.Hour),
		}); err != nil {
			return err
		}
		if err := w.CreateRunnerIdentity(t.Context(), runnerstore.Identity{
			OrganizationID:  orgID,
			RunnerID:        "runner_sprite_1",
			MachineID:       "machine_sprite_1",
			TokenID:         "tok_sprite_1",
			EnrollmentID:    "enr_sprite_1",
			Scope:           "organization",
			State:           "active",
			Revision:        1,
			HostServices:    []string{},
			Operations:      []string{"claim"},
			CreatedAt:       now.Add(-time.Hour),
			ExpiresAt:       now.Add(24 * time.Hour),
			LastHeartbeatAt: now.Add(-time.Hour),
		}); err != nil {
			return err
		}
		return w.CreateRunnerSpriteMembership(t.Context(), runnerstore.SpriteMembership{
			OrganizationID:       orgID,
			Name:                 "sprite-1",
			ProviderOrganization: "sprite-shared",
			TokenProjectID:       projectID,
			EnrollmentID:         "enr_sprite_1",
			State:                "enrolled",
			IdleSince:            now.Add(-time.Hour),
			CreatedAt:            now.Add(-time.Hour),
		})
	}); err != nil {
		t.Fatalf("seed sprite secret and membership: %v", err)
	}
	if _, err := admin.ExecContext(t.Context(), `INSERT INTO organization_sprite_pools(organization_id,min_runners,max_runners,idle_seconds,configured_by,revision,isolation_tier,share_idle_capacity,placement_mode,todo_threshold,overflow_slots,max_sprite_slots) VALUES($1,1,2,300,'admin',1,'sandbox',false,'blended',0,0,2)`, string(orgID)); err != nil {
		t.Fatalf("seed organization_sprite_pools: %v", err)
	}

	service.wakeSpritesForUrgentUpdate(t.Context(), orgID)
	select {
	case path := <-woke:
		if !strings.Contains(path, "sprite-1") {
			t.Fatalf("unexpected Sprite wake request path %q", path)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for Sprite wake after shared startup (hits=%d)", hits.Load())
	}
}

func TestSharedRuntimeMaintenanceRunsOmittedStepsForTwoOrganizations(t *testing.T) {
	rt, admin := openSharedRuntimeTestHost(t)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	v1Keys := secretTestKeys(t, "1", "1")
	v2Keys := secretTestKeys(t, "2", "1", "2")

	orgs := []struct {
		id   tracker.OrganizationID
		slug string
	}{
		{id: "org_maint_alpha", slug: "maint-alpha"},
		{id: "org_maint_beta", slug: "maint-beta"},
	}
	type orgState struct {
		service        *Service
		projectID      tracker.ProjectID
		conversationID string
		sessionID      int64
	}
	states := make(map[tracker.OrganizationID]orgState, len(orgs))

	for _, o := range orgs {
		svc, projID := seedSharedRuntimeOrganization(t, rt, admin, o.id, o.slug, Config{
			SecretKeys:   v2Keys,
			Conversation: &ConversationConfig{Enabled: true, SettleWindow: 10 * time.Minute},
			Clock:        func() time.Time { return now },
		})
		convID := conversation.NewConversationID()
		envelope, err := v1Keys.Seal([]byte("secret-"+o.slug), secretAAD(string(o.id), string(projID), flySpritesToken))
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.config.TenantRepository.WriteTenant(t.Context(), o.id, corestore.Background, func(w tenantstore.Writer) error {
			if err := w.StoreAccessSecret(t.Context(), accessstore.Secret{
				OrganizationID:   o.id,
				ProjectID:        projID,
				Kind:             flySpritesToken,
				OrganizationSlug: o.slug,
				Envelope:         envelope,
				UpdatedAt:        now.Add(-time.Hour),
			}, accessstore.SecretAudit{
				OrganizationID: o.id,
				ProjectID:      projID,
				Kind:           flySpritesToken,
				Actor:          "admin",
				Event:          "set",
				KeyVersion:     envelope.Version,
				RecordedAt:     now.Add(-time.Hour),
			}); err != nil {
				return err
			}
			idleAt := now.Add(-time.Hour)
			principalID := "principal_" + o.slug
			if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{
				OrganizationID: o.id,
				ID:             principalID,
				Name:           principalID,
				Hash:           apikey.HashToken("token-" + principalID),
				Scope:          "operator",
				NativeOnly:     true,
				Kind:           "service",
				ProjectAccess:  "all",
				CreatedAt:      idleAt,
				UpdatedAt:      idleAt,
			}); err != nil {
				return err
			}
			if _, err := w.CreateConversation(t.Context(), conversationstore.Conversation{
				OrganizationID:   o.id,
				ProjectID:        projID,
				ID:               convID,
				OwnerPrincipalID: principalID,
				Origin:           "user",
				Title:            "Idle " + o.slug,
				Visibility:       conversation.VisibilityPrivate,
				Status:           conversation.StatusActive,
				Revision:         1,
				Execution:        conversation.Execution{Status: conversation.ExecutionIdle, UpdatedAt: idleAt},
				Preferences:      conversation.DefaultPreferences(),
				CreatedAt:        idleAt,
				UpdatedAt:        idleAt,
			}); err != nil {
				return err
			}
			expiredAuditAt := now.Add(-40 * 24 * time.Hour)
			if _, err := w.RecordAccessAudit(t.Context(), accessstore.Audit{
				OrganizationID: o.id,
				ActualActor:    "admin",
				Event:          "test_expired_retention",
				Route:          "/api/v2/projects",
				ProjectID:      projID,
				Status:         http.StatusOK,
				RecordedAt:     expiredAuditAt,
				RecordedAtNS:   expiredAuditAt.UnixNano(),
			}); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatalf("seed tenant %s: %v", o.id, err)
		}
		if svc.requestMetrics != nil {
			svc.requestMetrics.Record(now, "/api/v2/projects", "browser", "caller", http.StatusOK, 15*time.Millisecond)
		}
		states[o.id] = orgState{service: svc, projectID: projID, conversationID: convID}
	}

	for _, o := range orgs {
		st := states[o.id]
		tenant := st.service.MaintenanceTenant()
		budget := hubmaintenance.Budget{Items: hubmaintenance.MinItems, Bytes: 16 << 20}
		stepCtx := budget.Context(t.Context(), tenant)
		for _, featureName := range []string{"search-refresh", "native-housekeeping", "conversations"} {
			feature := sharedRuntimeFeature(t, st.service, featureName)
			if _, err := st.service.RunSharedMaintenanceStep(stepCtx, tenant, budget, feature); err != nil {
				t.Fatalf("%s step %s: %v", o.id, featureName, err)
			}
		}

		// Verify secret was rewrapped from v1 to v2.
		var secretVersion int
		if err := st.service.config.TenantRepository.ReadTenant(t.Context(), o.id, corestore.Background, func(r tenantstore.Reader) error {
			secret, err := r.AccessSecret(t.Context(), st.projectID, flySpritesToken)
			if err != nil {
				return err
			}
			secretVersion = secret.Envelope.Version
			return nil
		}); err != nil {
			t.Fatalf("read secret for %s: %v", o.id, err)
		}
		if secretVersion != 2 {
			t.Fatalf("%s secret version = %d, want 2 (rewrapped)", o.id, secretVersion)
		}

		// Verify expired access audit was pruned by native retention.
		var remainingAudits int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM hosted_audit WHERE organization_id=$1 AND event='test_expired_retention'`, string(o.id)).Scan(&remainingAudits); err != nil {
			t.Fatalf("count hosted_audit for %s: %v", o.id, err)
		}
		if remainingAudits != 0 {
			t.Fatalf("%s expired access audit not pruned by native retention (remaining=%d)", o.id, remainingAudits)
		}

		// Verify request metrics were flushed to PostgreSQL.
		var flushedWindows int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM request_metric_windows WHERE organization_id=$1`, string(o.id)).Scan(&flushedWindows); err != nil {
			t.Fatalf("count request_metric_windows for %s: %v", o.id, err)
		}
		if flushedWindows == 0 {
			t.Fatalf("%s request metrics were not flushed by native-housekeeping", o.id)
		}

		// Verify idle conversation was settled.
		var status conversation.Status
		if err := st.service.config.TenantRepository.ReadTenant(t.Context(), o.id, corestore.Background, func(r tenantstore.Reader) error {
			conv, err := r.Conversation(t.Context(), st.projectID, st.conversationID)
			if err != nil {
				return err
			}
			status = conv.Status
			return nil
		}); err != nil {
			t.Fatalf("read conversation for %s: %v", o.id, err)
		}
		if status != conversation.StatusSettled {
			t.Fatalf("%s conversation status = %q, want %q", o.id, status, conversation.StatusSettled)
		}
	}
}

func TestSharedRuntimeConversationRecoveryBoundedAcrossEviction(t *testing.T) {
	rt, admin := openSharedRuntimeTestHost(t)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	orgID := tracker.OrganizationID("org_conv_recovery")
	cfg := Config{
		Hosted:       sharedRuntimeHostedConfig(t, orgID, "conv-recovery"),
		SecretKeys:   secretTestKeys(t, "1", "1"),
		Logger:       discardLogger(),
		RunDetails:   &memoryRunDetails{},
		Conversation: &ConversationConfig{Enabled: true, SettleWindow: time.Hour},
		Clock:        func() time.Time { return now },
	}
	registerSharedRuntimeOrg(t, admin, orgID, "conv-recovery", now)
	if err := rt.ProvisionTenant(t.Context(), orgID, "conv-recovery", "conv-recovery", cfg); err != nil {
		t.Fatalf("ProvisionTenant: %v", err)
	}
	initial, err := rt.OpenTenant(t.Context(), orgID, cfg)
	if err != nil {
		t.Fatalf("initial OpenTenant: %v", err)
	}
	var projectID tracker.ProjectID
	if err := initial.config.TenantRepository.WriteTenant(t.Context(), orgID, corestore.Background, func(w tenantstore.Writer) error {
		project, err := w.CreateProject(t.Context(), corestore.Project{
			OrganizationID: orgID,
			ID:             "prj_conv_recovery",
			Name:           "conv-project",
			Slug:           "conv-project",
			Profile:        "native",
			WorkflowSource: "example",
			CreatedAt:      now,
		})
		if err != nil {
			return err
		}
		projectID = project.ID
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{
			OrganizationID: orgID,
			ID:             "principal_conv_recovery",
			Name:           "principal_conv_recovery",
			Hash:           apikey.HashToken("token-conv-recovery"),
			Scope:          "operator",
			NativeOnly:     true,
			Kind:           "service",
			ProjectAccess:  "all",
			CreatedAt:      now,
			UpdatedAt:      now,
		}); err != nil {
			return err
		}
		for i := range 12 {
			if _, err := w.CreateConversation(t.Context(), conversationstore.Conversation{
				OrganizationID:   orgID,
				ProjectID:        projectID,
				ID:               conversation.NewConversationID(),
				OwnerPrincipalID: "principal_conv_recovery",
				Origin:           "user",
				Title:            fmt.Sprintf("Backlog %02d", i),
				Visibility:       conversation.VisibilityPrivate,
				Status:           conversation.StatusActive,
				Revision:         1,
				Execution:        conversation.Execution{Status: conversation.ExecutionRunning, UpdatedAt: now},
				Preferences:      conversation.DefaultPreferences(),
				CreatedAt:        now,
				UpdatedAt:        now,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed 12 running conversations: %v", err)
	}
	if err := initial.Close(); err != nil {
		t.Fatalf("close initial tenant: %v", err)
	}

	countRunning := func() int {
		t.Helper()
		var n int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM conversations WHERE organization_id=$1 AND execution_status='running'`, string(orgID)).Scan(&n); err != nil {
			t.Fatalf("count running conversations: %v", err)
		}
		return n
	}

	// Reopening the tenant must NOT run unbounded restart normalization synchronously.
	svc, err := rt.OpenTenant(t.Context(), orgID, cfg)
	if err != nil {
		t.Fatalf("OpenTenant with backlog: %v", err)
	}
	if got := countRunning(); got != 12 {
		t.Fatalf("OpenTenant normalized conversations synchronously: running = %d, want 12", got)
	}

	// Step 1 with budget=5 normalizes at most 5 conversations, leaving 7 running.
	budget := hubmaintenance.Budget{Items: 5, Bytes: 16 << 20}
	tenant := svc.MaintenanceTenant()
	feature := sharedRuntimeFeature(t, svc, "conversations")
	outcome, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, feature)
	if err != nil {
		t.Fatalf("step 1: %v", err)
	}
	if outcome.Items != 5 || !outcome.Progress {
		t.Fatalf("step 1 outcome = %+v, want items=5 progress=true", outcome)
	}
	if got := countRunning(); got != 7 {
		t.Fatalf("after step 1 running = %d, want 7", got)
	}

	// Simulate cache eviction + reopen: must NOT repeat or finish normalization synchronously.
	if err := svc.Close(); err != nil {
		t.Fatalf("close evicted tenant: %v", err)
	}
	svc, err = rt.OpenTenant(t.Context(), orgID, cfg)
	if err != nil {
		t.Fatalf("reopen evicted tenant: %v", err)
	}
	defer func() {
		if err := svc.Close(); err != nil {
			t.Errorf("close reopened tenant: %v", err)
		}
	}()
	if got := countRunning(); got != 7 {
		t.Fatalf("reopen altered running count = %d, want 7", got)
	}

	// Step 2 normalizes 5 more (2 remaining); step 3 finishes the remaining 2.
	feature = sharedRuntimeFeature(t, svc, "conversations")
	tenant = svc.MaintenanceTenant()
	if _, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, feature); err != nil {
		t.Fatalf("step 2: %v", err)
	}
	if got := countRunning(); got != 2 {
		t.Fatalf("after step 2 running = %d, want 2", got)
	}
	if _, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, feature); err != nil {
		t.Fatalf("step 3: %v", err)
	}
	if got := countRunning(); got != 0 {
		t.Fatalf("after step 3 running = %d, want 0", got)
	}
}
