package cloudentry

import (
	"container/heap"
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

type unhealthyTenantNode struct {
	id                string
	migration         hubserver.MigrationHealth
	lastSeenTraversal uint64
	prev              *unhealthyTenantNode
	next              *unhealthyTenantNode
}

type schemaVersionHeapEntry struct {
	version int64
	count   int
	index   int
}

type schemaVersionMaxHeap []*schemaVersionHeapEntry

func (h schemaVersionMaxHeap) Len() int           { return len(h) }
func (h schemaVersionMaxHeap) Less(i, j int) bool { return h[i].version > h[j].version }
func (h schemaVersionMaxHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *schemaVersionMaxHeap) Push(x any) {
	if entry, ok := x.(*schemaVersionHeapEntry); ok {
		entry.index = len(*h)
		*h = append(*h, entry)
	}
}

func (h *schemaVersionMaxHeap) Pop() any {
	old := *h
	n := len(old)
	entry := old[n-1]
	old[n-1] = nil
	entry.index = -1
	*h = old[:n-1]
	return entry
}

type tenantHealthRound struct {
	startedAt     time.Time
	completedAt   time.Time
	partial       bool
	healthy       bool
	migration     hubserver.MigrationHealth
	factsComplete bool
	fingerprint   string
	sawReady      bool
}

type tenantHealthSweep struct {
	mu                   sync.Mutex
	cursor               string
	traversalSeq         uint64
	inTraversal          bool
	lastFullTraversalSeq uint64
	inProgress           tenantHealthRound
	hasInProgress        bool
	completed            tenantHealthRound
	hasCompleted         bool
	unhealthy            map[string]*unhealthyTenantNode
	unhealthyHead        *unhealthyTenantNode
	unhealthyTail        *unhealthyTenantNode
	unhealthyMigrating   int
	unhealthyVersions    map[int64]*schemaVersionHeapEntry
	unhealthyVersionHeap schemaVersionMaxHeap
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
	w.traversalSeq = 0
	w.inTraversal = false
	w.lastFullTraversalSeq = 0
	w.inProgress = tenantHealthRound{}
	w.hasInProgress = false
	w.completed = tenantHealthRound{}
	w.hasCompleted = false
	w.unhealthy = nil
	w.unhealthyHead = nil
	w.unhealthyTail = nil
	w.unhealthyMigrating = 0
	w.unhealthyVersions = nil
	w.unhealthyVersionHeap = nil
}

func (w *tenantHealthSweep) resetSweep() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cursor = ""
	w.inTraversal = false
	w.inProgress = tenantHealthRound{}
	w.hasInProgress = false
	w.completed = tenantHealthRound{}
	w.hasCompleted = false
}

func (w *tenantHealthSweep) unlinkUnhealthy(node *unhealthyTenantNode) {
	if node.prev != nil {
		node.prev.next = node.next
	} else {
		w.unhealthyHead = node.next
	}
	if node.next != nil {
		node.next.prev = node.prev
	} else {
		w.unhealthyTail = node.prev
	}
	node.prev = nil
	node.next = nil
}

func (w *tenantHealthSweep) appendUnhealthy(node *unhealthyTenantNode) {
	node.prev = w.unhealthyTail
	node.next = nil
	if w.unhealthyTail != nil {
		w.unhealthyTail.next = node
	} else {
		w.unhealthyHead = node
	}
	w.unhealthyTail = node
}

func (w *tenantHealthSweep) addUnhealthyVersion(version int64) {
	if version <= 0 {
		return
	}
	if w.unhealthyVersions == nil {
		w.unhealthyVersions = make(map[int64]*schemaVersionHeapEntry)
	}
	if entry, ok := w.unhealthyVersions[version]; ok {
		entry.count++
		return
	}
	entry := &schemaVersionHeapEntry{version: version, count: 1}
	w.unhealthyVersions[version] = entry
	heap.Push(&w.unhealthyVersionHeap, entry)
}

func (w *tenantHealthSweep) removeUnhealthyVersion(version int64) {
	if version <= 0 || w.unhealthyVersions == nil {
		return
	}
	entry, ok := w.unhealthyVersions[version]
	if !ok {
		return
	}
	if entry.count > 1 {
		entry.count--
		return
	}
	delete(w.unhealthyVersions, version)
	if entry.index >= 0 && entry.index < len(w.unhealthyVersionHeap) {
		heap.Remove(&w.unhealthyVersionHeap, entry.index)
	}
}

