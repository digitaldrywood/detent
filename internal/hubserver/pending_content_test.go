package hubserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/usagecost"
)

type s3RunDetails struct{ attachment.ArchiveContents }

func (s s3RunDetails) StoreDetail(ctx context.Context, organization string, raw []byte) (attachment.ArchiveReference, error) {
	return s.PublishContent(ctx, organization, raw)
}
func (s s3RunDetails) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	return s.ReadContent(ctx, organization, ref)
}

func pendingRunEvent(f *attemptDiffFixture, key string) tracker.NativeRunEvent {
	return tracker.NativeRunEvent{Mutation: tracker.Mutation{IdempotencyKey: key}, Type: "run.finished", SchemaVersion: 1,
		Data: tracker.NativeRunData{Sequence: 2, Identity: &tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "gpt-6-astra"}, LeaseID: f.lease.ID, FencingToken: f.lease.FencingToken, RunID: f.run, AttemptID: f.attempt, PolicyID: f.policy, Outcome: "succeeded"}}
}

func pendingEventPath(f *attemptDiffFixture) string {
	return f.base + "/work-items/" + string(f.issue.WorkItemID) + "/events"
}

func readPublishedAttempt(t *testing.T, f *attemptDiffFixture) tracker.NativeAttempt {
	t.Helper()
	response := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/"+string(f.issue.WorkItemID)+"/attempts/"+f.attempt, f.token, nil)
	requireNativeStatus(t, response, http.StatusOK)
	var attempt tracker.NativeAttempt
	decodeHubResponse(t, response, &attempt)
	return attempt
}

type pendingRunSnapshot struct{ sequence, charged, objects, commands, history int64 }

