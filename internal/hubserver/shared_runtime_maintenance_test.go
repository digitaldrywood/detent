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
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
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
	rt.startedAt = now
	staleAt := now.Add(-time.Minute)
	liveAt := now.Add(time.Second)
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
	staleIDs := make([]string, 0, 12)
	if err := initial.config.TenantRepository.WriteTenant(t.Context(), orgID, corestore.Background, func(w tenantstore.Writer) error {
		project, err := w.CreateProject(t.Context(), corestore.Project{
			OrganizationID: orgID,
			ID:             "prj_conv_recovery",
			Name:           "conv-project",
			Slug:           "conv-project",
			Profile:        "native",
			WorkflowSource: "example",
			CreatedAt:      staleAt,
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
			CreatedAt:      staleAt,
			UpdatedAt:      staleAt,
		}); err != nil {
			return err
		}
		for i := range 12 {
			id := conversation.NewConversationID()
			staleIDs = append(staleIDs, id)
			if _, err := w.CreateConversation(t.Context(), conversationstore.Conversation{
				OrganizationID:   orgID,
				ProjectID:        projectID,
				ID:               id,
				OwnerPrincipalID: "principal_conv_recovery",
				Origin:           "user",
				Title:            fmt.Sprintf("Backlog %02d", i),
				Visibility:       conversation.VisibilityPrivate,
				Status:           conversation.StatusActive,
				Revision:         1,
				Execution: conversation.Execution{
					Status:       conversation.ExecutionRunning,
					Resume:       fmt.Sprintf("resume-stale-%02d", i),
					Capabilities: conversation.Capabilities{Steer: true, Interrupt: true},
					UpdatedAt:    staleAt,
				},
				Preferences: conversation.DefaultPreferences(),
				CreatedAt:   staleAt,
				UpdatedAt:   staleAt,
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

	svc, err := rt.OpenTenant(t.Context(), orgID, cfg)
	if err != nil {
		t.Fatalf("OpenTenant with backlog: %v", err)
	}
	if got := countRunning(); got != 12 {
		t.Fatalf("OpenTenant normalized conversations synchronously: running = %d, want 12", got)
	}

	liveID := conversation.NewConversationID()
	if err := svc.config.TenantRepository.WriteTenant(t.Context(), orgID, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.CreateConversation(t.Context(), conversationstore.Conversation{
			OrganizationID:   orgID,
			ProjectID:        projectID,
			ID:               liveID,
			OwnerPrincipalID: "principal_conv_recovery",
			Origin:           "user",
			Title:            "Live execution after startup",
			Visibility:       conversation.VisibilityPrivate,
			Status:           conversation.StatusActive,
			Revision:         1,
			Execution: conversation.Execution{
				Status:       conversation.ExecutionRunning,
				Resume:       "resume-live",
				Capabilities: conversation.Capabilities{Steer: true, Interrupt: true},
				UpdatedAt:    liveAt,
			},
			Preferences: conversation.DefaultPreferences(),
			CreatedAt:   liveAt,
			UpdatedAt:   liveAt,
		})
		return err
	}); err != nil {
		t.Fatalf("seed live running conversation: %v", err)
	}

	assertLiveIntact := func(step string, current *Service) {
		t.Helper()
		var stored conversationstore.Conversation
		if err := current.config.TenantRepository.ReadTenant(t.Context(), orgID, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			stored, err = r.Conversation(t.Context(), projectID, liveID)
			return err
		}); err != nil {
			t.Fatalf("%s read live conversation: %v", step, err)
		}
		if stored.Execution.Status != conversation.ExecutionRunning ||
			stored.Execution.Resume != "resume-live" ||
			!stored.Execution.Capabilities.Steer ||
			!stored.Execution.Capabilities.Interrupt {
			t.Fatalf("%s altered live execution: %+v", step, stored.Execution)
		}
	}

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
	if got := countRunning(); got != 8 {
		t.Fatalf("after step 1 running = %d, want 8 (7 stale + 1 live)", got)
	}
	assertLiveIntact("after step 1", svc)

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
	if got := countRunning(); got != 8 {
		t.Fatalf("reopen altered running count = %d, want 8", got)
	}
	assertLiveIntact("after reopen", svc)

	feature = sharedRuntimeFeature(t, svc, "conversations")
	tenant = svc.MaintenanceTenant()
	if _, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, feature); err != nil {
		t.Fatalf("step 2: %v", err)
	}
	if got := countRunning(); got != 3 {
		t.Fatalf("after step 2 running = %d, want 3 (2 stale + 1 live)", got)
	}
	assertLiveIntact("after step 2", svc)

	if _, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, feature); err != nil {
		t.Fatalf("step 3: %v", err)
	}
	if got := countRunning(); got != 1 {
		t.Fatalf("after step 3 running = %d, want 1 (live only)", got)
	}
	assertLiveIntact("after step 3", svc)

	if _, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, feature); err != nil {
		t.Fatalf("step 4: %v", err)
	}
	if got := countRunning(); got != 1 {
		t.Fatalf("after step 4 running = %d, want 1 (live only)", got)
	}
	assertLiveIntact("after step 4", svc)

	for _, id := range staleIDs {
		var stored conversationstore.Conversation
		if err := svc.config.TenantRepository.ReadTenant(t.Context(), orgID, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			stored, err = r.Conversation(t.Context(), projectID, id)
			return err
		}); err != nil {
			t.Fatalf("read stale conversation %s: %v", id, err)
		}
		if stored.Execution.Status != conversation.ExecutionUnknown || stored.Execution.Resume != "" || stored.Execution.Capabilities.Steer || stored.Execution.Capabilities.Interrupt {
			t.Fatalf("stale conversation %s not normalized: %+v", id, stored.Execution)
		}
	}
}

