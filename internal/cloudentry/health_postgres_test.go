package cloudentry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/testenv"
)

func TestEntryPostgresHealthPreservesReadinessAndReadScope(t *testing.T) {
	t.Parallel()
	admin := entryPostgresDatabase(t)
	f := newPostgresTenantEntryFixture(t, entryPostgresConfig(t, admin))
	if err := f.service.closeAllocator(); err != nil {
		t.Fatal(err)
	}
	waitEntryStartupBackground(t, f.service)
	pool := f.service.config.Storage.PostgresPool
	for _, test := range []struct {
		name             string
		state            string
		tenantFailure    bool
		incompleteSchema bool
		schemaFailure    bool
		closeDatabase    bool
		want             int
		complete         bool
	}{
		{name: "ready tenants and complete schemas", want: http.StatusOK, complete: true},
		{name: "startup requested", state: "requested", want: http.StatusOK},
		{name: "startup allocating", state: "allocating", want: http.StatusOK},
		{name: "tenant unavailable", tenantFailure: true, want: http.StatusServiceUnavailable},
		{name: "tenant schema incomplete", incompleteSchema: true, want: http.StatusOK},
		{name: "platform schema unavailable", schemaFailure: true, want: http.StatusServiceUnavailable},
		{name: "database unavailable", closeDatabase: true, want: http.StatusServiceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			f.service.healthSnapshot.Store(nil)
			if _, err := f.service.registry.store.db.ExecContext(t.Context(), "UPDATE platform.organizations SET state=$1 WHERE id=$2", "ready", "org_beta"); err != nil {
				t.Fatal(err)
			}
			if test.state != "" {
				if _, err := f.service.registry.store.db.ExecContext(t.Context(), "UPDATE platform.organizations SET state=$1 WHERE id=$2", test.state, "org_beta"); err != nil {
					t.Fatal(err)
				}
			}
			if test.schemaFailure {
				if _, err := admin.ExecContext(t.Context(), "ALTER TABLE public.goose_db_version RENAME TO example_unavailable_schema"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					ctx := testenv.WaitContext(t, context.WithoutCancel(t.Context()))
					if _, err := admin.ExecContext(ctx, "ALTER TABLE public.example_unavailable_schema RENAME TO goose_db_version"); err != nil {
						t.Error(err)
					}
				})
			}
			var visited sync.Map
			f.service.config.Transport = func(o Organization) (http.RoundTripper, error) {
				visited.Store(o.ID, true)
				transport := handlerTransport{f.tenants[o.Endpoint]}
				if o.ID == "org_beta" {
					if test.tenantFailure {
						return nil, errors.New("tenant unavailable")
					}
					if test.incompleteSchema {
						transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
							w.Header().Set("Content-Type", "application/json")
							if _, err := w.Write([]byte(`{"schema_version":1,"schema_facts_complete":false}`)); err != nil {
								t.Error(err)
							}
						})}
					}
				}
				return runtimeTransport(func(request *http.Request) (*http.Response, error) {
					if health, _ := request.Context().Value(entryHealthReadKey{}).(bool); !health {
						t.Error("public health did not propagate its read-only health scope")
					}
					return transport.RoundTrip(request)
				}), nil
			}
			if test.closeDatabase {
				pool.Close()
			}
			response := httptest.NewRecorder()
			f.service.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health", nil).WithContext(t.Context()))
			for _, id := range []string{"org_alpha", "org_beta"} {
				_, called := visited.Load(id)
				wantCall := !test.closeDatabase && (id != "org_beta" || test.state == "")
				if called != wantCall {
					t.Errorf("tenant %s probed = %v, want %v", id, called, wantCall)
				}
			}
			var health struct {
				Status                    string `json:"status"`
				SchemaFactsComplete       bool   `json:"schema_facts_complete"`
				PlatformSchemaVersion     int64  `json:"platform_schema_version"`
				PlatformSchemaFingerprint string `json:"platform_schema_fingerprint"`
				HubSchemaApplicable       bool   `json:"hub_schema_applicable"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &health); err != nil {
				t.Fatal(err)
			}
			if response.Code != test.want || health.SchemaFactsComplete != test.complete || (health.Status == "ok") != (test.want == http.StatusOK) {
				t.Fatalf("health = %d %s", response.Code, response.Body.String())
			}
			if test.complete && (!health.HubSchemaApplicable || health.PlatformSchemaVersion == 0 || health.PlatformSchemaFingerprint == "") {
				t.Fatalf("missing authoritative schema facts: %s", response.Body.String())
			}
		})
	}
}

func TestEntryHealthCoalescesAndCachesConcurrentAnonymousRequests(t *testing.T) {
	t.Parallel()
	admin := entryPostgresDatabase(t)
	f := newPostgresTenantEntryFixture(t, entryPostgresConfig(t, admin))
	if err := f.service.closeAllocator(); err != nil {
		t.Fatal(err)
	}
	waitEntryStartupBackground(t, f.service)
	var nowUnixNano atomic.Int64
	nowUnixNano.Store(time.Now().UTC().Add(-defaultHealthCacheTTL).UnixNano())
	f.service.config.Now = func() time.Time {
		return time.Unix(0, nowUnixNano.Load()).UTC()
	}
	pool := f.service.config.Storage.PostgresPool

	var tenantHealthCalls atomic.Int64
	probeEntered := make(chan struct{})
	var markEntered sync.Once
	releaseProbe := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseProbe) })
	}
	t.Cleanup(release)

	f.service.config.Transport = func(o Organization) (http.RoundTripper, error) {
		transport := handlerTransport{f.tenants[o.Endpoint]}
		return runtimeTransport(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/internal/v1/health" {
				tenantHealthCalls.Add(1)
				markEntered.Do(func() { close(probeEntered) })
				select {
				case <-releaseProbe:
				case <-request.Context().Done():
					return nil, request.Context().Err()
				}
			}
			return transport.RoundTrip(request)
		}), nil
	}

	const callers = 16
	acquiresBeforeFirstWave := pool.Stat().AcquireCount()
	start := make(chan struct{})
	codes := make([]int, callers)
	bodies := make([]string, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			response := httptest.NewRecorder()
			f.service.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health", nil).WithContext(t.Context()))
			codes[idx] = response.Code
			bodies[idx] = response.Body.String()
		}(i)
	}
	close(start)
	select {
	case <-probeEntered:
	case <-t.Context().Done():
		t.Fatal("timed out waiting for health probe to start")
	}
	release()
	wg.Wait()

	for i := range callers {
		if codes[i] != http.StatusOK {
			t.Fatalf("caller %d status = %d, want 200 (%s)", i, codes[i], bodies[i])
		}
	}
	if got := tenantHealthCalls.Load(); got != 2 {
		t.Fatalf("concurrent /health tenant calls = %d, want 2 (1 per ready organization)", got)
	}

	acquiresAfterFirstWave := pool.Stat().AcquireCount()
	firstWaveAcquires := acquiresAfterFirstWave - acquiresBeforeFirstWave
	if firstWaveAcquires <= 0 || firstWaveAcquires >= callers {
		t.Fatalf("concurrent /health miss DB acquisitions = %d, want between 1 and %d", firstWaveAcquires, callers-1)
	}
	nowUnixNano.Add(int64(defaultHealthCacheTTL - time.Millisecond))
	for i := range callers {
		response := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health", nil).WithContext(t.Context()))
		if response.Code != http.StatusOK {
			t.Fatalf("cached caller %d status = %d, want 200 (%s)", i, response.Code, response.Body.String())
		}
	}
	if got := tenantHealthCalls.Load(); got != 2 {
		t.Fatalf("cached /health triggered extra tenant calls: got %d, want 2", got)
	}
	if got := pool.Stat().AcquireCount(); got != acquiresAfterFirstWave {
		t.Fatalf("cached /health acquired database connections: got %d, want %d", got, acquiresAfterFirstWave)
	}

	nowUnixNano.Add(int64(time.Millisecond))
	cancelEntered := make(chan struct{})
	var markCancelEntered sync.Once
	releaseSecond := make(chan struct{})
	var releaseSecondOnce sync.Once
	releaseSecondFn := func() {
		releaseSecondOnce.Do(func() { close(releaseSecond) })
	}
	t.Cleanup(releaseSecondFn)

	f.service.config.Transport = func(o Organization) (http.RoundTripper, error) {
		transport := handlerTransport{f.tenants[o.Endpoint]}
		return runtimeTransport(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/internal/v1/health" {
				tenantHealthCalls.Add(1)
				markCancelEntered.Do(func() { close(cancelEntered) })
				select {
				case <-releaseSecond:
				case <-request.Context().Done():
					return nil, request.Context().Err()
				}
			}
			return transport.RoundTrip(request)
		}), nil
	}

	canceledCtx, cancelFirst := context.WithCancel(t.Context())
	defer cancelFirst()
	firstDone := make(chan int, 1)
	go func() {
		response := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health", nil).WithContext(canceledCtx))
		firstDone <- response.Code
	}()
	select {
	case <-cancelEntered:
	case <-t.Context().Done():
		t.Fatal("timed out waiting for second health probe to start")
	}

	secondDone := make(chan int, 1)
	go func() {
		response := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health", nil).WithContext(t.Context()))
		secondDone <- response.Code
	}()

	cancelFirst()
	if code := <-firstDone; code != http.StatusServiceUnavailable {
		t.Fatalf("canceled caller status = %d, want 503", code)
	}
	releaseSecondFn()
	if code := <-secondDone; code != http.StatusOK {
		t.Fatalf("coalesced caller after peer cancellation status = %d, want 200", code)
	}
	if got := tenantHealthCalls.Load(); got != 4 {
		t.Fatalf("refreshed /health tenant calls = %d, want 4", got)
	}
	refreshAcquires := pool.Stat().AcquireCount() - acquiresAfterFirstWave
	if refreshAcquires <= 0 {
		t.Fatalf("expected TTL expiry to refresh from database: acquires = %d", refreshAcquires)
	}
	if firstWaveAcquires != refreshAcquires {
		t.Fatalf("concurrent /health miss DB acquisitions = %d, single refresh = %d (concurrent callers multiplied DB reads)", firstWaveAcquires, refreshAcquires)
	}

	for i := range healthTenantProbeLimit + 4 {
		id := fmt.Sprintf("org_scale_%02d", i)
		if _, err := f.service.Registry().Register(t.Context(), Organization{
			ID: id, Slug: id, ProviderID: "p_" + id, Name: id, State: "ready", Endpoint: testSocketEndpoint(id + ".sock"), Generation: 1,
		}); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}
	f.service.healthSweep.reset()
	f.service.healthSnapshot.Store(nil)
	var boundedProbeCalls atomic.Int64
	var tailMigrating atomic.Bool
	f.service.config.Transport = func(org Organization) (http.RoundTripper, error) {
		return runtimeTransport(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/internal/v1/health" {
				boundedProbeCalls.Add(1)
			}
			recorder := httptest.NewRecorder()
			recorder.Header().Set("Content-Type", "application/json")
			if tailMigrating.Load() && org.ID == fmt.Sprintf("org_scale_%02d", healthTenantProbeLimit+3) {
				recorder.WriteHeader(http.StatusServiceUnavailable)
				_, _ = recorder.WriteString(`{"schema_version":43,"migrations_running":true,"schema_facts_complete":false}`)
				return recorder.Result(), nil
			}
			recorder.WriteHeader(http.StatusOK)
			_, _ = recorder.WriteString(`{"schema_version":42,"schema_fingerprint":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","migrations_running":false,"schema_facts_complete":true}`)
			return recorder.Result(), nil
		}), nil
	}
	type boundedHealthBody struct {
		Status              string `json:"status"`
		SchemaVersion       int64  `json:"schema_version"`
		SchemaFingerprint   string `json:"schema_fingerprint"`
		MigrationsRunning   bool   `json:"migrations_running"`
		HubSchemaApplicable bool   `json:"hub_schema_applicable"`
		SchemaFactsComplete bool   `json:"schema_facts_complete"`
	}
	probeBounded := func() (int, boundedHealthBody) {
		t.Helper()
		nowUnixNano.Add(int64(defaultHealthCacheTTL))
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil).WithContext(t.Context()))
		var body boundedHealthBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return rec.Code, body
	}

	code, body := probeBounded()
	if code != http.StatusOK || body.Status != "ok" || !body.HubSchemaApplicable || body.SchemaFactsComplete {
		t.Fatalf("incomplete first page of healthy large fleet /health = %d %+v, want 200 with schema_facts_complete=false", code, body)
	}
	if got := boundedProbeCalls.Load(); got != healthTenantProbeLimit {
		t.Fatalf("first page /health tenant calls = %d, want bounded limit %d", got, healthTenantProbeLimit)
	}

	code, body = probeBounded()
	if code != http.StatusOK || body.Status != "ok" || !body.HubSchemaApplicable || !body.SchemaFactsComplete || body.SchemaVersion != 42 || body.SchemaFingerprint == "" {
		t.Fatalf("completed large fleet /health = %d %+v, want 200 with schema_facts_complete=true", code, body)
	}
	if got := boundedProbeCalls.Load(); got != int64(healthTenantProbeLimit+6) {
		t.Fatalf("completed large fleet /health total tenant calls = %d, want %d", got, healthTenantProbeLimit+6)
	}

	nowUnixNano.Add(int64(defaultHealthSweepMaxAge))
	code, body = probeBounded()
	if code != http.StatusOK || body.Status != "ok" || !body.HubSchemaApplicable || body.SchemaFactsComplete {
		t.Fatalf("stale completed sweep partial /health = %d %+v, want 200 with schema_facts_complete=false", code, body)
	}

	tailMigrating.Store(true)
	code, body = probeBounded()
	if code != http.StatusServiceUnavailable || body.Status != "unavailable" || !body.MigrationsRunning || body.SchemaFactsComplete {
		t.Fatalf("large fleet with migrating tail tenant /health = %d %+v, want 503 migrating", code, body)
	}
}