func (w *tenantHealthSweep) recordUnhealthy(id string, migration hubserver.MigrationHealth, traversalSeq uint64) {
	if node, ok := w.unhealthy[id]; ok {
		if node.migration.MigrationsRunning != migration.MigrationsRunning {
			if migration.MigrationsRunning {
				w.unhealthyMigrating++
			} else {
				w.unhealthyMigrating--
			}
		}
		if node.migration.SchemaVersion != migration.SchemaVersion {
			w.removeUnhealthyVersion(node.migration.SchemaVersion)
			w.addUnhealthyVersion(migration.SchemaVersion)
		}
		node.migration = migration
		node.lastSeenTraversal = traversalSeq
		if node != w.unhealthyTail {
			w.unlinkUnhealthy(node)
			w.appendUnhealthy(node)
		}
		return
	}
	if w.unhealthy == nil {
		w.unhealthy = make(map[string]*unhealthyTenantNode)
	}
	node := &unhealthyTenantNode{
		id:                id,
		migration:         migration,
		lastSeenTraversal: traversalSeq,
	}
	w.unhealthy[id] = node
	w.appendUnhealthy(node)
	if migration.MigrationsRunning {
		w.unhealthyMigrating++
	}
	w.addUnhealthyVersion(migration.SchemaVersion)
}

func (w *tenantHealthSweep) clearUnhealthy(id string) {
	node, ok := w.unhealthy[id]
	if !ok {
		return
	}
	w.unlinkUnhealthy(node)
	delete(w.unhealthy, id)
	if node.migration.MigrationsRunning {
		w.unhealthyMigrating--
	}
	w.removeUnhealthyVersion(node.migration.SchemaVersion)
}

func (w *tenantHealthSweep) pruneStaleUnhealthy(limit int) int {
	if w.lastFullTraversalSeq == 0 || limit <= 0 {
		return 0
	}
	pruned := 0
	for pruned < limit && w.unhealthyHead != nil {
		if w.unhealthyHead.lastSeenTraversal >= w.lastFullTraversalSeq {
			break
		}
		w.clearUnhealthy(w.unhealthyHead.id)
		pruned++
	}
	return pruned
}

