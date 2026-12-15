package hubserver

import (
	"bytes"
	"container/list"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/billing"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/gotestreceiptstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/metricsstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/threadstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workspacerelay"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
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
	hosted, _ := sharedRuntimeHostedConfigWithSigner(t, orgID, slug)
	return hosted
}

func sharedRuntimeHostedConfigWithSigner(t *testing.T, orgID tracker.OrganizationID, slug string) (*hostedplans.HostedConfig, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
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
	}, priv
}

func sharedRuntimeSignedKeyRequest(t *testing.T, svc *Service, orgID tracker.OrganizationID, signer ed25519.PrivateKey, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, path, err)
		}
	}
	id, err := cloudassert.NewID()
	if err != nil {
		t.Fatalf("cloudassert.NewID: %v", err)
	}
	issuedAt := time.Now().UTC()
	assertion, err := cloudassert.Sign(signer, cloudassert.Claims{
		Issuer:               "detent-cloud-test",
		Audience:             string(orgID),
		Generation:           1,
		Kind:                 cloudassert.KindKey,
		Method:               method,
		Path:                 path,
		BodyDigest:           cloudassert.BodyDigest(raw),
		IssuedAt:             issuedAt,
		ExpiresAt:            issuedAt.Add(20 * time.Second),
		ID:                   id,
		Subject:              "user_shared_runtime_test",
		ProviderOrganization: "workos_" + string(orgID),
		Role:                 "owner",
		Key: &apikey.KeyAuthority{
			ID:             "entry-key-" + string(orgID),
			Kind:           "service",
			Permission:     apikey.ScopeAdmin,
			ProjectContext: apikey.ProjectContext{Access: "all"},
		},
	})
	if err != nil {
		t.Fatalf("cloudassert.Sign: %v", err)
	}
	var reader io.Reader
	if raw != nil {
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set(cloudassert.Header, assertion)
	if raw != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	return rec
}