func TestTenantHealthSweepBoundedUnhealthyAggregationAndReconciliation(t *testing.T) {
	t.Parallel()
	const fleetSize = 10000
	var sweep tenantHealthSweep
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	orgs := make([]Organization, fleetSize)
	rows := make([]platformTenantHealth, fleetSize)
	for i := range fleetSize {
		id := fmt.Sprintf("org_scale_%05d", i)
		orgs[i] = Organization{ID: id, State: "ready"}
		version := int64(40)
		migrating := false
		switch i {
		case 0:
			version = 45
			migrating = true
		case 1:
			version = 42
		}
		rows[i] = platformTenantHealth{
			ID:      id,
			Running: false,
			migration: hubserver.MigrationHealth{
				SchemaVersion:     version,
				MigrationsRunning: migrating,
			},
		}
	}

	for start := 0; start < fleetSize; start += healthTenantProbeLimit {
		end := min(start+healthTenantProbeLimit, fleetSize)
		hasMore := end < fleetSize
		healthy, migration, complete := sweep.recordPage(now, orgs[start:end], rows[start:end], hasMore, false)
		if healthy || complete || !migration.MigrationsRunning || migration.SchemaVersion != 45 {
			t.Fatalf("page %d = healthy=%v complete=%v migration=%+v, want unhealthy migrating schema_version=45", start/healthTenantProbeLimit, healthy, complete, migration)
		}
	}
	if len(sweep.unhealthy) != fleetSize {
		t.Fatalf("tracked unhealthy tenants = %d, want %d", len(sweep.unhealthy), fleetSize)
	}

	recoveredFirst := []platformTenantHealth{{
		ID:          orgs[0].ID,
		Running:     true,
		schemaKnown: true,
		schemaSet:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		migration:   hubserver.MigrationHealth{SchemaVersion: 40, SchemaFingerprint: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SchemaFactsComplete: true},
	}}
	healthy, migration, complete := sweep.recordPage(now.Add(defaultHealthCacheTTL), orgs[:1], recoveredFirst, true, false)
	if healthy || complete || migration.MigrationsRunning || migration.SchemaVersion != 42 {
		t.Fatalf("after migrating tenant recovery = healthy=%v complete=%v migration=%+v, want unhealthy non-migrating schema_version=42", healthy, complete, migration)
	}
	if len(sweep.unhealthy) != fleetSize-1 {
		t.Fatalf("tracked unhealthy after recovery = %d, want %d", len(sweep.unhealthy), fleetSize-1)
	}

	sweep.resetSweep()
	survivor := []Organization{{ID: "org_survivor", State: "ready"}}
	survivorRows := []platformTenantHealth{{
		ID:          "org_survivor",
		Running:     true,
		schemaKnown: true,
		schemaSet:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		migration:   hubserver.MigrationHealth{SchemaVersion: 42, SchemaFingerprint: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SchemaFactsComplete: true},
	}}
	beforePrune := len(sweep.unhealthy)
	healthy, _, complete = sweep.recordPage(now.Add(2*defaultHealthCacheTTL), survivor, survivorRows, false, false)
	if healthy || complete {
		t.Fatalf("first bounded prune round = healthy=%v complete=%v, want unhealthy while stale entries remain", healthy, complete)
	}
	if pruned := beforePrune - len(sweep.unhealthy); pruned != healthTenantProbeLimit {
		t.Fatalf("pruned stale entries = %d, want bounded %d", pruned, healthTenantProbeLimit)
	}

	for len(sweep.unhealthy) > healthTenantProbeLimit {
		sweep.pruneStaleUnhealthy(healthTenantProbeLimit)
	}
	healthy, migration, complete = sweep.recordPage(now.Add(3*defaultHealthCacheTTL), survivor, survivorRows, false, false)
	if !healthy || !complete || migration.MigrationsRunning || migration.SchemaVersion != 42 || len(sweep.unhealthy) != 0 {
		t.Fatalf("final recovery after bounded prune = healthy=%v complete=%v migration=%+v remaining=%d, want healthy complete", healthy, complete, migration, len(sweep.unhealthy))
	}
}

