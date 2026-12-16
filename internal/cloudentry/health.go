package cloudentry

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/cloudentry/tenant"
	"github.com/digitaldrywood/detent/internal/hubserver"
)

const (
	defaultHealthCacheTTL    = 5 * time.Second
	defaultHealthSweepMaxAge = time.Minute
	healthTenantProbeLimit   = platformTenantWorkers
)

type healthResponse struct {
	hubserver.MigrationHealth
	HubSchemaApplicable       bool   `json:"hub_schema_applicable"`
	RegistrySchemaVersion     int64  `json:"registry_schema_version"`
	RegistrySchemaFingerprint string `json:"registry_schema_fingerprint"`
	RegistrySchemaApplicable  bool   `json:"registry_schema_applicable"`
	AuthSchemaVersion         int64  `json:"auth_schema_version"`
	AuthSchemaFingerprint     string `json:"auth_schema_fingerprint"`
	AuthSchemaApplicable      bool   `json:"auth_schema_applicable"`
	PlatformSchemaVersion     int64  `json:"platform_schema_version"`
	PlatformSchemaFingerprint string `json:"platform_schema_fingerprint"`
	PlatformSchemaApplicable  bool   `json:"platform_schema_applicable"`
	SchemaFactsComplete       bool   `json:"schema_facts_complete"`
	Status                    string `json:"status"`
	Version                   string `json:"version"`
	Commit                    string `json:"commit"`
}

type healthSnapshot struct {
	code       int
	body       healthResponse
	observedAt time.Time
}

type unhealthyTenantObservation struct {
	migration     hubserver.MigrationHealth
	lastSeenRound uint64
}

type tenantHealthRound struct {
	lastPageAt    time.Time
	completedAt   time.Time
	partial       bool
	healthy       bool
	migration     hubserver.MigrationHealth
	factsComplete bool
	fingerprint   string
	sawReady      bool
}

type tenantHealthSweep struct {
	mu            sync.Mutex
	cursor        string
	roundSeq      uint64
	inProgress    tenantHealthRound
	hasInProgress bool
	completed     tenantHealthRound
	hasCompleted  bool
	unhealthy     map[string]unhealthyTenantObservation
}

func (w *tenantHealthSweep) nextCursor() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cursor
}

func (w *tenantHealthSweep) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cursor = ""
	w.inProgress = tenantHealthRound{}
	w.hasInProgress = false
	w.completed = tenantHealthRound{}
	w.hasCompleted = false
	w.unhealthy = nil
}

func (w *tenantHealthSweep) resetSweep() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cursor = ""
	w.inProgress = tenantHealthRound{}
	w.hasInProgress = false
	w.completed = tenantHealthRound{}
	w.hasCompleted = false
}

func (w *tenantHealthSweep) mergeUnhealthy(base hubserver.MigrationHealth) hubserver.MigrationHealth {
	for _, obs := range w.unhealthy {
		base.SchemaVersion = max(base.SchemaVersion, obs.migration.SchemaVersion)
		base.MigrationsRunning = base.MigrationsRunning || obs.migration.MigrationsRunning
	}
	return base
}

func isHealthSweepFresh(now, observedAt time.Time) bool {
	age := now.Sub(observedAt)
	return age >= 0 && age < defaultHealthSweepMaxAge
}