func TestSharedRuntimeConversationMaintenanceRespectsItemBudget(t *testing.T) {
	rt, admin := openSharedRuntimeTestHost(t)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	rt.startedAt = now

	t.Run("expired attachments", func(t *testing.T) {
		orgID := tracker.OrganizationID("org_conv_budget_att")
		objects := &conversationContentFixture{}
		hosted := sharedRuntimeHostedConfig(t, orgID, "conv-budget-att")
		hosted.SharedEntry.ArchiveContents = objects
		svc, projectID := seedSharedRuntimeOrganization(t, rt, admin, orgID, "conv-budget-att", Config{
			Hosted:       hosted,
			SecretKeys:   secretTestKeys(t, "1", "1"),
			Conversation: &ConversationConfig{Enabled: true, SettleWindow: time.Hour, ArchiveContents: objects},
			Clock:        func() time.Time { return now },
		})
		convID := conversation.NewConversationID()
		createdAt := now.Add(-2 * time.Minute)
		expiredAt := now.Add(-time.Minute)
		if err := svc.config.TenantRepository.WriteTenant(t.Context(), orgID, corestore.Background, func(w tenantstore.Writer) error {
			if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{
				OrganizationID: orgID,
				ID:             "principal_budget_att",
				Name:           "principal_budget_att",
				Hash:           apikey.HashToken("token-budget-att"),
				Scope:          "operator",
				NativeOnly:     true,
				Kind:           "service",
				ProjectAccess:  "all",
				CreatedAt:      createdAt,
				UpdatedAt:      createdAt,
			}); err != nil {
				return err
			}
			if _, err := w.CreateConversation(t.Context(), conversationstore.Conversation{
				OrganizationID:   orgID,
				ProjectID:        projectID,
				ID:               convID,
				OwnerPrincipalID: "principal_budget_att",
				Origin:           "user",
				Title:            "Expired attachments budget",
				Visibility:       conversation.VisibilityPrivate,
				Status:           conversation.StatusActive,
				Revision:         1,
				Execution:        conversation.Execution{Status: conversation.ExecutionIdle, UpdatedAt: now},
				Preferences:      conversation.DefaultPreferences(),
				CreatedAt:        createdAt,
				UpdatedAt:        now,
			}); err != nil {
				return err
			}
			attWriter, ok := w.(conversationstore.AttachmentWriter)
			if !ok {
				return fmt.Errorf("attachment writer unavailable")
			}
			for i := range 9 {
				payload := []byte(fmt.Sprintf("expired-attachment-body-%02d", i))
				ref, err := objects.PublishContent(t.Context(), string(orgID), payload)
				if err != nil {
					return err
				}
				attID := conversation.NewAttachmentID()
				contentID := conversations.ContentArchiveID(string(orgID), ref)
				exp := expiredAt.Add(time.Duration(i) * time.Second)
				if err := attWriter.CreateConversationAttachment(t.Context(), conversationstore.Attachment{
					OrganizationID: orgID,
					ConversationID: convID,
					ProjectID:      projectID,
					ID:             attID,
					PrincipalID:    "principal_budget_att",
					Name:           fmt.Sprintf("file-%02d.txt", i),
					MIME:           "text/plain",
					Size:           int64(len(payload)),
					ArtifactRef:    fmt.Sprintf("ref-%02d", i),
					ContentID:      contentID,
					CreatedAt:      createdAt,
					ExpiresAt:      &exp,
				}, conversationstore.ContentObject{
					OrganizationID: orgID,
					ID:             contentID,
					Reference:      ref,
					CreatedAt:      createdAt,
				}); err != nil {
					return err
				}
				if _, err := w.AdjustCollaborationBytes(t.Context(), int64(len(payload)), 1<<30); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed 9 expired attachments: %v", err)
		}

		countActiveExpired := func() int {
			t.Helper()
			var n int
			if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM conversation_attachments WHERE organization_id=$1 AND deleted_at IS NULL`, string(orgID)).Scan(&n); err != nil {
				t.Fatalf("count active expired attachments: %v", err)
			}
			return n
		}

		budget := hubmaintenance.Budget{Items: 8, Bytes: 16 << 20}
		tenant := svc.MaintenanceTenant()
		feature := sharedRuntimeFeature(t, svc, "conversations")
		outcome, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, feature)
		if err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		if outcome.Items != 8 || !outcome.Progress {
			t.Fatalf("tick 1 outcome = %+v, want items=8 progress=true", outcome)
		}
		if got := countActiveExpired(); got != 1 {
			t.Fatalf("after tick 1 active expired attachments = %d, want 1 surviving for next tick", got)
		}

		outcome, err = svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, feature)
		if err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		if outcome.Items > budget.Items || outcome.Items == 0 || !outcome.Progress {
			t.Fatalf("tick 2 outcome = %+v, want 0 < items <= %d and progress=true", outcome, budget.Items)
		}
		if got := countActiveExpired(); got != 0 {
			t.Fatalf("after tick 2 active expired attachments = %d, want 0", got)
		}
	})

	t.Run("event compaction", func(t *testing.T) {
		orgID := tracker.OrganizationID("org_conv_budget_cmp")
		objects := &conversationContentFixture{}
		hosted := sharedRuntimeHostedConfig(t, orgID, "conv-budget-cmp")
		hosted.SharedEntry.ArchiveContents = objects
		svc, projectID := seedSharedRuntimeOrganization(t, rt, admin, orgID, "conv-budget-cmp", Config{
			Hosted:       hosted,
			SecretKeys:   secretTestKeys(t, "1", "1"),
			Conversation: &ConversationConfig{Enabled: true, SettleWindow: time.Hour, ArchiveContents: objects},
			Clock:        func() time.Time { return now },
		})
		convID := conversation.NewConversationID()
		oldAt := now.Add(-conversationstore.EventRetention - 24*time.Hour)
		if err := svc.config.TenantRepository.WriteTenant(t.Context(), orgID, corestore.Background, func(w tenantstore.Writer) error {
			if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{
				OrganizationID: orgID,
				ID:             "principal_budget_cmp",
				Name:           "principal_budget_cmp",
				Hash:           apikey.HashToken("token-budget-cmp"),
				Scope:          "operator",
				NativeOnly:     true,
				Kind:           "service",
				ProjectAccess:  "all",
				CreatedAt:      oldAt,
				UpdatedAt:      oldAt,
			}); err != nil {
				return err
			}
			settledAt := oldAt
			if _, err := w.CreateConversation(t.Context(), conversationstore.Conversation{
				OrganizationID:   orgID,
				ProjectID:        projectID,
				ID:               convID,
				OwnerPrincipalID: "principal_budget_cmp",
				Origin:           "user",
				Title:            "Compaction budget",
				Visibility:       conversation.VisibilityPrivate,
				Status:           conversation.StatusSettled,
				Revision:         1,
				Execution:        conversation.Execution{Status: conversation.ExecutionCompleted, Settled: true, UpdatedAt: oldAt},
				Preferences:      conversation.DefaultPreferences(),
				CreatedAt:        oldAt,
				UpdatedAt:        oldAt,
				SettledAt:        &settledAt,
			}); err != nil {
				return err
			}
			if _, err := w.AppendConversationEvent(t.Context(), conversationstore.Event{
				OrganizationID: orgID,
				ConversationID: convID,
				Event: conversation.Event{
					Type:      conversation.EventConversationUpdated,
					Data:      []byte(`{"title":"Snapshot"}`),
					CreatedAt: oldAt,
				},
			}); err != nil {
				return err
			}
			for i := 1; i < 10; i++ {
				if _, err := w.AppendConversationEvent(t.Context(), conversationstore.Event{
					OrganizationID: orgID,
					ConversationID: convID,
					Event: conversation.Event{
						Type:      conversation.EventHeartbeat,
						Data:      []byte(`{}`),
						CreatedAt: oldAt.Add(time.Duration(i) * time.Second),
					},
				}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed 10 compactable events: %v", err)
		}

		countEvents := func() int {
			t.Helper()
			var n int
			if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM conversation_events WHERE organization_id=$1 AND conversation_id=$2`, string(orgID), convID).Scan(&n); err != nil {
				t.Fatalf("count conversation_events: %v", err)
			}
			return n
		}

		budget := hubmaintenance.Budget{Items: 6, Bytes: 16 << 20}
		tenant := svc.MaintenanceTenant()
		feature := sharedRuntimeFeature(t, svc, "conversations")
		outcome, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, feature)
		if err != nil {
			t.Fatalf("compaction tick 1: %v", err)
		}
		if outcome.Items > budget.Items || outcome.Items == 0 || !outcome.Progress {
			t.Fatalf("compaction tick 1 outcome = %+v, want 0 < items <= %d and progress=true", outcome, budget.Items)
		}
		afterTick1 := countEvents()
		if afterTick1 < 4 {
			t.Fatalf("compaction tick 1 exceeded budget of 6: remaining events = %d (started with 10)", afterTick1)
		}

		for tick := 2; tick <= 6; tick++ {
			stepOutcome, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, feature)
			if err != nil {
				t.Fatalf("compaction tick %d: %v", tick, err)
			}
			if stepOutcome.Items > budget.Items {
				t.Fatalf("compaction tick %d items = %d, exceeded budget %d", tick, stepOutcome.Items, budget.Items)
			}
			if countEvents() == 1 {
				break
			}
		}
		if got := countEvents(); got != 1 {
			t.Fatalf("after draining compaction remaining events = %d, want 1 retained snapshot", got)
		}
	})
}

