package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/cloudentry"
	"github.com/digitaldrywood/detent/internal/entryauthority"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
)

func TestCloudTenantConfigurationSelectsPostgresRuntime(t *testing.T) {
	t.Parallel()
	config := cloudFileConfig{Allocation: &cloudAllocationFileConfig{}, TenantPostgres: &hubPostgresFileConfig{
		Host: "db.example.test", Port: 5432, Database: "detent", User: "detent_runtime", PasswordEnv: "TENANT_DATABASE_PASSWORD", SSLMode: "verify-full",
		MaxConnections: 8, ServingConnections: 4, BackgroundConnections: 2,
	}}
	config.PublicURL = "https://hub.example.test"
	config.WorkOS.APIKeyEnv = "WORKOS_API_KEY"
	config.WorkOS.ClientID = "client_example"
	config.Assertion.Issuer = "detent-cloud"
	config.Storage.Backend = "postgres"
	spec := cloudentry.TenantSpec{
		Organization: cloudentry.Organization{ID: "org_example", ProviderID: "provider_example", Generation: 1},
		PublicURL:    config.PublicURL, Issuer: config.Assertion.Issuer, PublicKey: "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg=",
	}
	raw, err := tenantConfiguration(config)(spec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "private-database-password") || !strings.Contains(string(raw), "password_env: TENANT_DATABASE_PASSWORD") {
		t.Fatalf("generated hosted configuration contains an invalid secret reference: %s", raw)
	}
	values := map[string]string{"WORKOS_API_KEY": "workos-fixture", "TENANT_DATABASE_PASSWORD": "private-database-password"}
	hosted, err := parseHostedConfig(bytes.NewReader(raw), func(name string) string { return values[name] })
	if err != nil {
		t.Fatal(err)
	}
	if err := hostedplans.ValidateHostedConfig(hosted); err != nil {
		t.Fatal(err)
	}
	if hosted.Postgres == nil || hosted.Postgres.Connection.Database != "detent" || hosted.Postgres.Connection.Password != values["TENANT_DATABASE_PASSWORD"] {
		t.Fatalf("generated tenant PostgreSQL runtime = %+v", hosted.Postgres)
	}
}