func (w *tenantHealthSweep) recordPage(now time.Time, page []Organization, rows []platformTenantHealth, hasMore, hasPending bool) (bool, hubserver.MigrationHealth, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.hasCompleted && !isHealthSweepFresh(now, w.completed.completedAt) {
		w.completed = tenantHealthRound{}
		w.hasCompleted = false
	}
	if !w.hasInProgress {
		w.roundSeq++
		w.inProgress = tenantHealthRound{
			lastPageAt:    now,
			healthy:       true,
			factsComplete: !hasPending,
		}
		w.hasInProgress = true
	} else if !isHealthSweepFresh(now, w.inProgress.lastPageAt) {
		w.roundSeq++
		w.inProgress = tenantHealthRound{
			lastPageAt:    now,
			partial:       true,
			healthy:       true,
			factsComplete: false,
		}
	} else {
		w.inProgress.lastPageAt = now
		if hasPending {
			w.inProgress.factsComplete = false
		}
	}

	round := &w.inProgress
	if len(rows) > 0 {
		round.sawReady = true
	}
	for _, row := range rows {
		if !row.Running || row.migration.MigrationsRunning {
			round.healthy = false
			if w.unhealthy == nil {
				w.unhealthy = make(map[string]unhealthyTenantObservation)
			}
			w.unhealthy[row.ID] = unhealthyTenantObservation{
				migration:     row.migration,
				lastSeenRound: w.roundSeq,
			}
		} else {
			delete(w.unhealthy, row.ID)
		}
		round.migration.SchemaVersion = max(round.migration.SchemaVersion, row.migration.SchemaVersion)
		round.migration.MigrationsRunning = round.migration.MigrationsRunning || row.migration.MigrationsRunning
		round.factsComplete = round.factsComplete && row.schemaKnown
		if row.schemaKnown {
			if round.fingerprint == "" {
				round.fingerprint = row.schemaSet
			} else if round.fingerprint != row.schemaSet {
				round.factsComplete = false
			}
		}
	}
	round.migration.SchemaFingerprint = round.fingerprint

	if hasMore && len(page) > 0 {
		w.cursor = page[len(page)-1].ID
		if !round.healthy || round.migration.MigrationsRunning || len(w.unhealthy) > 0 {
			w.completed = tenantHealthRound{}
			w.hasCompleted = false
			return false, w.mergeUnhealthy(round.migration), false
		}
		if !w.hasCompleted {
			return true, round.migration, false
		}
		facts := w.completed.factsComplete && !hasPending && round.factsComplete
		if w.completed.fingerprint != "" && round.fingerprint != "" && w.completed.fingerprint != round.fingerprint {
			facts = false
		}
		return w.completed.healthy && !w.completed.migration.MigrationsRunning, w.completed.migration, facts
	}

	completed := *round
	completed.completedAt = now
	w.cursor = ""
	w.inProgress = tenantHealthRound{}
	w.hasInProgress = false
	if !completed.partial {
		for id, obs := range w.unhealthy {
			if obs.lastSeenRound != w.roundSeq {
				delete(w.unhealthy, id)
			}
		}
	}
	if !completed.sawReady {
		w.completed = tenantHealthRound{}
		w.hasCompleted = false
		if len(w.unhealthy) > 0 {
			return false, w.mergeUnhealthy(hubserver.MigrationHealth{}), false
		}
		return false, hubserver.MigrationHealth{}, false
	}
	if !completed.healthy || completed.migration.MigrationsRunning || len(w.unhealthy) > 0 {
		w.completed = tenantHealthRound{}
		w.hasCompleted = false
		return false, w.mergeUnhealthy(completed.migration), false
	}
	if completed.partial {
		w.completed = tenantHealthRound{}
		w.hasCompleted = false
		return true, completed.migration, false
	}
	w.completed = completed
	w.hasCompleted = true
	return true, completed.migration, completed.factsComplete && !hasPending
}

var errTenantMigrating = tenant.ErrMigrating

func (s *Service) tenantMigrationHealth(ctx context.Context, organization Organization) (hubserver.MigrationHealth, error) {
	status, body, err := s.serviceCall(ctx, organization, "/internal/v1/health", map[string]string{}, nil)
	var health hubserver.MigrationHealth
	if err != nil {
		return health, err
	}
	if status == http.StatusNoContent {
		return health, nil
	}
	if err := json.Unmarshal(body, &health); err != nil {
		return health, fmt.Errorf("decode tenant health: %w", err)
	}
	if status == http.StatusServiceUnavailable && health.MigrationsRunning {
		return health, errTenantMigrating
	}
	if status != http.StatusOK {
		return health, fmt.Errorf("tenant health returned HTTP %d", status)
	}
	return health, nil
}

func (s *Service) checkTenant(ctx context.Context, organization Organization) error {
	_, err := s.tenantMigrationHealth(ctx, organization)
	return err
}

func (s *Service) waitForTenantReadiness(ctx context.Context) error {
	if s.sharedHub != nil {
		if _, err := s.sharedHub.runtime.Health(ctx); err != nil {
			return fmt.Errorf("wait for shared Hub readiness: %w", err)
		}
		return nil
	}
	if s.config.Allocation == nil {
		return nil
	}
	organizations, err := s.registry.List(ctx)
	if err != nil {
		return fmt.Errorf("list tenant Hubs for startup: %w", err)
	}
	for _, organization := range organizations {
		if !organization.Managed || organization.State != "ready" {
			continue
		}
		if err := s.config.Allocation.Launcher.WaitReady(ctx, organization.ID); err != nil {
			return fmt.Errorf("wait for tenant Hub readiness: %w", err)
		}
	}
	return nil
}

