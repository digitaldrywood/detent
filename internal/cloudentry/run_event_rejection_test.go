package cloudentry

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/failureattribution"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/attachmentstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/usagecost"
)

type hostedRunEventDetailProxy struct {
	mu       sync.RWMutex
	store    *tenantDetailStore
	fallback tenantDetailFixture
}

func (p *hostedRunEventDetailProxy) set(store tenantDetailStore) {
	p.mu.Lock()
	p.store = &store
	p.mu.Unlock()
}

func (p *hostedRunEventDetailProxy) current() *tenantDetailStore {
	p.mu.RLock()
	store := p.store
	p.mu.RUnlock()
	return store
}

func (p *hostedRunEventDetailProxy) StoreDetail(ctx context.Context, organization string, data []byte) (attachment.ArchiveReference, error) {
	if store := p.current(); store != nil {
		return store.StoreDetail(ctx, organization, data)
	}
	return p.fallback.StoreDetail(ctx, organization, data)
}

func (p *hostedRunEventDetailProxy) PublishContentReference(ctx context.Context, organization string, ref attachment.ArchiveReference, content []byte) error {
	if store := p.current(); store != nil {
		return store.PublishContentReference(ctx, organization, ref, content)
	}
	_, err := p.fallback.StoreDetail(ctx, organization, content)
	return err
}

func (p *hostedRunEventDetailProxy) DeleteContent(ctx context.Context, organization string, ref attachment.ArchiveReference) error {
	if store := p.current(); store != nil {
		return store.DeleteContent(ctx, organization, ref)
	}
	return attachment.ErrInvalid
}

func (p *hostedRunEventDetailProxy) DeleteContentIfPresent(ctx context.Context, organization string, ref attachment.ArchiveReference) (bool, error) {
	if store := p.current(); store != nil {
		return store.DeleteContentIfPresent(ctx, organization, ref)
	}
	return false, attachment.ErrInvalid
}

func (p *hostedRunEventDetailProxy) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if store := p.current(); store != nil {
		raw, err := store.ReadDetail(ctx, organization, ref)
		if err == nil {
			return raw, nil
		}
		if fallback, fbErr := p.fallback.ReadDetail(ctx, organization, ref); fbErr == nil {
			return fallback, nil
		}
		return nil, err
	}
	return p.fallback.ReadDetail(ctx, organization, ref)
}

func (p *hostedRunEventDetailProxy) ReadDetails(ctx context.Context, organization string, refs []attachment.ArchiveReference) ([]attachment.DetailReadResult, error) {
	if store := p.current(); store != nil {
		return store.ReadDetails(ctx, organization, refs)
	}
	return attachment.ReadDetailBatch(ctx, organization, refs, p.fallback.ReadDetail)
}

func (p *hostedRunEventDetailProxy) ReadCanonicalDetail(ctx context.Context, organization, project, key string) ([]byte, error) {
	if store := p.current(); store != nil {
		return store.ReadCanonicalDetail(ctx, organization, project, key)
	}
	return nil, attachment.ErrInvalid
}

type hostedRunAccountingSnapshot struct {
	archiveObjects      int64
	archiveObjectOwners int64
	archiveUsageBytes   int64
	collaborationBytes  int64
	commands            int64
	events              int64
	attemptSequence     int64
	costRevisions       int64
}

type hostedRunEventRequestTagKey struct{}