func TestReadCloudConfig(t *testing.T) {
	t.Parallel()
	seed := "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg="
	base := "public_url: https://hub.example.test\nstate_directory: /var/lib/detent/cloud\nassertion:\n  issuer: detent-cloud\nworkos:\n  client_id: client_example\n"
	postgresStorage := "storage:\n  backend: postgres\n  postgres_dsn_env: EXAMPLE_PLATFORM_DSN\ntenant_postgres:\n  host: db.example.test\n  port: 5432\n  database: detent\n  user: detent_runtime\n  password_env: TENANT_DATABASE_PASSWORD\n  sslmode: verify-full\n  max_connections: 8\n  serving_connections: 4\n  background_connections: 2\nattachments:\n  endpoint: https://storage.example.test\n  region: test\n  bucket: private\n"
	for _, test := range []struct {
		name, body string
		env        map[string]string
		wantError  bool
	}{
		{name: "valid", body: base + postgresStorage, env: map[string]string{"WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": seed, "EXAMPLE_PLATFORM_DSN": "postgres://example:example@localhost/example", "TENANT_DATABASE_PASSWORD": "private-database-password"}},
		{name: "unknown entry backend", body: base + "storage:\n  backend: other\n", env: map[string]string{"WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": seed}, wantError: true},
		{name: "postgres needs explicit settings", body: base + "storage:\n  backend: postgres\n", env: map[string]string{"WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": seed}, wantError: true},
		{name: "postgres DSN stays in environment", body: base + "storage:\n  backend: postgres\n  postgres_dsn: forbidden\n", env: map[string]string{"WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": seed}, wantError: true},
		{name: "postgres without allocation or tenant_postgres", body: base + "storage:\n  backend: postgres\n  postgres_dsn_env: EXAMPLE_PLATFORM_DSN\n  max_connections: 5\n  serving_connections: 3\n  background_connections: 1\nattachments:\n  endpoint: https://storage.example.test\n  region: test\n  bucket: private\n", env: map[string]string{"WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": seed, "EXAMPLE_PLATFORM_DSN": "postgres://example:example@localhost/example"}, wantError: true},
		{name: "postgres", body: base + "storage:\n  backend: postgres\n  postgres_dsn_env: EXAMPLE_PLATFORM_DSN\n  max_connections: 5\n  serving_connections: 3\n  background_connections: 1\ntenant_postgres:\n  host: db.example.test\n  port: 5432\n  database: detent\n  user: detent_runtime\n  password_env: TENANT_DATABASE_PASSWORD\n  sslmode: verify-full\n  max_connections: 8\n  serving_connections: 4\n  background_connections: 2\nattachments:\n  endpoint: https://storage.example.test\n  region: test\n  bucket: private\n", env: map[string]string{"WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": seed, "EXAMPLE_PLATFORM_DSN": "postgres://example:example@localhost/example", "TENANT_DATABASE_PASSWORD": "private-database-password"}},
		{name: "product App webhook", body: base + postgresStorage, env: map[string]string{"EXAMPLE_PLATFORM_DSN": "postgres://example:example@localhost/example", "TENANT_DATABASE_PASSWORD": "private-database-password", "WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": seed, "DETENT_HUB_GITHUB_WEBHOOK_SECRET": "webhook-secret", "DETENT_HUB_GITHUB_APP_ID": "123", "DETENT_HUB_GITHUB_APP_PRIVATE_KEY": "app-key", "DETENT_HUB_GITHUB_APP_CLIENT_ID": "app-client", "DETENT_HUB_GITHUB_APP_CLIENT_SECRET": "app-secret"}},
		{name: "missing signing key", body: base, env: map[string]string{"WORKOS_API_KEY": "sk_test"}, wantError: true},
		{name: "literal secret rejected", body: base + "signing_key: " + seed + "\n", env: map[string]string{"WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": seed}, wantError: true},
		{name: "attachment secret in YAML rejected", body: base + "attachments:\n  endpoint: https://nyc3.digitaloceanspaces.com\n  region: nyc3\n  bucket: private\n  access_key_id: forbidden\n", env: map[string]string{"WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": seed}, wantError: true},
		{name: "invalid env name", body: strings.Replace(base, "issuer: detent-cloud", "issuer: detent-cloud\n  signing_key_env: bad-name", 1), wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "cloud.yaml")
			if err := os.WriteFile(path, []byte(test.body), 0o600); err != nil {
				t.Fatal(err)
			}
			config, err := readCloudConfig(path, func(name string) string { return test.env[name] })
			if (err != nil) != test.wantError {
				t.Fatalf("error = %v, want error %v", err, test.wantError)
			}
			if err == nil && (config.ListenAddress != "127.0.0.1:8017" || config.Issuer != "detent-cloud" || config.Provider == nil || len(config.SigningKey) == 0) {
				t.Fatalf("config = %+v", config)
			}
			if err == nil && string(config.GitHubWebhookSecret) != test.env["DETENT_HUB_GITHUB_WEBHOOK_SECRET"] {
				t.Fatal("entry webhook secret was not read from the environment")
			}
			if err == nil && test.env["DETENT_HUB_GITHUB_APP_ID"] != "" && (config.GitHubApp == nil || config.GitHubApp.AppID != "123" || config.GitHubApp.PrivateKey != "app-key") {
				t.Fatal("entry App credentials were not read from the environment")
			}
			if err == nil && (config.GitHubUserClientID != test.env["DETENT_HUB_GITHUB_APP_CLIENT_ID"] || config.GitHubUserClientSecret != test.env["DETENT_HUB_GITHUB_APP_CLIENT_SECRET"]) {
				t.Fatal("entry user authorization credentials were not read from the environment")
			}
			if err == nil && test.name == "valid" && (config.Storage.Pool.MaxConnections != 6 || config.Storage.Pool.ServingConnections != 4 || config.Storage.Pool.BackgroundConnections != 1) {
				t.Fatal("omitted platform budgets did not select 6/4/1")
			}
			if err == nil && test.name == "postgres" {
				if config.Storage.Backend != "postgres" || config.Storage.PostgresDSN != test.env["EXAMPLE_PLATFORM_DSN"] {
					t.Fatal("entry storage selection was not loaded")
				}
				if strings.Contains(string(config.RestartSettings), test.env["EXAMPLE_PLATFORM_DSN"]) {
					t.Fatal("restart settings contain the PostgreSQL credential")
				}
			}
			if err != nil && strings.Contains(err.Error(), seed) {
				t.Fatal("error exposes the signing key")
			}
		})
	}
}

func TestCloudEntitlementAdministrators(t *testing.T) {
	t.Parallel()
	seed := "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg="
	token := "entitlement-admin-token-0123456789abcdef"
	base := clihangCloudPostgres + clihangCloudAttachments + "public_url: https://hub.example.test\nstate_directory: /var/lib/detent/cloud\nplatform:\n  bootstrap_admin_email: operator@example.test\nstaff_emails: [ops@example.test, Plans@Example.test]\nassertion:\n  issuer: detent-cloud\nworkos:\n  client_id: client_example\n"
	allocation := "allocation:\n  tenant_root: /var/lib/detent/tenants\n  socket_root: /run/detent/tenants\n  binary: /usr/local/bin/detent\n  entitlement_administrator: pilot-operator\n  entitlement_admin_token_env: DETENT_ENTITLEMENT_ADMIN_TOKEN\n"
	for _, test := range []struct {
		name, body, wantError string
	}{
		{"staff administrator", base + "entitlement_administrators: [plans@example.test]\n" + allocation, ""},
		{"no administrators", base + allocation, ""},
		{"administrator outside staff", base + "entitlement_administrators: [finance@example.test]\n" + allocation, ""},
		{"administrator without tenant credential", base + "entitlement_administrators: [plans@example.test]\n", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "cloud.yaml")
			if err := os.WriteFile(path, []byte(test.body), 0o600); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": seed, "DETENT_ENTITLEMENT_ADMIN_TOKEN": token}
			config, err := readCloudConfig(path, clihangCloudLookup(env))
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("error = %v, want %q", err, test.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if config.Platform.BootstrapAdminEmail != "operator@example.test" {
				t.Fatalf("platform = %+v", config.Platform)
			}
			if test.name != "administrator without tenant credential" && (config.Allocation == nil || string(config.Allocation.EntitlementAdminToken) != token) {
				t.Fatalf("allocation = %+v", config.Allocation)
			}
			if strings.Contains(test.body, "entitlement_administrators") && strings.Join(config.EntitlementAdministrators, ",") != map[bool]string{true: "finance@example.test", false: "plans@example.test"}[test.name == "administrator outside staff"] {
				t.Fatalf("administrators = %v", config.EntitlementAdministrators)
			}
		})
	}
}

