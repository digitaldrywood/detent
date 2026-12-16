package health_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/cloudentry"
	"github.com/digitaldrywood/detent/internal/cloudentry/internal/entryfixture"
	"github.com/digitaldrywood/detent/internal/cloudentry/internal/entrytest"
	"github.com/digitaldrywood/detent/internal/cloudentry/internal/harness"
)

func TestEntryHealthRequiresServingTenants(t *testing.T) {
	t.Parallel()
	f := entryfixture.New(t)
	for index, test := range []struct {
		name          string
		body          string
		migrating     bool
		schema        int64
		tenantStatus  int
		unreachable   bool
		want          int
		factsComplete bool
	}{
		{name: "migration progress", tenantStatus: http.StatusServiceUnavailable, body: `{"schema_version":99999999999999,"migrations_running":true}`, schema: 99999999999999, migrating: true, want: http.StatusServiceUnavailable},
		{name: "migrated tenant ready", tenantStatus: http.StatusOK, body: `{"schema_version":99999999999999,"schema_fingerprint":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","migrations_running":false,"schema_facts_complete":true}`, schema: 99999999999999, want: http.StatusOK, factsComplete: true},
		{name: "unobserved tenant migration keeps schema facts incomplete", tenantStatus: http.StatusServiceUnavailable, body: `{"schema_version":100,"migrations_running":false,"schema_facts_complete":false}`, want: http.StatusServiceUnavailable},
		{name: "healthy", tenantStatus: http.StatusNoContent, want: http.StatusOK},
		{name: "connection refused", unreachable: true, want: http.StatusServiceUnavailable},
		{name: "tenant returns 502", tenantStatus: http.StatusBadGateway, want: http.StatusServiceUnavailable},
		{name: "tenant not ready", tenantStatus: http.StatusServiceUnavailable, want: http.StatusServiceUnavailable},
		{name: "recovered", tenantStatus: http.StatusNoContent, want: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			offset := time.Duration(0)
			if index%2 == 0 {
				offset = -10 * time.Second
			}
			f.Seams.SetNow(func() time.Time {
				return time.Now().UTC().Add(offset)
			})
			f.Seams.SetTransport(func(organization cloudentry.Organization) (http.RoundTripper, error) {
				if test.factsComplete {
					return entrytest.HandlerTransport{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.WriteHeader(test.tenantStatus)
						_, _ = io.WriteString(w, test.body)
					})}, nil
				}
				if organization.ID == "org_beta" {
					if test.unreachable {
						return nil, errors.New("connection refused")
					}
					return entrytest.HandlerTransport{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.WriteHeader(test.tenantStatus)
						_, _ = io.WriteString(w, test.body)
					})}, nil
				}
				return entrytest.HandlerTransport{Handler: f.Tenants[organization.Endpoint]}, nil
			})
			response := httptest.NewRecorder()
			f.Service.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health", nil))
			var health struct {
				SchemaVersion       int64 `json:"schema_version"`
				MigrationsRunning   bool  `json:"migrations_running"`
				SchemaFactsComplete bool  `json:"schema_facts_complete"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &health); err != nil {
				t.Fatal(err)
			}
			if health.MigrationsRunning != test.migrating || health.SchemaFactsComplete != test.factsComplete || (test.schema != 0 && health.SchemaVersion != test.schema) {
				t.Fatalf("migration health = %+v", health)
			}
			if response.Code != test.want || (strings.Contains(response.Body.String(), `"status":"ok"`) != (test.want == http.StatusOK)) {
				t.Fatalf("health = %d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestEntryHealthCompletesWithoutTenantDatabases(t *testing.T) {
	t.Parallel()
	admin := harness.PostgresDatabase(t)
	f := entryfixture.NewWithConfig(t, nil, []func(*cloudentry.Config){entryfixture.PostgresConfig(t, admin)})
	if _, err := admin.ExecContext(t.Context(), "TRUNCATE platform.organizations CASCADE"); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	f.Service.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health", nil))
	var health struct {
		SchemaVersion            int64  `json:"schema_version"`
		HubSchemaApplicable      bool   `json:"hub_schema_applicable"`
		RegistrySchemaVersion    int64  `json:"registry_schema_version"`
		RegistrySchemaApplicable bool   `json:"registry_schema_applicable"`
		AuthSchemaVersion        int64  `json:"auth_schema_version"`
		AuthSchemaApplicable     bool   `json:"auth_schema_applicable"`
		PlatformSchemaVersion    int64  `json:"platform_schema_version"`
		PlatformSchemaApplicable bool   `json:"platform_schema_applicable"`
		SchemaFactsComplete      bool   `json:"schema_facts_complete"`
		Status                   string `json:"status"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || health.Status != "ok" || !health.SchemaFactsComplete || health.HubSchemaApplicable || health.SchemaVersion != 0 || health.RegistrySchemaApplicable || health.RegistrySchemaVersion != 0 || health.AuthSchemaApplicable || health.AuthSchemaVersion != 0 || !health.PlatformSchemaApplicable || health.PlatformSchemaVersion == 0 {
		t.Fatalf("empty registry health = %d %+v", response.Code, health)
	}
}