type platformTenantHealth struct {
	migration     hubserver.MigrationHealth
	schemaKnown   bool
	schemaSet     string
	ID            string `json:"id"`
	Name          string `json:"name"`
	Running       bool   `json:"running"`
	UptimeSeconds *int64 `json:"uptime_seconds"`
	Restarts24h   *int   `json:"restarts_24h"`
	DatabaseBytes *int64 `json:"database_bytes"`
}

func (s *Service) tenantHealth(ctx context.Context, organizations []Organization) []platformTenantHealth {
	var targets []readyTenantTarget
	rows := []platformTenantHealth{}
	for _, organization := range organizations {
		if organization.State == "ready" {
			targets = append(targets, readyTenantTarget{index: len(rows), organization: organization})
			rows = append(rows, platformTenantHealth{ID: organization.ID, Name: organization.Name})
		}
	}
	s.eachReadyTenantTargets(ctx, targets, func(call context.Context, index int, organization Organization) {
		row := &rows[index]
		var err error
		row.migration, err = s.tenantMigrationHealth(call, organization)
		row.Running = err == nil
		row.schemaSet = row.migration.SchemaFingerprint
		row.schemaKnown = err == nil && row.migration.SchemaFactsComplete && row.migration.SchemaVersion > 0 && row.schemaSet != "" && !row.migration.MigrationsRunning
		if allocation := s.config.Allocation; allocation != nil && organization.Managed {
			if reader, ok := allocation.Launcher.(interface {
				Health(string, time.Time) (*int64, *int)
			}); ok {
				row.UptimeSeconds, row.Restarts24h = reader.Health(organization.ID, s.config.Now())
			}
		}
		if !row.Running {
			row.UptimeSeconds = nil
		}
	})
	return rows
}

func (s *Service) healthProbeTimeout() time.Duration {
	if s.config.platformDeadline > 0 {
		return s.config.platformDeadline
	}
	return platformRequestDeadline
}

func (s *Service) unavailableHealthSnapshot() healthSnapshot {
	registryApplicable := s.config.Storage.Backend != "postgres"
	return healthSnapshot{
		code: http.StatusServiceUnavailable,
		body: healthResponse{
			RegistrySchemaApplicable: registryApplicable,
			AuthSchemaApplicable:     registryApplicable,
			PlatformSchemaApplicable: !registryApplicable,
			Status:                   "unavailable",
			Version:                  s.config.Build.Version,
			Commit:                   s.config.Build.Commit,
		},
	}
}

func (s *Service) freshHealthSnapshot() (healthSnapshot, bool) {
	snapshot := s.healthSnapshot.Load()
	if snapshot == nil {
		return healthSnapshot{}, false
	}
	age := s.config.Now().Sub(snapshot.observedAt)
	if age < 0 || age >= defaultHealthCacheTTL {
		return healthSnapshot{}, false
	}
	return *snapshot, true
}

func (s *Service) beginHealthProbe() (context.Context, func(), bool) {
	s.healthCloseMu.Lock()
	defer s.healthCloseMu.Unlock()
	if s.healthClosed {
		return nil, nil, false
	}
	probeCtx, cancel := context.WithTimeout(context.WithValue(context.Background(), entryHealthReadKey{}, true), s.healthProbeTimeout())
	s.healthProbeCancel = cancel
	s.healthWG.Add(1)
	return probeCtx, func() {
		cancel()
		s.healthCloseMu.Lock()
		s.healthProbeCancel = nil
		s.healthCloseMu.Unlock()
		s.healthWG.Done()
	}, true
}

func (s *Service) isHealthClosed() bool {
	s.healthCloseMu.Lock()
	defer s.healthCloseMu.Unlock()
	return s.healthClosed
}

func (s *Service) health(c echo.Context) error {
	if snapshot, ok := s.freshHealthSnapshot(); ok {
		return c.JSON(snapshot.code, snapshot.body)
	}
	resultCh := s.healthGroup.DoChan("health", func() (any, error) {
		if snapshot, ok := s.freshHealthSnapshot(); ok {
			return snapshot, nil
		}
		probeCtx, done, ok := s.beginHealthProbe()
		if !ok {
			return s.unavailableHealthSnapshot(), nil
		}
		defer done()
		snapshot := s.computeHealth(probeCtx)
		if !s.isHealthClosed() {
			s.healthSnapshot.Store(&snapshot)
		}
		return snapshot, nil
	})
	select {
	case res := <-resultCh:
		snapshot, ok := res.Val.(healthSnapshot)
		if !ok || res.Err != nil {
			snapshot = s.unavailableHealthSnapshot()
		}
		return c.JSON(snapshot.code, snapshot.body)
	case <-c.Request().Context().Done():
		snapshot := s.unavailableHealthSnapshot()
		return c.JSON(snapshot.code, snapshot.body)
	}
}