func TestCloudAssertionKeyCommands(t *testing.T) {
	t.Parallel()
	run := func(env map[string]string, args ...string) (string, error) {
		cmd := newCloudCommand(options{lookupEnv: func(name string) string { return env[name] }})
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetErr(&output)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return output.String(), err
	}
	output, err := run(nil, "assertion-key")
	if err != nil {
		t.Fatal(err)
	}
	var generated map[string]string
	if err := json.Unmarshal([]byte(output), &generated); err != nil {
		t.Fatal(err)
	}
	if _, err := cloudassert.ParsePrivateKey(generated["signing_key"]); err != nil {
		t.Fatal(err)
	}
	output, err = run(map[string]string{"KEY": generated["signing_key"]}, "assertion-key", "--from-env", "KEY")
	if err != nil || !strings.Contains(output, generated["public_key"]) || strings.Contains(output, generated["signing_key"]) {
		t.Fatalf("public key output = %q, %v", output, err)
	}
}

func TestCloudAllocationGeneratesTenantConfiguration(t *testing.T) {
	t.Parallel()
	seed := "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg="
	body := clihangCloudPostgres + "public_url: https://hub.example.test\nstate_directory: /var/lib/detent/cloud\nstaff_emails: [support@example.test]\nsupport_actors: [support@example.test]\nassertion:\n  issuer: detent-cloud\nworkos:\n  client_id: client_example\nallocation:\n  tenant_root: /var/lib/detent/tenants\n  socket_root: /run/detent/tenants\n  binary: /usr/local/bin/detent\n"
	body += "attachments:\n  endpoint: https://nyc3.digitaloceanspaces.com\n  region: nyc3\n  bucket: detent-private-attachments\n"
	path := filepath.Join(t.TempDir(), "cloud.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": seed, "DETENT_ATTACHMENTS_ACCESS_KEY_ID": "spaces-key", "DETENT_ATTACHMENTS_SECRET_ACCESS_KEY": "spaces-secret"}
	config, err := readCloudConfig(path, clihangCloudLookup(env))
	if err != nil {
		t.Fatal(err)
	}
	allocation := config.Allocation
	if config.Attachments == nil || config.Attachments.AccessKeyID != env["DETENT_ATTACHMENTS_ACCESS_KEY_ID"] || config.Attachments.SecretAccessKey != env["DETENT_ATTACHMENTS_SECRET_ACCESS_KEY"] {
		t.Fatal("entry attachment credentials were not loaded from the environment")
	}
	if allocation == nil || allocation.MaxConcurrent != 1 || allocation.RetryLimit != 5 {
		t.Fatalf("allocation = %+v", allocation)
	}
	if config.SharedHub == nil || config.SharedHub.Configure == nil || config.SharedHub.TenantConfig == nil {
		t.Fatalf("shared hub = %+v", config.SharedHub)
	}
	key, err := cloudassert.ParsePrivateKey(seed)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := config.SharedHub.Configure(cloudentry.TenantSpec{Organization: cloudentry.Organization{ID: "org_tenant", ProviderID: "org_workos", Generation: 1}, PublicURL: "https://hub.example.test", Issuer: "detent-cloud", PublicKey: cloudassert.PublicKeyOf(key)})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk_test") || strings.Contains(string(raw), seed) {
		t.Fatal("tenant configuration contains a secret")
	}
	if strings.Contains(string(raw), "attachments") || strings.Contains(string(raw), "spaces-key") || strings.Contains(string(raw), "spaces-secret") {
		t.Fatal("tenant configuration contains attachment storage configuration or credentials")
	}
	tenantPath := filepath.Join(t.TempDir(), "tenant.yaml")
	if err := os.WriteFile(tenantPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	tenant, enabled, err := readHostedConfig(tenantPath, clihangCloudLookup(env))
	if err != nil {
		t.Fatalf("generated tenant configuration is invalid: %v\n%s", err, raw)
	}
	if !enabled || tenant == nil {
		t.Fatal("generated tenant configuration did not enable hosting")
	}
	if tenant.OrganizationID != "org_tenant" || tenant.WorkOSOrganizationID != "org_workos" || tenant.SharedEntry == nil || tenant.SharedEntry.Generation != 1 || tenant.BootstrapSubject != "" {
		t.Fatalf("tenant = %+v", tenant)
	}
	for _, test := range []struct {
		name, policy      string
		wrongOrganization bool
	}{
		{name: "absent"},
		{name: "disabled", policy: "enabled: false\nterminal: {enabled: false, isolation: sandbox, record: false}"},
		{name: "files only", policy: "enabled: true\nterminal: {enabled: false, isolation: sandbox}"},
		{name: "terminal policy", policy: "enabled: true\nrequest_timeout: 3m\nretain_after_run: 10m\nidle_timeout: 15m\nmax_lifetime: 2h\nperson_max_open: 2\nplan: {max_open: 7}\nrelay: {memory: 64MB}\nfiles: {deny: [private/**]}\nterminal: {enabled: true, isolation: container, record: false}"},
		{name: "wrong organization", policy: "enabled: true", wrongOrganization: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var prior hostedFileConfig
			if err := yaml.Unmarshal(raw, &prior); err != nil {
				t.Fatal(err)
			}
			if test.policy != "" {
				prior.Workspaces = &hostedWorkspaceFileConfig{}
				if err := yaml.Unmarshal([]byte(test.policy), prior.Workspaces); err != nil {
					t.Fatal(err)
				}
			}
			if test.wrongOrganization {
				prior.OrganizationID = "org_other"
			}
			directory := t.TempDir()
			spec := cloudentry.TenantSpec{Directory: directory, Organization: cloudentry.Organization{ID: "org_tenant", ProviderID: "org_workos", Generation: 2}, PublicURL: "https://hub.example.test", Issuer: "detent-cloud", PublicKey: cloudassert.PublicKeyOf(key)}
			for generation := int64(2); generation <= 3; generation++ {
				encoded, err := yaml.Marshal(prior)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(directory, "tenant.yaml"), encoded, 0o600); err != nil {
					t.Fatal(err)
				}
				spec.Organization.Generation = generation
				generated, err := config.SharedHub.Configure(spec)
				if err != nil {
					t.Fatal(err)
				}
				var next hostedFileConfig
				if err := yaml.Unmarshal(generated, &next); err != nil {
					t.Fatal(err)
				}
				if next.Workspaces != nil {
					t.Fatal("generated tenant configuration should not eagerly embed legacy tenant.yaml workspaces")
				}
				built, err := config.SharedHub.TenantConfig(generated, spec)
				if err != nil {
					t.Fatal(err)
				}
				if built.LegacyWorkspacePolicy == nil {
					t.Fatal("expected lazy LegacyWorkspacePolicy loader when tenant directory is set")
				}
				legacyWS, legacyFound, legacyErr := built.LegacyWorkspacePolicy()
				if test.wrongOrganization {
					if legacyErr == nil {
						t.Fatal("another organization's workspace policy was accepted")
					}
					return
				}
				if legacyErr != nil {
					t.Fatal(legacyErr)
				}
				wantWS, wantEnabled, err := readWorkspaceConfig(prior.Workspaces)
				if err != nil {
					t.Fatal(err)
				}
				if !wantEnabled {
					if legacyFound {
						t.Fatalf("legacy workspace policy = %+v (found=true), want not found", legacyWS)
					}
				} else if !legacyFound || !reflect.DeepEqual(legacyWS, wantWS) {
					t.Fatalf("legacy workspace policy = %+v (found=%v), want %+v", legacyWS, legacyFound, wantWS)
				}
				savedWorkspaces := prior.Workspaces
				prior.Workspaces = nil
				prior.SharedEntry.AllocationGeneration = generation
				if !reflect.DeepEqual(next, prior) {
					t.Fatal("unrelated tenant settings changed")
				}
				if err := yaml.Unmarshal(generated, &prior); err != nil {
					t.Fatal(err)
				}
				prior.Workspaces = savedWorkspaces
			}
			otherSpec := cloudentry.TenantSpec{Directory: t.TempDir(), Organization: cloudentry.Organization{ID: "org_other", ProviderID: "org_other", Generation: 1}, PublicURL: "https://hub.example.test", Issuer: "detent-cloud", PublicKey: cloudassert.PublicKeyOf(key)}
			other, err := config.SharedHub.Configure(otherSpec)
			if err != nil {
				t.Fatal(err)
			}
			otherBuilt, err := config.SharedHub.TenantConfig(other, otherSpec)
			if err != nil {
				t.Fatal(err)
			}
			if otherBuilt.LegacyWorkspacePolicy != nil {
				otherWS, otherFound, err := otherBuilt.LegacyWorkspacePolicy()
				if err != nil || otherFound {
					t.Fatalf("workspace policy propagated to another tenant: ws=%+v found=%v err=%v", otherWS, otherFound, err)
				}
			}
		})
	}
}