func readPendingRunSnapshot(t *testing.T, f *attemptDiffFixture) pendingRunSnapshot {
	t.Helper()
	var value pendingRunSnapshot
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		attempt, err := r.Attempt(t.Context(), f.attempt)
		if err != nil {
			return err
		}
		value.sequence = attempt.Sequence
		value.charged, err = r.CollaborationBytes(t.Context())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := usagePostgresAdmin(t, f.service).QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM archive_objects WHERE organization_id=$1),(SELECT count(*) FROM native_commands WHERE organization_id=$1),(SELECT count(*) FROM collaboration_events WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3)`, f.project.OrganizationID, f.project.ID, f.issue.WorkItemID).Scan(&value.objects, &value.commands, &value.history); err != nil {
		t.Fatal(err)
	}
	return value
}

func pendingCommitFailure(t *testing.T, f *attemptDiffFixture) {
	t.Helper()
	admin := usagePostgresAdmin(t, f.service)
	for _, statement := range []string{
		`CREATE FUNCTION example_publication_failure() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN IF NEW.organization_id=TG_ARGV[0] THEN RAISE EXCEPTION 'example publication failure'; END IF; RETURN NEW; END$$`,
		fmt.Sprintf(`CREATE CONSTRAINT TRIGGER example_publication_failure AFTER INSERT ON native_commands DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION example_publication_failure('%s')`, strings.ReplaceAll(string(f.project.OrganizationID), "'", "''")),
	} {
		if _, err := admin.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNativeEventPendingPublicationS3(t *testing.T) {
	t.Parallel()
	for _, recovery := range []bool{false, true} {
		t.Run(map[bool]string{false: "request", true: "recovery"}[recovery], func(t *testing.T) {
			var mu sync.Mutex
			objects := make(map[string][]byte)
			unavailable, uploads := false, 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Header.Get("Authorization") == "" || unavailable && r.Method == http.MethodPut {
					w.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code></Error>`)
					return
				}
				switch r.Method {
				case http.MethodPut:
					data, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, "read object", http.StatusBadRequest)
						return
					}
					objects[r.URL.Path] = data
					if !strings.Contains(r.URL.Path, "/probe/") {
						uploads++
					}
				case http.MethodDelete:
					delete(objects, r.URL.Path)
				case http.MethodGet, http.MethodHead:
					data, ok := objects[r.URL.Path]
					if !ok {
						if unavailable {
							w.WriteHeader(http.StatusForbidden)
							_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code></Error>`)
							return
						}
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
						return
					}
					w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
					if r.Method == http.MethodGet {
						_, _ = w.Write(data)
					}
				default:
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			t.Cleanup(server.Close)
			storage, err := attachment.NewStorage(t.Context(), attachment.Config{
				Endpoint: server.URL, Region: "test", Bucket: "private",
				AccessKeyID: "fixture-access", SecretAccessKey: "fixture-secret",
			}, server.Client().Transport)
			if err != nil {
				t.Fatal(err)
			}
			f := claimedAttemptDiffFixture(t, false, Config{RunDetails: s3RunDetails{ArchiveContents: attachment.ArchiveContents{Storage: storage.(attachment.ArchiveStorage)}}})
			f.start(t)
			before := readPendingRunSnapshot(t, f)
			mu.Lock()
			unavailable = recovery
			beforeUploads := uploads
			mu.Unlock()
			event := pendingRunEvent(f, "s3-finish")
			response := performHubAPIRequest(t, f.service, http.MethodPost, pendingEventPath(f), f.worker, event)
			if recovery {
				requireNativeStatus(t, response, http.StatusServiceUnavailable)
				if after := readPendingRunSnapshot(t, f); after != before {
					t.Fatalf("unavailable storage advanced metadata: before=%+v after=%+v", before, after)
				}
				mu.Lock()
				failedUploads := uploads
				unavailable = false
				mu.Unlock()
				if failedUploads != beforeUploads {
					t.Fatal("storage failure permitted an upload")
				}
				response = performHubAPIRequest(t, f.service, http.MethodPost, pendingEventPath(f), f.worker, event)
			}
			requireNativeStatus(t, response, http.StatusOK)
			after := readPendingRunSnapshot(t, f)
			if after.sequence != 2 || after.charged <= before.charged || after.objects != before.objects+3 {
				t.Fatalf("publication missing new scoped run/history/receipt objects: before=%+v after=%+v", before, after)
			}
			mu.Lock()
			gotUploads := uploads
			mu.Unlock()
			if gotUploads != beforeUploads+3 {
				t.Fatalf("uploads=%d want=%d", gotUploads, beforeUploads+3)
			}
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, pendingEventPath(f), f.worker, event), http.StatusOK)
			if replay := readPendingRunSnapshot(t, f); replay != after {
				t.Fatalf("replay changed publication: before=%+v after=%+v", after, replay)
			}
			mu.Lock()
			replayUploads := uploads
			mu.Unlock()
			if replayUploads != gotUploads {
				t.Fatal("replay uploaded stable content again")
			}
			if got := readPublishedAttempt(t, f); got.Sequence != 2 || got.Outcome != "succeeded" {
				t.Fatal("published payload lost committed run history")
			}
		})
	}
}

func TestChangeContentReadSurvivesPendingPublication(t *testing.T) {
	t.Parallel()
	store := &memoryRunDetails{}
	f := claimedAttemptDiffFixture(t, false, Config{RunDetails: store})
	f.start(t)
	uploaded, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var pause, release sync.Once
	store.afterStore = func(attachment.ArchiveReference) { pause.Do(func() { close(uploaded); <-resume }) }
	event := pendingRunEvent(f, "reader-publication")
	request := newHubAPIRequest(t, http.MethodPost, pendingEventPath(f), f.worker, event)
	response := httptest.NewRecorder()
	go func() { defer close(done); f.service.Handler().ServeHTTP(response, request) }()
	t.Cleanup(func() { release.Do(func() { close(resume) }); <-done })
	select {
	case <-uploaded:
	case <-done:
		t.Fatalf("request returned before preparation: status=%d body=%s", response.Code, response.Body.String())
	}
	if got := readPublishedAttempt(t, f); got.Sequence != 1 || got.Outcome != "" {
		t.Fatalf("reader observed unpublished run: %+v", got)
	}
	release.Do(func() { close(resume) })
	<-done
	requireNativeStatus(t, response, http.StatusOK)
	if got := readPublishedAttempt(t, f); got.Sequence != 2 || got.Outcome != "succeeded" {
		t.Fatalf("reader lost committed content: %+v", got)
	}
}

type uncertainRunDetails struct {
	*memoryRunDetails
	uncertain, unreadable, rejected bool
	blocked                         map[string]bool
	writes                          int
}

func (s *uncertainRunDetails) StoreDetail(ctx context.Context, organization string, raw []byte) (attachment.ArchiveReference, error) {
	s.writes++
	if s.rejected {
		return attachment.ArchiveReference{}, artifact.ErrStorage
	}
	ref, err := s.memoryRunDetails.StoreDetail(ctx, organization, raw)
	if err != nil {
		return ref, err
	}
	if s.unreadable {
		if s.blocked == nil {
			s.blocked = make(map[string]bool)
		}
		s.blocked[ref.Key] = true
	}
	if s.uncertain {
		return attachment.ArchiveReference{}, artifact.ErrStorage
	}
	return ref, nil
}

func (s *uncertainRunDetails) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if s.blocked[ref.Key] {
		return nil, artifact.ErrStorage
	}
	return s.memoryRunDetails.ReadDetail(ctx, organization, ref)
}

func TestNativeEventRejectionsLeaveNoContent(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"lease", "fence", "authority", "sequence", "usage conflict", "allowance", "commit failure"} {
		t.Run(name, func(t *testing.T) {
			clock := &leaseTestClock{value: time.Now().UTC().Truncate(time.Microsecond)}
			store := &memoryRunDetails{}
			f := claimedAttemptDiffFixture(t, false, Config{RunDetails: store, Clock: clock.Now})
			f.start(t)
			event := pendingRunEvent(f, "rejected-event")
			status := http.StatusConflict
			admin := usagePostgresAdmin(t, f.service)
			switch name {
			case "lease":
				result, err := admin.ExecContext(t.Context(), `UPDATE leases SET expires_at=renewed_at+interval '1 microsecond' WHERE organization_id=$1 AND lease_id=$2`, f.project.OrganizationID, f.lease.ID)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("lease expiry rows=%d error=%v", n, err)
				}
				clock.Advance(2 * time.Microsecond)
			case "fence":
				event.Data.FencingToken++
			case "authority":
				credential, code, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(f.worker), "", "")
				if err != nil || code != http.StatusOK {
					t.Fatalf("worker authority=%d error=%v", code, err)
				}
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					return w.RevokeAccessCredential(t.Context(), credential.ID, clock.Now())
				}); err != nil {
					t.Fatal(err)
				}
				status = http.StatusUnauthorized
			case "sequence":
				result, err := admin.ExecContext(t.Context(), `INSERT INTO native_attempt_events(organization_id,attempt_id,sequence,request_hash) VALUES($1,$2,2,$3)`, f.project.OrganizationID, f.attempt, strings.Repeat("a", 64))
				if err != nil {
					t.Fatal(err)
				}
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("sequence rows=%d error=%v", n, err)
				}
			case "usage conflict":
				start := clock.Now()
				clock.Advance(time.Second)
				now := clock.Now()
				event.OccurredAt = now
				event.Data.Usage = []tracker.NativeUsage{{Provider: "openai", Model: "example-model", Input: 1, Revision: 1, From: start, To: now}}
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, pendingEventPath(f), f.worker, event), http.StatusOK)
				event.IdempotencyKey, event.Data.Sequence, event.Data.Usage[0].Input = "conflicting-usage", 3, 2
			case "allowance":
				ref := billingstore.PlanReference{ID: "example-run-content", Version: 1}
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					if err := w.CreateBillingPlan(t.Context(), billingstore.Plan{OrganizationID: f.project.OrganizationID, PlanReference: ref, Name: "Example run content", Features: []string{"collaboration"}, Allowances: map[string]int64{"collaboration_bytes": 1}}); err != nil {
						return err
					}
					assignment, err := w.BillingAssignment(t.Context())
					if err != nil && !errors.Is(err, corestore.ErrNotFound) {
						return err
					}
					return w.SetBillingAssignment(t.Context(), billingstore.Assignment{OrganizationID: f.project.OrganizationID, Base: ref}, assignment.Revision)
				}); err != nil {
					t.Fatal(err)
				}
				f.service.database.billingRepository = f.service.config.TenantRepository
				f.service.config.BillingRepository = f.service.config.TenantRepository
				f.service.database.hostedRuntime.Store(&hostedplans.RuntimeConfig{Plans: hostedplans.HostedPlansConfig{Base: hostedplans.PlanReference{ID: ref.ID, Version: ref.Version}, WindowSeconds: 60, RetentionWindows: 10}})
				event.Type, event.Data.Outcome = "run.observed", ""
				event.Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "implementation", HeartbeatAt: clock.Now()}
				status = http.StatusTooManyRequests
			case "commit failure":
				pendingCommitFailure(t, f)
				status = http.StatusInternalServerError
			}
			before := readPendingRunSnapshot(t, f)
			store.mu.Lock()
			uploads := store.uploads
			store.mu.Unlock()
			response := performHubAPIRequest(t, f.service, http.MethodPost, pendingEventPath(f), f.worker, event)
			requireNativeStatus(t, response, status)
			if after := readPendingRunSnapshot(t, f); after != before {
				t.Fatalf("rejection changed committed content: before=%+v after=%+v", before, after)
			}
			store.mu.Lock()
			afterUploads := store.uploads
			store.mu.Unlock()
			if name != "commit failure" && afterUploads != uploads {
				t.Fatalf("preparation preceded definite rejection: uploads=%d want=%d", afterUploads, uploads)
			}
			if name == "commit failure" && !strings.Contains(response.Body.String(), "native_operation_failed") {
				t.Fatalf("unexpected commit rejection: %s", response.Body.String())
			}
		})
	}
}

type usageRaceDetails struct {
	attachment.DetailStore
	mu       sync.Mutex
	armed    bool
	keys     []string
	raceOnce func([]byte)
}

func (d *usageRaceDetails) StoreDetail(ctx context.Context, organization string, raw []byte) (attachment.ArchiveReference, error) {
	ref, err := d.DetailStore.StoreDetail(ctx, organization, raw)
	d.observeUpload(ref.Key, raw, err)
	return ref, err
}

func (d *usageRaceDetails) PublishContentReference(ctx context.Context, organization string, ref attachment.ArchiveReference, raw []byte) error {
	publisher, ok := d.DetailStore.(attachment.ArchiveContentReferencePublisher)
	if !ok {
		return attachment.ErrInvalid
	}
	err := publisher.PublishContentReference(ctx, organization, ref, raw)
	d.observeUpload(ref.Key, raw, err)
	return err
}

func (d *usageRaceDetails) DeleteContent(ctx context.Context, organization string, ref attachment.ArchiveReference) error {
	deleter, ok := d.DetailStore.(attachment.ArchiveContentDeleter)
	if !ok {
		return attachment.ErrInvalid
	}
	return deleter.DeleteContent(ctx, organization, ref)
}

func (d *usageRaceDetails) observeUpload(key string, raw []byte, err error) {
	d.mu.Lock()
	race := d.armed && err == nil && bytes.Contains(raw, []byte(`"source_id"`))
	if d.armed && err == nil {
		d.keys = append(d.keys, key)
	}
	if race {
		d.armed = false
	}
	d.mu.Unlock()
	if race {
		d.raceOnce(raw)
	}
}

func TestNativeUsageConflictDuringPublicationLeavesOnlyReclaimableObjects(t *testing.T) {
	t.Parallel()
	clock := &leaseTestClock{value: time.Now().UTC().Truncate(time.Microsecond)}
	f := claimedAttemptDiffFixture(t, false, Config{Clock: clock.Now})
	objects := f.service.config.TenantRepository.(*postgres.Repository).DetailStore(clock.Now)
	details := &usageRaceDetails{DetailStore: objects}
	f.service.config.RunDetails = details
	f.start(t)
	start := clock.Now()
	clock.Advance(time.Second)
	loser := pendingRunEvent(f, "usage-loser")
	loser.OccurredAt = clock.Now()
	loser.Data.Usage = []tracker.NativeUsage{{Provider: "openai", Model: "example-model", Input: 2, Revision: 1, From: start, To: clock.Now()}}
	var conflictKey string
	details.raceOnce = func(raw []byte) {
		var observation usagecost.Observation
		if err := json.Unmarshal(raw, &observation); err != nil {
			t.Error(err)
			return
		}
		observation.Input++
		conflicting, err := json.Marshal(observation)
		if err != nil {
			t.Error(err)
			return
		}
		ref, err := objects.StoreDetail(t.Context(), string(f.project.OrganizationID), conflicting)
		if err != nil {
			t.Error(err)
			return
		}
		conflictKey = ref.Key
		if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			_, err := w.RecordBillingCosts(t.Context(), []billingstore.CostObservation{{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, Observation: observation, Reference: billingstore.AuditReferenceFromArchive(ref), ReceivedAt: clock.Now()}})
			return err
		}); err != nil {
			t.Error(err)
		}
	}
	details.armed = true
	before := readPendingRunSnapshot(t, f)
	response := performHubAPIRequest(t, f.service, http.MethodPost, pendingEventPath(f), f.worker, loser)
	if conflictKey == "" {
		t.Fatal("conflicting usage was not committed during the losing publication")
	}
	requireNativeCode(t, response, http.StatusConflict, "idempotency_conflict")
	details.mu.Lock()
	losingKeys := append([]string(nil), details.keys...)
	details.mu.Unlock()
	if len(losingKeys) == 0 {
		t.Fatal("losing publication uploaded no objects before its write")
	}
	var events, receipts, revisions int
	admin := usagePostgresAdmin(t, f.service)
	if err := admin.QueryRowContext(t.Context(), "SELECT (SELECT count(*) FROM collaboration_events WHERE organization_id=$1 AND type LIKE 'run.%' AND payload_object_key=ANY($2::text[])),(SELECT count(*) FROM native_commands WHERE organization_id=$1 AND command_key=$3),(SELECT count(*) FROM cost_observation_revisions WHERE organization_id=$1 AND object_key=ANY($2::text[]))", f.project.OrganizationID, losingKeys, loser.IdempotencyKey).Scan(&events, &receipts, &revisions); err != nil {
		t.Fatal(err)
	}
	if events != 0 || receipts != 0 || revisions != 0 {
		t.Fatalf("losing publication committed events=%d receipts=%d usage revisions=%d", events, receipts, revisions)
	}
	if after := readPendingRunSnapshot(t, f); after != before {
		t.Fatalf("losing publication changed committed content: before=%+v after=%+v", before, after)
	}
	var winningKeys []string
	rows, err := admin.QueryContext(t.Context(), "SELECT object_key FROM cost_observation_revisions WHERE organization_id=$1", f.project.OrganizationID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			t.Fatal(err)
		}
		winningKeys = append(winningKeys, key)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(winningKeys) == 0 {
		t.Fatalf("winning usage revision keys=%v err=%v", winningKeys, err)
	}
	for _, key := range losingKeys {
		var present bool
		if err := admin.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM hub_detail_objects WHERE organization_id=$1 AND object_key=$2)", f.project.OrganizationID, key).Scan(&present); err != nil {
			t.Fatal(err)
		}
		if present {
			t.Fatalf("rejected losing object %s still present in hub_detail_objects without waiting for OrphanTTL", key)
		}
	}
	for _, key := range winningKeys {
		var present bool
		if err := admin.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM hub_detail_objects WHERE organization_id=$1 AND object_key=$2)", f.project.OrganizationID, key).Scan(&present); err != nil {
			t.Fatal(err)
		}
		if !present {
			t.Fatalf("winning object %s missing after losing publication cleanup", key)
		}
	}
	clock.Advance(attachment.OrphanTTL + time.Second)
	if _, err := objects.Reclaim(t.Context(), f.project.OrganizationID, clock.Now().Add(-attachment.OrphanTTL)); err != nil {
		t.Fatal(err)
	}
	reclaimed := 0
	for _, key := range losingKeys {
		var present bool
		if err := admin.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM hub_detail_objects WHERE organization_id=$1 AND object_key=$2)", f.project.OrganizationID, key).Scan(&present); err != nil {
			t.Fatal(err)
		}
		var referenced bool
		if err := admin.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM collaboration_events WHERE organization_id=$1 AND payload_object_key=$2) OR EXISTS(SELECT 1 FROM native_attempts WHERE organization_id=$1 AND payload_object_key=$2) OR EXISTS(SELECT 1 FROM archive_objects WHERE organization_id=$1 AND object_key=$2) OR EXISTS(SELECT 1 FROM cost_observation_revisions WHERE organization_id=$1 AND object_key=$2)", f.project.OrganizationID, key).Scan(&referenced); err != nil {
			t.Fatal(err)
		}
		if present != referenced {
			t.Fatalf("object %s present=%t after reclaim, want %t (referenced by committed work)", key, present, referenced)
		}
		if !present {
			reclaimed++
		}
	}
	if reclaimed == 0 {
		t.Fatal("reclaim left every object of the rejected publication")
	}
	for _, key := range winningKeys {
		var present bool
		if err := admin.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM hub_detail_objects WHERE organization_id=$1 AND object_key=$2)", f.project.OrganizationID, key).Scan(&present); err != nil || !present {
			t.Fatalf("reclaim deleted committed usage object %s: present=%t err=%v", key, present, err)
		}
	}
}

func TestNativeEventUploadsOnlyAfterCommit(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"fencing generation", "owner", "lease expiry", "lease release"} {
		t.Run(name, func(t *testing.T) {
			clock := &leaseTestClock{value: time.Now().UTC().Truncate(time.Microsecond)}
			store := &memoryRunDetails{}
			f := claimedAttemptDiffFixture(t, false, Config{RunDetails: store, Clock: clock.Now})
			f.start(t)
			before := readPendingRunSnapshot(t, f)
			uploaded, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var pause, release sync.Once
			store.afterStore = func(attachment.ArchiveReference) {
				if acquired := f.service.database.postgres.Stats().AcquiredConns(); acquired != 0 {
					t.Errorf("object preparation held %d PostgreSQL connections", acquired)
				}
				pause.Do(func() { close(uploaded); <-resume })
			}
			event := pendingRunEvent(f, "committed-finish")
			request := newHubAPIRequest(t, http.MethodPost, pendingEventPath(f), f.worker, event)
			response := httptest.NewRecorder()
			go func() { defer close(done); f.service.Handler().ServeHTTP(response, request) }()
			t.Cleanup(func() { release.Do(func() { close(resume) }); <-done })
			select {
			case <-uploaded:
			case <-done:
				t.Fatalf("request returned before upload: status=%d body=%s", response.Code, response.Body.String())
			}
			if after := readPendingRunSnapshot(t, f); after != before {
				t.Fatalf("preparation advanced metadata: before=%+v after=%+v", before, after)
			}
			admin := usagePostgresAdmin(t, f.service)
			status := http.StatusConflict
			switch name {
			case "fencing generation":
				_, err := admin.ExecContext(t.Context(), `UPDATE leases SET fencing_token=fencing_token+1 WHERE organization_id=$1 AND lease_id=$2`, f.project.OrganizationID, f.lease.ID)
				var failure *pgconn.PgError
				if !errors.As(err, &failure) || failure.Code != "428C9" {
					t.Fatalf("admitted lease fence mutation=%v want generated identity refusal", err)
				}
				status = http.StatusOK
			case "owner":
				credential, code, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(f.worker), "", "")
				if err != nil || code != http.StatusOK {
					t.Fatalf("worker authority=%d error=%v", code, err)
				}
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					return w.RevokeAccessCredential(t.Context(), credential.ID, clock.Now())
				}); err != nil {
					t.Fatal(err)
				}
				status = http.StatusForbidden
			case "lease expiry":
				result, err := admin.ExecContext(t.Context(), `UPDATE leases SET expires_at=renewed_at+interval '1 microsecond' WHERE organization_id=$1 AND lease_id=$2`, f.project.OrganizationID, f.lease.ID)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("expiry rows=%d error=%v", n, err)
				}
				clock.Advance(2 * time.Microsecond)
			case "lease release":
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					_, err := w.Release(t.Context(), leasestore.Fence{LeaseID: string(f.lease.ID), FencingToken: int64(f.lease.FencingToken)}, "example release")
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			release.Do(func() { close(resume) })
			<-done
			requireNativeStatus(t, response, status)
			after := readPendingRunSnapshot(t, f)
			if status != http.StatusOK {
				if after != before {
					t.Fatalf("superseded preparation committed content: before=%+v after=%+v", before, after)
				}
				if got := readPublishedAttempt(t, f); got.Sequence != 1 || got.Outcome != "" {
					t.Fatal("rejected preparation changed committed run history")
				}
			} else {
				if after.sequence != 2 {
					t.Fatalf("immutable fence prevented valid publication: %+v", after)
				}
				if got := readPublishedAttempt(t, f); got.Sequence != 2 || got.Outcome != "succeeded" {
					t.Fatal("immutable fence lost committed run history")
				}
				store.mu.Lock()
				uploads := store.uploads
				store.mu.Unlock()
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, pendingEventPath(f), f.worker, event), http.StatusOK)
				store.mu.Lock()
				afterUploads := store.uploads
				store.mu.Unlock()
				if afterUploads != uploads || readPendingRunSnapshot(t, f) != after {
					t.Fatal("stable replay repeated upload or charge")
				}
			}
		})
	}
}

func TestNativeEventPendingPublicationRecovery(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"before upload", "uncertain committed upload", "uncertain unreadable upload", "publication commit failure"} {
		t.Run(failure, func(t *testing.T) {
			store := &uncertainRunDetails{memoryRunDetails: &memoryRunDetails{}}
			f := claimedAttemptDiffFixture(t, false, Config{RunDetails: store})
			f.start(t)
			before := readPendingRunSnapshot(t, f)
			switch failure {
			case "before upload":
				store.rejected = true
			case "uncertain committed upload":
				store.uncertain = true
			case "uncertain unreadable upload":
				store.uncertain, store.unreadable = true, true
			case "publication commit failure":
				pendingCommitFailure(t, f)
			}
			event := pendingRunEvent(f, "pending-finish")
			response := performHubAPIRequest(t, f.service, http.MethodPost, pendingEventPath(f), f.worker, event)
			if failure == "uncertain committed upload" {
				requireNativeStatus(t, response, http.StatusOK)
			} else {
				status := http.StatusServiceUnavailable
				if failure == "publication commit failure" {
					status = http.StatusInternalServerError
				}
				requireNativeStatus(t, response, status)
				if after := readPendingRunSnapshot(t, f); after != before {
					t.Fatalf("unverified content changed metadata: before=%+v after=%+v", before, after)
				}
				if got := readPublishedAttempt(t, f); got.Sequence != 1 || got.Outcome != "" {
					t.Fatal("failed publication replaced prior run")
				}
			}
			store.rejected, store.uncertain, store.unreadable, store.blocked = false, false, false, nil
			if failure == "publication commit failure" {
				if _, err := usagePostgresAdmin(t, f.service).ExecContext(t.Context(), `DROP TRIGGER example_publication_failure ON native_commands`); err != nil {
					t.Fatal(err)
				}
			}
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, pendingEventPath(f), f.worker, event), http.StatusOK)
			after := readPendingRunSnapshot(t, f)
			if after.sequence != 2 || after.charged <= before.charged || after.objects != before.objects+2 {
				t.Fatalf("retry did not publish new run/history and shared receipt: before=%+v after=%+v", before, after)
			}
			writes := store.writes
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, pendingEventPath(f), f.worker, event), http.StatusOK)
			if store.writes != writes || readPendingRunSnapshot(t, f) != after {
				t.Fatal("durable replay repeated an upload or charge")
			}
			if got := readPublishedAttempt(t, f); got.Sequence != 2 || got.Outcome != "succeeded" {
				t.Fatal("publication changed run detail")
			}
			var payloadKey string
			if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				attempt, err := r.Attempt(t.Context(), f.attempt)
				payloadKey = attempt.PayloadObjectKey
				return err
			}); err != nil {
				t.Fatal(err)
			}
			store.mu.Lock()
			raw := bytes.Clone(store.data[payloadKey])
			store.mu.Unlock()
			ref, _, err := attachment.PrepareArchive(string(f.project.OrganizationID), 1, bytes.NewReader(raw))
			if err != nil || ref.Key != payloadKey {
				t.Fatalf("run archive identity=%s want=%s error=%v", ref.Key, payloadKey, err)
			}
			var object artifactstore.ArchiveObject
			if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				object, err = r.ArchiveObjectByReference(t.Context(), ref)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			object.Reference.CompressedSize++
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				_, err := w.RegisterArchiveObject(t.Context(), artifactstore.ArchiveObject{OrganizationID: object.OrganizationID, ID: object.ID, Reference: object.Reference, CreatedAt: object.CreatedAt})
				return err
			}); err == nil {
				t.Fatal("archive metadata became mutable")
			}
			if got := readPublishedAttempt(t, f); got.Sequence != 2 || got.Outcome != "succeeded" {
				t.Fatal("archive mutation changed run detail")
			}
		})
	}
}

type protectorTestRepo struct {
	tenantstore.Repository
	referenced map[string]bool
	readErr    error
}

type protectorTestReader struct {
	tenantstore.Reader
	referenced map[string]bool
}

func (r protectorTestReader) ConversationContent(context.Context, string) (conversationstore.ContentObject, error) {
	return conversationstore.ContentObject{}, corestore.ErrNotFound
}

func (r protectorTestReader) ReferencedAttachmentObjects(_ context.Context, keys []string) ([]bool, error) {
	out := make([]bool, len(keys))
	for i, key := range keys {
		out[i] = r.referenced[key]
	}
	return out, nil
}

func (r *protectorTestRepo) ReadTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	if r.readErr != nil {
		return r.readErr
	}
	return fn(protectorTestReader{referenced: r.referenced})
}

func (r *protectorTestRepo) WriteTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Writer) error) error {
	if r.readErr != nil {
		return r.readErr
	}
	return fn(nil)
}

type protectorTestDeleter struct {
	*memoryRunDetails
	deleteErr error
	deleted   []string
}

func (d *protectorTestDeleter) DeleteContent(_ context.Context, _ string, ref attachment.ArchiveReference) error {
	if d.deleteErr != nil {
		return d.deleteErr
	}
	d.deleted = append(d.deleted, ref.Key)
	return nil
}

func TestRunEventArchiveProtectorInFlightAndUncertainClassification(t *testing.T) {
	t.Parallel()
	const org = tracker.OrganizationID("org_example")
	payload := []byte(`{"example":"run-event"}`)
	cases := []struct {
		name              string
		concurrent        bool
		winnerCommitsPre  bool
		referenced        bool
		readErr           error
		deleteErr         error
		wantDelete        bool
		wantUncertain     bool
		recoverReferenced bool
		wantRecoverDelete bool
	}{
		{name: "definite unreferenced releases immediately", wantDelete: true},
		{name: "concurrent in-flight upload classified as uncertain", concurrent: true, wantDelete: false},
		{name: "winner commits before loser deletes preserves blob", concurrent: true, winnerCommitsPre: true, wantDelete: false},
		{name: "lookup failure hands key to owner and recovers unreferenced at fixed clock", readErr: errors.New("db unavailable"), wantDelete: false, wantUncertain: true, wantRecoverDelete: true},
		{name: "lookup failure hands key to owner and preserves committed at fixed clock", readErr: errors.New("db unavailable"), wantDelete: false, wantUncertain: true, recoverReferenced: true, wantRecoverDelete: false},
		{name: "delete failure hands key to owner and recovers unreferenced at fixed clock", deleteErr: errors.New("storage unavailable"), wantDelete: false, wantUncertain: true, wantRecoverDelete: true},
		{name: "delete failure hands key to owner and preserves committed at fixed clock", deleteErr: errors.New("storage unavailable"), wantDelete: false, wantUncertain: true, recoverReferenced: true, wantRecoverDelete: false},
		{name: "committed reference preserved on uncertain error", referenced: true, wantDelete: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			flight := &runEventContentFlight{}
			store := &protectorTestDeleter{memoryRunDetails: &memoryRunDetails{}, deleteErr: tc.deleteErr}
			expected, _, err := attachment.PrepareArchive(string(org), 1, bytes.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			repo := &protectorTestRepo{
				referenced: map[string]bool{expected.Key: tc.referenced},
			}
			first := newRunEventArchiveProtector(store, store, repo, org, func() time.Time { return fixedNow }, nil)
			first.inFlight = flight
			if _, err := first.StoreDetail(t.Context(), string(org), payload); err != nil {
				t.Fatal(err)
			}
			var second *runEventArchiveProtector
			if tc.concurrent {
				second = newRunEventArchiveProtector(store, store, repo, org, func() time.Time { return fixedNow }, nil)
				second.inFlight = flight
				if _, err := second.StoreDetail(t.Context(), string(org), payload); err != nil {
					t.Fatal(err)
				}
			}
			if tc.winnerCommitsPre && second != nil {
				repo.referenced[expected.Key] = true
				second.MarkCommitted()
				second.Release(t.Context())
				second = nil
			}
			repo.readErr = tc.readErr
			first.Release(t.Context())
			if tc.wantDelete && len(store.deleted) != 1 {
				t.Fatalf("deleted=%v want [%s]", store.deleted, expected.Key)
			}
			if !tc.wantDelete && len(store.deleted) != 0 {
				t.Fatalf("unexpected delete for %s: %v", tc.name, store.deleted)
			}
			if second != nil {
				second.MarkCommitted()
				second.Release(t.Context())
			}
			flight.mu.Lock()
			leaked := len(flight.entries)
			_, keptUncertain := flight.uncertain[org][expected.Key]
			flight.mu.Unlock()
			if leaked != 0 {
				t.Fatalf("in-flight tracker leaked %d entries", leaked)
			}
			if keptUncertain != tc.wantUncertain {
				t.Fatalf("uncertain retained=%v want %v", keptUncertain, tc.wantUncertain)
			}
			if tc.wantUncertain {
				repo.readErr = nil
				store.deleteErr = nil
				repo.referenced[expected.Key] = tc.recoverReferenced
				claimed := flight.claimUncertain(org, attachment.ReferenceBatchSize)
				if len(claimed) != 1 || claimed[0].Key != expected.Key {
					t.Fatalf("claimed uncertain=%v want [%s]", claimed, expected.Key)
				}
				if err := reconcileOwnedRunEventContent(t.Context(), repo, corestore.Background, store, flight, org, claimed, fixedNow, false, "", false); err != nil {
					t.Fatalf("reconcileOwnedRunEventContent: %v", err)
				}
				if tc.wantRecoverDelete && len(store.deleted) != 1 {
					t.Fatalf("expected uncertain key to be reclaimed after recovery at fixed clock, deleted=%v", store.deleted)
				}
				if !tc.wantRecoverDelete && len(store.deleted) != 0 {
					t.Fatalf("expected committed key to be preserved after recovery at fixed clock, deleted=%v", store.deleted)
				}
				flight.mu.Lock()
				remainingUncertain := len(flight.uncertain)
				remainingEntries := len(flight.entries)
				flight.mu.Unlock()
				if remainingUncertain != 0 || remainingEntries != 0 {
					t.Fatalf("expected empty tracker after reconciliation, uncertain=%d entries=%d", remainingUncertain, remainingEntries)
				}
			}
		})
	}
	t.Run("claimUncertain bounds inspected entries when all keys are busy", func(t *testing.T) {
		t.Parallel()
		flight := &runEventContentFlight{}
		const totalBusy = 64
		const limit = 8
		for i := range totalBusy {
			ref, _, err := attachment.PrepareArchive(string(org), 1, bytes.NewReader([]byte(fmt.Sprintf(`{"busy":%d}`, i))))
			if err != nil {
				t.Fatal(err)
			}
			if err := flight.acquire(t.Context(), org, ref.Key); err != nil {
				t.Fatal(err)
			}
			flight.recordUncertain(org, ref)
		}
		claimed, inspected := flight.claimUncertainBounded(org, limit)
		if len(claimed) != 0 {
			t.Fatalf("claimed=%d want 0 while all keys are busy", len(claimed))
		}
		if inspected != limit {
			t.Fatalf("inspected=%d want bounded %d", inspected, limit)
		}
	})
}

type flakyDeleteDetailStore struct {
	attachment.DetailStore
	deleter    attachment.ArchiveContentDeleter
	mu         sync.Mutex
	failDelete bool
}

func (s *flakyDeleteDetailStore) DeleteContent(ctx context.Context, organization string, ref attachment.ArchiveReference) error {
	s.mu.Lock()
	fail := s.failDelete
	s.mu.Unlock()
	if fail {
		return errors.New("transient storage delete failure")
	}
	return s.deleter.DeleteContent(ctx, organization, ref)
}

func (s *flakyDeleteDetailStore) DeleteContentIfPresent(ctx context.Context, organization string, ref attachment.ArchiveReference) (bool, error) {
	s.mu.Lock()
	fail := s.failDelete
	s.mu.Unlock()
	if fail {
		return false, errors.New("transient storage delete failure")
	}
	if reclaimer, ok := s.deleter.(attachment.ArchiveContentReclaimer); ok {
		return reclaimer.DeleteContentIfPresent(ctx, organization, ref)
	}
	err := s.deleter.DeleteContent(ctx, organization, ref)
	return err == nil, err
}

type delayedAmbiguousDetailStore struct {
	attachment.DetailStore
	publisher attachment.ArchiveContentReferencePublisher
	deleter   attachment.ArchiveContentDeleter
	mu        sync.Mutex
	delayed   []struct {
		org  string
		ref  attachment.ArchiveReference
		data []byte
	}
	deleted []string
}

func (s *delayedAmbiguousDetailStore) PublishContentReference(_ context.Context, organization string, ref attachment.ArchiveReference, data []byte) error {
	s.mu.Lock()
	s.delayed = append(s.delayed, struct {
		org  string
		ref  attachment.ArchiveReference
		data []byte
	}{org: organization, ref: ref, data: slices.Clone(data)})
	s.mu.Unlock()
	return errors.New("ambiguous upload timeout")
}

func (s *delayedAmbiguousDetailStore) DeleteContent(ctx context.Context, organization string, ref attachment.ArchiveReference) error {
	s.mu.Lock()
	s.deleted = append(s.deleted, ref.Key)
	s.mu.Unlock()
	return s.deleter.DeleteContent(ctx, organization, ref)
}

func (s *delayedAmbiguousDetailStore) DeleteContentIfPresent(ctx context.Context, organization string, ref attachment.ArchiveReference) (bool, error) {
	s.mu.Lock()
	s.deleted = append(s.deleted, ref.Key)
	s.mu.Unlock()
	if reclaimer, ok := s.deleter.(attachment.ArchiveContentReclaimer); ok {
		return reclaimer.DeleteContentIfPresent(ctx, organization, ref)
	}
	err := s.deleter.DeleteContent(ctx, organization, ref)
	return err == nil, err
}

func (s *delayedAmbiguousDetailStore) completeDelayed(ctx context.Context) error {
	s.mu.Lock()
	pending := s.delayed
	s.delayed = nil
	s.mu.Unlock()
	for _, item := range pending {
		if err := s.publisher.PublishContentReference(ctx, item.org, item.ref, item.data); err != nil {
			return err
		}
	}
	return nil
}

func TestNativeRetentionReconcilesUncertainRunEventContentAtFixedClock(t *testing.T) {
	t.Parallel()
	for _, restart := range []bool{false, true} {
		name := "same_service"
		if restart {
			name = "fresh_service_after_restart"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			service := newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return fixedNow }})
			f := newChangeFixture(t, service)
			org := f.project.OrganizationID
			objects := service.config.TenantRepository.(*postgres.Repository).DetailStore(func() time.Time { return fixedNow })
			flaky := &flakyDeleteDetailStore{DetailStore: objects, deleter: objects, failDelete: true}
			service.config.RunDetails = flaky

			loserPayload := []byte(`{"example":"uncertain-loser"}`)
			winnerObs := usagecost.Observation{
				SourceID:        "uncertain_winner",
				Revision:        1,
				Provider:        "openai",
				ProviderAccount: "default",
				ResourceID:      "example-model",
				Bucket:          "tokens",
				Metric:          "input",
				Currency:        "USD",
				Model:           "example-model",
				Input:           7,
				From:            fixedNow.Add(-time.Second),
				To:              fixedNow,
			}
			winnerPayload, err := json.Marshal(winnerObs)
			if err != nil {
				t.Fatal(err)
			}
			protector := newRunEventArchiveProtector(flaky, flaky, service.config.TenantRepository, org, func() time.Time { return fixedNow }, nil)
			protector.inFlight = &service.runEventInFlight
			loserRef, err := protector.StoreDetail(t.Context(), string(org), loserPayload)
			if err != nil {
				t.Fatal(err)
			}
			winnerRef, err := protector.StoreDetail(t.Context(), string(org), winnerPayload)
			if err != nil {
				t.Fatal(err)
			}

			protector.Release(t.Context())

			if err := service.config.TenantRepository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				_, err := w.RecordBillingCosts(t.Context(), []billingstore.CostObservation{{
					OrganizationID: org,
					ProjectID:      f.project.ID,
					Observation:    winnerObs,
					Reference:      billingstore.AuditReferenceFromArchive(winnerRef),
					ReceivedAt:     fixedNow,
				}})
				return err
			}); err != nil {
				t.Fatal(err)
			}

			flaky.mu.Lock()
			flaky.failDelete = false
			flaky.mu.Unlock()

			reconciler := service
			if restart {
				reconciler = &Service{
					config: Config{
						TenantRepository: service.config.TenantRepository,
						RunDetails:       flaky,
						Clock:            func() time.Time { return fixedNow },
					},
					localOrganization: string(org),
				}
			}
			if err := reconciler.expireNativeRecords(t.Context(), fixedNow); err != nil {
				t.Fatalf("expireNativeRecords: %v", err)
			}

			if _, err := objects.ReadDetail(t.Context(), string(org), loserRef); !errors.Is(err, artifact.ErrMissing) {
				t.Fatalf("expected uncertain loser to be reclaimed at fixed clock, got err=%v", err)
			}
			gotWinner, err := objects.ReadDetail(t.Context(), string(org), winnerRef)
			if err != nil {
				t.Fatalf("expected committed winner to survive reconciliation, got err=%v", err)
			}
			if !bytes.Equal(gotWinner, winnerPayload) {
				t.Fatalf("winner payload mismatch: got %q want %q", gotWinner, winnerPayload)
			}
			var durableRemaining []attachment.ArchiveReference
			if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
				var err error
				durableRemaining, err = r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if len(durableRemaining) != 0 {
				t.Fatalf("expected zero remaining durable uncertain keys, got %v", durableRemaining)
			}
			reconciler.runEventInFlight.mu.Lock()
			remainingUncertain := len(reconciler.runEventInFlight.uncertain)
			reconciler.runEventInFlight.mu.Unlock()
			if remainingUncertain != 0 {
				t.Fatalf("expected zero remaining uncertain keys, got %d", remainingUncertain)
			}
		})
	}

	t.Run("ambiguous_put_completes_after_cleanup", func(t *testing.T) {
		t.Parallel()
		fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		service := newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return fixedNow }})
		f := newChangeFixture(t, service)
		org := f.project.OrganizationID
		objects := service.config.TenantRepository.(*postgres.Repository).DetailStore(func() time.Time { return fixedNow })
		delayed := &delayedAmbiguousDetailStore{DetailStore: objects, publisher: objects, deleter: objects}
		service.config.RunDetails = delayed

		payload := []byte(`{"example":"delayed-ambiguous-put"}`)
		protector := newRunEventArchiveProtector(delayed, delayed, service.config.TenantRepository, org, func() time.Time { return fixedNow }, nil)
		protector.inFlight = &service.runEventInFlight
		if _, err := protector.StoreAttemptDetail(t.Context(), string(org), "", payload); err == nil {
			t.Fatal("expected ambiguous upload error")
		}
		if len(protector.uploaded) != 1 {
			t.Fatalf("expected 1 tracked ambiguous upload, got %d", len(protector.uploaded))
		}
		ambiguousRef := protector.uploaded[0]

		// Immediate cleanup runs before the delayed PUT finishes; it must preserve ownership
		// instead of deleting the still-absent key and forgetting it.
		protector.Release(t.Context())
		delayed.mu.Lock()
		deletedDuringRelease := len(delayed.deleted)
		delayed.mu.Unlock()
		if deletedDuringRelease != 0 {
			t.Fatalf("expected ambiguous upload not to be deleted-and-forgotten during Release, got %d deletes", deletedDuringRelease)
		}

		// Retention runs before the delayed PUT completes; NoSuchKey must preserve
		// durable ownership instead of clearing the key before the PUT lands.
		restarted := &Service{
			config: Config{
				TenantRepository: service.config.TenantRepository,
				RunDetails:       delayed,
				Clock:            func() time.Time { return fixedNow },
			},
			localOrganization: string(org),
		}
		if err := restarted.expireNativeRecords(t.Context(), fixedNow); err != nil {
			t.Fatalf("expireNativeRecords before delayed PUT: %v", err)
		}
		var durableBeforePut []attachment.ArchiveReference
		if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
			var err error
			durableBeforePut, err = r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(durableBeforePut) != 1 || durableBeforePut[0].Key != ambiguousRef.Key {
			t.Fatalf("expected durable uncertain key %q to survive pre-PUT retention, got %v", ambiguousRef.Key, durableBeforePut)
		}

		// Now the delayed PUT completes in storage after retention ran once.
		if err := delayed.completeDelayed(t.Context()); err != nil {
			t.Fatalf("completeDelayed: %v", err)
		}
		if got, err := objects.ReadDetail(t.Context(), string(org), ambiguousRef); err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("expected delayed PUT to land in storage, got err=%v", err)
		}

		// Running retention again at the same fixed clock reclaims the delayed-PUT blob
		// and clears durable ownership once deletion is definite.
		if err := restarted.expireNativeRecords(t.Context(), fixedNow); err != nil {
			t.Fatalf("expireNativeRecords after delayed PUT: %v", err)
		}
		if _, err := objects.ReadDetail(t.Context(), string(org), ambiguousRef); !errors.Is(err, artifact.ErrMissing) {
			t.Fatalf("expected delayed-PUT blob to be reclaimed at fixed clock, got err=%v", err)
		}
		var durableRemaining []attachment.ArchiveReference
		if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
			var err error
			durableRemaining, err = r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(durableRemaining) != 0 {
			t.Fatalf("expected zero remaining durable uncertain keys after delayed-PUT reclamation, got %v", durableRemaining)
		}
	})

	t.Run("restart_after_put_before_commit_or_cleanup", func(t *testing.T) {
		t.Parallel()
		fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		service := newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return fixedNow }})
		f := newChangeFixture(t, service)
		org := f.project.OrganizationID
		objects := service.config.TenantRepository.(*postgres.Repository).DetailStore(func() time.Time { return fixedNow })
		external := &flakyDeleteDetailStore{DetailStore: objects, deleter: objects}
		service.config.RunDetails = external

		payload := []byte(`{"example":"restart-after-put"}`)
		protector := newRunEventArchiveProtector(external, external, service.config.TenantRepository, org, func() time.Time { return fixedNow }, nil)
		protector.inFlight = &service.runEventInFlight
		protector.stageExternal = true

		ref, err := protector.StoreDetail(t.Context(), string(org), payload)
		if err != nil {
			t.Fatalf("StoreDetail: %v", err)
		}
		if err := protector.FlushExternalUploads(t.Context()); err != nil {
			t.Fatalf("FlushExternalUploads: %v", err)
		}

		// Simulate an abrupt process stop right after storage accepted the PUT:
		// neither event commit nor deferred Release runs.
		if got, err := objects.ReadDetail(t.Context(), string(org), ref); err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("expected uploaded blob in storage before restart, got err=%v", err)
		}
		var durableBeforeRestart []attachment.ArchiveReference
		if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
			var err error
			durableBeforeRestart, err = r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(durableBeforeRestart) != 1 || durableBeforeRestart[0].Key != ref.Key {
			t.Fatalf("expected durable ownership row %q before restart, got %v", ref.Key, durableBeforeRestart)
		}

		restarted := &Service{
			config: Config{
				TenantRepository: service.config.TenantRepository,
				RunDetails:       external,
				Clock:            func() time.Time { return fixedNow },
			},
			localOrganization: string(org),
		}
		if err := restarted.expireNativeRecords(t.Context(), fixedNow); err != nil {
			t.Fatalf("expireNativeRecords after restart: %v", err)
		}
		if _, err := objects.ReadDetail(t.Context(), string(org), ref); !errors.Is(err, artifact.ErrMissing) {
			t.Fatalf("expected orphaned blob after restart to be reclaimed at fixed clock, got err=%v", err)
		}
		var durableRemaining []attachment.ArchiveReference
		if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
			var err error
			durableRemaining, err = r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(durableRemaining) != 0 {
			t.Fatalf("expected zero remaining durable uncertain keys after restart reclamation, got %v", durableRemaining)
		}
	})

	t.Run("same_key_retry_paused_at_durable_delete_handoff_before_restart", func(t *testing.T) {
		t.Parallel()
		fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		service := newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return fixedNow }})
		f := newChangeFixture(t, service)
		org := f.project.OrganizationID
		objects := service.config.TenantRepository.(*postgres.Repository).DetailStore(func() time.Time { return fixedNow })
		external := &flakyDeleteDetailStore{DetailStore: objects, deleter: objects}
		service.config.RunDetails = external

		beforeDurableDelete := make(chan struct{})
		allowDurableDelete := make(chan struct{})
		var signalPause, releasePause sync.Once
		t.Cleanup(func() {
			releasePause.Do(func() { close(allowDurableDelete) })
		})
		pausedRepo := &pausingUncertainDeleteRepo{
			Repository: service.config.TenantRepository,
			onWrite: func() {
				signalPause.Do(func() { close(beforeDurableDelete) })
				<-allowDurableDelete
			},
		}

		payload := []byte(`{"example":"same-key-handoff"}`)
		first := newRunEventArchiveProtector(external, external, pausedRepo, org, func() time.Time { return fixedNow }, nil)
		first.inFlight = &service.runEventInFlight
		ref, err := first.StoreDetail(t.Context(), string(org), payload)
		if err != nil {
			t.Fatalf("first StoreDetail: %v", err)
		}
		pausedRepo.arm()

		firstReleaseDone := make(chan struct{})
		go func() {
			defer close(firstReleaseDone)
			first.Release(t.Context())
		}()

		select {
		case <-beforeDurableDelete:
		case <-firstReleaseDone:
			t.Fatal("first Release completed without invoking durable delete")
		}

		second := newRunEventArchiveProtector(external, external, service.config.TenantRepository, org, func() time.Time { return fixedNow }, nil)
		second.inFlight = &service.runEventInFlight
		secondDone := make(chan error, 1)
		go func() {
			_, err := second.StoreDetail(t.Context(), string(org), payload)
			secondDone <- err
		}()

		flightKey := runEventContentFlightKey{org: org, key: ref.Key}
		testenv.WaitUntil(t, t.Context(), func() error {
			select {
			case err := <-secondDone:
				secondDone <- err
				return nil
			default:
			}
			service.runEventInFlight.mu.Lock()
			entry := service.runEventInFlight.entries[flightKey]
			waiting := entry != nil && entry.deleting && entry.waiters > 0
			service.runEventInFlight.mu.Unlock()
			if !waiting {
				return errors.New("waiting for same-key retry to reach flight ownership handoff")
			}
			return nil
		})

		releasePause.Do(func() { close(allowDurableDelete) })
		<-firstReleaseDone
		if err := <-secondDone; err != nil {
			t.Fatalf("second StoreDetail: %v", err)
		}

		if got, err := objects.ReadDetail(t.Context(), string(org), ref); err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("expected second PUT to land in storage before restart, got err=%v", err)
		}
		var durableBeforeRestart []attachment.ArchiveReference
		if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
			var err error
			durableBeforeRestart, err = r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(durableBeforeRestart) != 1 || durableBeforeRestart[0].Key != ref.Key {
			t.Fatalf("expected durable ownership row %q to survive same-key handoff before restart, got %v", ref.Key, durableBeforeRestart)
		}

		restarted := &Service{
			config: Config{
				TenantRepository: service.config.TenantRepository,
				RunDetails:       external,
				Clock:            func() time.Time { return fixedNow },
			},
			localOrganization: string(org),
		}
		if err := restarted.expireNativeRecords(t.Context(), fixedNow); err != nil {
			t.Fatalf("expireNativeRecords after restart: %v", err)
		}
		if _, err := objects.ReadDetail(t.Context(), string(org), ref); !errors.Is(err, artifact.ErrMissing) {
			t.Fatalf("expected retried orphan blob to be reclaimed after restart, got err=%v", err)
		}
		var durableRemaining []attachment.ArchiveReference
		if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
			var err error
			durableRemaining, err = r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(durableRemaining) != 0 {
			t.Fatalf("expected zero remaining durable uncertain keys after restart reclamation, got %v", durableRemaining)
		}
	})

	t.Run("bounded_sweeps_advance_past_full_batch_of_absent_keys", func(t *testing.T) {
		t.Parallel()
		fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		service := newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return fixedNow }})
		f := newChangeFixture(t, service)
		org := f.project.OrganizationID
		objects := &memoryExternalDetailStore{blobs: map[string][]byte{}}
		service.config.RunDetails = objects

		type seeded struct {
			ref     attachment.ArchiveReference
			payload []byte
		}
		all := make([]seeded, 0, attachment.ReferenceBatchSize+1)
		for i := range attachment.ReferenceBatchSize + 1 {
			payload := []byte(fmt.Sprintf(`{"example":"sweep-advance-%03d"}`, i))
			ref, _, err := attachment.PrepareArchive(string(org), 1, bytes.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			all = append(all, seeded{ref: ref, payload: payload})
		}
		slices.SortFunc(all, func(a, b seeded) int { return strings.Compare(a.ref.Key, b.ref.Key) })

		absent := all[:attachment.ReferenceBatchSize]
		presentOrphan := all[attachment.ReferenceBatchSize]

		absentRefs := make([]attachment.ArchiveReference, len(absent))
		for i, item := range absent {
			absentRefs[i] = item.ref
		}
		if persisted, err := recordUncertainRunEventContent(t.Context(), service.config.TenantRepository, corestore.Serving, org, absentRefs, "", fixedNow); err != nil || !persisted {
			t.Fatalf("record absent uncertain batch: persisted=%v err=%v", persisted, err)
		}
		if persisted, err := recordUncertainRunEventContent(t.Context(), service.config.TenantRepository, corestore.Serving, org, []attachment.ArchiveReference{presentOrphan.ref}, "", fixedNow); err != nil || !persisted {
			t.Fatalf("record present orphan: persisted=%v err=%v", persisted, err)
		}
		if err := objects.PublishContentReference(t.Context(), string(org), presentOrphan.ref, presentOrphan.payload); err != nil {
			t.Fatalf("publish present orphan: %v", err)
		}

		if err := service.expireNativeRecords(t.Context(), fixedNow); err != nil {
			t.Fatalf("first sweep expireNativeRecords: %v", err)
		}
		service.runEventInFlight.mu.Lock()
		inMemoryAfterFirst := len(service.runEventInFlight.uncertain[org])
		service.runEventInFlight.mu.Unlock()
		if inMemoryAfterFirst != 0 {
			t.Fatalf("expected durable absent keys not to fill in-memory uncertain set, got %d", inMemoryAfterFirst)
		}

		if err := service.expireNativeRecords(t.Context(), fixedNow); err != nil {
			t.Fatalf("second sweep expireNativeRecords: %v", err)
		}
		if _, err := objects.ReadDetail(t.Context(), string(org), presentOrphan.ref); !errors.Is(err, artifact.ErrMissing) {
			t.Fatalf("expected present orphan after full absent batch to be reclaimed on second sweep, got err=%v", err)
		}

		var remaining []attachment.ArchiveReference
		if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
			after := ""
			for {
				page, err := r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), after, attachment.ReferenceBatchSize)
				if err != nil {
					return err
				}
				remaining = append(remaining, page...)
				if len(page) < attachment.ReferenceBatchSize {
					return nil
				}
				after = page[len(page)-1].Key
			}
		}); err != nil {
			t.Fatal(err)
		}
		if len(remaining) != len(absent) {
			t.Fatalf("remaining durable uncertain keys=%d want %d", len(remaining), len(absent))
		}
		for i, ref := range remaining {
			if ref.Key != absent[i].ref.Key {
				t.Fatalf("remaining[%d]=%q want absent key %q", i, ref.Key, absent[i].ref.Key)
			}
		}

		if err := service.expireNativeRecords(t.Context(), fixedNow); err != nil {
			t.Fatalf("third sweep expireNativeRecords: %v", err)
		}
	})

	t.Run("unattempted_batch_retry_preserves_prior_delayed_put_across_restart", func(t *testing.T) {
		t.Parallel()
		fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		service := newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return fixedNow }})
		f := newChangeFixture(t, service)
		org := f.project.OrganizationID
		objects := service.config.TenantRepository.(*postgres.Repository).DetailStore(func() time.Time { return fixedNow })
		delayed := &delayedAmbiguousDetailStore{DetailStore: objects, publisher: objects, deleter: objects}
		service.config.RunDetails = delayed

		delayedPayload := []byte(`{"example":"delayed-put-shared-key"}`)
		delayedRef, _, err := attachment.PrepareArchive(string(org), 1, bytes.NewReader(delayedPayload))
		if err != nil {
			t.Fatalf("PrepareArchive delayed: %v", err)
		}
		precedingPayload := []byte(`{"example":"preceding-batch-failure"}`)
		precedingRef, _, err := attachment.PrepareArchive(string(org), 1, bytes.NewReader(precedingPayload))
		if err != nil {
			t.Fatalf("PrepareArchive preceding: %v", err)
		}

		first := newRunEventArchiveProtector(delayed, delayed, service.config.TenantRepository, org, func() time.Time { return fixedNow }, nil)
		first.inFlight = &service.runEventInFlight
		first.stageExternal = true
		if err := first.ReferencePublisher().PublishContentReference(t.Context(), string(org), delayedRef, delayedPayload); err != nil {
			t.Fatalf("stage first delayed ref: %v", err)
		}
		if err := first.FlushExternalUploads(t.Context()); err == nil {
			t.Fatal("expected first FlushExternalUploads to return ambiguous timeout")
		}
		first.Release(t.Context())

		retry := newRunEventArchiveProtector(delayed, delayed, service.config.TenantRepository, org, func() time.Time { return fixedNow }, nil)
		retry.inFlight = &service.runEventInFlight
		retry.stageExternal = true
		if err := retry.ReferencePublisher().PublishContentReference(t.Context(), string(org), precedingRef, precedingPayload); err != nil {
			t.Fatalf("stage retry preceding ref: %v", err)
		}
		if err := retry.ReferencePublisher().PublishContentReference(t.Context(), string(org), delayedRef, delayedPayload); err != nil {
			t.Fatalf("stage retry delayed ref: %v", err)
		}
		if err := retry.FlushExternalUploads(t.Context()); err == nil {
			t.Fatal("expected retry FlushExternalUploads to fail on preceding PUT")
		}
		retry.Release(t.Context())

		var durableKeys []string
		if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
			refs, err := r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
			if err != nil {
				return err
			}
			for _, ref := range refs {
				durableKeys = append(durableKeys, ref.Key)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(durableKeys, delayedRef.Key) {
			t.Fatalf("expected prior uncertain key %q to survive rejected batch retry, got %v", delayedRef.Key, durableKeys)
		}

		if err := objects.PublishContentReference(t.Context(), string(org), delayedRef, delayedPayload); err != nil {
			t.Fatalf("complete delayed PUT: %v", err)
		}
		if got, err := objects.ReadDetail(t.Context(), string(org), delayedRef); err != nil || !bytes.Equal(got, delayedPayload) {
			t.Fatalf("expected delayed PUT blob in storage before restart, got err=%v", err)
		}

		restarted := &Service{
			config: Config{
				TenantRepository: service.config.TenantRepository,
				RunDetails:       delayed,
				Clock:            func() time.Time { return fixedNow },
			},
			localOrganization: string(org),
		}
		if err := restarted.expireNativeRecords(t.Context(), fixedNow); err != nil {
			t.Fatalf("expireNativeRecords after restart: %v", err)
		}
		if _, err := objects.ReadDetail(t.Context(), string(org), delayedRef); !errors.Is(err, artifact.ErrMissing) {
			t.Fatalf("expected delayed PUT blob to be reclaimed after restart, got err=%v", err)
		}
		var durableRemaining []attachment.ArchiveReference
		if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
			var err error
			durableRemaining, err = r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, ref := range durableRemaining {
			if ref.Key == delayedRef.Key {
				t.Fatalf("expected reclaimed key %q to be deleted from durable uncertain table", delayedRef.Key)
			}
		}
	})

	t.Run("uploaded_retry_commit_rejection_preserves_prior_delayed_put_across_restart", func(t *testing.T) {
		t.Parallel()
		fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		service := newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return fixedNow }})
		f := newChangeFixture(t, service)
		org := f.project.OrganizationID
		objects := service.config.TenantRepository.(*postgres.Repository).DetailStore(func() time.Time { return fixedNow })
		delayed := &delayedAmbiguousDetailStore{DetailStore: objects, publisher: objects, deleter: objects}
		service.config.RunDetails = delayed

		delayedPayload := []byte(`{"example":"delayed-put-uploaded-retry-shared-key"}`)
		delayedRef, _, err := attachment.PrepareArchive(string(org), 1, bytes.NewReader(delayedPayload))
		if err != nil {
			t.Fatalf("PrepareArchive delayed: %v", err)
		}

		first := newRunEventArchiveProtector(delayed, delayed, service.config.TenantRepository, org, func() time.Time { return fixedNow }, nil)
		first.inFlight = &service.runEventInFlight
		first.stageExternal = true
		if err := first.ReferencePublisher().PublishContentReference(t.Context(), string(org), delayedRef, delayedPayload); err != nil {
			t.Fatalf("stage first delayed ref: %v", err)
		}
		if err := first.FlushExternalUploads(t.Context()); err == nil {
			t.Fatal("expected first FlushExternalUploads to return ambiguous timeout")
		}
		first.Release(t.Context())

		retry := newRunEventArchiveProtector(objects, objects, service.config.TenantRepository, org, func() time.Time { return fixedNow }, nil)
		retry.inFlight = &service.runEventInFlight
		retry.stageLocal = false
		retry.stageExternal = true
		if err := retry.ReferencePublisher().PublishContentReference(t.Context(), string(org), delayedRef, delayedPayload); err != nil {
			t.Fatalf("stage retry ref: %v", err)
		}
		if err := retry.FlushExternalUploads(t.Context()); err != nil {
			t.Fatalf("retry FlushExternalUploads: %v", err)
		}
		if got, err := objects.ReadDetail(t.Context(), string(org), delayedRef); err != nil || !bytes.Equal(got, delayedPayload) {
			t.Fatalf("expected retry upload to be visible before commit rejection, got err=%v", err)
		}
		retry.Release(t.Context())

		if _, err := objects.ReadDetail(t.Context(), string(org), delayedRef); !errors.Is(err, artifact.ErrMissing) {
			t.Fatalf("expected retry cleanup to delete its visible upload, got err=%v", err)
		}

		var durableKeys []string
		if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
			refs, err := r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
			if err != nil {
				return err
			}
			for _, ref := range refs {
				durableKeys = append(durableKeys, ref.Key)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(durableKeys, delayedRef.Key) {
			t.Fatalf("expected prior uncertain key %q to survive uploaded retry commit rejection, got %v", delayedRef.Key, durableKeys)
		}

		secondRetry := newRunEventArchiveProtector(objects, objects, service.config.TenantRepository, org, func() time.Time { return fixedNow }, nil)
		secondRetry.inFlight = &service.runEventInFlight
		secondRetry.stageLocal = false
		secondRetry.stageExternal = true
		if err := secondRetry.ReferencePublisher().PublishContentReference(t.Context(), string(org), delayedRef, delayedPayload); err != nil {
			t.Fatalf("stage second retry ref: %v", err)
		}
		if err := secondRetry.FlushExternalUploads(t.Context()); err != nil {
			t.Fatalf("second retry FlushExternalUploads: %v", err)
		}
		secondRetry.Release(t.Context())
		if _, err := objects.ReadDetail(t.Context(), string(org), delayedRef); !errors.Is(err, artifact.ErrMissing) {
			t.Fatalf("expected second retry cleanup to delete its visible upload, got err=%v", err)
		}
		durableKeys = nil
		if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
			refs, err := r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
			if err != nil {
				return err
			}
			for _, ref := range refs {
				durableKeys = append(durableKeys, ref.Key)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(durableKeys, delayedRef.Key) {
			t.Fatalf("expected prior uncertain key %q to survive second rejected retry, got %v", delayedRef.Key, durableKeys)
		}

		if err := objects.PublishContentReference(t.Context(), string(org), delayedRef, delayedPayload); err != nil {
			t.Fatalf("complete delayed PUT: %v", err)
		}
		if got, err := objects.ReadDetail(t.Context(), string(org), delayedRef); err != nil || !bytes.Equal(got, delayedPayload) {
			t.Fatalf("expected delayed PUT blob in storage before restart, got err=%v", err)
		}

		restarted := &Service{
			config: Config{
				TenantRepository: service.config.TenantRepository,
				RunDetails:       delayed,
				Clock:            func() time.Time { return fixedNow },
			},
			localOrganization: string(org),
		}
		if err := restarted.expireNativeRecords(t.Context(), fixedNow); err != nil {
			t.Fatalf("expireNativeRecords after restart: %v", err)
		}
		if _, err := objects.ReadDetail(t.Context(), string(org), delayedRef); !errors.Is(err, artifact.ErrMissing) {
			t.Fatalf("expected delayed PUT blob to be reclaimed after restart, got err=%v", err)
		}
		var durableRemaining []attachment.ArchiveReference
		if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
			var err error
			durableRemaining, err = r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, ref := range durableRemaining {
			if ref.Key == delayedRef.Key {
				t.Fatalf("expected reclaimed key %q to be deleted from durable uncertain table", delayedRef.Key)
			}
		}
	})

	t.Run("two_timed_out_puts_for_same_payload_both_reclaimed_across_restart", func(t *testing.T) {
		t.Parallel()
		fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		service := newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return fixedNow }})
		f := newChangeFixture(t, service)
		org := f.project.OrganizationID
		objects := service.config.TenantRepository.(*postgres.Repository).DetailStore(func() time.Time { return fixedNow })
		delayed := &delayedAmbiguousDetailStore{DetailStore: objects, publisher: objects, deleter: objects}
		service.config.RunDetails = delayed

		attemptPayload := []byte(`{"example":"two-timed-out-attempt-puts"}`)
		detailPayload := []byte(`{"example":"two-timed-out-detail-puts"}`)
		attemptNonce := "attempt:att_example:1:payload"

		stageAndTimeoutAttempt := func() attachment.ArchiveReference {
			p := newRunEventArchiveProtector(delayed, delayed, service.config.TenantRepository, org, func() time.Time { return fixedNow }, nil)
			p.inFlight = &service.runEventInFlight
			p.stageExternal = true
			ref, err := p.StoreAttemptDetail(t.Context(), string(org), attemptNonce, attemptPayload)
			if err != nil {
				t.Fatalf("StoreAttemptDetail: %v", err)
			}
			if err := p.FlushExternalUploads(t.Context()); err == nil {
				t.Fatal("expected FlushExternalUploads to fail with ambiguous timeout")
			}
			p.Release(t.Context())
			return ref
		}
		stageAndTimeoutDetail := func() attachment.ArchiveReference {
			p := newRunEventArchiveProtector(delayed, delayed, service.config.TenantRepository, org, func() time.Time { return fixedNow }, nil)
			p.inFlight = &service.runEventInFlight
			p.stageExternal = true
			ref, err := p.StoreDetail(t.Context(), string(org), detailPayload)
			if err != nil {
				t.Fatalf("StoreDetail: %v", err)
			}
			if err := p.FlushExternalUploads(t.Context()); err == nil {
				t.Fatal("expected FlushExternalUploads to fail with ambiguous timeout")
			}
			p.Release(t.Context())
			return ref
		}

		firstAttemptRef := stageAndTimeoutAttempt()
		secondAttemptRef := stageAndTimeoutAttempt()
		firstDetailRef := stageAndTimeoutDetail()
		secondDetailRef := stageAndTimeoutDetail()

		if firstAttemptRef.Key == secondAttemptRef.Key {
			t.Fatalf("expected distinct per-upload attempt keys, got duplicate %q", firstAttemptRef.Key)
		}
		if firstDetailRef.Key == secondDetailRef.Key {
			t.Fatalf("expected distinct per-upload detail keys, got duplicate %q", firstDetailRef.Key)
		}

		if err := objects.PublishContentReference(t.Context(), string(org), firstAttemptRef, attemptPayload); err != nil {
			t.Fatalf("complete first delayed attempt PUT: %v", err)
		}
		if err := objects.PublishContentReference(t.Context(), string(org), firstDetailRef, detailPayload); err != nil {
			t.Fatalf("complete first delayed detail PUT: %v", err)
		}
		if err := service.expireNativeRecords(t.Context(), fixedNow); err != nil {
			t.Fatalf("expireNativeRecords after first PUT lands: %v", err)
		}
		if _, err := objects.ReadDetail(t.Context(), string(org), firstAttemptRef); !errors.Is(err, artifact.ErrMissing) {
			t.Fatalf("expected first attempt blob reclaimed, got err=%v", err)
		}
		if _, err := objects.ReadDetail(t.Context(), string(org), firstDetailRef); !errors.Is(err, artifact.ErrMissing) {
			t.Fatalf("expected first detail blob reclaimed, got err=%v", err)
		}

		if err := objects.PublishContentReference(t.Context(), string(org), secondAttemptRef, attemptPayload); err != nil {
			t.Fatalf("complete second delayed attempt PUT: %v", err)
		}
		if err := objects.PublishContentReference(t.Context(), string(org), secondDetailRef, detailPayload); err != nil {
			t.Fatalf("complete second delayed detail PUT: %v", err)
		}

		restarted := &Service{
			config: Config{
				TenantRepository: service.config.TenantRepository,
				RunDetails:       delayed,
				Clock:            func() time.Time { return fixedNow },
			},
			localOrganization: string(org),
		}
		if err := restarted.expireNativeRecords(t.Context(), fixedNow); err != nil {
			t.Fatalf("expireNativeRecords after restart: %v", err)
		}
		if _, err := objects.ReadDetail(t.Context(), string(org), secondAttemptRef); !errors.Is(err, artifact.ErrMissing) {
			t.Fatalf("expected second delayed attempt blob reclaimed after restart, got err=%v", err)
		}
		if _, err := objects.ReadDetail(t.Context(), string(org), secondDetailRef); !errors.Is(err, artifact.ErrMissing) {
			t.Fatalf("expected second delayed detail blob reclaimed after restart, got err=%v", err)
		}
		var durableRemaining []attachment.ArchiveReference
		if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
			var err error
			durableRemaining, err = r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(durableRemaining) != 0 {
			t.Fatalf("expected zero remaining uncertain rows after both delayed PUTs reclaimed, got %v", durableRemaining)
		}
	})
}

type memoryExternalDetailStore struct {
	mu    sync.Mutex
	blobs map[string][]byte
}

func (s *memoryExternalDetailStore) StoreDetail(_ context.Context, organization string, raw []byte) (attachment.ArchiveReference, error) {
	ref, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(raw))
	if err != nil {
		return attachment.ArchiveReference{}, err
	}
	s.mu.Lock()
	s.blobs[ref.Key] = bytes.Clone(raw)
	s.mu.Unlock()
	return ref, nil
}

func (s *memoryExternalDetailStore) ReadDetail(_ context.Context, _ string, ref attachment.ArchiveReference) ([]byte, error) {
	s.mu.Lock()
	raw, ok := s.blobs[ref.Key]
	s.mu.Unlock()
	if !ok {
		return nil, artifact.ErrMissing
	}
	return bytes.Clone(raw), nil
}

func (s *memoryExternalDetailStore) PublishContentReference(_ context.Context, _ string, ref attachment.ArchiveReference, raw []byte) error {
	s.mu.Lock()
	s.blobs[ref.Key] = bytes.Clone(raw)
	s.mu.Unlock()
	return nil
}

func (s *memoryExternalDetailStore) DeleteContent(_ context.Context, _ string, ref attachment.ArchiveReference) error {
	s.mu.Lock()
	delete(s.blobs, ref.Key)
	s.mu.Unlock()
	return nil
}

func (s *memoryExternalDetailStore) DeleteContentIfPresent(_ context.Context, _ string, ref attachment.ArchiveReference) (bool, error) {
	s.mu.Lock()
	_, ok := s.blobs[ref.Key]
	if ok {
		delete(s.blobs, ref.Key)
	}
	s.mu.Unlock()
	return ok, nil
}

type lostCommitAckRepo struct {
	*postgres.Repository
	mu             sync.Mutex
	eventPaused    bool
	rollback       bool
	txPaused       chan struct{}
	cleanupEntered chan struct{}
	releaseTx      chan struct{}
	txDone         chan error
	signalCleanup  sync.Once
}

func (r *lostCommitAckRepo) WriteRunnerEventCommand(ctx context.Context, org tracker.OrganizationID, credentialID, runnerID string, command eventstore.RunCommand, write func(context.Context, tenantstore.Writer) error) error {
	bgCtx := context.WithoutCancel(ctx)
	go func() {
		r.txDone <- r.Repository.WriteRunnerEventCommand(bgCtx, org, credentialID, runnerID, command, func(txCtx context.Context, w tenantstore.Writer) error {
			if err := write(txCtx, w); err != nil {
				return err
			}
			r.mu.Lock()
			r.eventPaused = true
			r.mu.Unlock()
			close(r.txPaused)
			<-r.releaseTx
			if r.rollback {
				return errors.New("rolled back after lost commit ack")
			}
			return nil
		})
	}()
	select {
	case <-r.txPaused:
		return corestore.ErrCommitUncertain
	case err := <-r.txDone:
		return err
	}
}

func (r *lostCommitAckRepo) WriteTenant(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, fn func(tenantstore.Writer) error) error {
	r.mu.Lock()
	paused := r.eventPaused
	r.mu.Unlock()
	if paused {
		r.signalCleanup.Do(func() { close(r.cleanupEntered) })
	}
	return r.Repository.WriteTenant(ctx, org, workload, fn)
}

func TestNativeEventLostCommitAckSerializesCleanupBeforeDelete(t *testing.T) {
	t.Parallel()
	for _, rollback := range []bool{false, true} {
		name := "commit_succeeds_after_cleanup_starts"
		if rollback {
			name = "rollback_after_cleanup_starts"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			objects := make(map[string][]byte)
			deletes := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Header.Get("Authorization") == "" {
					w.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code></Error>`)
					return
				}
				switch r.Method {
				case http.MethodPut:
					data, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, "read object", http.StatusBadRequest)
						return
					}
					objects[r.URL.Path] = data
				case http.MethodDelete:
					deletes++
					delete(objects, r.URL.Path)
				case http.MethodGet, http.MethodHead:
					data, ok := objects[r.URL.Path]
					if !ok {
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
						return
					}
					w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
					if r.Method == http.MethodGet {
						_, _ = w.Write(data)
					}
				default:
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			t.Cleanup(server.Close)
			storage, err := attachment.NewStorage(t.Context(), attachment.Config{
				Endpoint: server.URL, Region: "test", Bucket: "private",
				AccessKeyID: "fixture-access", SecretAccessKey: "fixture-secret",
			}, server.Client().Transport)
			if err != nil {
				t.Fatal(err)
			}
			f := claimedAttemptDiffFixture(t, false, Config{RunDetails: s3RunDetails{ArchiveContents: attachment.ArchiveContents{Storage: storage.(attachment.ArchiveStorage)}}})
			f.start(t)

			mu.Lock()
			blobsBefore := len(objects)
			deletes = 0
			mu.Unlock()

			admin := usagePostgresAdmin(t, f.service)
			poolCfg, err := f.service.config.Postgres.Connection.PoolConfig()
			if err != nil {
				t.Fatal(err)
			}
			poolCfg.MaxConns = 4
			connectionLimit := f.service.config.Postgres.Pool.MaxConnections + int(poolCfg.MaxConns) + 2
			if _, err := admin.ExecContext(t.Context(), "ALTER DATABASE "+pgx.Identifier{poolCfg.ConnConfig.Database}.Sanitize()+fmt.Sprintf(" CONNECTION LIMIT %d", connectionLimit)); err != nil {
				t.Fatal(err)
			}
			pgtransport.Configure(poolCfg)
			pool, err := pgxpool.NewWithConfig(t.Context(), poolCfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.Close)
			concurrentRepo, err := postgres.NewRepository(t.Context(), pool, postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1})
			if err != nil {
				t.Fatal(err)
			}

			releaseTx := make(chan struct{})
			var releaseOnce sync.Once
			t.Cleanup(func() { releaseOnce.Do(func() { close(releaseTx) }) })

			originalRepo := f.service.config.TenantRepository
			lostRepo := &lostCommitAckRepo{
				Repository:     concurrentRepo,
				rollback:       rollback,
				txPaused:       make(chan struct{}),
				cleanupEntered: make(chan struct{}),
				releaseTx:      releaseTx,
				txDone:         make(chan error, 1),
			}
			f.service.config.TenantRepository = lostRepo
			t.Cleanup(func() { f.service.config.TenantRepository = originalRepo })

			event := pendingRunEvent(f, "lost-commit-ack-"+name)
			reqDone := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				reqDone <- performHubAPIRequest(t, f.service, http.MethodPost, pendingEventPath(f), f.worker, event)
			}()

			select {
			case <-lostRepo.cleanupEntered:
			case rec := <-reqDone:
				t.Fatalf("request finished before cleanup started: status=%d body=%s", rec.Code, rec.Body.String())
			}

			testenv.WaitUntil(t, t.Context(), func() error {
				select {
				case rec := <-reqDone:
					t.Fatalf("request finished before cleanup blocked on durable ownership lock: status=%d body=%s", rec.Code, rec.Body.String())
				default:
				}
				var waiting bool
				if err := admin.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND array_length(pg_blocking_pids(pid), 1) > 0)`).Scan(&waiting); err != nil {
					return err
				}
				if !waiting {
					return errors.New("waiting for cleanup transaction to block on hub_uncertain_content_objects lock")
				}
				return nil
			})

			releaseOnce.Do(func() { close(releaseTx) })

			txErr := <-lostRepo.txDone
			rec := <-reqDone
			f.service.config.TenantRepository = originalRepo
			requireNativeStatus(t, rec, http.StatusConflict)

			var durableRemaining []attachment.ArchiveReference
			if err := lostRepo.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Background, func(r tenantstore.Reader) error {
				var err error
				durableRemaining, err = r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if len(durableRemaining) != 0 {
				t.Fatalf("expected zero remaining hub_uncertain_content_objects rows, got %v", durableRemaining)
			}

			mu.Lock()
			gotDeletes := deletes
			blobsAfter := len(objects)
			mu.Unlock()

			if !rollback {
				if txErr != nil {
					t.Fatalf("expected background event commit to succeed, got %v", txErr)
				}
				if gotDeletes != 0 {
					t.Fatalf("cleanup deleted %d blobs after lost commit ack that committed; want 0", gotDeletes)
				}
				if got := readPublishedAttempt(t, f); got.Sequence != 2 || got.Outcome != "succeeded" {
					t.Fatalf("expected committed referenced blob to remain readable, got sequence=%d outcome=%q", got.Sequence, got.Outcome)
				}
				return
			}

			if txErr == nil {
				t.Fatal("expected background event transaction to roll back")
			}
			if gotDeletes == 0 {
				t.Fatal("expected cleanup to delete uploaded blobs after rolled-back uncertain commit")
			}
			if blobsAfter != blobsBefore {
				t.Fatalf("blobsAfter = %d; want %d (zero orphans after rollback)", blobsAfter, blobsBefore)
			}
		})
	}
}

func TestRunEventDefiniteS3RefusalReleasesRecoveryRowWhileUncertainPutRetainsIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		putStatus      int
		putBody        string
		wantDurableRow bool
	}{
		{
			name:           "definite_s3_refusal_releases_recovery_row",
			putStatus:      http.StatusForbidden,
			putBody:        `<Error><Code>AccessDenied</Code></Error>`,
			wantDurableRow: false,
		},
		{
			name:           "uncertain_s3_put_retains_recovery_row",
			putStatus:      http.StatusServiceUnavailable,
			putBody:        `<Error><Code>ServiceUnavailable</Code></Error>`,
			wantDurableRow: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			objects := make(map[string][]byte)
			failPut := false
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Header.Get("Authorization") == "" {
					w.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code></Error>`)
					return
				}
				switch r.Method {
				case http.MethodPut:
					if failPut && strings.Contains(r.URL.Path, "/blobs/") {
						w.WriteHeader(tc.putStatus)
						_, _ = io.WriteString(w, tc.putBody)
						return
					}
					data, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, "read object", http.StatusBadRequest)
						return
					}
					objects[r.URL.Path] = data
				case http.MethodDelete:
					delete(objects, r.URL.Path)
				case http.MethodGet, http.MethodHead:
					data, ok := objects[r.URL.Path]
					if !ok {
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
						return
					}
					w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
					if r.Method == http.MethodGet {
						_, _ = w.Write(data)
					}
				default:
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			t.Cleanup(server.Close)
			storage, err := attachment.NewStorage(t.Context(), attachment.Config{
				Endpoint: server.URL, Region: "test", Bucket: "private",
				AccessKeyID: "fixture-access", SecretAccessKey: "fixture-secret",
			}, server.Client().Transport)
			if err != nil {
				t.Fatal(err)
			}
			f := claimedAttemptDiffFixture(t, false, Config{RunDetails: s3RunDetails{ArchiveContents: attachment.ArchiveContents{Storage: storage.(attachment.ArchiveStorage)}}})
			f.start(t)

			mu.Lock()
			failPut = true
			mu.Unlock()

			event := pendingRunEvent(f, tc.name)
			rec := performHubAPIRequest(t, f.service, http.MethodPost, pendingEventPath(f), f.worker, event)
			requireNativeStatus(t, rec, http.StatusServiceUnavailable)

			listDurable := func() []attachment.ArchiveReference {
				var rows []attachment.ArchiveReference
				if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Background, func(r tenantstore.Reader) error {
					var err error
					rows, err = r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return rows
			}

			rows := listDurable()
			if tc.wantDurableRow {
				if len(rows) == 0 {
					t.Fatal("expected uncertain S3 PUT to retain durable recovery row")
				}
				if err := f.service.expireNativeRecords(t.Context(), f.service.config.Clock().UTC()); err != nil {
					t.Fatalf("expireNativeRecords: %v", err)
				}
				if afterSweep := listDurable(); len(afterSweep) == 0 {
					t.Fatal("expected retention sweep to retain recovery row while uncertain PUT is absent")
				}
				return
			}
			if len(rows) != 0 {
				t.Fatalf("expected definite S3 refusal to release durable recovery rows, got %v", rows)
			}
		})
	}
}