func TestHostedRunEventPostPrepareRejectionsReclaimStorage(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name               string
		wantStatus         int
		wantCode           string
		withUsage          bool
		withCompletion     bool
		useObserved        bool
		independentFailure bool
		expectWinning      bool
	}{
		{name: "lease release after hydration", wantStatus: http.StatusConflict},
		{name: "authority revoked after hydration", wantStatus: http.StatusForbidden},
		{name: "stored usage conflict after hydration", wantStatus: http.StatusConflict, wantCode: "idempotency_conflict", withUsage: true, expectWinning: true},
		{name: "allowance exhaustion after hydration", wantStatus: http.StatusTooManyRequests, useObserved: true},
		{name: "commit failure after hydration", wantStatus: http.StatusInternalServerError, wantCode: "native_operation_failed"},
		{name: "independent repair commit failure after hydration", wantStatus: http.StatusInternalServerError, wantCode: "native_operation_failed", independentFailure: true},
		{name: "completion comment commit failure after hydration", wantStatus: http.StatusInternalServerError, wantCode: "native_operation_failed", withCompletion: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			proxy := &hostedRunEventDetailProxy{fallback: tenantDetailFixture{ConversationArchive: &conversationArchiveFixture{}}}
			var alphaDB *sql.DB
			f := newEntryFixtureOn(t, nil, slog.New(slog.DiscardHandler), nil, func(cfg *hubserver.Config) {
				if cfg.Hosted != nil && cfg.Hosted.OrganizationID == "org_alpha" {
					alphaDB = configurePostgresTenant(t, cfg)
					*cfg = hubfixture.WithoutBackgroundMaintenance(*cfg)
					cfg.WebhookMaintenanceInterval = time.Hour
					cfg.RunDetails = proxy
				}
			})
			if err := f.service.closeAllocator(); err != nil {
				t.Fatal(err)
			}
			tenant := f.fixtures["org_alpha"]
			tenant.Database = alphaDB
			org := tracker.OrganizationID(tenant.ID)
			organization, err := f.service.readyOrganization(t.Context(), tenant.ID)
			if err != nil {
				t.Fatal(err)
			}
			migrations, err := postgres.MigrationFiles()
			if err != nil {
				t.Fatal(err)
			}
			repo, err := postgres.Open(t.Context(), *tenant.Config.Postgres, migrations)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := repo.Close(); err != nil {
					t.Error(err)
				}
			})

			store := newSpacesFixture(t, false)
			var hookMu sync.Mutex
			triggered := false
			puts := 0
			var rejectedPutKeys []string
			backgroundPutKeys := map[string]struct{}{}
			var hookErr error
			var winningUsageKey string
			var onFirstPut func(path string, body []byte) error
			setOnFirstPut := func(fn func(path string, body []byte) error) {
				hookMu.Lock()
				onFirstPut = fn
				hookMu.Unlock()
			}
			transport := runtimeTransport(func(req *http.Request) (*http.Response, error) {
				var bodyCopy []byte
				if req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/blobs/sha256/") {
					key := strings.TrimPrefix(req.URL.Path, "/private/")
					tag, _ := req.Context().Value(hostedRunEventRequestTagKey{}).(string)
					if tag == "" {
						hookMu.Lock()
						backgroundPutKeys[key] = struct{}{}
						hookMu.Unlock()
					}
					var err error
					bodyCopy, err = io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					req.Body = io.NopCloser(bytes.NewReader(bodyCopy))
				}
				resp, err := store.Transport.RoundTrip(req)
				if err != nil {
					return resp, err
				}
				if req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/blobs/sha256/") {
					key := strings.TrimPrefix(req.URL.Path, "/private/")
					tag, _ := req.Context().Value(hostedRunEventRequestTagKey{}).(string)
					isRejectedRequest := tag == "rejected-run-event"
					hookMu.Lock()
					if isRejectedRequest {
						puts++
						rejectedPutKeys = append(rejectedPutKeys, key)
					}
					fire := isRejectedRequest && !triggered && onFirstPut != nil
					if fire {
						triggered = true
					}
					fn := onFirstPut
					hookMu.Unlock()
					if fire {
						if err := fn(req.URL.Path, bodyCopy); err != nil {
							hookMu.Lock()
							hookErr = errors.Join(hookErr, err)
							hookMu.Unlock()
						}
					}
				}
				return resp, nil
			})
			cfg := store.Config()
			cfg.Endpoint = "https://objects.example.test"
			storage, err := attachment.NewStorage(t.Context(), cfg, transport)
			if err != nil {
				t.Fatal(err)
			}
			f.service.attachments = storage
			f.service.config.Attachments = &cfg
			owner := tenantDetailStore{service: f.service, allocation: organization}
			proxy.set(owner)

			leased := hubfixture.SeedLeasedRunnersThrough(t, &hubfixture.Hub{Service: tenant.Service, Config: tenant.Config, Admin: tenant.Database, Repository: repo, Primary: org}, org, f.service.Handler())
			lease := leased.Leases[0]
			workerToken := leased.Tokens[0]
			eventPath := "/api/v2/organizations/" + tenant.ID + "/projects/prj_runner/work-items/" + string(lease.WorkItemID) + "/events"

			postEvent := func(tag string, event tracker.NativeRunEvent) *httptest.ResponseRecorder {
				t.Helper()
				ctx := context.WithValue(t.Context(), hostedRunEventRequestTagKey{}, tag)
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, eventPath, jsonBody(t, event))
				req.Header.Set("Authorization", "Bearer "+workerToken)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				f.service.Handler().ServeHTTP(rec, req)
				return rec
			}

			attemptID := leased.Data[0].AttemptID

			readSnapshot := func() hostedRunAccountingSnapshot {
				t.Helper()
				var snap hostedRunAccountingSnapshot
				if err := tenant.Database.QueryRowContext(t.Context(), `SELECT
					(SELECT count(*) FROM archive_objects WHERE organization_id=$1),
					(SELECT count(*) FROM archive_object_owners WHERE organization_id=$1),
					COALESCE((SELECT compressed_bytes FROM archive_usage_counters WHERE organization_id=$1), 0),
					COALESCE((SELECT value FROM hosted_usage_counters WHERE organization_id=$1 AND name='collaboration_bytes'), 0),
					(SELECT count(*) FROM native_commands WHERE organization_id=$1),
					(SELECT count(*) FROM collaboration_events WHERE organization_id=$1 AND project_id='prj_runner' AND work_item_id=$2),
					COALESCE((SELECT sequence FROM native_attempts WHERE organization_id=$1 AND id=$3), 0),
					(SELECT count(*) FROM cost_observation_revisions WHERE organization_id=$1)`,
					org, lease.WorkItemID, attemptID).Scan(
					&snap.archiveObjects, &snap.archiveObjectOwners, &snap.archiveUsageBytes,
					&snap.collaborationBytes, &snap.commands, &snap.events,
					&snap.attemptSequence, &snap.costRevisions,
				); err != nil {
					t.Fatal(err)
				}
				return snap
			}

			s3BlobKeys := func() []string {
				t.Helper()
				prefix := "orgs/" + tenant.ID + "/blobs/sha256/"
				store.Mu.Lock()
				defer store.Mu.Unlock()
				keys := make([]string, 0, len(store.Objects))
				for key := range store.Objects {
					if strings.HasPrefix(key, prefix) {
						keys = append(keys, key)
					}
				}
				slices.Sort(keys)
				return keys
			}

			if tc.independentFailure {
				if _, err := tenant.Database.ExecContext(t.Context(), `UPDATE issues SET doctor_identity_revision = revision WHERE organization_id = $1 AND project_id = 'prj_runner'`, org); err != nil {
					t.Fatal(err)
				}
				if err := repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
					return w.PutWorkItemFacts(t.Context(), claimstore.WorkItemFacts{OrganizationID: org, ProjectID: "prj_runner", WorkItemID: lease.WorkItemID})
				}); err != nil {
					t.Fatal(err)
				}
				headSHA := strings.Repeat("b", 40)
				checkpointData := leased.Data[0]
				checkpointData.Sequence = 2
				checkpointData.Outcome = ""
				checkpointData.Handoff = &tracker.NativeCheckpoint{
					Resume:         "fresh_checkout",
					Availability:   "available",
					Storage:        "local_only",
					WorktreeState:  "clean",
					HeadSHA:        headSHA,
					ExternalEffect: "none",
					EffectState:    "none",
				}
				checkpointEvent := tracker.NativeRunEvent{
					Mutation:      tracker.Mutation{IdempotencyKey: "hosted-checkpoint"},
					Type:          "run.checkpointed",
					SchemaVersion: 1,
					OccurredAt:    time.Now().UTC().Truncate(time.Microsecond),
					Data:          checkpointData,
				}
				hubfixture.RequireStatus(t, postEvent("seed-checkpoint", checkpointEvent), http.StatusOK)
			}

			countUnreferencedArchives := func() int64 {
				t.Helper()
				var count int64
				if err := tenant.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM archive_objects a WHERE a.organization_id=$1
					AND NOT EXISTS(SELECT 1 FROM archive_object_owners o WHERE o.organization_id=a.organization_id AND o.archive_id=a.id)
					AND NOT EXISTS(SELECT 1 FROM collaboration_events e WHERE e.organization_id=a.organization_id AND e.payload_object_key=a.object_key)
					AND NOT EXISTS(SELECT 1 FROM native_attempts n WHERE n.organization_id=a.organization_id AND a.object_key IN (n.payload_object_key, n.checkpoint_object_key, n.artifacts_object_key))
					AND NOT EXISTS(SELECT 1 FROM native_commands c WHERE c.organization_id=a.organization_id AND c.payload_object_key=a.object_key)
					AND NOT EXISTS(SELECT 1 FROM cost_observation_revisions r WHERE r.organization_id=a.organization_id AND r.object_key=a.object_key)`, org).Scan(&count); err != nil {
					t.Fatal(err)
				}
				return count
			}

			if tc.withCompletion {
				var uploaderID string
				if err := tenant.Database.QueryRowContext(t.Context(), `SELECT id FROM api_tokens WHERE organization_id=$1 AND token_hash=$2`, org, apikey.HashToken(workerToken)).Scan(&uploaderID); err != nil {
					t.Fatal(err)
				}
				if err := repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
					return w.CreateAttachment(t.Context(), attachmentstore.Record{
						OrganizationID: org,
						Metadata: attachment.Metadata{
							ID:          "att_0123456789abcdef0123456789abcdef",
							ProjectID:   "prj_runner",
							WorkItemID:  string(lease.WorkItemID),
							Uploader:    uploaderID,
							Name:        "evidence.txt",
							ContentType: "text/plain",
							Size:        4,
							SHA256:      strings.Repeat("d", 64),
							CreatedAt:   time.Now().UTC().Truncate(time.Microsecond),
						},
						EvidenceAttemptID: attemptID,
						EvidenceCaption:   "Evidence",
						Kind:              "attachment",
						Retention:         "project",
					})
				}); err != nil {
					t.Fatal(err)
				}
			}

			before := readSnapshot()
			beforeUnreferencedArchives := countUnreferencedArchives()
			beforeKeys := s3BlobKeys()
			if len(beforeKeys) == 0 {
				t.Fatal("run.started uploaded no hosted S3 objects")
			}

			now := time.Now().UTC().Truncate(time.Microsecond)
			eventData := leased.Data[0]
			eventData.Sequence = 2
			if tc.independentFailure {
				eventData.Sequence = 3
			}
			eventData.Outcome = "succeeded"
			event := tracker.NativeRunEvent{
				Mutation:      tracker.Mutation{IdempotencyKey: "hosted-rejected"},
				Type:          "run.finished",
				SchemaVersion: 1,
				OccurredAt:    now,
				Data:          eventData,
			}
			if tc.useObserved {
				event.Type = "run.observed"
				event.Data.Outcome = ""
				event.Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "implementation", HeartbeatAt: now}
			}
			if tc.independentFailure {
				baseSHA := strings.Repeat("a", 40)
				headSHA := strings.Repeat("b", 40)
				diagnostic := "source.go:4:2: invalid input"
				base := failureattribution.Observation{Command: "check-input", HeadSHA: baseSHA, ExitCode: 1, Output: diagnostic, Complete: true}
				normalized := &gate.ValidatorResult{
					BaseSHA:  baseSHA,
					HeadSHA:  headSHA,
					Verdict:  gate.ValidatorVerdictRework,
					Findings: []gate.Finding{{Severity: "p1", Body: diagnostic, CheckCommand: base.Command, CheckDiagnostic: diagnostic}},
					Commands: []gate.CommandResult{{
						Command:          base.Command,
						ReceiptID:        "timing_0123456789abcdef0123456789abcdef",
						Stage:            gate.StageSourceFinalization,
						HeadSHA:          headSHA,
						TreeSHA:          strings.Repeat("c", 40),
						ExitCode:         1,
						StartedAt:        now.Add(-time.Second),
						FinishedAt:       now,
						DurationNS:       int64(time.Second),
						Output:           diagnostic,
						BaseReproduction: &base,
					}},
				}
				gate.NormalizeAttribution(normalized)
				cmd := normalized.Commands[0]
				event.Data.Outcome = "failed"
				event.Data.Runtime = &tracker.NativeRuntimeObservation{
					Phase:       "completed",
					HeartbeatAt: now,
					Validation:  &cmd,
				}
			}
			if tc.withUsage {
				event.Data.Usage = []tracker.NativeUsage{{
					Provider: "openai",
					Model:    "example-model",
					Input:    10,
					Revision: 1,
					From:     now.Add(-time.Second),
					To:       now,
				}}
			}
			if tc.withCompletion {
				event.Data.CompletionBody = "completion evidence body"
			}

			switch tc.name {
			case "lease release after hydration":
				setOnFirstPut(func(string, []byte) error {
					return repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
						_, err := w.Release(t.Context(), leasestore.Fence{LeaseID: string(lease.ID), FencingToken: int64(lease.FencingToken)}, "post-prepare release")
						return err
					})
				})
			case "authority revoked after hydration":
				tokenHash := apikey.HashToken(workerToken)
				var tokenID string
				if err := tenant.Database.QueryRowContext(t.Context(), `SELECT id FROM api_tokens WHERE organization_id=$1 AND token_hash=$2`, org, tokenHash).Scan(&tokenID); err != nil {
					t.Fatal(err)
				}
				setOnFirstPut(func(string, []byte) error {
					return repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
						return w.RevokeAccessCredential(t.Context(), tokenID, time.Now().UTC())
					})
				})
			case "stored usage conflict after hydration":
				setOnFirstPut(func(_ string, compressed []byte) error {
					reader, err := gzip.NewReader(bytes.NewReader(compressed))
					if err != nil {
						return err
					}
					raw, readErr := io.ReadAll(reader)
					if err := errors.Join(readErr, reader.Close()); err != nil {
						return err
					}
					var observation usagecost.Observation
					if err := json.Unmarshal(raw, &observation); err != nil || observation.SourceID == "" {
						return nil
					}
					observation.Input++
					conflicting, err := json.Marshal(observation)
					if err != nil {
						return err
					}
					winningRef, err := owner.StoreDetail(context.WithValue(t.Context(), hostedRunEventRequestTagKey{}, "winning-usage"), tenant.ID, conflicting)
					if err != nil {
						return err
					}
					winningUsageKey = winningRef.Key
					return repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
						_, err := w.RecordBillingCosts(t.Context(), []billingstore.CostObservation{{
							OrganizationID: org,
							ProjectID:      "prj_runner",
							Observation:    observation,
							Reference:      billingstore.AuditReferenceFromArchive(winningRef),
							ReceivedAt:     now,
						}})
						return err
					})
				})
			case "allowance exhaustion after hydration":
				generous := billingstore.PlanReference{ID: "hosted-allowance-race", Version: 1}
				tight := billingstore.PlanReference{ID: "hosted-allowance-race", Version: 2}
				if err := repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
					if err := w.CreateBillingPlan(t.Context(), billingstore.Plan{
						OrganizationID: org, PlanReference: generous, Name: "Generous",
						Features:   []string{"collaboration"},
						Allowances: map[string]int64{"collaboration_bytes": before.collaborationBytes + 100000},
					}); err != nil {
						return err
					}
					if err := w.CreateBillingPlan(t.Context(), billingstore.Plan{
						OrganizationID: org, PlanReference: tight, Name: "Tight",
						Features:   []string{"collaboration"},
						Allowances: map[string]int64{"collaboration_bytes": before.collaborationBytes + 1},
					}); err != nil {
						return err
					}
					assignment, err := w.BillingAssignment(t.Context())
					if err != nil && !errors.Is(err, corestore.ErrNotFound) {
						return err
					}
					return w.SetBillingAssignment(t.Context(), billingstore.Assignment{OrganizationID: org, Base: generous}, assignment.Revision)
				}); err != nil {
					t.Fatal(err)
				}
				setOnFirstPut(func(string, []byte) error {
					return repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
						assignment, err := w.BillingAssignment(t.Context())
						if err != nil {
							return err
						}
						return w.SetBillingAssignment(t.Context(), billingstore.Assignment{OrganizationID: org, Base: tight}, assignment.Revision)
					})
				})
			case "commit failure after hydration", "independent repair commit failure after hydration", "completion comment commit failure after hydration":
				for _, stmt := range []string{
					`CREATE FUNCTION hosted_run_event_commit_failure() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN IF NEW.organization_id=TG_ARGV[0] THEN RAISE EXCEPTION 'hosted run event commit failure'; END IF; RETURN NEW; END$$`,
					fmt.Sprintf(`CREATE CONSTRAINT TRIGGER hosted_run_event_commit_failure AFTER INSERT ON native_commands DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION hosted_run_event_commit_failure('%s')`, strings.ReplaceAll(tenant.ID, "'", "''")),
				} {
					if _, err := tenant.Database.ExecContext(t.Context(), stmt); err != nil {
						t.Fatal(err)
					}
				}
			}

			hookMu.Lock()
			beforePuts := puts
			hookMu.Unlock()

			response := postEvent("rejected-run-event", event)

			hookMu.Lock()
			afterPuts := puts
			injectedErr := hookErr
			capturedPuts := slices.Clone(rejectedPutKeys)
			hookMu.Unlock()
			if injectedErr != nil {
				t.Fatalf("post-prepare hook failed: %v", injectedErr)
			}
			if tc.wantCode != "" {
				hubfixture.RequireCode(t, response, tc.wantStatus, tc.wantCode)
			} else {
				hubfixture.RequireStatus(t, response, tc.wantStatus)
			}
			if afterPuts <= beforePuts {
				t.Fatalf("expected post-prepare S3 uploads before rejection: before=%d after=%d", beforePuts, afterPuts)
			}

			after := readSnapshot()
			expectedSnapshot := before
			if tc.expectWinning {
				if winningUsageKey == "" {
					t.Fatal("winning conflicting usage observation was not committed")
				}
				expectedSnapshot.costRevisions = before.costRevisions + 1
			}
			if after != expectedSnapshot {
				t.Fatalf("hosted accounting changed on rejected run event: got=%+v want=%+v", after, expectedSnapshot)
			}

			unreferencedArchives := countUnreferencedArchives()
			if unreferencedArchives != beforeUnreferencedArchives {
				t.Fatalf("rejected run event left unreferenced registered archive_objects: before=%d after=%d", beforeUnreferencedArchives, unreferencedArchives)
			}

			losingKeys := make([]string, 0, len(capturedPuts))
			for _, key := range capturedPuts {
				if key == winningUsageKey || slices.Contains(beforeKeys, key) || slices.Contains(losingKeys, key) {
					continue
				}
				losingKeys = append(losingKeys, key)
			}
			if len(losingKeys) == 0 {
				t.Fatalf("expected new S3 keys uploaded before rejection: captured=%v", capturedPuts)
			}
			if tc.independentFailure && len(losingKeys) < 4 {
				t.Fatalf("expected independent repair version/event S3 uploads before deferred commit failure: losingKeys=%v", losingKeys)
			}
			if tc.withCompletion && len(losingKeys) < 6 {
				t.Fatalf("expected completion comment body/version/event S3 uploads before deferred commit failure: losingKeys=%v", losingKeys)
			}

			afterKeys := s3BlobKeys()
			hookMu.Lock()
			nonRequestKeys := make(map[string]struct{}, len(backgroundPutKeys))
			for k := range backgroundPutKeys {
				nonRequestKeys[k] = struct{}{}
			}
			hookMu.Unlock()
			for _, key := range losingKeys {
				if slices.Contains(afterKeys, key) {
					t.Fatalf("rejected run event left unreferenced S3 object %s without waiting for OrphanTTL", key)
				}
			}
			if tc.expectWinning && !slices.Contains(afterKeys, winningUsageKey) {
				t.Fatalf("rejected run event deleted committed winning usage object %s", winningUsageKey)
			}
			requestAttributedKeys := make([]string, 0, len(afterKeys))
			for _, key := range afterKeys {
				if _, concurrentFixture := nonRequestKeys[key]; concurrentFixture {
					continue
				}
				requestAttributedKeys = append(requestAttributedKeys, key)
			}
			if len(requestAttributedKeys) > 0 {
				var referenced []bool
				if err := repo.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
					var err error
					referenced, err = r.ReferencedAttachmentObjects(t.Context(), requestAttributedKeys)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				for i, ok := range referenced {
					if !ok {
						t.Fatalf("unreferenced S3 object %s survived rejected run event", requestAttributedKeys[i])
					}
				}
			}
			var uncertainCount int64
			if err := tenant.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM hub_uncertain_content_objects WHERE organization_id=$1`, org).Scan(&uncertainCount); err != nil {
				t.Fatal(err)
			}
			if uncertainCount != 0 {
				t.Fatalf("rejected run event left %d hub_uncertain_content_objects rows", uncertainCount)
			}
		})
	}
}