func TestCloudBillingConfiguration(t *testing.T) {
	t.Parallel()
	seed := "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg="
	base := clihangCloudPostgres + clihangCloudAttachments + "public_url: https://hub.example.test\nstate_directory: /var/lib/detent/cloud\nassertion:\n  issuer: detent-cloud\nworkos:\n  client_id: client_example\n"
	allocation := "allocation:\n  tenant_root: /t\n  socket_root: /s\n  binary: /bin/detent\n  entitlements:\n    base: {id: free, version: 1}\n    window_seconds: 3600\n    retention_windows: 24\n    connected_seconds: 90\n    invitation_seconds: 86400\n    plans:\n      - {id: free, version: 1, features: [collaboration], allowances: {projects: 3}}\n      - {id: team, version: 1, features: [collaboration], allowances: {projects: 30}}\n  billing:\n    mode: MODE\n    account_id: acct_fixture\n    portal_configuration_id: bpc_fixture\n    api_key_env: DETENT_STRIPE_TEST_KEY\n    webhook_secret_env: DETENT_STRIPE_TEST_WEBHOOK_SECRET\n    grace_seconds: 3600\n    reconcile_seconds: 120\n    credit_cost_multiplier: 2\n    prices:\n      - {price_id: price_team, label: Team, plan: {id: team, version: 1}}\n"
	env := map[string]string{"WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": seed, "DETENT_STRIPE_TEST_KEY": "sk_test_fixture_value", "DETENT_STRIPE_TEST_WEBHOOK_SECRET": "whsec_fixture_secret_value", "DETENT_STRIPE_LIVE_KEY": "sk_live_fixture_value"}
	for _, test := range []struct {
		name, body string
		wantError  bool
	}{
		{name: "test mode", body: base + "billing:\n  account_id: acct_fixture\n" + strings.Replace(allocation, "MODE", "test", 1)},
		{name: "tenant mode differs", body: base + "billing:\n  account_id: acct_fixture\n" + strings.Replace(allocation, "MODE", "live", 1), wantError: true},
		{name: "tenant billing without entry billing", body: base + strings.Replace(allocation, "MODE", "test", 1), wantError: true},
		{name: "live mode needs live webhook secret", body: base + "billing:\n  mode: live\n  account_id: acct_fixture\n", wantError: true},
		{name: "live key in test mode", body: base + "billing:\n  account_id: acct_fixture\n  api_key_env: DETENT_STRIPE_LIVE_KEY\n", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "cloud.yaml")
			if err := os.WriteFile(path, []byte(test.body), 0o600); err != nil {
				t.Fatal(err)
			}
			config, err := readCloudConfig(path, clihangCloudLookup(env))
			if (err != nil) != test.wantError {
				t.Fatalf("error = %v, want error %v", err, test.wantError)
			}
			if err != nil {
				return
			}
			if config.Billing == nil || config.Billing.Mode != "test" || string(config.Billing.WebhookSecret) != env["DETENT_STRIPE_TEST_WEBHOOK_SECRET"] {
				t.Fatalf("billing = %+v", config.Billing)
			}
			if config.SharedHub == nil {
				t.Fatal("shared hub is nil")
			}
			raw, err := config.SharedHub.Configure(cloudentry.TenantSpec{Organization: cloudentry.Organization{ID: "org_tenant", ProviderID: "org_workos", Generation: 1}, PublicURL: "https://hub.example.test", Issuer: "detent-cloud", PublicKey: "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg="})
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{"sk_test_fixture_value", "whsec_fixture_secret_value"} {
				if strings.Contains(string(raw), secret) {
					t.Fatal("tenant configuration contains a secret")
				}
			}
			tenantPath := filepath.Join(t.TempDir(), "tenant.yaml")
			if err := os.WriteFile(tenantPath, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			tenant, _, err := readHostedConfig(tenantPath, clihangCloudLookup(env))
			if err != nil || tenant.Billing == nil || tenant.Billing.Mode != "test" || tenant.Billing.CustomerID != "" || tenant.Billing.CreditCostMultiplier != 2 {
				t.Fatalf("tenant billing = %+v, %v\n%s", tenant, err, raw)
			}
		})
	}
}
func TestCloudAllocationPassesEntitlementAdministration(t *testing.T) {
	t.Parallel()
	seed := "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg="
	token := "entitlement-operator-token-0123456789abcdef"
	base := clihangCloudPostgres + clihangCloudAttachments + "public_url: https://hub.example.test\nstate_directory: /var/lib/detent/cloud\nassertion:\n  issuer: detent-cloud\nworkos:\n  client_id: client_example\nallocation:\n  tenant_root: /var/lib/detent/tenants\n  socket_root: /run/detent/tenants\n  binary: /usr/local/bin/detent\n  entitlements:\n    base: {id: pilot_free, version: 1}\n    window_seconds: 3600\n    retention_windows: 24\n    connected_seconds: 90\n    invitation_seconds: 86400\n    plans:\n      - {id: pilot_free, version: 1, features: [collaboration], allowances: {projects: 1}}\n"
	administration := "  entitlement_administrator: pilot-operator\n  entitlement_admin_token_env: DETENT_ENTITLEMENT_TOKEN\n"
	for _, test := range []struct {
		name, body string
		env        map[string]string
		wantError  bool
		wantGrants bool
	}{
		{name: "without entitlement administration", body: base},
		{name: "operator grants", body: base + administration, env: map[string]string{"DETENT_ENTITLEMENT_TOKEN": token}, wantGrants: true},
		{name: "missing token", body: base + administration, wantError: true},
		{name: "short token", body: base + administration, env: map[string]string{"DETENT_ENTITLEMENT_TOKEN": "short"}, wantError: true},
		{name: "missing administrator", body: base + "  entitlement_admin_token_env: DETENT_ENTITLEMENT_TOKEN\n", env: map[string]string{"DETENT_ENTITLEMENT_TOKEN": token}, wantError: true},
		{name: "administrator without token environment", body: base + "  entitlement_administrator: pilot-operator\n", env: map[string]string{"DETENT_ENTITLEMENT_TOKEN": token}, wantError: true},
		{name: "administrator with spaces", body: base + "  entitlement_administrator: pilot operator\n  entitlement_admin_token_env: DETENT_ENTITLEMENT_TOKEN\n", env: map[string]string{"DETENT_ENTITLEMENT_TOKEN": token}, wantError: true},
		{name: "reuses tenant admin token", body: base + "  entitlement_administrator: pilot-operator\n  entitlement_admin_token_env: DETENT_HUB_ADMIN_TOKEN\n", env: map[string]string{"DETENT_HUB_ADMIN_TOKEN": token}, wantError: true},
		{name: "reuses provider secret", body: base + "  entitlement_administrator: pilot-operator\n  entitlement_admin_token_env: WORKOS_API_KEY\n", env: map[string]string{"WORKOS_API_KEY": token}, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			env := map[string]string{"WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": seed}
			for key, value := range test.env {
				env[key] = value
			}
			path := filepath.Join(t.TempDir(), "cloud.yaml")
			if err := os.WriteFile(path, []byte(test.body), 0o600); err != nil {
				t.Fatal(err)
			}
			config, err := readCloudConfig(path, clihangCloudLookup(env))
			if (err != nil) != test.wantError {
				t.Fatalf("error = %v, want error %v", err, test.wantError)
			}
			if err != nil {
				if strings.Contains(err.Error(), token) {
					t.Fatal("error exposes the entitlement token")
				}
				return
			}
			if config.SharedHub == nil {
				t.Fatal("shared hub is nil")
			}
			key, err := cloudassert.ParsePrivateKey(seed)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := config.SharedHub.Configure(cloudentry.TenantSpec{Organization: cloudentry.Organization{ID: "org_tenant", ProviderID: "org_workos", Generation: 1}, PublicURL: "https://hub.example.test", Issuer: "detent-cloud", PublicKey: cloudassert.PublicKeyOf(key)})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), token) {
				t.Fatal("tenant configuration contains the entitlement token")
			}
			tenantPath := filepath.Join(t.TempDir(), "tenant.yaml")
			if err := os.WriteFile(tenantPath, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			tenant, _, err := readHostedConfig(tenantPath, clihangCloudLookup(env))
			if err != nil {
				t.Fatalf("generated tenant configuration is invalid: %v\n%s", err, raw)
			}
			if got := string(tenant.EntitlementAdminToken) == token && tenant.EntitlementAdministrator == "pilot-operator"; got != test.wantGrants {
				t.Fatalf("tenant entitlement administration = %v, want %v", got, test.wantGrants)
			}
			if tenant.Plans == nil || tenant.Billing != nil {
				t.Fatalf("tenant plans = %v billing = %v", tenant.Plans, tenant.Billing)
			}
		})
	}
}