type pausingUncertainDeleteRepo struct {
	tenantstore.Repository
	mu      sync.Mutex
	armed   bool
	onWrite func()
}

func (r *pausingUncertainDeleteRepo) arm() {
	r.mu.Lock()
	r.armed = true
	r.mu.Unlock()
}

func (r *pausingUncertainDeleteRepo) WriteTenant(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, fn func(tenantstore.Writer) error) error {
	r.mu.Lock()
	armed := r.armed
	r.mu.Unlock()
	if armed && r.onWrite != nil {
		r.onWrite()
	}
	return r.Repository.WriteTenant(ctx, org, workload, fn)
}

type pauseBeforeRunEventCommandRepo struct {
	*postgres.Repository
	once   sync.Once
	paused chan struct{}
	resume chan struct{}
}

func (r *pauseBeforeRunEventCommandRepo) WriteRunnerEventCommand(ctx context.Context, org tracker.OrganizationID, credentialID, runnerID string, command eventstore.RunCommand, write func(context.Context, tenantstore.Writer) error) error {
	r.once.Do(func() {
		close(r.paused)
		<-r.resume
	})
	return r.Repository.WriteRunnerEventCommand(ctx, org, credentialID, runnerID, command, write)
}

func TestTwoServiceRetentionFencesLiveUploadBeforePublication(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		pauseMidDelete bool
	}{
		{name: "retention_completes_before_publication", pauseMidDelete: false},
		{name: "retention_fenced_mid_delete_before_publication", pauseMidDelete: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			objects := make(map[string][]byte)
			pauseDeleteArmed := false
			deleteStarted := make(chan struct{})
			allowDelete := make(chan struct{})
			var signalDelete, releaseDelete sync.Once
			if !tc.pauseMidDelete {
				releaseDelete.Do(func() { close(allowDelete) })
			}

			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "" {
					w.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code></Error>`)
					return
				}
				switch r.Method {
				case http.MethodPut:
					data, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, "read object", http.StatusBadRequest)
						return
					}
					mu.Lock()
					objects[r.URL.Path] = data
					mu.Unlock()
				case http.MethodDelete:
					mu.Lock()
					armed := pauseDeleteArmed
					mu.Unlock()
					if tc.pauseMidDelete && armed {
						pausedHere := false
						signalDelete.Do(func() {
							pausedHere = true
							close(deleteStarted)
						})
						if pausedHere {
							<-allowDelete
						}
					}
					mu.Lock()
					delete(objects, r.URL.Path)
					mu.Unlock()
				case http.MethodGet, http.MethodHead:
					mu.Lock()
					data, ok := objects[r.URL.Path]
					mu.Unlock()
					if !ok {
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
						return
					}
					w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
					if r.Method == http.MethodGet {
						_, _ = w.Write(data)
					}
				default:
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { releaseDelete.Do(func() { close(allowDelete) }) })
			storage, err := attachment.NewStorage(t.Context(), attachment.Config{
				Endpoint: server.URL, Region: "test", Bucket: "private",
				AccessKeyID: "fixture-access", SecretAccessKey: "fixture-secret",
			}, server.Client().Transport)
			if err != nil {
				t.Fatal(err)
			}
			runDetails := s3RunDetails{ArchiveContents: attachment.ArchiveContents{Storage: storage.(attachment.ArchiveStorage)}}
			f := claimedAttemptDiffFixture(t, false, Config{RunDetails: runDetails})
			f.start(t)

			mu.Lock()
			blobsBefore := len(objects)
			mu.Unlock()

			baseRepo := f.service.config.TenantRepository.(*postgres.Repository)
			secondService := &Service{
				config: Config{
					TenantRepository: baseRepo,
					RunDetails:       runDetails,
					Clock:            f.service.config.Clock,
				},
				localOrganization: string(f.project.OrganizationID),
			}

			paused := make(chan struct{})
			resume := make(chan struct{})
			var releaseResume sync.Once
			t.Cleanup(func() { releaseResume.Do(func() { close(resume) }) })
			f.service.config.TenantRepository = &pauseBeforeRunEventCommandRepo{
				Repository: baseRepo,
				paused:     paused,
				resume:     resume,
			}
			t.Cleanup(func() { f.service.config.TenantRepository = baseRepo })

			event := pendingRunEvent(f, "two-service-"+tc.name)
			reqDone := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				reqDone <- performHubAPIRequest(t, f.service, http.MethodPost, pendingEventPath(f), f.worker, event)
			}()

			select {
			case <-paused:
			case rec := <-reqDone:
				t.Fatalf("request finished before pausing after PUT: status=%d body=%s", rec.Code, rec.Body.String())
			}

			mu.Lock()
			pauseDeleteArmed = true
			mu.Unlock()

			retentionDone := make(chan error, 1)
			go func() {
				retentionDone <- secondService.expireNativeRecords(t.Context(), f.service.config.Clock().UTC())
			}()

			if tc.pauseMidDelete {
				select {
				case <-deleteStarted:
				case err := <-retentionDone:
					t.Fatalf("retention finished before S3 delete started: err=%v", err)
				}
			} else {
				if err := <-retentionDone; err != nil {
					t.Fatalf("second service expireNativeRecords: %v", err)
				}
			}

			releaseResume.Do(func() { close(resume) })
			rec := <-reqDone
			if tc.pauseMidDelete {
				releaseDelete.Do(func() { close(allowDelete) })
				if err := <-retentionDone; err != nil {
					t.Fatalf("second service expireNativeRecords: %v", err)
				}
			}
			f.service.config.TenantRepository = baseRepo

			requireNativeStatus(t, rec, http.StatusServiceUnavailable)

			if got := readPublishedAttempt(t, f); got.Sequence != 1 {
				t.Fatalf("expected fenced publication to roll back, got sequence=%d outcome=%q", got.Sequence, got.Outcome)
			}

			var durableRemaining []attachment.ArchiveReference
			if err := baseRepo.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Background, func(r tenantstore.Reader) error {
				var err error
				durableRemaining, err = r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if len(durableRemaining) != 0 {
				t.Fatalf("expected zero remaining hub_uncertain_content_objects rows, got %v", durableRemaining)
			}

			mu.Lock()
			blobsAfterFence := len(objects)
			mu.Unlock()
			if blobsAfterFence != blobsBefore {
				t.Fatalf("expected zero orphaned blobs after fenced publication, got %d want %d", blobsAfterFence, blobsBefore)
			}

			retryRec := performHubAPIRequest(t, f.service, http.MethodPost, pendingEventPath(f), f.worker, event)
			requireNativeStatus(t, retryRec, http.StatusOK)
			if got := readPublishedAttempt(t, f); got.Sequence != 2 || got.Outcome != "succeeded" {
				t.Fatalf("expected retried publication to commit readable attempt, got sequence=%d outcome=%q", got.Sequence, got.Outcome)
			}
			if err := baseRepo.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Background, func(r tenantstore.Reader) error {
				var err error
				durableRemaining, err = r.(uncertainContentReader).ListUncertainContentObjects(t.Context(), "", attachment.ReferenceBatchSize)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if len(durableRemaining) != 0 {
				t.Fatalf("expected zero remaining hub_uncertain_content_objects rows after retry, got %v", durableRemaining)
			}
		})
	}
}