func TestHostedRunEventDuplicateAfterUploadReclaimsUnusedUsageAndCompletion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		failUsageDelete bool
	}{
		{name: "reclaims_unused_usage_and_completion_blobs"},
		{name: "retains_recovery_row_when_duplicate_usage_delete_fails", failUsageDelete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			proxy := &hostedRunEventDetailProxy{fallback: tenantDetailFixture{ConversationArchive: &conversationArchiveFixture{}}}
			var alphaDB *sql.DB
			f := newEntryFixtureOn(t, nil, slog.New(slog.DiscardHandler), nil, func(cfg *hubserver.Config) {
				if cfg.Hosted != nil && cfg.Hosted.OrganizationID == "org_alpha" {
					alphaDB = configurePostgresTenant(t, cfg)
					*cfg = hubfixture.WithoutBackgroundMaintenance(*cfg)
					cfg.WebhookMaintenanceInterval = time.Hour
					cfg.RunDetails = proxy
				}
			})
			if err := f.service.closeAllocator(); err != nil {
				t.Fatal(err)
			}
			tenant := f.fixtures["org_alpha"]
			tenant.Database = alphaDB
			org := tracker.OrganizationID(tenant.ID)
			organization, err := f.service.readyOrganization(t.Context(), tenant.ID)
			if err != nil {
				t.Fatal(err)
			}
			migrations, err := postgres.MigrationFiles()
			if err != nil {
				t.Fatal(err)
			}
			repo, err := postgres.Open(t.Context(), *tenant.Config.Postgres, migrations)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := repo.Close(); err != nil {
					t.Error(err)
				}
			})

			store := newSpacesFixture(t, false)
			var hookMu sync.Mutex
			triggered := false
			var duplicatePutKeys []string
			var duplicateUsageKey string
			var onFirstPut func() error
			transport := runtimeTransport(func(req *http.Request) (*http.Response, error) {
				if tc.failUsageDelete && req.Method == http.MethodDelete {
					key := strings.TrimPrefix(req.URL.Path, "/private/")
					hookMu.Lock()
					fail := duplicateUsageKey != "" && key == duplicateUsageKey
					hookMu.Unlock()
					if fail {
						return &http.Response{
							StatusCode: http.StatusInternalServerError,
							Body:       io.NopCloser(strings.NewReader("injected delete failure")),
							Header:     make(http.Header),
						}, nil
					}
				}
				var bodyCopy []byte
				if req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/blobs/sha256/") {
					var err error
					bodyCopy, err = io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					req.Body = io.NopCloser(bytes.NewReader(bodyCopy))
				}
				resp, err := store.Transport.RoundTrip(req)
				if err != nil {
					return resp, err
				}
				if req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/blobs/sha256/") {
					key := strings.TrimPrefix(req.URL.Path, "/private/")
					tag, _ := req.Context().Value(hostedRunEventRequestTagKey{}).(string)
					if tag == "duplicate-after-upload" {
						isUsage := false
						if reader, gzErr := gzip.NewReader(bytes.NewReader(bodyCopy)); gzErr == nil {
							if raw, readErr := io.ReadAll(reader); readErr == nil {
								var obs usagecost.Observation
								if json.Unmarshal(raw, &obs) == nil && obs.SourceID != "" {
									isUsage = true
								}
							}
							_ = reader.Close()
						}
						hookMu.Lock()
						duplicatePutKeys = append(duplicatePutKeys, key)
						if isUsage && duplicateUsageKey == "" {
							duplicateUsageKey = key
						}
						fire := !triggered && onFirstPut != nil
						if fire {
							triggered = true
						}
						fn := onFirstPut
						hookMu.Unlock()
						if fire {
							if err := fn(); err != nil {
								t.Errorf("competing winner post failed: %v", err)
							}
						}
					}
				}
				return resp, nil
			})
			cfg := store.Config()
			cfg.Endpoint = "https://objects.example.test"
			storage, err := attachment.NewStorage(t.Context(), cfg, transport)
			if err != nil {
				t.Fatal(err)
			}
			f.service.attachments = storage
			f.service.config.Attachments = &cfg
			proxy.set(tenantDetailStore{service: f.service, allocation: organization})

			leased := hubfixture.SeedLeasedRunnersThrough(t, &hubfixture.Hub{Service: tenant.Service, Config: tenant.Config, Admin: tenant.Database, Repository: repo, Primary: org}, org, f.service.Handler())
			lease := leased.Leases[0]
			workerToken := leased.Tokens[0]
			attemptID := leased.Data[0].AttemptID
			eventPath := "/api/v2/organizations/" + tenant.ID + "/projects/prj_runner/work-items/" + string(lease.WorkItemID) + "/events"

			var uploaderID string
			if err := tenant.Database.QueryRowContext(t.Context(), `SELECT id FROM api_tokens WHERE organization_id=$1 AND token_hash=$2`, org, apikey.HashToken(workerToken)).Scan(&uploaderID); err != nil {
				t.Fatal(err)
			}
			if err := repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				return w.CreateAttachment(t.Context(), attachmentstore.Record{
					OrganizationID: org,
					Metadata: attachment.Metadata{
						ID:          "att_0123456789abcdef0123456789abcdef",
						ProjectID:   "prj_runner",
						WorkItemID:  string(lease.WorkItemID),
						Uploader:    uploaderID,
						Name:        "evidence.txt",
						ContentType: "text/plain",
						Size:        4,
						SHA256:      strings.Repeat("e", 64),
						CreatedAt:   time.Now().UTC().Truncate(time.Microsecond),
					},
					EvidenceAttemptID: attemptID,
					EvidenceCaption:   "Evidence",
					Kind:              "attachment",
					Retention:         "project",
				})
			}); err != nil {
				t.Fatal(err)
			}

			postEvent := func(tag string, event tracker.NativeRunEvent) *httptest.ResponseRecorder {
				t.Helper()
				ctx := context.WithValue(t.Context(), hostedRunEventRequestTagKey{}, tag)
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, eventPath, jsonBody(t, event))
				req.Header.Set("Authorization", "Bearer "+workerToken)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				f.service.Handler().ServeHTTP(rec, req)
				return rec
			}

			now := time.Now().UTC().Truncate(time.Microsecond)
			baseData := leased.Data[0]
			baseData.Sequence = 2
			baseData.Outcome = "succeeded"
			baseData.CompletionBody = "duplicate completion evidence body"
			baseData.Usage = []tracker.NativeUsage{{
				Provider: "openai",
				Model:    "example-model",
				Input:    10,
				Revision: 1,
				From:     now.Add(-time.Second),
				To:       now,
			}}

			winner := tracker.NativeRunEvent{
				Mutation:      tracker.Mutation{IdempotencyKey: "hosted-duplicate-winner"},
				Type:          "run.finished",
				SchemaVersion: 1,
				OccurredAt:    now,
				Data:          baseData,
			}
			loser := winner
			loser.IdempotencyKey = "hosted-duplicate-loser"

			hookMu.Lock()
			onFirstPut = func() error {
				rec := postEvent("competing-winner", winner)
				if rec.Code != http.StatusOK {
					return fmt.Errorf("winner status=%d body=%s", rec.Code, rec.Body.String())
				}
				return nil
			}
			hookMu.Unlock()

			rec := postEvent("duplicate-after-upload", loser)
			hubfixture.RequireStatus(t, rec, http.StatusOK)

			hookMu.Lock()
			usageKey := duplicateUsageKey
			putKeys := slices.Clone(duplicatePutKeys)
			hookMu.Unlock()
			if usageKey == "" || len(putKeys) < 6 {
				t.Fatalf("expected duplicate request to upload usage + completion + attempt blobs before losing race: usageKey=%q puts=%v", usageKey, putKeys)
			}

			prefix := "orgs/" + tenant.ID + "/blobs/sha256/"
			store.Mu.Lock()
			afterKeys := make([]string, 0, len(store.Objects))
			for key := range store.Objects {
				if strings.HasPrefix(key, prefix) {
					afterKeys = append(afterKeys, key)
				}
			}
			store.Mu.Unlock()

			if tc.failUsageDelete {
				if !slices.Contains(afterKeys, usageKey) {
					t.Fatalf("expected injected delete failure to leave usage blob %s for retention", usageKey)
				}
				var retained int64
				if err := tenant.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM hub_uncertain_content_objects WHERE organization_id=$1 AND object_key=$2`, org, usageKey).Scan(&retained); err != nil {
					t.Fatal(err)
				}
				if retained != 1 {
					t.Fatalf("duplicate discovered after upload cleared hub_uncertain_content_objects recovery row for unreferenced usage blob %s (got %d rows)", usageKey, retained)
				}
				return
			}

			if slices.Contains(afterKeys, usageKey) {
				t.Fatalf("duplicate discovered after upload left unreferenced usage blob %s in S3", usageKey)
			}
			var referenced []bool
			if err := repo.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				referenced, err = r.ReferencedAttachmentObjects(t.Context(), afterKeys)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			for i, ok := range referenced {
				if !ok {
					t.Fatalf("unreferenced S3 object %s survived duplicate-after-upload run event", afterKeys[i])
				}
			}
			var uncertainCount int64
			if err := tenant.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM hub_uncertain_content_objects WHERE organization_id=$1`, org).Scan(&uncertainCount); err != nil {
				t.Fatal(err)
			}
			if uncertainCount != 0 {
				t.Fatalf("duplicate-after-upload left %d hub_uncertain_content_objects rows", uncertainCount)
			}
		})
	}
}