func TestSelfHostedIdentityNeverEnablesBilling(t *testing.T) {
	t.Parallel()
	env := map[string]string{"WORKOS_API_KEY": "sk_test_identity", "STRIPE_SECRET_KEY": "sk_test_billing", "STRIPE_WEBHOOK_SECRET": "whsec_0123456789abcdef"}
	for _, test := range []struct{ name, body string }{
		{name: "workos identity", body: "organization_id: org_self\nbootstrap_subject: user_owner\npublic_url: https://detent.example.test\nworkos:\n  client_id: client_example\n"},
		{name: "workos identity with entitlements", body: "organization_id: org_self\nbootstrap_subject: user_owner\npublic_url: https://detent.example.test\nworkos:\n  client_id: client_example\nentitlements:\n  base: {id: team, version: 1}\n  window_seconds: 3600\n  retention_windows: 24\n  connected_seconds: 90\n  invitation_seconds: 86400\n  plans:\n    - {id: team, version: 1, features: [collaboration], allowances: {projects: 100}}\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "hosted.yaml")
			if err := os.WriteFile(path, []byte(test.body), 0o600); err != nil {
				t.Fatal(err)
			}
			config, ok, err := readHostedConfig(path, func(name string) string { return env[name] })
			if err != nil || !ok {
				t.Fatalf("readHostedConfig = %v %v", ok, err)
			}
			if config.Billing != nil {
				t.Fatal("billing enabled without an explicit billing section")
			}
		})
	}
}