func TestSharedRuntimeHousekeepingRespectsItemBudgetAndCompactionOwner(t *testing.T) {
	rt, admin := openSharedRuntimeTestHost(t)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	rt.startedAt = now

	orgID := tracker.OrganizationID("org_housekeeping_budget")
	objects := &conversationContentFixture{}
	hosted := sharedRuntimeHostedConfig(t, orgID, "housekeeping-budget")
	hosted.SharedEntry.ArchiveContents = objects
	svc, projectID := seedSharedRuntimeOrganization(t, rt, admin, orgID, "housekeeping-budget", Config{
		Hosted:       hosted,
		SecretKeys:   secretTestKeys(t, "1", "1"),
		Conversation: &ConversationConfig{Enabled: true, SettleWindow: time.Hour, ArchiveContents: objects},
		Clock:        func() time.Time { return now },
	})

	convID := conversation.NewConversationID()
	oldAt := now.Add(-conversationstore.EventRetention - time.Hour)
	expiredAuditAt := now.Add(-hostedAuditRetention - 24*time.Hour)
	if err := svc.config.TenantRepository.WriteTenant(t.Context(), orgID, corestore.Background, func(w tenantstore.Writer) error {
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{
			OrganizationID: orgID,
			ID:             "principal_housekeeping_budget",
			Name:           "principal_housekeeping_budget",
			Hash:           apikey.HashToken("token-housekeeping-budget"),
			Scope:          "operator",
			NativeOnly:     true,
			Kind:           "service",
			ProjectAccess:  "all",
			CreatedAt:      oldAt,
			UpdatedAt:      oldAt,
		}); err != nil {
			return err
		}
		for i := range 12 {
			at := expiredAuditAt.Add(time.Duration(i) * time.Second)
			if _, err := w.RecordAccessAudit(t.Context(), accessstore.Audit{
				OrganizationID: orgID,
				ActualActor:    "principal_housekeeping_budget",
				Event:          "test_budget_expired",
				Route:          fmt.Sprintf("/api/v2/test/%02d", i),
				ProjectID:      projectID,
				Status:         http.StatusOK,
				RecordedAt:     at,
				RecordedAtNS:   at.UnixNano(),
			}); err != nil {
				return err
			}
		}
		if _, err := w.CreateConversation(t.Context(), conversationstore.Conversation{
			OrganizationID:   orgID,
			ProjectID:        projectID,
			ID:               convID,
			OwnerPrincipalID: "principal_housekeeping_budget",
			Origin:           "user",
			Title:            "Compaction single owner",
			Visibility:       conversation.VisibilityPrivate,
			Status:           conversation.StatusSettled,
			Revision:         1,
			Execution:        conversation.Execution{Status: conversation.ExecutionIdle, UpdatedAt: oldAt},
			Preferences:      conversation.DefaultPreferences(),
			SettledAt:        &oldAt,
			CreatedAt:        oldAt,
			UpdatedAt:        oldAt,
		}); err != nil {
			return err
		}
		if _, err := w.AppendConversationEvent(t.Context(), conversationstore.Event{
			OrganizationID: orgID,
			ConversationID: convID,
			Event: conversation.Event{
				Type:      conversation.EventConversationUpdated,
				Data:      []byte(`{"title":"Snapshot"}`),
				CreatedAt: oldAt,
			},
		}); err != nil {
			return err
		}
		for i := 1; i < 6; i++ {
			if _, err := w.AppendConversationEvent(t.Context(), conversationstore.Event{
				OrganizationID: orgID,
				ConversationID: convID,
				Event: conversation.Event{
					Type:      conversation.EventHeartbeat,
					Data:      []byte(`{}`),
					CreatedAt: oldAt.Add(time.Duration(i) * time.Second),
				},
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed expired audits and compactable events: %v", err)
	}

	countExpiredAudits := func() int {
		t.Helper()
		var n int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM hosted_audit WHERE organization_id=$1 AND event='test_budget_expired'`, string(orgID)).Scan(&n); err != nil {
			t.Fatalf("count hosted_audit: %v", err)
		}
		return n
	}
	countEvents := func() int {
		t.Helper()
		var n int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM conversation_events WHERE organization_id=$1 AND conversation_id=$2`, string(orgID), convID).Scan(&n); err != nil {
			t.Fatalf("count conversation_events: %v", err)
		}
		return n
	}

	budget := hubmaintenance.Budget{Items: 5, Bytes: 16 << 20}
	tenant := svc.MaintenanceTenant()
	housekeeping := sharedRuntimeFeature(t, svc, "native-housekeeping")

	outcome, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping)
	if err != nil {
		t.Fatalf("housekeeping tick 1: %v", err)
	}
	if outcome.Items != 5 || !outcome.Progress {
		t.Fatalf("housekeeping tick 1 outcome = %+v, want items=5 progress=true", outcome)
	}
	if got := countExpiredAudits(); got != 7 {
		t.Fatalf("after housekeeping tick 1 remaining expired audits = %d, want 7 (budget 5 of 12)", got)
	}
	if got := countEvents(); got != 6 {
		t.Fatalf("native-housekeeping compacted conversation events: remaining = %d, want 6", got)
	}

	outcome, err = svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping)
	if err != nil {
		t.Fatalf("housekeeping tick 2: %v", err)
	}
	if outcome.Items != 5 || !outcome.Progress {
		t.Fatalf("housekeeping tick 2 outcome = %+v, want items=5 progress=true", outcome)
	}
	if got := countExpiredAudits(); got != 2 {
		t.Fatalf("after housekeeping tick 2 remaining expired audits = %d, want 2", got)
	}

	outcome, err = svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping)
	if err != nil {
		t.Fatalf("housekeeping tick 3: %v", err)
	}
	if outcome.Items != 2 || !outcome.Progress {
		t.Fatalf("housekeeping tick 3 outcome = %+v, want items=2 progress=true", outcome)
	}
	if got := countExpiredAudits(); got != 0 {
		t.Fatalf("after housekeeping tick 3 remaining expired audits = %d, want 0", got)
	}
	if got := countEvents(); got != 6 {
		t.Fatalf("native-housekeeping compacted conversation events across ticks: remaining = %d, want 6", got)
	}

	conversationsFeature := sharedRuntimeFeature(t, svc, "conversations")
	for tick := 1; tick <= 4; tick++ {
		if _, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, conversationsFeature); err != nil {
			t.Fatalf("conversations tick %d: %v", tick, err)
		}
		if countEvents() == 1 {
			break
		}
	}
	if got := countEvents(); got != 1 {
		t.Fatalf("conversations owner did not compact events: remaining = %d, want 1", got)
	}
}