func (s *Service) computeHealth(ctx context.Context) healthSnapshot {
	status, code := "unavailable", http.StatusServiceUnavailable
	var migration hubserver.MigrationHealth
	var registrySchema, authSchema, platformSchema int64
	var registryFingerprint, authFingerprint, platformFingerprint string
	registryApplicable, authApplicable := s.config.Storage.Backend != "postgres", s.config.Storage.Backend != "postgres"
	platformApplicable := s.config.Storage.Backend == "postgres"
	hubApplicable := false
	var factsComplete bool
	var dbHealthy bool
	hasReady, hasPending, err := s.registry.HealthPresence(ctx)
	dbHealthy = err == nil && s.auth.store.db.PingContext(ctx) == nil
	if dbHealthy {
		hubApplicable = hasReady || hasPending
		factsComplete = !hasPending
		if s.sharedHub != nil {
			sharedHealth, healthErr := s.sharedHub.runtime.Health(ctx)
			if healthErr != nil {
				factsComplete = false
			} else {
				if hubApplicable {
					migration = sharedHealth
					factsComplete = factsComplete && sharedHealth.SchemaFactsComplete && sharedHealth.SchemaVersion > 0 && sharedHealth.SchemaFingerprint != "" && !sharedHealth.MigrationsRunning
				}
				status, code = "ok", http.StatusOK
			}
		} else if !hasReady {
			s.healthSweep.reset()
			status, code = "ok", http.StatusOK
		} else {
			cursor := s.healthSweep.nextCursor()
			page, pageErr := s.readyOrganizationsPage(ctx, cursor, healthTenantProbeLimit+1)
			if pageErr != nil {
				s.healthSweep.resetSweep()
				factsComplete = false
			} else {
				hasMore := len(page) > healthTenantProbeLimit
				if hasMore {
					page = page[:healthTenantProbeLimit]
				}
				rows := s.tenantHealth(ctx, page)
				healthy, sweepMigration, sweepComplete := s.healthSweep.recordPage(s.config.Now(), page, rows, hasMore, hasPending)
				migration = sweepMigration
				factsComplete = sweepComplete
				if healthy {
					status, code = "ok", http.StatusOK
				}
			}
		}
	} else {
		s.healthSweep.resetSweep()
		factsComplete = false
	}
	if dbHealthy {
		if registryApplicable {
			registrySchema, err = s.registry.store.schemaVersion(ctx)
			if err == nil {
				registryFingerprint, err = s.registry.store.schemaFingerprint(ctx)
			}
			if err == nil {
				authSchema, err = s.auth.store.schemaVersion(ctx)
			}
			if err == nil {
				authFingerprint, err = s.auth.store.schemaFingerprint(ctx)
			}
		} else {
			platformSchema, err = s.registry.store.schemaVersion(ctx)
			if err == nil {
				platformFingerprint, err = s.registry.store.schemaFingerprint(ctx)
			}
		}
		if err != nil {
			status, code = "unavailable", http.StatusServiceUnavailable
			factsComplete = false
		}
	}
	return healthSnapshot{
		code: code,
		body: healthResponse{
			MigrationHealth:           migration,
			HubSchemaApplicable:       hubApplicable,
			RegistrySchemaVersion:     registrySchema,
			RegistrySchemaFingerprint: registryFingerprint,
			RegistrySchemaApplicable:  registryApplicable,
			AuthSchemaVersion:         authSchema,
			AuthSchemaFingerprint:     authFingerprint,
			AuthSchemaApplicable:      authApplicable,
			PlatformSchemaVersion:     platformSchema,
			PlatformSchemaFingerprint: platformFingerprint,
			PlatformSchemaApplicable:  platformApplicable,
			SchemaFactsComplete:       factsComplete,
			Status:                    status,
			Version:                   s.config.Build.Version,
			Commit:                    s.config.Build.Commit,
		},
		observedAt: s.config.Now(),
	}
}