func TestCloudEmptyEntitlementsUseDefaultCatalog(t *testing.T) {
	t.Parallel()
	seed := "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg="
	base := clihangCloudPostgres + clihangCloudAttachments + "public_url: https://hub.example.test\nstate_directory: /var/lib/detent/cloud\nassertion:\n  issuer: detent-cloud\nworkos:\n  client_id: client_example\nallocation:\n  tenant_root: /t\n  socket_root: /s\n  binary: /bin/detent\n"
	for _, test := range []struct{ name, body string }{
		{name: "absent", body: base},
		{name: "empty mapping", body: base + "  entitlements: {}\n"},
		{name: "empty block", body: base + "  entitlements:\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			env := map[string]string{"WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": seed}
			path := filepath.Join(t.TempDir(), "cloud.yaml")
			if err := os.WriteFile(path, []byte(test.body), 0o600); err != nil {
				t.Fatal(err)
			}
			config, err := readCloudConfig(path, clihangCloudLookup(env))
			if err != nil {
				t.Fatalf("readCloudConfig() error = %v", err)
			}
			if config.SharedHub == nil {
				t.Fatal("shared hub is nil")
			}
			raw, err := config.SharedHub.Configure(cloudentry.TenantSpec{Organization: cloudentry.Organization{ID: "org_tenant", ProviderID: "org_workos", Generation: 1}, PublicURL: "https://hub.example.test", Issuer: "detent-cloud", PublicKey: seed})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), "\nentitlements: null\n") {
				t.Fatalf("generated tenant configuration overrides the default catalog:\n%s", raw)
			}
			tenant, err := parseHostedConfig(bytes.NewReader(raw), clihangCloudLookup(env))
			if err != nil {
				t.Fatal(err)
			}
			if err := hostedplans.ValidateHostedConfig(tenant); err != nil || tenant.Plans != nil {
				t.Fatalf("tenant plans = %+v, %v; want default catalog", tenant.Plans, err)
			}
		})
	}
}