func TestSharedRuntimeSecretRotationAdvancesAcrossTenantEviction(t *testing.T) {
	rt, admin := openSharedRuntimeTestHost(t)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	rt.startedAt = now

	orgID := tracker.OrganizationID("org_secret_eviction")
	priorKeys := secretTestKeys(t, "1", "1")
	activeKeys := secretTestKeys(t, "2", "1", "2")
	cfg := Config{
		Hosted:     sharedRuntimeHostedConfig(t, orgID, "secret-eviction"),
		SecretKeys: activeKeys,
		Logger:     discardLogger(),
		RunDetails: &memoryRunDetails{},
		Clock:      func() time.Time { return now },
	}
	svc, _ := seedSharedRuntimeOrganization(t, rt, admin, orgID, "secret-eviction", cfg)

	kinds := []string{"secret_1", "secret_2", "secret_3", "secret_4", "secret_5"}
	if err := svc.config.TenantRepository.WriteTenant(t.Context(), orgID, corestore.Background, func(w tenantstore.Writer) error {
		for _, kind := range kinds {
			envelope, err := priorKeys.Seal([]byte("value-"+kind), accessstore.SecretAAD(orgID, "", kind))
			if err != nil {
				return err
			}
			if err := w.StoreAccessSecret(t.Context(), accessstore.Secret{
				OrganizationID:   orgID,
				OrganizationSlug: "secret-eviction",
				Kind:             kind,
				Envelope:         envelope,
				UpdatedAt:        now,
			}, accessstore.SecretAudit{
				OrganizationID: orgID,
				Kind:           kind,
				Actor:          "test",
				Event:          "set",
				KeyVersion:     1,
				RecordedAt:     now,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed 5 v1 secrets: %v", err)
	}

	countRotated := func() int {
		t.Helper()
		var n int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM organization_secrets WHERE organization_id=$1 AND kind LIKE 'secret_%' AND master_key_version=2`, string(orgID)).Scan(&n); err != nil {
			t.Fatalf("count rotated secrets: %v", err)
		}
		return n
	}

	budget := hubmaintenance.Budget{Items: 2, Bytes: 16 << 20}
	wantRotated := []int{2, 4, 5}
	wantItems := []int{2, 2, 1}
	for i := range wantRotated {
		if i > 0 {
			if err := svc.Close(); err != nil {
				t.Fatalf("close tenant before tick %d: %v", i+1, err)
			}
			var err error
			svc, err = rt.OpenTenant(t.Context(), orgID, cfg)
			if err != nil {
				t.Fatalf("reopen tenant for tick %d: %v", i+1, err)
			}
			reopened := svc
			t.Cleanup(func() {
				if err := reopened.Close(); err != nil {
					t.Errorf("close reopened tenant service: %v", err)
				}
			})
		}
		tenant := svc.MaintenanceTenant()
		housekeeping := sharedRuntimeFeature(t, svc, "native-housekeeping")
		outcome, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping)
		if err != nil {
			t.Fatalf("secret rotation tick %d: %v", i+1, err)
		}
		if outcome.Items != wantItems[i] || !outcome.Progress {
			t.Fatalf("tick %d outcome = %+v, want items=%d progress=true", i+1, outcome, wantItems[i])
		}
		if got := countRotated(); got != wantRotated[i] {
			t.Fatalf("after tick %d rotated secrets = %d, want %d", i+1, got, wantRotated[i])
		}
	}

	tenant := svc.MaintenanceTenant()
	housekeeping := sharedRuntimeFeature(t, svc, "native-housekeeping")
	idle, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping)
	if err != nil {
		t.Fatalf("idle housekeeping tick: %v", err)
	}
	if idle.Items != 0 || idle.Progress {
		t.Fatalf("idle tick outcome = %+v, want items=0 progress=false", idle)
	}

	if err := svc.config.TenantRepository.ReadTenant(t.Context(), orgID, corestore.Background, func(r tenantstore.Reader) error {
		for _, kind := range kinds {
			secret, err := r.AccessSecret(t.Context(), "", kind)
			if err != nil {
				return err
			}
			if secret.Envelope.Version != 2 {
				return fmt.Errorf("%s version = %d, want 2", kind, secret.Envelope.Version)
			}
			plain, err := activeKeys.Open(secret.Envelope, accessstore.SecretAAD(orgID, "", kind))
			if err != nil || string(plain) != "value-"+kind {
				return fmt.Errorf("%s decrypt failed: %q err=%v", kind, string(plain), err)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("verify rotated secrets: %v", err)
	}
}