func TestEntryHealthLifecycleApplicability(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		state         string
		applicable    bool
		factsComplete bool
	}{
		{name: "requested tenant remains incomplete", state: "requested", applicable: true},
		{name: "allocating tenant remains incomplete", state: "allocating", applicable: true},
		{name: "failed tenant is not an active Hub child", state: "failed", factsComplete: true},
		{name: "disabled tenant is not an active Hub child", state: "disabled", factsComplete: true},
		{name: "deleting tenant is not an active Hub child", state: "deleting", factsComplete: true},
		{name: "deleted tenant does not require a Hub schema", state: "deleted", factsComplete: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := entryfixture.New(t)
			if _, err := f.DB.ExecContext(t.Context(), `UPDATE platform.organizations SET state=$1`, test.state); err != nil {
				t.Fatal(err)
			}
			response := httptest.NewRecorder()
			f.Service.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health", nil))
			var health struct {
				HubSchemaApplicable bool   `json:"hub_schema_applicable"`
				SchemaFactsComplete bool   `json:"schema_facts_complete"`
				SchemaVersion       int64  `json:"schema_version"`
				Status              string `json:"status"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &health); err != nil {
				t.Fatal(err)
			}
			if response.Code != http.StatusOK || health.Status != "ok" || health.HubSchemaApplicable != test.applicable || health.SchemaFactsComplete != test.factsComplete {
				t.Fatalf("state %s health = %d %+v", test.state, response.Code, health)
			}
			if !test.applicable && health.SchemaVersion != 0 {
				t.Fatalf("state %s has non-applicable Hub schema version %d", test.state, health.SchemaVersion)
			}
		})
	}
}

func TestEntryHealthLargeFleetReadinessAndSchema(t *testing.T) {
	t.Parallel()
	f := entryfixture.New(t)
	const extraTenants = 10
	for i := range extraTenants {
		id := fmt.Sprintf("org_fleet_%02d", i)
		if _, err := f.Service.Registry().Register(t.Context(), cloudentry.Organization{
			ID:         id,
			Slug:       id,
			ProviderID: "provider_" + id,
			Name:       id,
			State:      "ready",
			Endpoint:   fmt.Sprintf("unix:/unused/%s.sock", id),
			Generation: 1,
		}); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}

	var nowUnixNano atomic.Int64
	nowUnixNano.Store(time.Now().UTC().UnixNano())
	f.Seams.SetNow(func() time.Time {
		return time.Unix(0, nowUnixNano.Load()).UTC()
	})

	var calls atomic.Int64
	var tailUnavailable atomic.Bool
	tailUnavailable.Store(true)
	f.Seams.SetTransport(func(organization cloudentry.Organization) (http.RoundTripper, error) {
		return entrytest.HandlerTransport{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/internal/v1/health" {
				calls.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			if tailUnavailable.Load() && organization.ID == fmt.Sprintf("org_fleet_%02d", extraTenants-1) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"schema_version":200,"migrations_running":true,"schema_facts_complete":false}`)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"schema_version":200,"schema_fingerprint":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","migrations_running":false,"schema_facts_complete":true}`)
		})}, nil
	})

	type healthPayload struct {
		Status              string `json:"status"`
		SchemaVersion       int64  `json:"schema_version"`
		SchemaFingerprint   string `json:"schema_fingerprint"`
		MigrationsRunning   bool   `json:"migrations_running"`
		HubSchemaApplicable bool   `json:"hub_schema_applicable"`
		SchemaFactsComplete bool   `json:"schema_facts_complete"`
	}
	probe := func(advance time.Duration) (int, healthPayload) {
		t.Helper()
		nowUnixNano.Add(int64(advance))
		rec := httptest.NewRecorder()
		f.Service.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		var body healthPayload
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return rec.Code, body
	}

	code, body := probe(10 * time.Second)
	if code != http.StatusOK || body.Status != "ok" || !body.HubSchemaApplicable || body.SchemaFactsComplete {
		t.Fatalf("first page before full sweep = %d %+v, want 200 incomplete", code, body)
	}
	if got := calls.Load(); got != 8 {
		t.Fatalf("first page tenant calls = %d, want 8", got)
	}

	code, body = probe(10 * time.Second)
	if code != http.StatusServiceUnavailable || body.Status != "unavailable" || !body.MigrationsRunning || body.SchemaFactsComplete {
		t.Fatalf("second page with migrating tail tenant = %d %+v, want 503 migrating", code, body)
	}
	if got := calls.Load(); got != 12 {
		t.Fatalf("full round tenant calls = %d, want 12", got)
	}

	tailUnavailable.Store(false)
	code, body = probe(10 * time.Second)
	if code != http.StatusServiceUnavailable || body.Status != "unavailable" || body.SchemaFactsComplete {
		t.Fatalf("recovery round first page = %d %+v, want 503 until tail verified", code, body)
	}

	code, body = probe(10 * time.Second)
	if code != http.StatusOK || body.Status != "ok" || !body.HubSchemaApplicable || !body.SchemaFactsComplete || body.SchemaVersion != 200 || body.SchemaFingerprint == "" || body.MigrationsRunning {
		t.Fatalf("completed recovery round = %d %+v, want 200 with complete schema facts", code, body)
	}

	code, body = probe(10 * time.Second)
	if code != http.StatusOK || body.Status != "ok" || !body.HubSchemaApplicable || !body.SchemaFactsComplete {
		t.Fatalf("fresh partial sweep = %d %+v, want 200 reusing fresh completed round", code, body)
	}

	code, body = probe(70 * time.Second)
	if code != http.StatusOK || body.Status != "ok" || !body.HubSchemaApplicable || body.SchemaFactsComplete {
		t.Fatalf("expired sweep tail = %d %+v, want 200 with schema_facts_complete=false", code, body)
	}
}