func TestCloudRejectsInvalidTenantConfigurationAtStartup(t *testing.T) {
	t.Parallel()
	seed := "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg="
	base := "public_url: https://hub.example.test\nstate_directory: /var/lib/detent/cloud\nassertion:\n  issuer: detent-cloud\nworkos:\n  client_id: client_example\nallocation:\n  tenant_root: /t\n  socket_root: /s\n  binary: /bin/detent\n"
	windows := "    window_seconds: 3600\n    retention_windows: 24\n    connected_seconds: 90\n    invitation_seconds: 86400\n"
	plan := "    plans:\n      - {id: free, version: 1, features: [collaboration], allowances: {projects: 3}}\n"
	for _, test := range []struct{ name, entitlements string }{
		{name: "plans without windows", entitlements: "    base: {id: free, version: 1}\n" + plan},
		{name: "windows without plans", entitlements: "    base: {id: free, version: 1}\n" + windows},
		{name: "base only", entitlements: "    base: {id: free, version: 1}\n"},
		{name: "explicitly empty plan list", entitlements: "    plans: []\n"},
		{name: "missing base", entitlements: windows + plan},
		{name: "base not configured", entitlements: "    base: {id: team, version: 1}\n" + windows + plan},
		{name: "unknown feature", entitlements: "    base: {id: free, version: 1}\n" + windows + "    plans:\n      - {id: free, version: 1, features: [admin_bypass]}\n"},
		{name: "unknown allowance", entitlements: "    base: {id: free, version: 1}\n" + windows + "    plans:\n      - {id: free, version: 1, allowances: {unlimited: 1}}\n"},
		{name: "negative allowance", entitlements: "    base: {id: free, version: 1}\n" + windows + "    plans:\n      - {id: free, version: 1, allowances: {projects: -1}}\n"},
		{name: "duplicate plan", entitlements: "    base: {id: free, version: 1}\n" + windows + plan + "      - {id: free, version: 1}\n"},
		{name: "unbounded retention", entitlements: "    base: {id: free, version: 1}\n    window_seconds: 3600\n    retention_windows: 721\n    connected_seconds: 90\n    invitation_seconds: 86400\n" + plan},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			env := map[string]string{"WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": seed}
			path := filepath.Join(t.TempDir(), "cloud.yaml")
			if err := os.WriteFile(path, []byte(base+"  entitlements:\n"+test.entitlements), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := readCloudConfig(path, func(name string) string { return env[name] })
			if err == nil || !strings.Contains(err.Error(), "allocated tenant configuration is invalid") {
				t.Fatalf("readCloudConfig() error = %v, want tenant configuration rejection", err)
			}
		})
	}
}

func TestCloudReloadValidatesFileAndPreservesLaunchIdentity(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "cloud.yaml")
	body := clihangCloudPostgres + clihangCloudAttachments + "public_url: https://hub.example.test\nstate_directory: /var/lib/detent/cloud\nassertion:\n  issuer: detent-cloud\nworkos:\n  client_id: client_example\nallocation:\n  tenant_root: /var/lib/detent/tenants\n  socket_root: /run/detent/tenants\n  binary: /usr/local/bin/detent\n  entitlement_administrator: test-operator\n  entitlement_admin_token_env: ENTITLEMENT_TOKEN\n  entitlements:\n    base: {id: free_example, version: 1}\n    window_seconds: 3600\n    retention_windows: 24\n    connected_seconds: 90\n    invitation_seconds: 86400\n    plans:\n      - {id: free_example, version: 1, features: [collaboration], allowances: {projects: 1}}\n"
	write := func(raw string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(body)
	env := map[string]string{"WORKOS_API_KEY": "sk_test", "DETENT_CLOUD_ASSERTION_KEY": "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg=", "ENTITLEMENT_TOKEN": "entitlement-admin-token-0123456789abcdef"}
	config, err := readCloudConfig(path, clihangCloudLookup(env))
	if err != nil {
		t.Fatal(err)
	}
	write(strings.Replace(body, "allocation:\n", "allocation:\n  allowed_emails: [member@example.test]\n  allowed_domains: [example.org]\n", 1))
	allowlisted, err := config.Reload()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(config.RestartSettings, allowlisted.RestartSettings) ||
		!reflect.DeepEqual(allowlisted.Allocation.AllowedEmails, []string{"member@example.test"}) ||
		!reflect.DeepEqual(allowlisted.Allocation.AllowedDomains, []string{"example.org"}) {
		t.Fatal("allowlist reload lost values or changed restart-only settings")
	}
	for _, invalid := range []string{body + "unknown_key: true\n", body + "---\npublic_url: https://other.example.test\n", strings.Replace(body, "connected_seconds: 90", "connected_seconds: 0", 1), strings.Replace(body, "client_id: client_example", "client_id: ''", 1)} {
		write(invalid)
		if _, err := config.Reload(); err == nil {
			t.Fatal("invalid complete cloud file accepted")
		}
	}
	write(strings.Replace(strings.Replace(body, "hub.example.test", "changed.example.test", 1), "projects: 1", "projects: 50", 1))
	next, err := config.Reload()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := config.ConfigureRuntime(*next.Runtime)(cloudentry.TenantSpec{Organization: cloudentry.Organization{ID: "org_example", ProviderID: "porg_example", Generation: 1}, PublicURL: config.PublicURL, Issuer: config.Issuer, PublicKey: cloudassert.PublicKeyOf(config.SigningKey)})
	if err != nil {
		t.Fatal(err)
	}
	var tenant hostedFileConfig
	if err := yaml.Unmarshal(raw, &tenant); err != nil {
		t.Fatal(err)
	}
	if tenant.PublicURL != "https://hub.example.test" || tenant.Plans.Plans[0].Allowances["projects"] != 50 {
		t.Fatalf("reloaded tenant=%+v", tenant)
	}
}