func TestHostedDeleteContentPreservesWinnerCommittedBeforeDelete(t *testing.T) {
	t.Parallel()
	proxy := &hostedRunEventDetailProxy{fallback: tenantDetailFixture{ConversationArchive: &conversationArchiveFixture{}}}
	f := newEntryFixtureOn(t, nil, slog.New(slog.DiscardHandler), nil, func(cfg *hubserver.Config) {
		if cfg.Hosted != nil && cfg.Hosted.OrganizationID == "org_alpha" {
			configurePostgresTenant(t, cfg)
			*cfg = hubfixture.WithoutBackgroundMaintenance(*cfg)
			cfg.WebhookMaintenanceInterval = time.Hour
			cfg.RunDetails = proxy
		}
	})
	if err := f.service.closeAllocator(); err != nil {
		t.Fatal(err)
	}
	tenant := f.fixtures["org_alpha"]
	org := tracker.OrganizationID(tenant.ID)
	organization, err := f.service.readyOrganization(t.Context(), tenant.ID)
	if err != nil {
		t.Fatal(err)
	}
	migrations, err := postgres.MigrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	repo, err := postgres.Open(t.Context(), *tenant.Config.Postgres, migrations)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := repo.Close(); err != nil {
			t.Error(err)
		}
	})

	store := newSpacesFixture(t, false)
	cfg := store.Config()
	cfg.Endpoint = "https://objects.example.test"
	storage, err := attachment.NewStorage(t.Context(), cfg, store.Transport)
	if err != nil {
		t.Fatal(err)
	}
	f.service.attachments = storage
	f.service.config.Attachments = &cfg
	owner := tenantDetailStore{service: f.service, allocation: organization}
	proxy.set(owner)

	now := time.Now().UTC().Truncate(time.Microsecond)
	observation := usagecost.Observation{
		SourceID:        "usage_winner_between_lookup_and_delete",
		Revision:        1,
		Provider:        "openai",
		ProviderAccount: "default",
		ResourceID:      "example-model",
		Bucket:          "tokens",
		Metric:          "input",
		Currency:        "USD",
		Model:           "example-model",
		Input:           42,
		From:            now.Add(-time.Second),
		To:              now,
	}
	raw, err := json.Marshal(observation)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := owner.StoreDetail(t.Context(), tenant.ID, raw)
	if err != nil {
		t.Fatal(err)
	}

	var referencedBefore []bool
	if err := repo.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		referencedBefore, err = r.ReferencedAttachmentObjects(t.Context(), []string{ref.Key})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(referencedBefore) != 1 || referencedBefore[0] {
		t.Fatalf("expected unreferenced before winner commit, got %v", referencedBefore)
	}

	if err := repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.RecordBillingCosts(t.Context(), []billingstore.CostObservation{{
			OrganizationID: org,
			ProjectID:      "prj_runner",
			Observation:    observation,
			Reference:      billingstore.AuditReferenceFromArchive(ref),
			ReceivedAt:     now,
		}})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	resolved, err := owner.DeleteContentIfPresent(t.Context(), tenant.ID, ref)
	if err != nil {
		t.Fatalf("DeleteContentIfPresent after winner commit: %v", err)
	}
	if !resolved {
		t.Fatal("expected DeleteContentIfPresent to report definite outcome for referenced winner")
	}

	got, err := owner.ReadDetail(t.Context(), tenant.ID, ref)
	if err != nil {
		t.Fatalf("ReadDetail after DeleteContentIfPresent: %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatalf("winner payload mismatch: got %q want %q", got, raw)
	}

	// Verify NoSuchKey returns (false, nil) until the delayed PUT actually lands,
	// then returns (true, nil) and reclaims the object once present.
	delayedPayload := []byte(`{"delayed":"hosted-put"}`)
	delayedRef, _, err := attachment.PrepareArchive(tenant.ID, 1, bytes.NewReader(delayedPayload))
	if err != nil {
		t.Fatal(err)
	}
	resolved, err = owner.DeleteContentIfPresent(t.Context(), tenant.ID, delayedRef)
	if err != nil {
		t.Fatalf("DeleteContentIfPresent before delayed PUT: %v", err)
	}
	if resolved {
		t.Fatal("expected DeleteContentIfPresent on absent key to return resolved=false")
	}
	if _, err := owner.StoreDetail(t.Context(), tenant.ID, delayedPayload); err != nil {
		t.Fatalf("StoreDetail delayed payload: %v", err)
	}
	resolved, err = owner.DeleteContentIfPresent(t.Context(), tenant.ID, delayedRef)
	if err != nil {
		t.Fatalf("DeleteContentIfPresent after delayed PUT: %v", err)
	}
	if !resolved {
		t.Fatal("expected DeleteContentIfPresent on present unreferenced key to return resolved=true")
	}
	if _, err := owner.ReadDetail(t.Context(), tenant.ID, delayedRef); !errors.Is(err, artifact.ErrMissing) {
		t.Fatalf("expected delayed payload to be deleted, got err=%v", err)
	}
}