func TestTenantHealthSweepVersionHeapBoundedAcrossRepeatedFlaps(t *testing.T) {
	t.Parallel()
	var sweep tenantHealthSweep
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	orgs := []Organization{
		{ID: "org_pin_high", State: "ready"},
		{ID: "org_flap", State: "ready"},
		{ID: "org_pin_low", State: "ready"},
	}
	unhealthyRow := func(id string, version int64) platformTenantHealth {
		return platformTenantHealth{
			ID:      id,
			Running: false,
			migration: hubserver.MigrationHealth{
				SchemaVersion: version,
			},
		}
	}
	healthyRow := func(id string, version int64) platformTenantHealth {
		return platformTenantHealth{
			ID:          id,
			Running:     true,
			schemaKnown: true,
			schemaSet:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			migration: hubserver.MigrationHealth{
				SchemaVersion:       version,
				SchemaFingerprint:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				SchemaFactsComplete: true,
			},
		}
	}

	step := 0
	for range 200 {
		step++
		healthy, migration, complete := sweep.recordPage(
			now.Add(time.Duration(step)*defaultHealthCacheTTL),
			orgs,
			[]platformTenantHealth{
				unhealthyRow("org_pin_high", 45),
				unhealthyRow("org_flap", 42),
				unhealthyRow("org_pin_low", 40),
			},
			false,
			false,
		)
		if healthy || complete || migration.SchemaVersion != 45 {
			t.Fatalf("flap down step %d = healthy=%v complete=%v migration=%+v, want unhealthy schema_version=45", step, healthy, complete, migration)
		}
		if len(sweep.unhealthyVersionHeap) != len(sweep.unhealthyVersions) || len(sweep.unhealthyVersionHeap) != 3 {
			t.Fatalf("flap down step %d heap=%d versions=%d, want 3 active entries", step, len(sweep.unhealthyVersionHeap), len(sweep.unhealthyVersions))
		}

		step++
		healthy, migration, complete = sweep.recordPage(
			now.Add(time.Duration(step)*defaultHealthCacheTTL),
			orgs,
			[]platformTenantHealth{
				unhealthyRow("org_pin_high", 45),
				healthyRow("org_flap", 42),
				unhealthyRow("org_pin_low", 40),
			},
			false,
			false,
		)
		if healthy || complete || migration.SchemaVersion != 45 {
			t.Fatalf("flap up step %d = healthy=%v complete=%v migration=%+v, want unhealthy schema_version=45", step, healthy, complete, migration)
		}
		if len(sweep.unhealthyVersionHeap) != len(sweep.unhealthyVersions) || len(sweep.unhealthyVersionHeap) != 2 {
			t.Fatalf("flap up step %d heap=%d versions=%d, want 2 active entries", step, len(sweep.unhealthyVersionHeap), len(sweep.unhealthyVersions))
		}
	}

	step++
	healthy, migration, complete := sweep.recordPage(
		now.Add(time.Duration(step)*defaultHealthCacheTTL),
		orgs,
		[]platformTenantHealth{
			healthyRow("org_pin_high", 40),
			healthyRow("org_flap", 40),
			unhealthyRow("org_pin_low", 40),
		},
		false,
		false,
	)
	if healthy || complete || migration.SchemaVersion != 40 {
		t.Fatalf("after high-version recovery = healthy=%v complete=%v migration=%+v, want unhealthy schema_version=40", healthy, complete, migration)
	}
	if len(sweep.unhealthyVersionHeap) != 1 || len(sweep.unhealthyVersions) != 1 {
		t.Fatalf("after high-version recovery heap=%d versions=%d, want 1 active entry", len(sweep.unhealthyVersionHeap), len(sweep.unhealthyVersions))
	}

	step++
	healthy, migration, complete = sweep.recordPage(
		now.Add(time.Duration(step)*defaultHealthCacheTTL),
		orgs,
		[]platformTenantHealth{
			healthyRow("org_pin_high", 40),
			healthyRow("org_flap", 40),
			healthyRow("org_pin_low", 40),
		},
		false,
		false,
	)
	if !healthy || !complete || migration.SchemaVersion != 40 {
		t.Fatalf("after full recovery = healthy=%v complete=%v migration=%+v, want healthy complete schema_version=40", healthy, complete, migration)
	}
	if len(sweep.unhealthyVersionHeap) != 0 || len(sweep.unhealthyVersions) != 0 {
		t.Fatalf("after full recovery heap=%d versions=%d, want 0 entries", len(sweep.unhealthyVersionHeap), len(sweep.unhealthyVersions))
	}
}