func sharedRuntimeSignedRequest(t *testing.T, svc *Service, orgID tracker.OrganizationID, signer ed25519.PrivateKey, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, path, err)
		}
	}
	id, err := cloudassert.NewID()
	if err != nil {
		t.Fatalf("cloudassert.NewID: %v", err)
	}
	issuedAt := time.Now().UTC()
	assertion, err := cloudassert.Sign(signer, cloudassert.Claims{
		Issuer:     "detent-cloud-test",
		Audience:   string(orgID),
		Generation: 1,
		Kind:       cloudassert.KindMachine,
		Method:     method,
		Path:       path,
		BodyDigest: cloudassert.BodyDigest(raw),
		IssuedAt:   issuedAt,
		ExpiresAt:  issuedAt.Add(20 * time.Second),
		ID:         id,
	})
	if err != nil {
		t.Fatalf("cloudassert.Sign: %v", err)
	}
	var reader io.Reader
	if raw != nil {
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(cloudassert.Header, assertion)
	if raw != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	return rec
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
	rt.startedAt = now.Add(-10 * time.Minute)

	orgID := tracker.OrganizationID("org_housekeeping_budget")
	objects := &conversationContentFixture{}
	hosted, signer := sharedRuntimeHostedConfigWithSigner(t, orgID, "housekeeping-budget")
	hosted.SharedEntry.ArchiveContents = objects
	svc, projectID := seedSharedRuntimeOrganization(t, rt, admin, orgID, "housekeeping-budget", Config{
		Hosted:       hosted,
		SecretKeys:   secretTestKeys(t, "1", "1"),
		Conversation: &ConversationConfig{Enabled: true, SettleWindow: time.Hour, ArchiveContents: objects},
		Workspace:    &WorkspaceConfig{Enabled: true, PersonMaxOpen: 50, PlanMaxOpen: 50},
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
		for i := range 7 {
			if err := w.CreateGoTestReceiptAttestation(t.Context(), gotestreceiptstore.Attestation{
				OrganizationID: orgID,
				ProjectID:      projectID,
				ID:             fmt.Sprintf("att_budget_%02d", i),
				CredentialID:   "principal_housekeeping_budget",
				RunnerID:       "runner_housekeeping_budget",
				CreatedAt:      oldAt,
				ExpiresAt:      oldAt.Add(time.Minute + time.Duration(i)*time.Second),
			}); err != nil {
				return err
			}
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
	expiredMetricMinute := now.Add(-metricsstore.MinuteRetention - time.Hour).UTC().Truncate(time.Minute)
	expiredMetrics := make([]metricsstore.Metric, 0, 6)
	for i := range 6 {
		expiredMetrics = append(expiredMetrics, metricsstore.Metric{
			At:          expiredMetricMinute,
			Route:       fmt.Sprintf("GET /api/v2/budget/%02d", i),
			CallerKind:  "browser",
			CallerID:    "principal_housekeeping_budget",
			StatusClass: 2,
			Latency:     metricsstore.Latency{Count: 1, Sum: 1, Max: 1, Histogram: [64]int64{1}},
		})
	}
	if err := svc.database.postgres.MergeRequestMetrics(t.Context(), orgID, expiredMetricMinute, expiredMetrics); err != nil {
		t.Fatalf("seed expired request metrics: %v", err)
	}
	createProjRec := sharedRuntimeSignedKeyRequest(t, svc, orgID, signer, http.MethodPost, fmt.Sprintf("/api/v2/organizations/%s/projects", orgID), map[string]any{
		"idempotency_key": "create-budget-ws-project",
		"name":            "Budget workspace project",
		"grant_access":    true,
	})
	if createProjRec.Code != http.StatusCreated {
		t.Fatalf("create project = %d: %s", createProjRec.Code, createProjRec.Body.String())
	}
	var budgetProj struct {
		ProjectID tracker.ProjectID `json:"project_id"`
	}
	if err := json.Unmarshal(createProjRec.Body.Bytes(), &budgetProj); err != nil {
		t.Fatalf("decode project: %v", err)
	}
	wsProjectID := budgetProj.ProjectID
	if wsProjectID == "" {
		t.Fatalf("empty project id from %s", createProjRec.Body.String())
	}
	createItemRec := sharedRuntimeSignedKeyRequest(t, svc, orgID, signer, http.MethodPost, fmt.Sprintf("/api/v2/organizations/%s/projects/%s/work-items", orgID, wsProjectID), map[string]any{
		"idempotency_key": "create-budget-ws-item",
		"title":           "Budget workspace subject",
		"body":            "Subject for due workspace sweep.",
		"state":           "Backlog",
	})
	if createItemRec.Code != http.StatusOK {
		t.Fatalf("create subject work item = %d: %s", createItemRec.Code, createItemRec.Body.String())
	}
	var subjectItem struct {
		WorkItemID tracker.NativeWorkItemID `json:"work_item_id"`
	}
	if err := json.Unmarshal(createItemRec.Body.Bytes(), &subjectItem); err != nil {
		t.Fatalf("decode subject work item: %v", err)
	}
	if err := svc.config.TenantRepository.WriteTenant(t.Context(), orgID, corestore.Background, func(w tenantstore.Writer) error {
		wsWriter := w.(postgres.WorkspaceWriter)
		for i := range 5 {
			if _, err := wsWriter.CreateWorkspaceSession(t.Context(), postgres.WorkspaceCreate{
				OrganizationID:     orgID,
				ProjectID:          wsProjectID,
				ID:                 fmt.Sprintf("ws_%032x", i+1),
				SubjectWorkItemID:  string(subjectItem.WorkItemID),
				Ref:                "refs/heads/main",
				Requires:           []string{workspacesession.CapabilityFiles},
				IdleTimeoutSeconds: 300,
				ExpiresAt:          now.Add(time.Hour + time.Duration(i)*time.Minute),
				RequestedExpiresAt: now.Add(-time.Minute),
				CreatedBy:          "principal_housekeeping_budget",
				CreatedAt:          now.Add(-2 * time.Minute),
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed due workspaces: %v", err)
	}
	const relayRoomID = "ws_relay_budget_room"
	relayConn := &workspacerelay.Connection{
		ID:          "relayconn_budget_person",
		WorkspaceID: relayRoomID,
		PrincipalID: "principal_housekeeping_budget",
		SessionID:   "session_budget",
		Out:         make(chan workspacerelay.Outbound, 8),
		Done:        make(chan struct{}),
	}
	if err := svc.workspaces.relay.AttachPerson(relayConn); err != nil {
		t.Fatalf("attach relay person: %v", err)
	}
	for range 6 {
		if _, code := svc.workspaces.relay.OpenStream(relayConn, workspacesession.ChannelFiles); code != "" {
			t.Fatalf("open relay stream failed: %s", code)
		}
	}
	svc.workspaces.relay.DetachPerson(t.Context(), relayConn, now.Add(-workspacesession.ResumeWindow-time.Minute))
	if err := svc.requestMetrics.Drain(t.Context(), now); err != nil {
		t.Fatalf("drain setup request metrics: %v", err)
	}
	for i := range 6 {
		svc.requestMetrics.Record(now, fmt.Sprintf("GET /api/v2/pending-flush/%02d", i), "browser", "principal_housekeeping_budget", http.StatusOK, 10*time.Millisecond)
	}
	if got := svc.requestMetrics.PendingCount(); got != 6 {
		t.Fatalf("seeded pending request metrics = %d, want 6", got)
	}

	countFlushedPendingMetrics := func() int {
		t.Helper()
		var n int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM request_minutes WHERE organization_id=$1 AND route LIKE 'GET /api/v2/pending-flush/%'`, string(orgID)).Scan(&n); err != nil {
			t.Fatalf("count flushed pending request_minutes: %v", err)
		}
		return n
	}

	countExpiredAttestations := func() int {
		t.Helper()
		var n int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM go_test_receipt_attestations WHERE organization_id=$1`, string(orgID)).Scan(&n); err != nil {
			t.Fatalf("count go_test_receipt_attestations: %v", err)
		}
		return n
	}
	countExpiredRequestMinutes := func() int {
		t.Helper()
		var n int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM request_minutes WHERE organization_id=$1 AND minute < $2`, string(orgID), now.Add(-metricsstore.MinuteRetention).UTC().Truncate(time.Minute)).Scan(&n); err != nil {
			t.Fatalf("count request_minutes: %v", err)
		}
		return n
	}
	countExpiredRequestWindows := func() int {
		t.Helper()
		var n int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM request_metric_windows WHERE organization_id=$1 AND minute < $2`, string(orgID), now.Add(-metricsstore.MinuteRetention).UTC().Truncate(time.Minute)).Scan(&n); err != nil {
			t.Fatalf("count request_metric_windows: %v", err)
		}
		return n
	}
	countExpiredAudits := func() int {
		t.Helper()
		var n int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM hosted_audit WHERE organization_id=$1 AND event='test_budget_expired'`, string(orgID)).Scan(&n); err != nil {
			t.Fatalf("count hosted_audit: %v", err)
		}
		return n
	}
	countOpenWorkspaces := func() int {
		t.Helper()
		var n int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM workspace_sessions WHERE organization_id=$1 AND state NOT IN ('closed','failed')`, string(orgID)).Scan(&n); err != nil {
			t.Fatalf("count open workspace_sessions: %v", err)
		}
		return n
	}
	countFailedWorkspaces := func() int {
		t.Helper()
		var n int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM workspace_sessions WHERE organization_id=$1 AND state='failed' AND reason=$2`, string(orgID), workspacesession.ReasonNoRunner).Scan(&n); err != nil {
			t.Fatalf("count failed workspace_sessions: %v", err)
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

	// Tick 1: 5 of 7 expired attestations exhaust the 5-item budget; metrics, audits, workspaces, and relay streams stay untouched.
	outcome, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping)
	if err != nil {
		t.Fatalf("housekeeping tick 1: %v", err)
	}
	if outcome.Items != 5 || !outcome.Progress {
		t.Fatalf("housekeeping tick 1 outcome = %+v, want items=5 progress=true", outcome)
	}
	if got := countExpiredAttestations(); got != 2 {
		t.Fatalf("after housekeeping tick 1 remaining attestations = %d, want 2", got)
	}
	if got := countExpiredRequestMinutes(); got != 6 {
		t.Fatalf("after housekeeping tick 1 remaining request_minutes = %d, want 6 (budget exhausted by receipts)", got)
	}
	if got := svc.requestMetrics.PendingCount(); got != 6 {
		t.Fatalf("after housekeeping tick 1 pending request metrics = %d, want 6 (budget exhausted by receipts)", got)
	}
	if got := countFlushedPendingMetrics(); got != 0 {
		t.Fatalf("after housekeeping tick 1 flushed pending request metrics = %d, want 0", got)
	}
	if got := countExpiredAudits(); got != 12 {
		t.Fatalf("after housekeeping tick 1 remaining expired audits = %d, want 12", got)
	}
	if got := countOpenWorkspaces(); got != 5 {
		t.Fatalf("after housekeeping tick 1 open workspaces = %d, want 5", got)
	}
	if got := svc.workspaces.relay.DetachedCount(relayRoomID); got != 6 {
		t.Fatalf("after housekeeping tick 1 detached relay streams = %d, want 6", got)
	}
	if got := countEvents(); got != 6 {
		t.Fatalf("native-housekeeping compacted conversation events: remaining = %d, want 6", got)
	}

	// Tick 2: 2 remaining attestations + 3 of 6 expired request_minutes = 5 (partially available tick for metrics); pending metrics still untouched.
	outcome, err = svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping)
	if err != nil {
		t.Fatalf("housekeeping tick 2: %v", err)
	}
	if outcome.Items != 5 || !outcome.Progress {
		t.Fatalf("housekeeping tick 2 outcome = %+v, want items=5 progress=true (2 attestations + 3 request_minutes)", outcome)
	}
	if got := countExpiredAttestations(); got != 0 {
		t.Fatalf("after housekeeping tick 2 remaining attestations = %d, want 0", got)
	}
	if got := countExpiredRequestMinutes(); got != 3 {
		t.Fatalf("after housekeeping tick 2 remaining request_minutes = %d, want 3", got)
	}
	if got := countExpiredRequestWindows(); got != 1 {
		t.Fatalf("after housekeeping tick 2 remaining request_metric_windows = %d, want 1", got)
	}
	if got := svc.requestMetrics.PendingCount(); got != 6 {
		t.Fatalf("after housekeeping tick 2 pending request metrics = %d, want 6 (budget exhausted by receipts and retention)", got)
	}
	if got := countFlushedPendingMetrics(); got != 0 {
		t.Fatalf("after housekeeping tick 2 flushed pending request metrics = %d, want 0", got)
	}
	if got := countExpiredAudits(); got != 12 {
		t.Fatalf("after housekeeping tick 2 remaining expired audits = %d, want 12", got)
	}
	if got := svc.workspaces.relay.DetachedCount(relayRoomID); got != 6 {
		t.Fatalf("after housekeeping tick 2 detached relay streams = %d, want 6", got)
	}

	// Tick 3: 3 remaining request_minutes + 1 request_metric_window + 1 pending request metric flush = 5.
	outcome, err = svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping)
	if err != nil {
		t.Fatalf("housekeeping tick 3: %v", err)
	}
	if outcome.Items != 5 || !outcome.Progress {
		t.Fatalf("housekeeping tick 3 outcome = %+v, want items=5 progress=true (3 minutes + 1 window + 1 pending metric)", outcome)
	}
	if got := countExpiredRequestMinutes(); got != 0 {
		t.Fatalf("after housekeeping tick 3 remaining request_minutes = %d, want 0", got)
	}
	if got := countExpiredRequestWindows(); got != 0 {
		t.Fatalf("after housekeeping tick 3 remaining request_metric_windows = %d, want 0", got)
	}
	if got := svc.requestMetrics.PendingCount(); got != 5 {
		t.Fatalf("after housekeeping tick 3 pending request metrics = %d, want 5", got)
	}
	if got := countFlushedPendingMetrics(); got != 1 {
		t.Fatalf("after housekeeping tick 3 flushed pending request metrics = %d, want 1", got)
	}
	if got := countExpiredAudits(); got != 12 {
		t.Fatalf("after housekeeping tick 3 remaining expired audits = %d, want 12", got)
	}
	if got := countOpenWorkspaces(); got != 5 {
		t.Fatalf("after housekeeping tick 3 open workspaces = %d, want 5", got)
	}
	if got := svc.workspaces.relay.DetachedCount(relayRoomID); got != 6 {
		t.Fatalf("after housekeeping tick 3 detached relay streams = %d, want 6", got)
	}

	// Tick 4: remaining 5 pending request metrics flush = 5; audits remain untouched.
	outcome, err = svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping)
	if err != nil {
		t.Fatalf("housekeeping tick 4: %v", err)
	}
	if outcome.Items != 5 || !outcome.Progress {
		t.Fatalf("housekeeping tick 4 outcome = %+v, want items=5 progress=true (5 pending metrics)", outcome)
	}
	if got := svc.requestMetrics.PendingCount(); got != 0 {
		t.Fatalf("after housekeeping tick 4 pending request metrics = %d, want 0", got)
	}
	if got := countFlushedPendingMetrics(); got != 6 {
		t.Fatalf("after housekeeping tick 4 flushed pending request metrics = %d, want 6", got)
	}
	if got := countExpiredAudits(); got != 12 {
		t.Fatalf("after housekeeping tick 4 remaining expired audits = %d, want 12", got)
	}

	// Tick 5: 5 audits (remaining 7).
	outcome, err = svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping)
	if err != nil {
		t.Fatalf("housekeeping tick 5: %v", err)
	}
	if outcome.Items != 5 || !outcome.Progress {
		t.Fatalf("housekeeping tick 5 outcome = %+v, want items=5 progress=true", outcome)
	}
	if got := countExpiredAudits(); got != 7 {
		t.Fatalf("after housekeeping tick 5 remaining expired audits = %d, want 7", got)
	}

	// Tick 6: 5 audits (remaining 2).
	outcome, err = svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping)
	if err != nil {
		t.Fatalf("housekeeping tick 6: %v", err)
	}
	if outcome.Items != 5 || !outcome.Progress {
		t.Fatalf("housekeeping tick 6 outcome = %+v, want items=5 progress=true", outcome)
	}
	if got := countExpiredAudits(); got != 2 {
		t.Fatalf("after housekeeping tick 6 remaining expired audits = %d, want 2", got)
	}
	if got := countOpenWorkspaces(); got != 5 {
		t.Fatalf("after housekeeping tick 6 open workspaces = %d, want 5", got)
	}
	if got := svc.workspaces.relay.DetachedCount(relayRoomID); got != 6 {
		t.Fatalf("after housekeeping tick 6 detached relay streams = %d, want 6", got)
	}

	// Tick 7: 2 remaining audits + 3 due workspaces = 5; all 6 expired relay streams remain pending because budget is exhausted.
	outcome, err = svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping)
	if err != nil {
		t.Fatalf("housekeeping tick 7: %v", err)
	}
	if outcome.Items != 5 || !outcome.Progress {
		t.Fatalf("housekeeping tick 7 outcome = %+v, want items=5 progress=true (2 audits + 3 workspaces)", outcome)
	}
	if got := countExpiredAudits(); got != 0 {
		t.Fatalf("after housekeeping tick 7 remaining expired audits = %d, want 0", got)
	}
	if got := countOpenWorkspaces(); got != 2 {
		t.Fatalf("after housekeeping tick 7 open workspaces = %d, want 2", got)
	}
	if got := countFailedWorkspaces(); got != 3 {
		t.Fatalf("after housekeeping tick 7 failed workspaces = %d, want 3", got)
	}
	if got := svc.workspaces.relay.DetachedCount(relayRoomID); got != 6 {
		t.Fatalf("after housekeeping tick 7 detached relay streams = %d, want 6 (budget exhausted by workspaces)", got)
	}

	// Tick 8: 2 remaining workspaces + 3 of 6 expired relay streams = 5 (partially available tick for relay).
	outcome, err = svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping)
	if err != nil {
		t.Fatalf("housekeeping tick 8: %v", err)
	}
	if outcome.Items != 5 || !outcome.Progress {
		t.Fatalf("housekeeping tick 8 outcome = %+v, want items=5 progress=true (2 workspaces + 3 relay streams)", outcome)
	}
	if got := countOpenWorkspaces(); got != 0 {
		t.Fatalf("after housekeeping tick 8 open workspaces = %d, want 0", got)
	}
	if got := countFailedWorkspaces(); got != 5 {
		t.Fatalf("after housekeeping tick 8 failed workspaces = %d, want 5", got)
	}
	if got := svc.workspaces.relay.DetachedCount(relayRoomID); got != 3 {
		t.Fatalf("after housekeeping tick 8 detached relay streams = %d, want 3", got)
	}

	// Tick 9: remaining 3 expired relay streams drain.
	outcome, err = svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping)
	if err != nil {
		t.Fatalf("housekeeping tick 9: %v", err)
	}
	if outcome.Items != 3 || !outcome.Progress {
		t.Fatalf("housekeeping tick 9 outcome = %+v, want items=3 progress=true (remaining 3 relay streams)", outcome)
	}
	if got := svc.workspaces.relay.DetachedCount(relayRoomID); got != 0 {
		t.Fatalf("after housekeeping tick 9 detached relay streams = %d, want 0", got)
	}

	// Tick 10: idle.
	outcome, err = svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping)
	if err != nil {
		t.Fatalf("housekeeping tick 9: %v", err)
	}
	if outcome.Items != 0 || outcome.Progress {
		t.Fatalf("housekeeping tick 9 outcome = %+v, want items=0 progress=false", outcome)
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

func TestSharedRuntimeWorkspaceWorkerRecoversWithOriginalLease(t *testing.T) {
	admin := postgresStartupTemplate.Database(t)
	conn := startupConnection(t, admin, postgres.RuntimeRoleName, "NOSUPERUSER NOBYPASSRLS")
	now := time.Now().UTC().Add(time.Second).Truncate(time.Microsecond)
	openRuntime := func(startedAt time.Time) *HostedRuntime {
		t.Helper()
		rt, err := OpenHostedRuntime(t.Context(), postgres.Config{
			Connection: conn,
			Pool:       postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
		})
		if err != nil {
			t.Fatalf("OpenHostedRuntime: %v", err)
		}
		rt.startedAt = startedAt
		return rt
	}
	rt := openRuntime(now)
	defer func() {
		if rt != nil {
			if err := rt.Close(); err != nil {
				t.Errorf("close HostedRuntime: %v", err)
			}
		}
	}()

	orgID := tracker.OrganizationID("org_ws_recovery")
	hosted, signer := sharedRuntimeHostedConfigWithSigner(t, orgID, "ws-recovery")
	secretKeys := secretTestKeys(t, "1", "1")
	cfg := Config{
		Hosted:     hosted,
		SecretKeys: secretKeys,
		Workspace:  &WorkspaceConfig{Enabled: true, PersonMaxOpen: 50, PlanMaxOpen: 50},
		Logger:     discardLogger(),
		RunDetails: &memoryRunDetails{},
		Clock:      func() time.Time { return now },
	}
	registerSharedRuntimeOrg(t, admin, orgID, "ws-recovery", now)
	if err := rt.ProvisionTenant(t.Context(), orgID, "ws-recovery", "ws-recovery", cfg); err != nil {
		t.Fatalf("ProvisionTenant: %v", err)
	}
	svc, err := rt.OpenTenant(t.Context(), orgID, cfg)
	if err != nil {
		t.Fatalf("OpenTenant: %v", err)
	}
	defer func() {
		if svc != nil {
			if err := svc.Close(); err != nil {
				t.Errorf("close tenant service: %v", err)
			}
		}
	}()
	const operatorToken = ""
	runnerToken, err := apikey.GenerateToken()
	if err != nil {
		t.Fatalf("generate runner token: %v", err)
	}

	doRequest := func(method, path, token string, body any) *httptest.ResponseRecorder {
		t.Helper()
		if token == "" {
			return sharedRuntimeSignedKeyRequest(t, svc, orgID, signer, method, path, body)
		}
		return sharedRuntimeSignedRequest(t, svc, orgID, signer, method, path, token, body)
	}

	var createdProject struct {
		ProjectID tracker.ProjectID `json:"project_id"`
	}
	if rec := doRequest(http.MethodPost, fmt.Sprintf("/api/v2/organizations/%s/projects", orgID), operatorToken, map[string]any{
		"idempotency_key": "create-ws-recovery-project",
		"name":            "Workspace recovery project",
		"grant_access":    true,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create project = %d: %s", rec.Code, rec.Body.String())
	} else if err := json.Unmarshal(rec.Body.Bytes(), &createdProject); err != nil {
		t.Fatalf("decode project: %v", err)
	}
	projectID := createdProject.ProjectID
	if projectID == "" {
		t.Fatalf("empty project id from create project")
	}

	binding := runnerauth.NewBinding()
	machineID := binding.MachineID
	backendIsolation := isolation.Report{"test": {isolation.Sandbox, isolation.NativeTrusted}}
	var enrollment runnerauth.Enrollment
	if rec := doRequest(http.MethodPost, fmt.Sprintf("/api/v2/organizations/%s/runner-enrollments", orgID), operatorToken, runnerauth.EnrollmentRequest{
		Scope:      "projects",
		Binding:    binding,
		ProjectIDs: []tracker.ProjectID{projectID},
		Operations: []string{runnerauth.Read, runnerauth.Collaborate, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events},
		TTLSeconds: 600,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create runner enrollment = %d: %s", rec.Code, rec.Body.String())
	} else if err := json.Unmarshal(rec.Body.Bytes(), &enrollment); err != nil {
		t.Fatalf("decode enrollment: %v", err)
	}
	if rec := doRequest(http.MethodPost, fmt.Sprintf("/api/v2/organizations/%s/runner-enrollments/redeem", orgID), enrollment.Token, runnerauth.Redemption{
		Binding:          binding,
		Credential:       runnerToken,
		Hostname:         "customer-host",
		DisplayName:      "Workspace runner",
		Capacity:         8,
		Version:          "test",
		BackendIsolation: backendIsolation,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("redeem runner enrollment = %d: %s", rec.Code, rec.Body.String())
	}

	base := fmt.Sprintf("/api/v2/organizations/%s/projects/%s", orgID, projectID)
	caps := workspacesession.Capabilities{Files: true, Diff: true, Exec: true, Git: true}
	regBody := map[string]any{
		"id":                     machineID,
		"hostname":               "customer-host",
		"display_name":           "Workspace runner",
		"backend_isolation":      backendIsolation,
		"capacity":               8,
		"version":                "test",
		"workspace_capabilities": caps,
		"workspace_isolation":    workspacesession.IsolationContainer,
	}
	if rec := doRequest(http.MethodPost, base+"/machines/register", runnerToken, regBody); rec.Code != http.StatusOK {
		t.Fatalf("register machine = %d: %s", rec.Code, rec.Body.String())
	}
	regBody["capacity_configuration"] = runnerauth.CapacityConfig{
		Revision:   strings.Repeat("c", 64),
		LocalLimit: 8, ClientLimit: 8, RuntimeLimit: 8,
		Manageable: true, ObservedAt: now,
	}
	if rec := doRequest(http.MethodPost, base+"/machines/"+string(machineID)+"/heartbeat", runnerToken, regBody); rec.Code != http.StatusOK {
		t.Fatalf("machine heartbeat = %d: %s", rec.Code, rec.Body.String())
	}

	descriptor := hubTestPolicy()
	if rec := doRequest(http.MethodPut, base+"/policy", operatorToken, policy.Change{Policy: descriptor}); rec.Code != http.StatusOK {
		t.Fatalf("approve policy = %d: %s", rec.Code, rec.Body.String())
	}

	var issueResp struct {
		WorkItemID tracker.NativeWorkItemID `json:"work_item_id"`
	}
	if rec := doRequest(http.MethodPost, base+"/work-items", operatorToken, map[string]any{
		"idempotency_key": "create-ws-recovery-subject",
		"title":           "Workspace recovery subject",
		"body":            "Subject item for shared Hub workspace recovery.",
		"state":           "Backlog",
	}); rec.Code != http.StatusOK {
		t.Fatalf("create work item = %d: %s", rec.Code, rec.Body.String())
	} else if err := json.Unmarshal(rec.Body.Bytes(), &issueResp); err != nil {
		t.Fatalf("decode work item: %v", err)
	}

	readSession := func(id string) workspacesession.Session {
		t.Helper()
		rec := doRequest(http.MethodGet, base+"/workspaces/"+id, operatorToken, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("get workspace %s = %d: %s", id, rec.Code, rec.Body.String())
		}
		var out struct {
			Workspace workspacesession.Session `json:"workspace"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode workspace: %v", err)
		}
		if out.Workspace.ID != "" {
			return out.Workspace
		}
		var direct workspacesession.Session
		if err := json.Unmarshal(rec.Body.Bytes(), &direct); err != nil {
			t.Fatalf("decode direct workspace: %v", err)
		}
		return direct
	}

	occupancy := func(id string) (total, open int) {
		t.Helper()
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*), count(*) FILTER (WHERE ended_at IS NULL) FROM workspace_occupancy WHERE organization_id=$1 AND workspace_id=$2`, string(orgID), id).Scan(&total, &open); err != nil {
			t.Fatalf("count workspace_occupancy: %v", err)
		}
		return total, open
	}

	budget := hubmaintenance.Budget{Items: 5, Bytes: 16 << 20}
	runHousekeeping := func() hubmaintenance.Outcome {
		t.Helper()
		tenant := svc.MaintenanceTenant()
		feature := sharedRuntimeFeature(t, svc, "native-housekeeping")
		outcome, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, feature)
		if err != nil {
			t.Fatalf("run native-housekeeping: %v", err)
		}
		return outcome
	}

	for cycle := range 2 {
		var opened workspacesession.Session
		if rec := doRequest(http.MethodPost, base+"/workspaces", operatorToken, map[string]any{
			"idempotency_key": fmt.Sprintf("open-ws-recovery-%d", cycle),
			"work_item_id":    string(issueResp.WorkItemID),
		}); rec.Code != http.StatusCreated {
			t.Fatalf("cycle %d open workspace = %d: %s", cycle, rec.Code, rec.Body.String())
		} else if err := json.Unmarshal(rec.Body.Bytes(), &opened); err != nil {
			t.Fatalf("decode opened workspace: %v", err)
		}

		var dispatchItemID string
		if err := admin.QueryRowContext(t.Context(), `SELECT work_item_id FROM workspace_items WHERE organization_id=$1 AND workspace_id=$2`, string(orgID), opened.ID).Scan(&dispatchItemID); err != nil {
			t.Fatalf("cycle %d lookup dispatch item: %v", cycle, err)
		}

		var lease tracker.NativeLease
		if rec := doRequest(http.MethodPost, base+"/claims", runnerToken, tracker.NativeClaim{
			PolicyID:      descriptor.ID,
			WorkItemID:    tracker.NativeWorkItemID(dispatchItemID),
			MachineID:     machineID,
			SessionID:     hubapi.NewID("session"),
			TTLSeconds:    600,
			ProtocolMajor: 2,
			Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability},
		}); rec.Code != http.StatusOK {
			t.Fatalf("cycle %d claim workspace = %d: %s", cycle, rec.Code, rec.Body.String())
		} else if err := json.Unmarshal(rec.Body.Bytes(), &lease); err != nil {
			t.Fatalf("decode lease: %v", err)
		}
		if lease.RenewedAt.After(now) {
			now = lease.RenewedAt
		}

		bindPayload := workspaceBindRequest{
			workspaceWorkerIdentity: workspaceWorkerIdentity{LeaseID: lease.ID, FencingToken: lease.FencingToken},
			Capabilities:            caps,
			Isolation:               workspacesession.IsolationContainer,
		}
		var bound workspaceBindResponse
		if rec := doRequest(http.MethodPost, base+"/workspaces/"+opened.ID+"/worker/bind", runnerToken, bindPayload); rec.Code != http.StatusOK {
			t.Fatalf("cycle %d bind workspace = %d: %s", cycle, rec.Code, rec.Body.String())
		} else if err := json.Unmarshal(rec.Body.Bytes(), &bound); err != nil {
			t.Fatalf("decode bind response: %v", err)
		}

		// Ordinary tenant-cache reopen within the same HostedRuntime must leave live sessions untouched.
		now = now.Add(2 * time.Second)
		if err := svc.Close(); err != nil {
			t.Fatalf("cycle %d close tenant for cache reopen: %v", cycle, err)
		}
		var err error
		svc, err = rt.OpenTenant(t.Context(), orgID, cfg)
		if err != nil {
			t.Fatalf("cycle %d reopen tenant on same runtime: %v", cycle, err)
		}
		if outcome := runHousekeeping(); outcome.Items != 0 || outcome.Progress {
			t.Fatalf("cycle %d cache-reopen housekeeping = %+v, want items=0 progress=false", cycle, outcome)
		}
		afterCacheReopen := readSession(bound.Session.ID)
		if afterCacheReopen.State != bound.Session.State || afterCacheReopen.Capabilities == nil {
			t.Fatalf("cycle %d ordinary tenant-cache reopen disturbed live workspace: before=%+v after=%+v", cycle, bound.Session, afterCacheReopen)
		}

		// Real Hub restart: new HostedRuntime with a newer startedAt recovers pre-restart sessions via bounded housekeeping.
		now = now.Add(2 * time.Second)
		if err := svc.Close(); err != nil {
			t.Fatalf("cycle %d close tenant before Hub restart: %v", cycle, err)
		}
		svc = nil
		if err := rt.Close(); err != nil {
			t.Fatalf("cycle %d close HostedRuntime: %v", cycle, err)
		}
		rt = openRuntime(now)
		svc, err = rt.OpenTenant(t.Context(), orgID, cfg)
		if err != nil {
			t.Fatalf("cycle %d open tenant on restarted runtime: %v", cycle, err)
		}
		if outcome := runHousekeeping(); outcome.Items != cycle+1 || !outcome.Progress {
			t.Fatalf("cycle %d restart recovery housekeeping = %+v, want items=%d progress=true", cycle, outcome, cycle+1)
		}
		if outcome := runHousekeeping(); outcome.Items != 0 || outcome.Progress {
			t.Fatalf("cycle %d second tick after recovery = %+v, want items=0 progress=false", cycle, outcome)
		}
		recovered := readSession(bound.Session.ID)
		if recovered.State != workspacesession.StateRequested || recovered.Reason != workspacesession.ReasonHubRestarted || recovered.RunnerID != bound.Session.RunnerID || recovered.MachineID != bound.Session.MachineID || recovered.Capabilities != nil {
			t.Fatalf("cycle %d recovery lost original owner: before=%+v after=%+v", cycle, bound.Session, recovered)
		}

		var rebound workspaceBindResponse
		if rec := doRequest(http.MethodPost, base+"/workspaces/"+bound.Session.ID+"/worker/bind", runnerToken, bindPayload); rec.Code != http.StatusOK {
			t.Fatalf("cycle %d rebind after restart = %d: %s", cycle, rec.Code, rec.Body.String())
		} else if err := json.Unmarshal(rec.Body.Bytes(), &rebound); err != nil {
			t.Fatalf("decode rebind response: %v", err)
		}
		if rebound.Session.State != workspacesession.StateReady || rebound.Owner != bound.Owner {
			t.Fatalf("cycle %d restart bind replaced owner or failed to become ready: %+v", cycle, rebound)
		}
		if rows, open := occupancy(bound.Session.ID); rows != 1 || open != 1 {
			t.Fatalf("cycle %d rebind duplicated occupancy: rows=%d open=%d", cycle, rows, open)
		}
	}

	// Unclaimed workspace created before a Hub restart must follow its ordinary no-runner deadline and release occupancy.
	var unclaimed workspacesession.Session
	if rec := doRequest(http.MethodPost, base+"/workspaces", operatorToken, map[string]any{
		"idempotency_key": "open-ws-unclaimed-before-restart",
		"work_item_id":    string(issueResp.WorkItemID),
	}); rec.Code != http.StatusCreated {
		t.Fatalf("open unclaimed workspace = %d: %s", rec.Code, rec.Body.String())
	} else if err := json.Unmarshal(rec.Body.Bytes(), &unclaimed); err != nil {
		t.Fatalf("decode unclaimed workspace: %v", err)
	}
	if unclaimed.State != workspacesession.StateRequested {
		t.Fatalf("unclaimed workspace initial state = %s, want requested", unclaimed.State)
	}

	var requestedExpiresAt time.Time
	if err := admin.QueryRowContext(t.Context(), `SELECT requested_expires_at FROM workspace_sessions WHERE organization_id=$1 AND id=$2`, string(orgID), unclaimed.ID).Scan(&requestedExpiresAt); err != nil {
		t.Fatalf("lookup unclaimed requested_expires_at: %v", err)
	}

	now = now.Add(2 * time.Second)
	if err := svc.Close(); err != nil {
		t.Fatalf("close tenant before unclaimed restart: %v", err)
	}
	svc = nil
	if err := rt.Close(); err != nil {
		t.Fatalf("close HostedRuntime before unclaimed restart: %v", err)
	}
	rt = openRuntime(now)
	svc, err = rt.OpenTenant(t.Context(), orgID, cfg)
	if err != nil {
		t.Fatalf("open tenant after unclaimed restart: %v", err)
	}
	// First sweep recovers the two previously bound sessions, leaving the unclaimed requested workspace untouched before its deadline.
	if outcome := runHousekeeping(); outcome.Items != 2 || !outcome.Progress {
		t.Fatalf("unclaimed restart recovery tick = %+v, want items=2 progress=true", outcome)
	}
	stillWaiting := readSession(unclaimed.ID)
	if stillWaiting.State != workspacesession.StateRequested || stillWaiting.Reason == workspacesession.ReasonHubRestarted {
		t.Fatalf("unclaimed workspace disturbed before deadline: %+v", stillWaiting)
	}

	// Advance past the unclaimed workspace's requested deadline; housekeeping must expire it with no_runner and release occupancy.
	now = requestedExpiresAt.Add(time.Second)
	if outcome := runHousekeeping(); outcome.Items < 1 || !outcome.Progress {
		t.Fatalf("unclaimed deadline expiry tick = %+v, want items>=1 progress=true", outcome)
	}
	var expiredState, expiredReason string
	if err := admin.QueryRowContext(t.Context(), `SELECT state, reason FROM workspace_sessions WHERE organization_id=$1 AND id=$2`, string(orgID), unclaimed.ID).Scan(&expiredState, &expiredReason); err != nil {
		t.Fatalf("read unclaimed workspace after deadline: %v", err)
	}
	if expiredState != workspacesession.StateFailed || expiredReason != workspacesession.ReasonNoRunner {
		t.Fatalf("unclaimed workspace after deadline = state=%s reason=%s, want failed/no_runner", expiredState, expiredReason)
	}
	if _, open := occupancy(unclaimed.ID); open != 0 {
		t.Fatalf("unclaimed expired workspace retained open occupancy: %d", open)
	}
	var closedCount int
	if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM workspace_items WHERE organization_id=$1 AND workspace_id=$2 AND closed_at IS NOT NULL`, string(orgID), unclaimed.ID).Scan(&closedCount); err != nil {
		t.Fatalf("check unclaimed workspace_items closure: %v", err)
	}
	if closedCount != 1 {
		t.Fatalf("unclaimed workspace dispatch item closed_at count = %d, want 1", closedCount)
	}

	if err := svc.Close(); err != nil {
		t.Fatalf("close final tenant service: %v", err)
	}
	svc = nil
}

type sharedRuntimeBillingProvider struct {
	mu        sync.Mutex
	snapshots map[string]billing.Snapshot
	reconcile map[string]int
	checkouts map[string][]billing.CheckoutRequest
}

func (p *sharedRuntimeBillingProvider) Reconcile(_ context.Context, binding billing.Binding) (billing.Snapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reconcile == nil {
		p.reconcile = make(map[string]int)
	}
	p.reconcile[binding.OrganizationID]++
	return p.snapshots[binding.OrganizationID], nil
}

func (p *sharedRuntimeBillingProvider) Checkout(_ context.Context, req billing.CheckoutRequest) (billing.Session, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.checkouts == nil {
		p.checkouts = make(map[string][]billing.CheckoutRequest)
	}
	p.checkouts[req.OrganizationID] = append(p.checkouts[req.OrganizationID], req)
	return billing.Session{
		ID:        "cs_" + req.OrganizationID,
		URL:       "https://checkout.stripe.com/c/pay/" + req.OrganizationID,
		ExpiresAt: req.ExpiresAt,
	}, nil
}

func (p *sharedRuntimeBillingProvider) Portal(_ context.Context, binding billing.Binding, _, _ string) (billing.Session, error) {
	return billing.Session{
		ID:  "bps_" + binding.OrganizationID,
		URL: "https://billing.stripe.com/p/session/" + binding.OrganizationID,
	}, nil
}

func TestSharedRuntimeHostedBillingCheckoutAndScheduledReconcile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Postgres shared runtime billing test in -short mode")
	}

	rt, admin := openSharedRuntimeTestHost(t)
	now := time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	provider := &sharedRuntimeBillingProvider{
		snapshots: map[string]billing.Snapshot{
			"org_bill_a": {Status: "free"},
			"org_bill_b": {Status: "free"},
		},
	}

	makePlans := func() *hostedplans.HostedPlansConfig {
		plans := hostedplans.PilotPlans()
		plans.Plans = append(plans.Plans, hostedplans.HostedPlan{
			PlanReference: hostedplans.PlanReference{ID: "extended", Version: 1},
			Features:      []string{"collaboration", "native_execution"},
			Allowances:    map[string]int64{"projects": 5, "api_mutations": 100},
		})
		return &plans
	}

	type orgFixture struct {
		id         tracker.OrganizationID
		customerID string
		service    *Service
	}
	orgs := []orgFixture{
		{id: "org_bill_a", customerID: "cus_bill_a"},
		{id: "org_bill_b", customerID: "cus_bill_b"},
	}

	for i := range orgs {
		o := &orgs[i]
		plans := makePlans()
		hosted := sharedRuntimeHostedConfig(t, o.id, string(o.id))
		hosted.Plans = plans
		hosted.Billing = &hostedplans.HostedBillingConfig{
			AccountID:             "acct_fixture",
			CustomerID:            o.customerID,
			Mode:                  billing.ModeTest,
			PortalConfigurationID: "bpc_fixture",
			WebhookSecret:         []byte("whsec_fixture_shared_billing"),
			GraceSeconds:          3600,
			ReconcileSeconds:      60,
			Provider:              provider,
			Prices:                []hostedplans.HostedBillingPrice{{PriceID: "price_fixture", Label: "Extended", Plan: plans.Plans[len(plans.Plans)-1].PlanReference}},
		}
		if err := hostedplans.ValidateHostedConfig(hosted); err != nil {
			t.Fatalf("validate hosted config (%s): %v", o.id, err)
		}
		cfg := Config{Clock: clock, Hosted: hosted, SecretKeys: secretTestKeys(t, "1", "1"), RunDetails: &memoryRunDetails{}}
		seedSharedRuntimeOrganization(t, rt, admin, o.id, string(o.id), cfg)
		svc, err := rt.OpenTenant(t.Context(), o.id, cfg)
		if err != nil {
			t.Fatalf("OpenTenant(%s): %v", o.id, err)
		}
		t.Cleanup(func() { _ = svc.Close() })
		if svc.billing == nil {
			t.Fatalf("OpenTenant(%s) left s.billing nil", o.id)
		}
		o.service = svc
	}

	for _, o := range orgs {
		authorize := func(context.Context) (hubapi.APICredential, error) {
			return hubapi.APICredential{
				ID:         "hosted_owner_" + string(o.id),
				Scope:      hubapi.APIScopeAdmin,
				HostedRole: "owner",
				Hosted:     &auth.HostedIdentity{Subject: "user_" + string(o.id), OrganizationID: "workos_" + string(o.id)},
			}, nil
		}
		dest, err := o.service.checkoutBilling(t.Context(), authorize, "price_fixture", "")
		if err != nil {
			t.Fatalf("checkoutBilling(%s): %v", o.id, err)
		}
		wantURL := "https://checkout.stripe.com/c/pay/" + string(o.id)
		if dest.URL != wantURL {
			t.Fatalf("checkoutBilling(%s) URL = %q, want %q", o.id, dest.URL, wantURL)
		}
		eventID := "evt_" + string(o.id) + "_1"
		if err := hubapi.FromFeatureError(o.service.database.plansService().WriteBillingTenant(t.Context(), func(writer tenantstore.Writer) error {
			_, err := writer.CreateBillingEvent(t.Context(), billingstore.Event{
				OrganizationID: o.id,
				ID:             eventID,
				Type:           "customer.subscription.updated",
				ReceivedAt:     now,
			})
			return err
		})); err != nil {
			t.Fatalf("seed billing event (%s): %v", o.id, err)
		}
	}

	provider.mu.Lock()
	provider.snapshots["org_bill_a"] = activeBillingSnapshot(now)
	provider.snapshots["org_bill_b"] = activeBillingSnapshot(now)
	provider.mu.Unlock()

	budget := hubmaintenance.Budget{Items: 10, Bytes: 4 << 20}
	for _, o := range orgs {
		tenant := o.service.MaintenanceTenant()
		feature := sharedRuntimeFeature(t, o.service, "hosted-billing")
		outcome, err := o.service.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, feature)
		if err != nil {
			t.Fatalf("run hosted-billing (%s): %v", o.id, err)
		}
		if !outcome.Progress || outcome.Items < 1 {
			t.Fatalf("hosted-billing (%s) first tick = %+v, want progress with items>=1", o.id, outcome)
		}
		state, err := hubapi.FeatureResult(o.service.database.plansService().ReadBilling(t.Context()))
		if err != nil {
			t.Fatalf("ReadBilling(%s): %v", o.id, err)
		}
		if state.Status != "active" || state.Plan.ID != "extended" {
			t.Fatalf("ReadBilling(%s) = status=%q plan=%q, want active/extended", o.id, state.Status, state.Plan.ID)
		}
		var remaining int
		if err := hubapi.FromFeatureError(o.service.database.plansService().ReadBillingTenant(t.Context(), func(reader tenantstore.Reader) error {
			events, err := reader.UnprocessedBillingEvents(t.Context(), 10)
			if err != nil {
				return err
			}
			remaining = len(events)
			return nil
		})); err != nil {
			t.Fatalf("UnprocessedBillingEvents(%s): %v", o.id, err)
		}
		if remaining != 0 {
			t.Fatalf("UnprocessedBillingEvents(%s) = %d, want 0", o.id, remaining)
		}
		second, err := o.service.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, feature)
		if err != nil {
			t.Fatalf("run hosted-billing second tick (%s): %v", o.id, err)
		}
		if second.Progress || second.Items != 0 {
			t.Fatalf("hosted-billing (%s) second tick within cadence = %+v, want idle", o.id, second)
		}
	}

	provider.mu.Lock()
	for _, o := range orgs {
		if got := provider.reconcile[string(o.id)]; got != 2 {
			provider.mu.Unlock()
			t.Fatalf("provider reconcile calls (%s) = %d, want 2 (1 during checkout + 1 scheduled)", o.id, got)
		}
		if got := len(provider.checkouts[string(o.id)]); got != 1 {
			provider.mu.Unlock()
			t.Fatalf("provider checkout calls (%s) = %d, want 1", o.id, got)
		}
	}
	provider.mu.Unlock()

	// Verify scheduled billing shares the per-step item allowance between credit processing
	// and subscription reconciliation so distinct PostgreSQL event rows updated never exceed limit.
	orgA := orgs[0]
	if err := hubapi.FromFeatureError(orgA.service.database.plansService().WriteBillingTenant(t.Context(), func(writer tenantstore.Writer) error {
		for i := range 5 {
			id := fmt.Sprintf("evt_budget_credit_%d", i+1)
			if _, err := writer.CreateBillingEvent(t.Context(), billingstore.Event{
				OrganizationID: orgA.id,
				ID:             id,
				Type:           "customer.subscription.updated",
				ReceivedAt:     now,
			}); err != nil {
				return err
			}
			if err := writer.SetBillingEventProcessed(t.Context(), id, now); err != nil {
				return err
			}
		}
		for i := range 6 {
			id := fmt.Sprintf("evt_budget_sub_%d", i+1)
			if _, err := writer.CreateBillingEvent(t.Context(), billingstore.Event{
				OrganizationID: orgA.id,
				ID:             id,
				Type:           "customer.subscription.updated",
				ReceivedAt:     now,
			}); err != nil {
				return err
			}
			if err := writer.SetBillingEventCreditProcessed(t.Context(), id); err != nil {
				return err
			}
		}
		return nil
	})); err != nil {
		t.Fatalf("seed shared-budget billing events: %v", err)
	}

	sharedBudget := hubmaintenance.Budget{Items: 8, Bytes: 4 << 20}
	tenantA := orgA.service.MaintenanceTenant()
	featureA := sharedRuntimeFeature(t, orgA.service, "hosted-billing")
	firstShared, err := orgA.service.RunSharedMaintenanceStep(sharedBudget.Context(t.Context(), tenantA), tenantA, sharedBudget, featureA)
	if err != nil {
		t.Fatalf("run shared-budget billing step 1: %v", err)
	}
	var creditUpdated, subUpdated int
	if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM public.hosted_billing_events WHERE organization_id = $1 AND event_id LIKE 'evt_budget_credit_%' AND credit_processed`, string(orgA.id)).Scan(&creditUpdated); err != nil {
		t.Fatalf("count credit-updated billing events: %v", err)
	}
	if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM public.hosted_billing_events WHERE organization_id = $1 AND event_id LIKE 'evt_budget_sub_%' AND processed_at IS NOT NULL`, string(orgA.id)).Scan(&subUpdated); err != nil {
		t.Fatalf("count subscription-updated billing events: %v", err)
	}
	if creditUpdated != 5 || subUpdated != 3 {
		t.Fatalf("step 1 distinct PostgreSQL event rows updated: credit=%d sub=%d (total=%d), want credit=5 sub=3 (total=8)", creditUpdated, subUpdated, creditUpdated+subUpdated)
	}
	if !firstShared.Progress || firstShared.Items != 8 {
		t.Fatalf("step 1 outcome = %+v, want progress=true items=8", firstShared)
	}

	secondShared, err := orgA.service.RunSharedMaintenanceStep(sharedBudget.Context(t.Context(), tenantA), tenantA, sharedBudget, featureA)
	if err != nil {
		t.Fatalf("run shared-budget billing step 2: %v", err)
	}
	if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM public.hosted_billing_events WHERE organization_id = $1 AND event_id LIKE 'evt_budget_sub_%' AND processed_at IS NOT NULL`, string(orgA.id)).Scan(&subUpdated); err != nil {
		t.Fatalf("count subscription-updated billing events after step 2: %v", err)
	}
	if subUpdated != 6 {
		t.Fatalf("step 2 subscription-updated billing events = %d, want 6", subUpdated)
	}
	if !secondShared.Progress || secondShared.Items != 3 {
		t.Fatalf("step 2 outcome = %+v, want progress=true items=3", secondShared)
	}
}

func TestSharedRuntimeCheckpointBackfillAdvancesAcrossServiceReopenings(t *testing.T) {
	t.Parallel()
	rt, admin := openSharedRuntimeTestHost(t)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	orgID := tracker.OrganizationID("org_checkpoint_reopen")
	details := &memoryRunDetails{}
	newCfg := func() Config {
		return Config{
			Hosted:     sharedRuntimeHostedConfig(t, orgID, "checkpoint-reopen"),
			SecretKeys: secretTestKeys(t, "1", "1"),
			Logger:     discardLogger(),
			Clock:      func() time.Time { return now },
			RunDetails: details,
		}
	}
	svc, projID := seedSharedRuntimeOrganization(t, rt, admin, orgID, "checkpoint-reopen", newCfg())
	content := eventstore.NewContent(details)
	checkpoint := tracker.NativeCheckpoint{Resume: "fresh_checkout", Availability: "available", Storage: "local_only", WorktreeState: "clean", HeadSHA: "0123456789abcdef0123456789abcdef01234567"}
	checkpointRef, err := content.PreparePayload(t.Context(), orgID, historyTestJSON(t, checkpoint))
	if err != nil {
		t.Fatal(err)
	}
	var issueID int64
	if err := svc.config.TenantRepository.WriteTenant(t.Context(), orgID, corestore.Serving, func(w tenantstore.Writer) error {
		if _, err := w.RegisterArchiveObject(t.Context(), artifactstore.ArchiveObject{
			OrganizationID: orgID,
			ID:             "archive_" + checkpointRef.SHA256,
			Reference:      checkpointRef,
			CreatedAt:      now,
		}); err != nil {
			return err
		}
		item, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{
			OrganizationID: orgID,
			ProjectID:      projID,
			NativeID:       "wi_ckpt_1",
			Number:         1,
			Title:          "Checkpoint issue",
		})
		if err != nil {
			return err
		}
		issueID = item.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(t.Context(),
		`INSERT INTO machines(organization_id,id,hostname,capacity,version,last_heartbeat_at,registered_at,updated_at) VALUES($1,'machine_ckpt','ckpt-host',1,'fixture',$2,$2,$2)`,
		string(orgID), now,
	); err != nil {
		t.Fatal(err)
	}
	for i, attemptID := range []string{"attempt_ckpt_1", "attempt_ckpt_2"} {
		leaseID := fmt.Sprintf("lease_ckpt_%d", i+1)
		runID := fmt.Sprintf("run_ckpt_%d", i+1)
		var fence int64
		if err := admin.QueryRowContext(t.Context(),
			`INSERT INTO leases(organization_id,lease_id,issue_id,machine_id,session_id,work_item_revision,expires_at,acquired_at,renewed_at,released_at,project_id,runner_id)
			 VALUES($1,$2,$3,'machine_ckpt',$2,1,$4,$5,$5,$5,$6,'runner_ckpt') RETURNING fencing_token`,
			string(orgID), leaseID, issueID, now.Add(time.Hour), now, string(projID),
		).Scan(&fence); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(t.Context(),
			`INSERT INTO native_attempt_runs(organization_id,run_id,issue_id) VALUES($1,$2,$3)`,
			string(orgID), runID, issueID,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(t.Context(),
			`INSERT INTO native_attempts(organization_id,project_id,id,issue_id,lease_id,fencing_token,run_id,sequence,status,work_item_revision,dispatch_generation,payload_object_key,checkpoint_object_key,worker_cleanup_required,runtime_summary_sequence,failure_sequence,started_at,updated_at)
			 VALUES($1,$2,$3,$4,$5,$6,$7,1,'interrupted',1,0,$8,$8,FALSE,1,1,$9,$9)`,
			string(orgID), string(projID), attemptID, issueID, leaseID, fence, runID, checkpointRef.Key, now,
		); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.CloseContext(t.Context()); err != nil {
		t.Fatalf("close initial tenant service: %v", err)
	}

	openFreshService := func() *Service {
		t.Helper()
		reopened, err := rt.OpenTenant(t.Context(), orgID, newCfg())
		if err != nil {
			t.Fatalf("reopen tenant service: %v", err)
		}
		return reopened
	}

	remainingUnclassified := func() int {
		t.Helper()
		var n int
		if err := admin.QueryRowContext(t.Context(),
			`SELECT count(*) FROM native_attempts WHERE organization_id=$1 AND project_id=$2 AND checkpoint_preserves_source IS NULL`,
			string(orgID), string(projID),
		).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	scheduled := make(map[string]bool)
	for _, f := range HostedMaintenanceSchedule(func(context.Context, hubmaintenance.Tenant, hubmaintenance.Budget, string) (hubmaintenance.Outcome, error) {
		return hubmaintenance.Outcome{}, nil
	}) {
		scheduled[f.Name] = true
	}
	if !scheduled["checkpoint-backfill"] {
		t.Fatal("HostedMaintenanceSchedule missing checkpoint-backfill")
	}

	budget := hubmaintenance.Budget{Items: hubmaintenance.MinItems, Bytes: 4 << 20}
	for visit, wantRemaining := range []int{1, 0} {
		reopened := openFreshService()
		tenant := reopened.MaintenanceTenant()
		stepCtx := budget.Context(t.Context(), tenant)
		searchFeature := sharedRuntimeFeature(t, reopened, "search-refresh")
		if _, err := reopened.RunSharedMaintenanceStep(stepCtx, tenant, budget, searchFeature); err != nil {
			t.Fatalf("visit %d search-refresh: %v", visit+1, err)
		}
		ckptFeature := sharedRuntimeFeature(t, reopened, "checkpoint-backfill")
		outcome, err := reopened.RunSharedMaintenanceStep(stepCtx, tenant, budget, ckptFeature)
		if err != nil {
			t.Fatalf("visit %d checkpoint-backfill: %v", visit+1, err)
		}
		if !outcome.Progress || outcome.Items != 1 {
			t.Fatalf("visit %d checkpoint-backfill outcome = %+v, want Progress=true Items=1", visit+1, outcome)
		}
		if err := reopened.CloseContext(t.Context()); err != nil {
			t.Fatalf("visit %d close reopened service: %v", visit+1, err)
		}
		if got := remainingUnclassified(); got != wantRemaining {
			t.Fatalf("visit %d unclassified checkpoints = %d, want %d", visit+1, got, wantRemaining)
		}
	}

	reopened := openFreshService()
	defer func() {
		if err := reopened.CloseContext(t.Context()); err != nil {
			t.Errorf("close final reopened service: %v", err)
		}
	}()
	tenant := reopened.MaintenanceTenant()
	ckptFeature := sharedRuntimeFeature(t, reopened, "checkpoint-backfill")
	idle, err := reopened.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, ckptFeature)
	if err != nil {
		t.Fatalf("idle checkpoint-backfill: %v", err)
	}
	if idle.Progress || idle.Items != 0 {
		t.Fatalf("idle checkpoint-backfill outcome = %+v, want idle", idle)
	}
}

func TestSharedRuntimeSearchRefreshRespectsItemBudget(t *testing.T) {
	rt, admin := openSharedRuntimeTestHost(t)
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	orgID := tracker.OrganizationID("org_search_budget")
	details := &memoryRunDetails{}
	service, projID := seedSharedRuntimeOrganization(t, rt, admin, orgID, "search-budget", Config{
		Clock:      func() time.Time { return now },
		RunDetails: details,
	})

	credentialID := "cred_search_budget"
	if err := service.config.TenantRepository.WriteTenant(t.Context(), orgID, corestore.Serving, func(w tenantstore.Writer) error {
		return w.CreateAccessCredential(t.Context(), accessstore.Credential{
			OrganizationID: orgID,
			ID:             credentialID,
			Name:           "Search budget",
			Hash:           apikey.HashToken("token-search-budget"),
			Scope:          "operator",
			NativeOnly:     true,
			Kind:           "service",
			ProjectAccess:  "all",
			CreatedAt:      now,
			UpdatedAt:      now,
		})
	}); err != nil {
		t.Fatalf("create credential: %v", err)
	}

	timestamp := conversationTime(now)
	content := threadstore.NewContent(details)
	for i := range 12 {
		id := fmt.Sprintf("th_budget_%03d", i)
		post, err := content.PreparePost(t.Context(), orgID, threadstore.PostRecord{
			Post: threadstore.Post{
				Author:    credentialID,
				Name:      "Example owner",
				Kind:      "note",
				Body:      "Example unread",
				CreatedAt: timestamp,
			},
			RequestKey: id,
			InputHash:  strings.Repeat("d", 64),
		})
		if err != nil {
			t.Fatalf("prepare post %s: %v", id, err)
		}
		if err := service.config.TenantRepository.WriteTenant(t.Context(), orgID, corestore.Serving, func(w tenantstore.Writer) error {
			if err := w.CreateThread(t.Context(), threadstore.Record{
				Thread: threadstore.Thread{
					ID:          id,
					Scope:       "general",
					Title:       "Example budget thread",
					Status:      "open",
					Creator:     credentialID,
					CreatorName: "Example owner",
					CreatedAt:   timestamp,
					UpdatedAt:   timestamp,
				},
				RequestKey: id,
				InputHash:  strings.Repeat("c", 64),
			}); err != nil {
				return err
			}
			_, err := w.AppendThreadPost(t.Context(), id, post)
			return err
		}); err != nil {
			t.Fatalf("create thread %s: %v", id, err)
		}
	}

	summaryID := "unread_search_budget"
	if err := service.config.TenantRepository.WriteTenant(t.Context(), orgID, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.RequestThreadUnread(t.Context(), threadstore.UnreadRequest{
			ID:           summaryID,
			Principal:    credentialID,
			CredentialID: credentialID,
			KeyKind:      "service",
			Projects:     []tracker.ProjectID{projID},
			ScopeHash:    strings.Repeat("b", 64),
			Refresh:      true,
		})
		return err
	}); err != nil {
		t.Fatalf("request unread summary: %v", err)
	}

	tenant := service.MaintenanceTenant()
	feature := sharedRuntimeFeature(t, service, "search-refresh")
	budget := hubmaintenance.Budget{Items: 8, Bytes: feature.Bytes}
	stepCtx := budget.Context(t.Context(), tenant)

	first, err := service.RunSharedMaintenanceStep(stepCtx, tenant, budget, feature)
	if err != nil {
		t.Fatalf("first search-refresh step: %v", err)
	}
	if !first.Progress || first.Items != 8 {
		t.Fatalf("first search-refresh outcome = %+v, want Progress=true Items=8", first)
	}

	var partialCount, completedRev, requestedRev int64
	var afterThread string
	var unreadCount sql.NullInt64
	if err := admin.QueryRowContext(t.Context(),
		`SELECT partial_count, completed_revision, requested_revision, after_thread, unread_count FROM team_thread_unread_summaries WHERE organization_id=$1 AND id=$2`,
		string(orgID), summaryID,
	).Scan(&partialCount, &completedRev, &requestedRev, &afterThread, &unreadCount); err != nil {
		t.Fatalf("query unread summary after first step: %v", err)
	}
	if partialCount != 8 || completedRev != 0 || requestedRev <= completedRev || afterThread != "th_budget_007" || unreadCount.Valid {
		t.Fatalf("after first step: partial=%d completed=%d requested=%d after=%q unread=%+v, want partial=8 pending after=th_budget_007", partialCount, completedRev, requestedRev, afterThread, unreadCount)
	}

	second, err := service.RunSharedMaintenanceStep(stepCtx, tenant, budget, feature)
	if err != nil {
		t.Fatalf("second search-refresh step: %v", err)
	}
	if !second.Progress || second.Items != 4 {
		t.Fatalf("second search-refresh outcome = %+v, want Progress=true Items=4", second)
	}
	if err := admin.QueryRowContext(t.Context(),
		`SELECT partial_count, completed_revision, requested_revision, after_thread, unread_count FROM team_thread_unread_summaries WHERE organization_id=$1 AND id=$2`,
		string(orgID), summaryID,
	).Scan(&partialCount, &completedRev, &requestedRev, &afterThread, &unreadCount); err != nil {
		t.Fatalf("query unread summary after second step: %v", err)
	}
	if !unreadCount.Valid || unreadCount.Int64 != 12 || completedRev != requestedRev || afterThread != "" || partialCount != 0 {
		t.Fatalf("after second step: partial=%d completed=%d requested=%d after=%q unread=%+v, want completed unread=12", partialCount, completedRev, requestedRev, afterThread, unreadCount)
	}

	idle, err := service.RunSharedMaintenanceStep(stepCtx, tenant, budget, feature)
	if err != nil {
		t.Fatalf("idle search-refresh step: %v", err)
	}
	if idle.Progress || idle.Items != 0 {
		t.Fatalf("idle search-refresh outcome = %+v, want idle", idle)
	}
}

func TestSharedRuntimeActionRunSweepAdvancesAcrossReopenings(t *testing.T) {
	t.Parallel()
	rt, admin := openSharedRuntimeTestHost(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	rt.startedAt = now.Add(-10 * time.Minute)
	orgID := tracker.OrganizationID("org_action_sweep_reopen")
	details := &memoryRunDetails{}
	newCfg := func() Config {
		return Config{
			Hosted:     sharedRuntimeHostedConfig(t, orgID, "action-sweep-reopen"),
			SecretKeys: secretTestKeys(t, "1", "1"),
			Workspace:  &WorkspaceConfig{Enabled: true, PersonMaxOpen: 50, PlanMaxOpen: 50},
			Logger:     discardLogger(),
			Clock:      func() time.Time { return now },
			RunDetails: details,
		}
	}
	svc, projID := seedSharedRuntimeOrganization(t, rt, admin, orgID, "action-sweep-reopen", newCfg())

	var subjectID string
	if err := svc.config.TenantRepository.WriteTenant(t.Context(), orgID, corestore.Background, func(w tenantstore.Writer) error {
		item, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{
			OrganizationID: orgID,
			ProjectID:      projID,
			NativeID:       "wi_action_sweep_1",
			Number:         1,
			Title:          "Action sweep subject",
		})
		if err != nil {
			return err
		}
		subjectID = string(item.NativeID)
		return nil
	}); err != nil {
		t.Fatalf("seed subject work item: %v", err)
	}

	const (
		liveWorkspaceID   = "ws_00000000000000000000000000000001"
		closedWorkspaceID = "ws_00000000000000000000000000000002"
		actionID          = "act_sweep_reopen"
	)
	for _, ws := range []struct {
		id    string
		state string
	}{
		{liveWorkspaceID, string(workspacesession.StateReady)},
		{closedWorkspaceID, string(workspacesession.StateClosed)},
	} {
		if _, err := admin.ExecContext(t.Context(),
			`INSERT INTO workspace_sessions(organization_id,project_id,id,subject_work_item_id,ref,state,requires,idle_timeout_seconds,expires_at,requested_expires_at,created_by,created_at,updated_at)
			 VALUES($1,$2,$3,$4,'refs/heads/main',$5,ARRAY['exec']::text[],300,$6,$6,'principal_sweep',$7,$7)`,
			string(orgID), string(projID), ws.id, subjectID, ws.state, now.Add(time.Hour), now,
		); err != nil {
			t.Fatalf("seed workspace %s: %v", ws.id, err)
		}
	}
	if _, err := admin.ExecContext(t.Context(),
		`INSERT INTO project_actions(organization_id,project_id,id,slot,name,created_by,revision,created_at,updated_at,command_object_key,command_sha256,command_bytes,command_content_bytes)
		 VALUES($1,$2,$3,0,'Sweep action','principal_sweep',1,$4,$4,'cmd/sweep',repeat('a',64),10,10)`,
		string(orgID), string(projID), actionID, now,
	); err != nil {
		t.Fatalf("seed project action: %v", err)
	}

	// Seed a full first page (5 rows) of live running action runs followed by 1 orphaned run on a closed workspace.
	const pageSize = 5
	for i := range pageSize {
		runID := fmt.Sprintf("arun_01_live_%02d", i)
		if _, err := admin.ExecContext(t.Context(),
			`INSERT INTO project_action_runs(organization_id,project_id,id,action_id,workspace_id,status,command_object_key,command_sha256,command_bytes,command_content_bytes,created_by,created_at,updated_at)
			 VALUES($1,$2,$3,$4,$5,'running','cmd/sweep',repeat('a',64),10,10,'principal_sweep',$6,$6)`,
			string(orgID), string(projID), runID, actionID, liveWorkspaceID, now,
		); err != nil {
			t.Fatalf("seed live action run %s: %v", runID, err)
		}
	}
	const orphanedRunID = "arun_02_orphaned_00"
	if _, err := admin.ExecContext(t.Context(),
		`INSERT INTO project_action_runs(organization_id,project_id,id,action_id,workspace_id,status,command_object_key,command_sha256,command_bytes,command_content_bytes,created_by,created_at,updated_at)
		 VALUES($1,$2,$3,$4,$5,'running','cmd/sweep',repeat('a',64),10,10,'principal_sweep',$6,$6)`,
		string(orgID), string(projID), orphanedRunID, actionID, closedWorkspaceID, now,
	); err != nil {
		t.Fatalf("seed orphaned action run: %v", err)
	}

	runStatus := func(id string) (string, string) {
		t.Helper()
		var status, reason string
		if err := admin.QueryRowContext(t.Context(),
			`SELECT status, reason FROM project_action_runs WHERE organization_id=$1 AND project_id=$2 AND id=$3`,
			string(orgID), string(projID), id,
		).Scan(&status, &reason); err != nil {
			t.Fatalf("query action run %s: %v", id, err)
		}
		return status, reason
	}

	budget := hubmaintenance.Budget{Items: pageSize, Bytes: 16 << 20}
	tenant := svc.MaintenanceTenant()
	housekeeping := sharedRuntimeFeature(t, svc, "native-housekeeping")

	// Tick 1 scans the full first page of 5 live runs and records the cursor after arun_01_live_04.
	if _, err := svc.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, housekeeping); err != nil {
		t.Fatalf("housekeeping tick 1: %v", err)
	}
	if status, _ := runStatus(orphanedRunID); status != "running" {
		t.Fatalf("after tick 1 orphaned run status = %q, want running (still on page 2)", status)
	}

	// Simulate idle tenant eviction by closing and reopening the tenant service on the same HostedRuntime.
	if err := svc.Close(); err != nil {
		t.Fatalf("close tenant service before reopen: %v", err)
	}
	reopened, err := rt.OpenTenant(t.Context(), orgID, newCfg())
	if err != nil {
		t.Fatalf("reopen tenant service: %v", err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("close reopened tenant service: %v", err)
		}
	})

	// Tick 2 on the reopened service must resume from the saved cursor and fail the orphaned run on page 2.
	reopenedHousekeeping := sharedRuntimeFeature(t, reopened, "native-housekeeping")
	outcome, err := reopened.RunSharedMaintenanceStep(budget.Context(t.Context(), tenant), tenant, budget, reopenedHousekeeping)
	if err != nil {
		t.Fatalf("housekeeping tick 2 after reopen: %v", err)
	}
	if !outcome.Progress || outcome.Items != 1 {
		t.Fatalf("housekeeping tick 2 outcome = %+v, want Progress=true Items=1", outcome)
	}
	if status, reason := runStatus(orphanedRunID); status != "failed" || reason != "workspace_closed" {
		t.Fatalf("after tick 2 orphaned run = (%q, %q), want (failed, workspace_closed)", status, reason)
	}
	for i := range pageSize {
		runID := fmt.Sprintf("arun_01_live_%02d", i)
		if status, _ := runStatus(runID); status != "running" {
			t.Fatalf("live run %s status = %q, want running", runID, status)
		}
	}
}

func TestHostedMaintenanceScheduleMatchesSharedFeatures(t *testing.T) {
	t.Parallel()
	var svc Service
	shared := svc.SharedMaintenanceFeatures()
	scheduled := HostedMaintenanceSchedule(func(context.Context, hubmaintenance.Tenant, hubmaintenance.Budget, string) (hubmaintenance.Outcome, error) {
		return hubmaintenance.Outcome{}, nil
	})
	if len(scheduled) != len(shared) {
		t.Fatalf("HostedMaintenanceSchedule len = %d, want %d", len(scheduled), len(shared))
	}
	for i := range shared {
		if scheduled[i].Name != shared[i].Name || scheduled[i].Bytes != shared[i].Bytes || scheduled[i].Lead != shared[i].Lead {
			t.Fatalf("feature[%d] = {Name:%q Bytes:%d Lead:%v}, want {Name:%q Bytes:%d Lead:%v}",
				i, scheduled[i].Name, scheduled[i].Bytes, scheduled[i].Lead,
				shared[i].Name, shared[i].Bytes, shared[i].Lead)
		}
	}
}

func TestHostedRuntimeActionSweepCursorsBoundedAndGenerationScoped(t *testing.T) {
	t.Parallel()
	rt := &HostedRuntime{actionSweepCursors: make(map[tracker.OrganizationID]*list.Element)}
	for i := range maxActionSweepCursors + 32 {
		org := tracker.OrganizationID(fmt.Sprintf("org_cursor_%04d", i))
		rt.setActionSweepCursor(org, 1, tracker.ProjectID(fmt.Sprintf("prj_%04d", i)), fmt.Sprintf("arun_%04d", i))
	}
	if got := len(rt.actionSweepCursors); got != maxActionSweepCursors {
		t.Fatalf("len(actionSweepCursors) = %d, want %d", got, maxActionSweepCursors)
	}
	if proj, id := rt.actionSweepCursor("org_cursor_0000", 1); proj != "" || id != "" {
		t.Fatalf("evicted cursor still present: (%q, %q)", proj, id)
	}
	lastOrg := tracker.OrganizationID(fmt.Sprintf("org_cursor_%04d", maxActionSweepCursors+31))
	rt.setActionSweepCursor(lastOrg, 2, "prj_gen2", "arun_gen2")
	rt.setActionSweepCursor(lastOrg, 1, "prj_stale", "arun_stale")
	if proj, id := rt.actionSweepCursor(lastOrg, 1); proj != "" || id != "" {
		t.Fatalf("stale generation cursor returned (%q, %q), want empty", proj, id)
	}
	if proj, id := rt.actionSweepCursor(lastOrg, 2); proj != "prj_gen2" || id != "arun_gen2" {
		t.Fatalf("current generation cursor = (%q, %q), want (prj_gen2, arun_gen2)", proj, id)
	}
	rt.setActionSweepCursor(lastOrg, 1, "", "")
	if proj, id := rt.actionSweepCursor(lastOrg, 2); proj != "prj_gen2" || id != "arun_gen2" {
		t.Fatalf("stale clear removed newer generation cursor: (%q, %q)", proj, id)
	}
	rt.setActionSweepCursor(lastOrg, 2, "", "")
	if proj, id := rt.actionSweepCursor(lastOrg, 2); proj != "" || id != "" {
		t.Fatalf("cleared cursor still present: (%q, %q)", proj, id)
	}
}
