package hostedapi_test

import (
	"crypto/ed25519"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func hostedStorageConfig(t *testing.T, configure ...func(*hubserver.Config)) (hubserver.Config, *sql.DB, *postgres.Repository) {
	t.Helper()
	cfg := hubserver.Config{
		Logger:            discardLogger(),
		ListenAddress:     "127.0.0.1:0",
		InitialAdminToken: []byte(testHubAdminToken),
		RunDetails:        hubtest.NewDetails(),
		SecretKeys:        hubfixture.SecretKeys(t),
		Clock:             time.Now,
		Hosted: &hostedplans.HostedConfig{
			OrganizationID:       "org_hosted",
			WorkOSOrganizationID: "org_provider",
			PublicURL:            "https://tenant.example.test",
			Provider:             hubfixture.NewHostedProvider(),
		},
	}
	for _, apply := range configure {
		apply(&cfg)
	}
	admin := hubtest.Database(t)
	connection := hubtest.PostgresConfig(t, admin, hubtest.WithMaxConnections(4))
	cfg.DatabaseBackend, cfg.Postgres = hubserver.DatabasePostgres, &connection
	repository := hubtest.RepositoryOn(t, admin, hubtest.WithMaxConnections(4), hubtest.WithClock(cfg.Clock))
	return cfg, admin, repository
}

func openHostedStorage(t *testing.T, cfg hubserver.Config, repository *postgres.Repository) *hubserver.Service {
	t.Helper()
	hubfixture.SeedHostedOrganization(t, repository, cfg,
		hubfixture.WithOrganizationName("Example organization", "local-organization"),
		hubfixture.WithAdminToken(testHubAdminToken),
		hubfixture.WithHubIdentity(),
		hubfixture.WithCursorSecret("fixture", "create"),
	)
	service, err := hubserver.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Error(err)
		}
	})
	return service
}

func hostedStorageProject(t *testing.T, repository *postgres.Repository, organization tracker.OrganizationID, id tracker.ProjectID) projectstore.Record {
	t.Helper()
	var record projectstore.Record
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		var err error
		record, err = w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: organization, ID: id, Name: "private-project-sentinel", Profile: "native"}, States: nativeFixtureStates()})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return record
}

func TestHostedDatabaseCloudAliases(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, from, to         string
		mutate                 func(*hubserver.Config)
		originBound, wantError bool
	}{
		{name: "production", from: "https://hub.detent.build", to: "https://cloud.detent.build"},
		{name: "staging", from: "https://staging.hub.detent.build", to: "https://staging.cloud.detent.build"},
		{name: "production rollback", from: "https://cloud.detent.build", to: "https://hub.detent.build"},
		{name: "staging rollback", from: "https://staging.cloud.detent.build", to: "https://staging.hub.detent.build"},
		{name: "cross environment", from: "https://hub.detent.build", to: "https://staging.cloud.detent.build", wantError: true},
		{name: "unapproved origin", from: "https://tenant.example.test", to: "https://cloud.detent.build", wantError: true},
		{name: "origin-bound tenant", from: "https://hub.detent.build", to: "https://cloud.detent.build", originBound: true, wantError: true},
		{name: "changed generation", from: "https://hub.detent.build", to: "https://cloud.detent.build", mutate: func(c *hubserver.Config) { c.Hosted.SharedEntry.Generation++ }, wantError: true},
		{name: "changed organization", from: "https://hub.detent.build", to: "https://cloud.detent.build", mutate: func(c *hubserver.Config) { c.Hosted.OrganizationID = "org_other" }, wantError: true},
		{name: "changed provider", from: "https://hub.detent.build", to: "https://cloud.detent.build", mutate: func(c *hubserver.Config) { c.Hosted.WorkOSOrganizationID = "org_other" }, wantError: true},
		{name: "changed bootstrap", from: "https://hub.detent.build", to: "https://cloud.detent.build", mutate: func(c *hubserver.Config) { c.Hosted.BootstrapSubject = "user_other" }, wantError: true},
		{name: "removed shared entry", from: "https://hub.detent.build", to: "https://cloud.detent.build", mutate: func(c *hubserver.Config) { c.Hosted.SharedEntry = nil }, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			cfg, admin, repository := hostedStorageConfig(t, func(cfg *hubserver.Config) {
				cfg.Hosted.PublicURL = test.from
				if !test.originBound {
					cfg.Hosted.SharedEntry = &hostedplans.HostedSharedEntry{Issuer: "entry", Generation: 1, PublicKeys: []ed25519.PublicKey{hostedSharedKey(71).Public().(ed25519.PublicKey)}}
				}
			})
			service := openHostedStorage(t, cfg, repository)
			hostedStorageProject(t, repository, tracker.OrganizationID(cfg.Hosted.OrganizationID), "prj_alias")
			if err := service.Close(); err != nil {
				t.Fatal(err)
			}
			cfg.Hosted.PublicURL = test.to
			if test.mutate != nil {
				test.mutate(&cfg)
			}
			reopened, err := hubserver.Open(t.Context(), cfg)
			if test.wantError {
				if !errors.Is(err, hubserver.ErrHostedDatabaseBinding) || reopened != nil {
					if reopened != nil {
						reopened.Close()
					}
					t.Fatalf("reopen = %v, %v; want binding rejection", reopened, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			var stored string
			var generation, projects, migrations int
			if err := admin.QueryRowContext(t.Context(), `SELECT public_url,allocation_generation,(SELECT count(*) FROM projects WHERE organization_id=$1),(SELECT count(*) FROM hosted_binding_migrations WHERE organization_id=$1) FROM hosted_tenant WHERE organization_id=$1`, cfg.Hosted.OrganizationID).Scan(&stored, &generation, &projects, &migrations); err != nil {
				t.Fatal(err)
			}
			if stored != test.from || generation != 1 || projects != 1 || migrations != 0 {
				t.Fatalf("stored = %q, generation = %d, projects = %d, migrations = %d", stored, generation, projects, migrations)
			}
		})
	}
}

func TestHostedDatabaseRejectsInvalidBinding(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"organization", "public URL", "provider without bootstrap"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			cfg, _, _ := hostedStorageConfig(t)
			switch field {
			case "organization":
				cfg.Hosted.OrganizationID = ""
			case "public URL":
				cfg.Hosted.PublicURL = ""
			case "provider without bootstrap":
				cfg.Hosted.WorkOSOrganizationID = ""
			}
			service, err := hubserver.Open(t.Context(), cfg)
			if err == nil || service != nil {
				if service != nil {
					service.Close()
				}
				t.Fatalf("Service = %v, error = %v", service, err)
			}
		})
	}
}