func TestSharedHubTenantConfigWiresResolveKeyAndPreservedWorkspaces(t *testing.T) {
	t.Parallel()
	tenantDir := t.TempDir()
	existingTenantYAML := "organization_id: org_example\nworkos_organization_id: provider_example\nworkspaces:\n  enabled: true\n  person_max_open: 3\n  idle_timeout: 15m\n"
	if err := os.WriteFile(filepath.Join(tenantDir, "tenant.yaml"), []byte(existingTenantYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	config := cloudFileConfig{Allocation: &cloudAllocationFileConfig{}, TenantPostgres: &hubPostgresFileConfig{
		Host: "db.example.test", Port: 5432, Database: "detent", User: "detent_runtime", PasswordEnv: "TENANT_DATABASE_PASSWORD", SSLMode: "verify-full",
		MaxConnections: 8, ServingConnections: 4, BackgroundConnections: 2,
	}}
	config.PublicURL = "https://hub.example.test"
	config.WorkOS.APIKeyEnv = "WORKOS_API_KEY"
	config.WorkOS.ClientID = "client_example"
	config.Assertion.Issuer = "detent-cloud"
	config.Storage.Backend = "postgres"

	resolved := false
	spec := cloudentry.TenantSpec{
		Organization: cloudentry.Organization{ID: "org_example", ProviderID: "provider_example", Generation: 2},
		Directory:    tenantDir,
		PublicURL:    config.PublicURL,
		Issuer:       config.Assertion.Issuer,
		PublicKey:    "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg=",
		ResolveKey: func(_ context.Context, origin entryauthority.Origin) (cloudassert.Claims, error) {
			resolved = origin.KeyID == "key_revalidated"
			return cloudassert.Claims{Subject: origin.Subject}, nil
		},
	}
	raw, err := tenantConfiguration(config)(spec)
	if err != nil {
		t.Fatalf("tenantConfiguration: %v", err)
	}
	values := map[string]string{"WORKOS_API_KEY": "workos-fixture", "TENANT_DATABASE_PASSWORD": "private-database-password"}
	built, err := sharedHubTenantConfig(func(name string) string { return values[name] })(raw, spec)
	if err != nil {
		t.Fatalf("sharedHubTenantConfig: %v", err)
	}
	if built.Hosted == nil || built.Hosted.SharedEntry == nil || built.Hosted.SharedEntry.ResolveKey == nil {
		t.Fatal("sharedHubTenantConfig did not install spec.ResolveKey on Hosted.SharedEntry")
	}
	if _, err := built.Hosted.SharedEntry.ResolveKey(t.Context(), entryauthority.Origin{KeyID: "key_revalidated", Subject: "user_1"}); err != nil {
		t.Fatalf("ResolveKey: %v", err)
	}
	if !resolved {
		t.Fatal("ResolveKey did not invoke spec.ResolveKey")
	}
	if built.Workspace != nil {
		t.Fatalf("built.Workspace = %+v, want nil until PostgreSQL or lazy legacy import resolves it", built.Workspace)
	}
	if built.LegacyWorkspacePolicy == nil {
		t.Fatal("built.LegacyWorkspacePolicy was not wired for tenant directory")
	}
	legacyWS, legacyFound, err := built.LegacyWorkspacePolicy()
	if err != nil {
		t.Fatalf("LegacyWorkspacePolicy: %v", err)
	}
	if !legacyFound || !legacyWS.Enabled || legacyWS.PersonMaxOpen != 3 || legacyWS.IdleTimeout != 15*time.Minute {
		t.Fatalf("legacyWS = %+v (found=%v), want enabled workspaces with person_max_open=3 idle_timeout=15m", legacyWS, legacyFound)
	}
}

func TestCloudServeRejectsPostgresWithoutSharedRuntime(t *testing.T) {
	t.Parallel()
	seed := "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg="
	configBody := "public_url: https://hub.example.test\nstate_directory: " + t.TempDir() + "\nassertion:\n  issuer: detent-cloud\nworkos:\n  client_id: client_example\nstorage:\n  backend: postgres\n  postgres_dsn_env: EXAMPLE_PLATFORM_DSN\n  max_connections: 5\n  serving_connections: 3\n  background_connections: 1\nattachments:\n  endpoint: https://storage.example.test\n  region: test\n  bucket: private\n"
	path := filepath.Join(t.TempDir(), "cloud.yaml")
	if err := os.WriteFile(path, []byte(configBody), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"WORKOS_API_KEY":             "sk_test",
		"DETENT_CLOUD_ASSERTION_KEY": seed,
		"EXAMPLE_PLATFORM_DSN":       "postgres://example:example@localhost/example",
	}
	cmd := newCloudCommand(options{lookupEnv: func(name string) string { return env[name] }})
	cmd.SetArgs([]string{"serve", "--entry-config", path})
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	err := cmd.Execute()
	if err == nil {
		t.Fatal("detent cloud serve succeeded without tenant_postgres or allocation")
	}
	if !strings.Contains(err.Error(), "PostgreSQL tenant runtime is required") {
		t.Fatalf("unexpected error = %v", err)
	}
}