func TestEntryHealthLargeFleetSweepBoundaryAndPersistentFailure(t *testing.T) {
	t.Parallel()
	admin := entryPostgresDatabase(t)
	f := newPostgresTenantEntryFixture(t, entryPostgresConfig(t, admin))
	if err := f.service.closeAllocator(); err != nil {
		t.Fatal(err)
	}
	waitEntryStartupBackground(t, f.service)
	f.provider.Users["user_staff"] = "staff@example.test"

	const totalReady = 97
	const extraTenants = totalReady - 2
	for i := range extraTenants {
		id := fmt.Sprintf("org_fleet_%03d", i)
		if _, err := f.service.Registry().Register(t.Context(), Organization{
			ID: id, Slug: id, ProviderID: "p_" + id, Name: id, State: "ready", Endpoint: testSocketEndpoint(id + ".sock"), Generation: 1,
		}); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}

	var nowUnixNano atomic.Int64
	nowUnixNano.Store(time.Now().UTC().UnixNano())
	f.service.config.Now = func() time.Time {
		return time.Unix(0, nowUnixNano.Load()).UTC()
	}

	var probeCalls atomic.Int64
	var alphaMigrating atomic.Bool
	var removedOneMigrating atomic.Bool
	var removedTwoMigrating atomic.Bool
	var schemaVersion atomic.Int64
	schemaVersion.Store(42)
	f.service.config.Transport = func(org Organization) (http.RoundTripper, error) {
		return runtimeTransport(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/internal/v1/health" {
				probeCalls.Add(1)
			}
			recorder := httptest.NewRecorder()
			recorder.Header().Set("Content-Type", "application/json")
			if alphaMigrating.Load() && org.ID == "org_alpha" {
				recorder.WriteHeader(http.StatusServiceUnavailable)
				_, _ = recorder.WriteString(`{"schema_version":43,"migrations_running":true,"schema_facts_complete":false}`)
				return recorder.Result(), nil
			}
			if removedOneMigrating.Load() && org.ID == "org_a_removed_1" {
				recorder.WriteHeader(http.StatusServiceUnavailable)
				_, _ = recorder.WriteString(`{"schema_version":44,"migrations_running":true,"schema_facts_complete":false}`)
				return recorder.Result(), nil
			}
			if removedTwoMigrating.Load() && org.ID == "org_a_removed_2" {
				recorder.WriteHeader(http.StatusServiceUnavailable)
				_, _ = recorder.WriteString(`{"schema_version":43,"migrations_running":true,"schema_facts_complete":false}`)
				return recorder.Result(), nil
			}
			recorder.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(recorder, `{"schema_version":%d,"schema_fingerprint":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","migrations_running":false,"schema_facts_complete":true}`, schemaVersion.Load())
			return recorder.Result(), nil
		}), nil
	}

	type healthBody struct {
		Status              string `json:"status"`
		SchemaVersion       int64  `json:"schema_version"`
		SchemaFingerprint   string `json:"schema_fingerprint"`
		MigrationsRunning   bool   `json:"migrations_running"`
		HubSchemaApplicable bool   `json:"hub_schema_applicable"`
		SchemaFactsComplete bool   `json:"schema_facts_complete"`
	}
	probe := func(advance time.Duration) (int, healthBody) {
		t.Helper()
		nowUnixNano.Add(int64(advance))
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil).WithContext(t.Context()))
		var body healthBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return rec.Code, body
	}

	f.service.healthSweep.reset()
	f.service.healthSnapshot.Store(nil)
	pages := (totalReady + healthTenantProbeLimit - 1) / healthTenantProbeLimit
	if pages != 13 {
		t.Fatalf("expected 13 pages for %d tenants, got %d", totalReady, pages)
	}

	for page := range pages - 1 {
		before := probeCalls.Load()
		code, body := probe(defaultHealthCacheTTL)
		if code != http.StatusOK || body.Status != "ok" || !body.HubSchemaApplicable || body.SchemaFactsComplete {
			t.Fatalf("sweep 1 page %d = %d %+v, want 200 with schema_facts_complete=false", page+1, code, body)
		}
		if got := probeCalls.Load() - before; got != healthTenantProbeLimit {
			t.Fatalf("sweep 1 page %d tenant calls = %d, want %d", page+1, got, healthTenantProbeLimit)
		}
	}
	code, body := probe(defaultHealthCacheTTL)
	if code != http.StatusOK || body.Status != "ok" || !body.HubSchemaApplicable || body.SchemaFactsComplete {
		t.Fatalf("sweep 1 final page past startedAt max age = %d %+v, want 200 with schema_facts_complete=false", code, body)
	}
	if got := probeCalls.Load(); got != totalReady {
		t.Fatalf("sweep 1 total tenant calls = %d, want %d", got, totalReady)
	}

	anonPlatform := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(anonPlatform, httptest.NewRequest(http.MethodGet, "/api/cloud/platform/health", nil).WithContext(t.Context()))
	if anonPlatform.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous /api/cloud/platform/health = %d, want 401", anonPlatform.Code)
	}

	staff := newBrowser(t, f.service.Handler())
	staff.Login("/auth/oidc/start", "user_staff:")
	readOperatorHealth := func() healthBody {
		t.Helper()
		_, raw := staff.Get("/api/cloud/platform/health")
		var payload struct {
			ReleaseHealth healthBody `json:"release_health"`
		}
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatalf("decode operator health: %v (%s)", err, raw)
		}
		return payload.ReleaseHealth
	}

	opHealth := readOperatorHealth()
	if opHealth.Status != "ok" || !opHealth.HubSchemaApplicable || !opHealth.SchemaFactsComplete || opHealth.SchemaVersion != 42 || opHealth.SchemaFingerprint == "" || opHealth.MigrationsRunning {
		t.Fatalf("operator release health = %+v, want ok complete schema_version=42", opHealth)
	}

	f.service.healthSweep.reset()
	f.service.healthSnapshot.Store(nil)
	code, body = probe(defaultHealthCacheTTL)
	if code != http.StatusOK || body.Status != "ok" || body.SchemaFactsComplete {
		t.Fatalf("page 1 before state change = %d %+v, want 200 incomplete", code, body)
	}

	alphaMigrating.Store(true)
	opHealth = readOperatorHealth()
	if opHealth.Status != "unavailable" || !opHealth.MigrationsRunning || opHealth.SchemaVersion != 43 || opHealth.SchemaFactsComplete {
		t.Fatalf("operator release health after sampled tenant starts migrating = %+v, want unavailable migrating schema_version=43", opHealth)
	}

	f.service.healthSweep.reset()
	f.service.healthSnapshot.Store(nil)
	for page := range pages - 2 {
		code, body = probe(defaultHealthCacheTTL)
		if code != http.StatusServiceUnavailable || body.Status != "unavailable" || !body.MigrationsRunning || body.SchemaVersion != 43 || body.SchemaFactsComplete {
			t.Fatalf("persistent migrating tenant page %d = %d %+v, want 503 migrating schema_version=43", page+1, code, body)
		}
	}

	code, body = probe(defaultHealthSweepMaxAge)
	if code != http.StatusServiceUnavailable || body.Status != "unavailable" || !body.MigrationsRunning || body.SchemaVersion != 43 || body.SchemaFactsComplete {
		t.Fatalf("persistent migrating tenant across sweep expiry = %d %+v, want 503 migrating schema_version=43", code, body)
	}

	code, body = probe(defaultHealthCacheTTL)
	if code != http.StatusServiceUnavailable || body.Status != "unavailable" || !body.MigrationsRunning || body.SchemaVersion != 43 || body.SchemaFactsComplete {
		t.Fatalf("persistent migrating tenant final page of expired sweep = %d %+v, want 503 migrating schema_version=43", code, body)
	}

	alphaMigrating.Store(false)
	schemaVersion.Store(43)
	code, body = probe(defaultHealthCacheTTL)
	if code != http.StatusOK || body.Status != "ok" || body.MigrationsRunning || body.SchemaFactsComplete {
		t.Fatalf("recovered tenant first page = %d %+v, want 200 ok with schema_facts_complete=false", code, body)
	}
	opHealth = readOperatorHealth()
	if opHealth.Status != "ok" || !opHealth.HubSchemaApplicable || !opHealth.SchemaFactsComplete || opHealth.SchemaVersion != 43 || opHealth.SchemaFingerprint == "" || opHealth.MigrationsRunning {
		t.Fatalf("operator release health after recovery = %+v, want ok complete schema_version=43", opHealth)
	}

	for _, id := range []string{"org_a_removed_1", "org_a_removed_2"} {
		if _, err := f.service.Registry().Register(t.Context(), Organization{
			ID: id, Slug: id, ProviderID: "p_" + id, Name: id, State: "ready", Endpoint: testSocketEndpoint(id + ".sock"), Generation: 1,
		}); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}
	schemaVersion.Store(42)
	removedOneMigrating.Store(true)
	removedTwoMigrating.Store(true)
	f.service.healthSweep.reset()
	f.service.healthSnapshot.Store(nil)

	code, body = probe(defaultHealthCacheTTL)
	if code != http.StatusServiceUnavailable || body.Status != "unavailable" || !body.MigrationsRunning || body.SchemaVersion != 44 {
		t.Fatalf("page 1 with two migrating tenants = %d %+v, want 503 migrating schema_version=44", code, body)
	}

	if _, err := f.service.registry.store.db.ExecContext(t.Context(), `UPDATE platform.organizations SET state = 'disabled' WHERE id = 'org_a_removed_1'`); err != nil {
		t.Fatalf("disable org_a_removed_1: %v", err)
	}
	for range (pages - 1) + pages {
		code, body = probe(defaultHealthCacheTTL)
	}
	if code != http.StatusServiceUnavailable || body.Status != "unavailable" || !body.MigrationsRunning || body.SchemaVersion != 43 {
		t.Fatalf("after removing org_a_removed_1 while org_a_removed_2 remains migrating (98 ready) = %d %+v, want 503 migrating schema_version=43", code, body)
	}

	if _, err := f.service.registry.store.db.ExecContext(t.Context(), `UPDATE platform.organizations SET state = 'disabled' WHERE id = 'org_a_removed_2'`); err != nil {
		t.Fatalf("disable org_a_removed_2: %v", err)
	}
	for range pages {
		code, body = probe(defaultHealthCacheTTL)
	}
	if code != http.StatusOK || body.Status != "ok" || body.MigrationsRunning || body.SchemaFactsComplete {
		t.Fatalf("after removing org_a_removed_2 with 97 healthy ready tenants remaining = %d %+v, want 200 ok with schema_facts_complete=false", code, body)
	}
}

func waitEntryStartupBackground(t *testing.T, service *Service) {
	t.Helper()
	for _, done := range []chan struct{}{service.webhookDiscoveryDone, service.authResealDone, service.oauthBackfillDone} {
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-t.Context().Done():
			t.Fatal("timed out waiting for entry startup background work")
		}
	}
}
