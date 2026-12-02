package hubfixture

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type HostedOrgOption func(*hostedOrgOptions)

type hostedOrgOptions struct {
	name         string
	slug         string
	plans        *hostedplans.HostedPlansConfig
	adminToken   string
	hubIdentity  bool
	cursorSecret bool
	secretActor  string
	secretEvent  string
}

func WithOrganizationName(name, slug string) HostedOrgOption {
	return func(o *hostedOrgOptions) {
		o.name = name
		o.slug = slug
	}
}

func WithPlans(plans hostedplans.HostedPlansConfig) HostedOrgOption {
	return func(o *hostedOrgOptions) {
		copyPlans := plans
		o.plans = &copyPlans
	}
}

func WithAdminToken(token string) HostedOrgOption {
	return func(o *hostedOrgOptions) {
		o.adminToken = token
	}
}

func WithHubIdentity() HostedOrgOption {
	return func(o *hostedOrgOptions) {
		o.hubIdentity = true
	}
}

func WithCursorSecret(actor, event string) HostedOrgOption {
	return func(o *hostedOrgOptions) {
		o.cursorSecret = true
		o.secretActor = actor
		o.secretEvent = event
	}
}

func NewHostedSecurityProvider() *HostedProvider {
	return NewHostedProvider()
}

func (p *HostedProvider) AddMembership(key string, membership auth.Membership) {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	p.Members[key] = membership
}

func (p *HostedProvider) Identity(subject, email, organization, support string) auth.Identity {
	now := time.Now().UTC()
	identity := auth.Identity{
		Subject: subject,
		Email:   email,
		Hosted: &auth.HostedIdentity{
			Subject:        subject,
			OrganizationID: organization,
			SessionID:      hubapi.NewID("session"),
			CreatedAt:      now,
			ExpiresAt:      now.Add(24 * time.Hour),
			SupportActor:   support,
		},
	}
	p.AddSession(*identity.Hosted)
	return identity
}

func HostedPlans(collaborationBytes int64) hostedplans.HostedPlansConfig {
	return hostedplans.HostedPlansConfig{
		Base:              hostedplans.PlanReference{ID: "pilot_free", Version: 1},
		WindowSeconds:     3600,
		RetentionWindows:  24,
		ConnectedSeconds:  90,
		InvitationSeconds: 86400,
		Plans: []hostedplans.HostedPlan{{
			PlanReference: hostedplans.PlanReference{ID: "pilot_free", Version: 1},
			Features:      []string{"collaboration", "native_execution", "github_integration"},
			Allowances: map[string]int64{
				"members":             10,
				"projects":            10,
				"repositories":        10,
				"registered_runners":  10,
				"connected_runners":   10,
				"concurrent_work":     5,
				"api_mutations":       1000000,
				"ingested_events":     1000000,
				"collaboration_bytes": collaborationBytes,
				"history_records":     10000,
			},
		}},
	}
}

func SeedHostedOrganization(t *testing.T, repository tenantstore.Repository, cfg hubserver.Config, opts ...HostedOrgOption) {
	t.Helper()
	if cfg.Hosted == nil {
		t.Fatal("hubfixture.SeedHostedOrganization requires cfg.Hosted")
	}
	options := hostedOrgOptions{name: "Example organization", slug: "local-organization"}
	for _, apply := range opts {
		if apply != nil {
			apply(&options)
		}
	}
	if options.plans != nil {
		cfg.Hosted.Plans = options.plans
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	now := clock().UTC().Truncate(time.Microsecond)
	organization := tracker.OrganizationID(cfg.Hosted.OrganizationID)
	cursor := bytes.Repeat([]byte{0x6b}, 32)
	envelope := sealedCursorSecret(t, cfg, organization, cursor, now, options.cursorSecret)
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		return writeHostedOrganization(t.Context(), w, cfg.Hosted, organization, cursor, envelope, now, options)
	}); err != nil {
		t.Fatal(err)
	}
}

func sealedCursorSecret(t *testing.T, cfg hubserver.Config, organization tracker.OrganizationID, cursor []byte, now time.Time, enabled bool) accessstore.Secret {
	t.Helper()
	if !enabled {
		return accessstore.Secret{}
	}
	if cfg.SecretKeys == nil {
		t.Fatal("hubfixture.SeedHostedOrganization with cursor secret requires cfg.SecretKeys")
	}
	sealed, err := cfg.SecretKeys.Seal(cursor, accessstore.SecretAAD(organization, "", accessstore.NativeCursorKeyKind))
	if err != nil {
		t.Fatal(err)
	}
	return accessstore.Secret{
		OrganizationID: organization,
		Kind:           accessstore.NativeCursorKeyKind,
		Envelope:       sealed,
		UpdatedAt:      now,
	}
}

func writeHostedOrganization(ctx context.Context, w tenantstore.Writer, hosted *hostedplans.HostedConfig, organization tracker.OrganizationID, cursor []byte, secret accessstore.Secret, now time.Time, options hostedOrgOptions) error {
	deployment, generation := hosted.Deployment()
	if err := w.CreateAccessOrganization(ctx, accessstore.Organization{
		OrganizationID: organization,
		Name:           options.name,
		Slug:           options.slug,
		CreatedAt:      now,
	}); err != nil {
		return err
	}
	if err := w.CreateAccessTenant(ctx, accessstore.Tenant{
		OrganizationID:       organization,
		ProviderID:           hosted.WorkOSOrganizationID,
		BootstrapSubject:     hosted.BootstrapSubject,
		Deployment:           deployment,
		PublicURL:            hosted.PublicURL,
		AllocationGeneration: generation,
	}); err != nil {
		return err
	}
	if options.adminToken != "" {
		if err := w.CreateAccessCredential(ctx, accessstore.Credential{
			OrganizationID: organization,
			ID:             AdminCredentialID,
			Name:           "Example administrator",
			Hash:           apikey.HashToken(options.adminToken),
			Scope:          "admin",
			KeyScope:       "admin",
			ProjectAccess:  "all",
			Kind:           "service",
			CreatedAt:      now,
			UpdatedAt:      now,
		}); err != nil {
			return err
		}
	}
	if options.hubIdentity {
		if err := w.CreateHubIdentity(ctx, accessstore.HubIdentity{
			OrganizationID: organization,
			ID:             hubapi.NewID("hub"),
			CursorKey:      cursor,
		}); err != nil {
			return err
		}
	}
	if options.cursorSecret {
		return w.StoreAccessSecret(ctx, secret, accessstore.SecretAudit{
			OrganizationID: organization,
			Kind:           accessstore.NativeCursorKeyKind,
			Actor:          options.secretActor,
			Event:          options.secretEvent,
			KeyVersion:     secret.Envelope.Version,
			RecordedAt:     now,
		})
	}
	return nil
}