func (w *tenantHealthSweep) mergeUnhealthy(base hubserver.MigrationHealth) hubserver.MigrationHealth {
	if len(w.unhealthy) == 0 {
		return base
	}
	base.MigrationsRunning = base.MigrationsRunning || w.unhealthyMigrating > 0
	if len(w.unhealthyVersionHeap) > 0 {
		base.SchemaVersion = max(base.SchemaVersion, w.unhealthyVersionHeap[0].version)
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
	if !w.inTraversal {
		w.traversalSeq++
		w.inTraversal = true
	}
	if w.hasCompleted && !isHealthSweepFresh(now, w.completed.completedAt) {
		w.completed = tenantHealthRound{}
		w.hasCompleted = false
	}
	if !w.hasInProgress {
		w.inProgress = tenantHealthRound{
			startedAt:     now,
			healthy:       true,
			factsComplete: !hasPending,
		}
		w.hasInProgress = true
	} else if !isHealthSweepFresh(now, w.inProgress.startedAt) {
		w.inProgress = tenantHealthRound{
			startedAt:     now,
			partial:       true,
			healthy:       true,
			factsComplete: false,
		}
	} else if hasPending {
		w.inProgress.factsComplete = false
	}

	round := &w.inProgress
	if len(rows) > 0 {
		round.sawReady = true
	}
	for _, row := range rows {
		if !row.Running || row.migration.MigrationsRunning {
			round.healthy = false
			w.recordUnhealthy(row.ID, row.migration, w.traversalSeq)
		} else {
			w.clearUnhealthy(row.ID)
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
		w.pruneStaleUnhealthy(healthTenantProbeLimit)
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
	if !hasMore && w.inTraversal {
		w.lastFullTraversalSeq = w.traversalSeq
	}
	w.inTraversal = false
	w.pruneStaleUnhealthy(healthTenantProbeLimit)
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

func (s *Service) populateHealthSchemas(ctx context.Context, body *healthResponse) error {
	var err error
	if body.RegistrySchemaApplicable {
		body.RegistrySchemaVersion, err = s.registry.store.schemaVersion(ctx)
		if err == nil {
			body.RegistrySchemaFingerprint, err = s.registry.store.schemaFingerprint(ctx)
		}
		if err == nil {
			body.AuthSchemaVersion, err = s.auth.store.schemaVersion(ctx)
		}
		if err == nil {
			body.AuthSchemaFingerprint, err = s.auth.store.schemaFingerprint(ctx)
		}
		return err
	}
	body.PlatformSchemaVersion, err = s.registry.store.schemaVersion(ctx)
	if err == nil {
		body.PlatformSchemaFingerprint, err = s.registry.store.schemaFingerprint(ctx)
	}
	return err
}

func (s *Service) operatorReleaseHealth(ctx context.Context, sharedHealth hubserver.MigrationHealth, sharedErr error, hubs []platformTenantHealth) healthResponse {
	registryApplicable := s.config.Storage.Backend != "postgres"
	body := healthResponse{
		RegistrySchemaApplicable: registryApplicable,
		AuthSchemaApplicable:     registryApplicable,
		PlatformSchemaApplicable: !registryApplicable,
		Status:                   "unavailable",
		Version:                  s.config.Build.Version,
		Commit:                   s.config.Build.Commit,
	}
	hasReady, hasPending, err := s.registry.HealthPresence(ctx)
	if err != nil || s.auth.store.db.PingContext(ctx) != nil {
		return body
	}
	body.HubSchemaApplicable = hasReady || hasPending
	factsComplete := !hasPending
	healthy := false
	if s.sharedHub != nil {
		if sharedErr == nil {
			if body.HubSchemaApplicable {
				body.MigrationHealth = sharedHealth
				factsComplete = factsComplete && sharedHealth.SchemaFactsComplete && sharedHealth.SchemaVersion > 0 && sharedHealth.SchemaFingerprint != "" && !sharedHealth.MigrationsRunning
			}
			healthy = true
		} else {
			factsComplete = false
		}
	} else if !hasReady {
		healthy = true
	} else if len(hubs) > 0 {
		healthy = true
		var fingerprint string
		for _, row := range hubs {
			if !row.Running || row.migration.MigrationsRunning {
				healthy = false
			}
			body.SchemaVersion = max(body.SchemaVersion, row.migration.SchemaVersion)
			body.MigrationsRunning = body.MigrationsRunning || row.migration.MigrationsRunning
			factsComplete = factsComplete && row.schemaKnown
			if row.schemaKnown {
				if fingerprint == "" {
					fingerprint = row.schemaSet
				} else if fingerprint != row.schemaSet {
					factsComplete = false
				}
			}
		}
		body.SchemaFingerprint = fingerprint
		if !healthy || body.MigrationsRunning {
			factsComplete = false
		}
	} else {
		factsComplete = false
	}
	if err := s.populateHealthSchemas(ctx, &body); err != nil {
		body.Status = "unavailable"
		body.SchemaFactsComplete = false
		return body
	}
	body.SchemaFactsComplete = factsComplete
	if healthy {
		body.Status = "ok"
	}
	return body
}

func (s *Service) computeHealth(ctx context.Context) healthSnapshot {
	registryApplicable := s.config.Storage.Backend != "postgres"
	body := healthResponse{
		RegistrySchemaApplicable: registryApplicable,
		AuthSchemaApplicable:     registryApplicable,
		PlatformSchemaApplicable: !registryApplicable,
		Status:                   "unavailable",
		Version:                  s.config.Build.Version,
		Commit:                   s.config.Build.Commit,
	}
	code := http.StatusServiceUnavailable
	hasReady, hasPending, err := s.registry.HealthPresence(ctx)
	dbHealthy := err == nil && s.auth.store.db.PingContext(ctx) == nil
	if dbHealthy {
		body.HubSchemaApplicable = hasReady || hasPending
		body.SchemaFactsComplete = !hasPending
		if s.sharedHub != nil {
			sharedHealth, healthErr := s.sharedHub.runtime.Health(ctx)
			if healthErr != nil {
				body.SchemaFactsComplete = false
			} else {
				if body.HubSchemaApplicable {
					body.MigrationHealth = sharedHealth
					body.SchemaFactsComplete = body.SchemaFactsComplete && sharedHealth.SchemaFactsComplete && sharedHealth.SchemaVersion > 0 && sharedHealth.SchemaFingerprint != "" && !sharedHealth.MigrationsRunning
				}
				body.Status, code = "ok", http.StatusOK
			}
		} else if !hasReady {
			s.healthSweep.reset()
			body.Status, code = "ok", http.StatusOK
		} else {
			cursor := s.healthSweep.nextCursor()
			page, pageErr := s.readyOrganizationsPage(ctx, cursor, healthTenantProbeLimit+1)
			if pageErr != nil {
				s.healthSweep.resetSweep()
				body.SchemaFactsComplete = false
			} else {
				hasMore := len(page) > healthTenantProbeLimit
				if hasMore {
					page = page[:healthTenantProbeLimit]
				}
				rows := s.tenantHealth(ctx, page)
				healthy, sweepMigration, sweepComplete := s.healthSweep.recordPage(s.config.Now(), page, rows, hasMore, hasPending)
				body.MigrationHealth = sweepMigration
				body.SchemaFactsComplete = sweepComplete
				if healthy {
					body.Status, code = "ok", http.StatusOK
				}
			}
		}
	} else {
		s.healthSweep.resetSweep()
		body.SchemaFactsComplete = false
	}
	if dbHealthy {
		if err := s.populateHealthSchemas(ctx, &body); err != nil {
			body.Status, code = "unavailable", http.StatusServiceUnavailable
			body.SchemaFactsComplete = false
		}
	}
	return healthSnapshot{
		code:       code,
		body:       body,
		observedAt: s.config.Now(),
	}
}
