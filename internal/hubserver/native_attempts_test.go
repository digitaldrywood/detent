package hubserver

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/attachmentstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/issueorigin"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
	"github.com/digitaldrywood/detent/internal/workpad"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func claimNativeAttempt(t *testing.T, f nativeFixture, worker, hostname, session string, item tracker.NativeWorkItemID, policyIDs ...string) tracker.NativeLease {
	t.Helper()
	credential, status, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(worker), "", "")
	if err != nil || status != http.StatusOK || credential.Runner.MachineID == "" {
		t.Fatalf("attempt runner authentication status=%d: %v", status, err)
	}
	machineID := credential.Runner.MachineID
	report := map[string]any{"id": machineID, "hostname": hostname, "display_name": "Example runner", "version": "test", "capacity": 1, "backend_isolation": isolation.Report{"codex": {isolation.Sandbox, isolation.NativeTrusted}}}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/machines/register", worker, report), http.StatusOK)
	report["capacity_configuration"] = runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 1, ClientLimit: 1, RuntimeLimit: 1, Manageable: true, ObservedAt: f.service.config.Clock()}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/machines/"+string(machineID)+"/heartbeat", worker, report), http.StatusOK)
	policyID := hubTestPolicy().ID
	if len(policyIDs) > 0 {
		policyID = policyIDs[0]
	}
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", worker, tracker.NativeClaim{
		PolicyID: policyID, WorkItemID: item, MachineID: machineID, SessionID: session,
		TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability},
	})
	requireNativeStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	decodeHubResponse(t, response, &lease)
	return lease
}

func reportRunnerCapacity(t *testing.T, service *Service, projectBase, credential string, machine tracker.MachineID, displayName string, backends isolation.Report, capacity int) {
	t.Helper()
	requireNativeStatus(t, performHubAPIRequest(t, service, http.MethodPost, projectBase+"/machines/"+string(machine)+"/heartbeat", credential, map[string]any{
		"display_name": displayName, "capacity": capacity, "version": "test", "backend_isolation": backends,
		"capacity_configuration": runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: capacity, ClientLimit: capacity, RuntimeLimit: capacity, Manageable: true, ObservedAt: service.config.Clock()},
	}), http.StatusOK)
}

func nativeStartedEvent(lease tracker.NativeLease) tracker.NativeRunEvent {
	return tracker.NativeRunEvent{Mutation: tracker.Mutation{IdempotencyKey: "start"}, Type: "run.started", SchemaVersion: 1,
		Data: tracker.NativeRunData{Sequence: 1, Identity: &tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test-model"},
			LeaseID: lease.ID, FencingToken: lease.FencingToken, PolicyID: lease.PolicyID, RunID: hubapi.NewID("run"), AttemptID: hubapi.NewID("attempt")}}
}

func nativeTestCheckpoint() *tracker.NativeCheckpoint {
	return &tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "dirty", ExternalEffect: "none", EffectState: "none"}
}

func nativeAttemptTestDatabase(t *testing.T, f nativeFixture) *sql.DB {
	t.Helper()
	admin, ok := projectRecordDatabases.Load(f.service.config.TenantRepository)
	if !ok {
		t.Fatal("native attempt fixture has no isolated PostgreSQL database")
	}
	return admin.(*sql.DB)
}

func nativeAttemptListingPayload(t *testing.T, f nativeFixture, id string, raw []byte) {
	t.Helper()
	organization := f.project.OrganizationID
	ref, err := f.service.RunDetailStore().StoreDetail(t.Context(), string(organization), raw)
	if err != nil {
		t.Fatalf("store listing payload: %v", err)
	}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.RegisterArchiveObject(t.Context(), artifactstore.ArchiveObject{OrganizationID: organization, ID: hubapi.NewID("archive"), Reference: ref, CreatedAt: f.service.config.Clock().UTC()})
		return err
	}); err != nil {
		t.Fatalf("register listing payload: %v", err)
	}
	if _, err := nativeAttemptTestDatabase(t, f).ExecContext(t.Context(), "UPDATE native_attempts SET payload_object_key=$1 WHERE organization_id=$2 AND id=$3", ref.Key, organization, id); err != nil {
		t.Fatal(err)
	}
}

func nativeAttemptListingScope(t *testing.T, f nativeFixture) hubscope.NativeScope {
	t.Helper()
	credential, status, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(f.token), "", "")
	if err != nil || status != http.StatusOK {
		t.Fatalf("authenticate listing fixture: status=%d error=%v", status, err)
	}
	return hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: credential}
}

func nativeAttemptFixtureLease(t *testing.T, runner runnerFixture, issue tracker.NativeIssue, session string, duration ...time.Duration) tracker.NativeLease {
	t.Helper()
	ttl := time.Hour
	if len(duration) > 0 {
		ttl = duration[0]
	}
	f := runner.nativeFixture
	var issueID int64
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), issue.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		item, err := r.WorkItem(t.Context(), issue.ProjectID, issue.WorkItemID)
		issueID = item.ID
		return err
	}); err != nil {
		t.Fatalf("read attempt work item %s: %v", issue.WorkItemID, err)
	}
	cancellation, err := f.service.prepareExpiredNativeLeaseCancellation(t.Context(), hubscope.NativeScope{Organization: issue.OrganizationID, Project: issue.ProjectID}, issueID, true)
	if err != nil {
		t.Fatalf("prepare lost attempt cancellation: %v", err)
	}
	var claimed leasestore.Lease
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), issue.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		item, err := w.WorkItem(t.Context(), issue.ProjectID, issue.WorkItemID)
		if err != nil {
			return fmt.Errorf("read attempt work item %s: %w", issue.WorkItemID, err)
		}
		claimed, err = w.Claim(t.Context(), leasestore.Claim{IssueID: item.ID, ExpectedRevision: item.Revision, MachineID: string(runner.binding.MachineID), SessionID: session, LeaseID: hubapi.NewID("lease"), TTL: ttl, PreviousAttemptCancellation: cancellation.AttemptCancellation()})
		if err != nil {
			return fmt.Errorf("claim work item: %w", err)
		}
		now := f.service.config.Clock().UTC()
		if err := w.AssignRunnerLease(t.Context(), runnerstore.LeaseAssignment{OrganizationID: issue.OrganizationID, LeaseID: claimed.LeaseID, RunnerID: runner.binding.RunnerID, AssignedAt: now}); err != nil {
			return fmt.Errorf("assign attempt runner: %w", err)
		}
		if err := w.BindLeasePolicy(t.Context(), policystore.LeasePolicy{OrganizationID: issue.OrganizationID, ProjectID: issue.ProjectID, LeaseID: tracker.LeaseID(claimed.LeaseID), PolicyID: hubTestPolicy().ID, BoundAt: now}); err != nil {
			return fmt.Errorf("bind attempt policy: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("claim attempt lease: %v", err)
	}
	return tracker.NativeLease{ID: tracker.LeaseID(claimed.LeaseID), WorkItemID: issue.WorkItemID, MachineID: runner.binding.MachineID, SessionID: claimed.SessionID, FencingToken: tracker.FencingToken(claimed.FencingToken), PolicyID: hubTestPolicy().ID, ExpiresAt: claimed.ExpiresAt}
}

func reopenNativeAttemptService(t *testing.T, previous *Service) *Service {
	t.Helper()
	admin := nativeAttemptTestDatabase(t, nativeFixture{service: previous})
	config := previous.config
	config.TenantRepository, config.AccessRepository, config.BillingRepository = nil, nil, nil
	config.NativeRunEvents, config.ConversationDispatch, config.ProjectParticipants = nil, nil, nil
	store, err := openPostgresDatabase(t.Context(), *config.Postgres)
	if err != nil {
		t.Fatal(err)
	}
	repository := store.postgres
	projectRecordDatabases.Store(repository, admin)
	t.Cleanup(func() { projectRecordDatabases.Delete(repository) })
	config.Hosted = startupConfig(config.Postgres.Connection).Hosted
	restarted := openLocalPostgresHubTestService(t, repository, config)
	restarted.database.hostedOrganization, restarted.localOrganization, restarted.requestMetrics.Organization = previous.database.hostedOrganization, previous.localOrganization, previous.requestMetrics.Organization
	if restarted.config.Postgres.Connection.Database != previous.config.Postgres.Connection.Database || restarted.config.TenantRepository == previous.config.TenantRepository {
		t.Fatal("attempt restart changed database or retained closed repository")
	}
	return restarted
}

func appendNativeAttemptHistoryFixture(t *testing.T, f nativeFixture, value tracker.CollaborationEvent) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := eventstore.NewContent(f.service.RunDetailStore()).PrepareEvent(t.Context(), f.project.OrganizationID, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error { _, err := w.AppendEvent(t.Context(), prepared); return err }); err != nil {
		t.Fatal(err)
	}
}

func copyNativeAttemptFixture(t *testing.T, f nativeFixture, worker string, issue tracker.NativeIssue, first tracker.NativeLease, sourceID string, index int) tracker.NativeLease {
	t.Helper()
	credential, status, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(worker), "", "")
	if err != nil || status != http.StatusOK {
		t.Fatalf("copy runner status=%d: %v", status, err)
	}
	source, err := f.service.readNativeAttemptTenant(t.Context(), nativeAttemptListingScope(t, f), string(issue.WorkItemID), sourceID)
	if err != nil {
		t.Fatal(err)
	}
	if source.FencingToken != first.FencingToken {
		t.Fatal("copy source changed")
	}
	var template leasestore.Attempt
	var checkpoint attachment.ArchiveReference
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		template, err = r.Attempt(t.Context(), source.AttemptID)
		if err != nil {
			return err
		}
		reader, ok := r.(hubrecords.AttemptArchiveReader)
		if !ok {
			return hubapi.NativeRunEventStorageUnavailable()
		}
		object, err := reader.ArchiveObjectByKey(t.Context(), hubapi.StringValue(template.CheckpointObjectKey))
		checkpoint = object.Reference
		return err
	}); err != nil {
		t.Fatal(err)
	}
	runner := runnerFixture{nativeFixture: f, binding: credential.Runner.Binding}
	lease := nativeAttemptFixtureLease(t, runner, issue, fmt.Sprintf("historical-%d", index), 90*time.Second)
	start := nativeStartedEvent(lease)
	for _, sequence := range []int64{1, 2, 3} {
		data := start.Data
		status := "running"
		switch sequence {
		case 3:
			data = source.NativeRunData
			data.AttemptID, data.RunID, data.LeaseID, data.FencingToken, data.SessionID = start.Data.AttemptID, start.Data.RunID, lease.ID, lease.FencingToken, lease.SessionID
			status = "succeeded"
		case 2:
			data.Handoff = nativeTestCheckpoint()
		}
		data.Sequence = sequence
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		ref, err := f.service.RunDetailStore().StoreDetail(t.Context(), string(f.project.OrganizationID), raw)
		if err != nil {
			t.Fatal(err)
		}
		event := leasestore.AttemptEvent{ID: data.AttemptID, Fence: leasestore.Fence{LeaseID: string(lease.ID), FencingToken: int64(lease.FencingToken)}, RunID: data.RunID, Sequence: sequence, Status: status, StartedAt: source.StartedAt, PayloadReference: ref, PayloadObjectKey: ref.Key, Usage: data.Usage}
		if sequence > 1 {
			event.CheckpointObjectKey, event.CheckpointPreservesSource, event.CheckpointReference = template.CheckpointObjectKey, template.CheckpointPreservesSource, checkpoint
		}
		if data.Runtime != nil {
			event.RuntimeHeartbeatAt = new(data.Runtime.HeartbeatAt)
		}
		if data.Disposition != nil && data.Disposition.HumanAction {
			event.HumanActionStatus = new(data.Disposition.Status)
		}
		var history *eventstore.Event
		if sequence == 3 {
			actor := (hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: credential}).Actor()
			value := tracker.CollaborationEvent{ID: hubapi.NewID("evt"), OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, AggregateType: "issue", AggregateID: issue.WorkItemID, Type: "run.finished", SchemaVersion: 1, Actor: actor, RecordedAt: f.service.config.Clock(), Data: tracker.CollaborationData{Run: &data}}
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			prepared, err := eventstore.NewContent(f.service.RunDetailStore()).PrepareEvent(t.Context(), f.project.OrganizationID, raw)
			if err != nil {
				t.Fatal(err)
			}
			history = &prepared
		}
		if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			attempt, err := w.RecordAttempt(t.Context(), event)
			if err != nil {
				return err
			}
			if err := w.SetAttemptClaimFacts(t.Context(), attemptClaimFacts(attempt, nativeAttemptClaimDisposition(data, source.Checkpoint, issue.ProjectID), false)); err != nil {
				return err
			}
			if history != nil {
				_, err = w.AppendEvent(t.Context(), *history)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/release", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
	return lease
}

func TestNativeRecoveryAfterReassignmentAndRestart(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		retained bool
		closed   bool
	}{
		{name: "expired attempt"},
		{name: "released retained source after runner loss", retained: true},
		{name: "closed unresolved source survives retention and restart", retained: true, closed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
			clock := &leaseTestClock{value: now}
			config := Config{Clock: clock.Now, RunDetails: &memoryRunDetails{}}
			f := newNativeFixture(t, newClockedPostgresNativeService(t, config), "", "recovery")
			approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
			issue := f.create(t, "work")
			owner := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate)
			owner.enroll(t)
			owner.reportCapacity(t)
			worker, firstMachine := owner.redemption.Credential, string(owner.binding.MachineID)
			claim := func(token, machine, session string) tracker.NativeLease {
				t.Helper()
				response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", token, tracker.NativeClaim{
					PolicyID: hubTestPolicy().ID, WorkItemID: issue.WorkItemID, MachineID: tracker.MachineID(machine), SessionID: session,
					TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability},
				})
				requireNativeStatus(t, response, http.StatusOK)
				var lease tracker.NativeLease
				decodeHubResponse(t, response, &lease)
				return lease
			}
			lease := claim(worker, firstMachine, "first-session")
			event := nativeStartedEvent(lease)
			event.Data.Identity.Role, event.Data.MachineID = "code", lease.MachineID
			path := f.base + "/work-items/" + string(issue.WorkItemID)
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker, event), http.StatusOK)
			event.Type, event.IdempotencyKey, event.Data.Sequence = "run.checkpointed", "push-ambiguity", 2
			event.Data.Handoff = nativeTestCheckpoint()
			event.Data.Handoff.ExternalEffect, event.Data.Handoff.EffectState, event.Data.Handoff.EffectID = "git_push", "ambiguous", hubapi.NewID("effect")
			event.Data.Handoff.HeadSHA = strings.Repeat("a", 40)
			event.Data.Handoff.ExpectedHeadSHA = strings.Repeat("b", 40)
			var version tracker.ChangeVersion
			var bundle []byte
			var originalCheckout, successorCheckout, changePath string
			git := func(directory string, args ...string) string {
				t.Helper()
				command := exec.CommandContext(t.Context(), "git", append([]string{"-C", directory, "-c", "user.name=Recovery Fixture", "-c", "user.email=recovery@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
				for _, value := range os.Environ() {
					if !strings.HasPrefix(value, "GIT_") {
						command.Env = append(command.Env, value)
					}
				}
				command.Env = append(command.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
				output, err := command.CombinedOutput()
				if err != nil {
					t.Fatalf("recovery fixture git %v: %s: %v", args, output, err)
				}
				return strings.TrimSpace(string(output))
			}
			if test.retained {
				input := changeTestInput()
				input.AttemptID, input.RunID = event.Data.AttemptID, event.Data.RunID
				input.Repository = "https://github.com/example-org/example-project"
				bundle, originalCheckout = changeTestSourceCheckout(t, &input, []byte("retained recovery source\n"))
				event.Data.Handoff.HeadSHA = input.HeadSHA
				response := performHubAPIRequest(t, f.service, http.MethodPost, path+"/changes", f.token, tracker.CreateChange{Mutation: tracker.Mutation{IdempotencyKey: "change"}, Title: "Retained recovery source", Body: "Source custody"})
				requireNativeStatus(t, response, http.StatusOK)
				var change tracker.ChangeRequest
				decodeHubResponse(t, response, &change)
				changePath = path + "/changes/" + change.ID
				input.PolicyID = lease.PolicyID
				operator := performHubAPIRequest(t, f.service, http.MethodPost, changePath+"/versions", f.token, tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: "operator-retained-source"}, ChangeVersionInput: input, SourceBundle: bundle})
				requireNativeError(t, operator, http.StatusConflict, "run_sequence_conflict")
				diff := tracker.AttemptDiffRequest{Producer: tracker.DiffProducer{Kind: tracker.DiffSourceAttempt, ID: input.AttemptID, LeaseID: lease.ID, FencingToken: lease.FencingToken}, Generation: tracker.DiffGeneration{Source: tracker.DiffSourceAttempt, Seq: 1}, BaseSHA: input.BaseSHA, HeadSHA: input.HeadSHA}
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/attempts/"+input.AttemptID+"/diff", worker, diff), http.StatusAccepted)
				response = performHubAPIRequest(t, f.service, http.MethodPost, changePath+"/versions", worker, tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: "retained-source", LeaseID: lease.ID, FencingToken: lease.FencingToken}, ChangeVersionInput: input, SourceBundle: bundle})
				requireNativeStatus(t, response, http.StatusOK)
				decodeHubResponse(t, response, &version)
				origin := t.TempDir()
				git(origin, "init", "--bare", "--object-format=sha1", "--template=")
				git(origin, "fetch", originalCheckout, input.BaseSHA+":refs/heads/main")
				git(origin, "symbolic-ref", "HEAD", "refs/heads/main")
				successorCheckout = t.TempDir()
				git(successorCheckout, "init", "-b", "main", "--object-format=sha1", "--template=")
				git(successorCheckout, "fetch", origin, "main")
				git(successorCheckout, "reset", "--hard", "FETCH_HEAD")
				git(successorCheckout, "remote", "add", "origin", input.Repository)
				git(successorCheckout, "config", "url."+origin+".insteadOf", input.Repository)
			}
			wantCheckpoint := *event.Data.Handoff
			event.Data.Runtime = &tracker.NativeRuntimeObservation{LocalAttemptID: 168, Generation: 27, Phase: "implementation", HeartbeatAt: now, Phases: []tracker.NativePhase{{Name: "implementation", StartedAt: now}}, Activity: &workflowmetrics.ActivityProfile{Schema: 1, AttemptID: 168, Generation: 27, Dropped: 3, Unpaired: 2, Coverage: "partial", AsOf: now}}
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker, event), http.StatusOK)
			for _, elapsed := range []time.Duration{30 * time.Second, 70 * time.Second} {
				clock.Advance(elapsed)
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/renew", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, TTLSeconds: 90}), http.StatusOK)
			}
			if test.retained {
				if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
					attempt, err := r.Attempt(t.Context(), event.Data.AttemptID)
					if err != nil {
						return err
					}
					if attempt.PayloadObjectKey == "" || attempt.CheckpointObjectKey == nil || *attempt.CheckpointObjectKey == "" {
						t.Fatal("attempt or checkpoint is not reference-backed")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			var evidence tracker.NativeRuntimeEvidence
			decodeHubResponse(t, performHubAPIRequest(t, f.service, http.MethodGet, path+"/runtime", worker, nil), &evidence)
			if !evidence.Attempt.Current || evidence.Attempt.RuntimeFreshness != "expired" || !reflect.DeepEqual(evidence.Attempt.Checkpoint, &wantCheckpoint) {
				t.Fatalf("renewal manufactured activity freshness=%#v", evidence.Attempt)
			}
			if test.retained {
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/release", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "released"}), http.StatusNoContent)
				if err := os.RemoveAll(originalCheckout); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.service.Close(); err != nil {
				t.Fatal(err)
			}
			f.service = reopenNativeAttemptService(t, f.service)
			clock.Advance(90*time.Second + time.Nanosecond)
			now = clock.Now()
			if test.retained {
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					identity, err := w.RunnerIdentity(t.Context(), owner.binding.RunnerID)
					if err != nil {
						return err
					}
					identity.LastHeartbeatAt = now.Add(-runnerauth.HeartbeatTimeout - time.Minute)
					return w.UpdateRunnerIdentity(t.Context(), identity)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if test.closed {
				move := func(state string) {
					t.Helper()
					current := readWorkItem(t, f, issue.WorkItemID, "")
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/workflow", f.token, tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "retention-" + state}, ExpectedRevision: current.Revision, State: state, Reason: "user_requested"}), http.StatusOK)
				}
				move("Done")
				if err := f.service.maintainNativeRetention(t.Context(), now.Add(73*time.Hour)); err != nil {
					t.Fatal(err)
				}
				if err := f.service.Close(); err != nil {
					t.Fatal(err)
				}
				f.service = reopenNativeAttemptService(t, f.service)
				if current := readWorkItem(t, f, issue.WorkItemID, ""); current.Archived || current.State != "Done" {
					t.Fatal("retention or restart lost the live closed unresolved issue")
				}
				var retained tracker.NativeRecovery
				decodeHubResponse(t, performHubAPIRequest(t, f.service, http.MethodGet, path+"?view=recovery", worker, nil), &retained)
				if retained.ChangeDetail == nil || len(retained.ChangeDetail.Versions) != 1 || retained.ChangeDetail.Versions[0].ID != version.ID || !reflect.DeepEqual(retained.ChangeDetail.Versions[0].Source, version.Source) {
					t.Fatalf("retention lost unresolved immutable source: detail=%+v want version=%s", retained.ChangeDetail, version.ID)
				}
				move("Todo")
			}
			refuseEvidence := func(mutation tracker.Mutation) {
				t.Helper()
				credential, _, err := f.service.authenticateAPIToken(t.Context(), worker, "", "")
				if err != nil {
					t.Fatal(err)
				}
				scope := hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: credential}
				err = f.service.checkAttachmentEvidenceTenant(t.Context(), scope, attachment.EvidenceRequest{Mutation: mutation, WorkItemID: issue.WorkItemID, AttemptID: event.Data.AttemptID, Caption: "Expired evidence"})
				want := "stale_execution"
				if test.retained && mutation.LeaseID != "" && mutation.LeaseID != lease.ID {
					want = "not_found"
				}
				var failure *hubapi.NativeError
				if !errors.As(err, &failure) || failure.Code != want {
					t.Fatalf("stale evidence was not fenced: %v", err)
				}
			}
			refuseEvidence(tracker.Mutation{LeaseID: lease.ID, FencingToken: lease.FencingToken})
			other, successorMachine := worker, firstMachine
			if test.retained {
				successor := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate)
				successor.enroll(t)
				successor.reportCapacity(t)
				other, successorMachine = successor.redemption.Credential, string(successor.binding.MachineID)
				if successorMachine == firstMachine || successor.binding.RunnerID == owner.binding.RunnerID {
					t.Fatal("recovery reused the original runner")
				}
			} else {
				reportRunnerCapacity(t, f.service, f.base, owner.redemption.Credential, owner.binding.MachineID, owner.redemption.DisplayName, owner.redemption.BackendIsolation, owner.redemption.Capacity)
			}
			replacement := claim(other, successorMachine, "other-session")
			if replacement.FencingToken <= lease.FencingToken {
				t.Fatal("lease reassignment did not advance fencing")
			}
			decodeHubResponse(t, performHubAPIRequest(t, f.service, http.MethodGet, path+"/runtime?native_attempt_id="+event.Data.AttemptID, other, nil), &evidence)
			if evidence.Attempt.Current || evidence.Attempt.Status != "cancelled" || evidence.Attempt.RuntimeFreshness != "available" || evidence.Attempt.Runtime.Activity.Dropped != 3 || evidence.Attempt.Runtime.Activity.Unpaired != 2 || evidence.CurrentLease == nil || evidence.CurrentLease.ID != replacement.ID || evidence.Scheduling.Outcome != "claimed" {
				t.Fatalf("restart lost runtime observation=%#v", evidence.Attempt)
			}
			if test.retained && (evidence.Attempt.ClaimReleasedAt == nil || !reflect.DeepEqual(evidence.Attempt.Checkpoint, &wantCheckpoint)) {
				t.Fatalf("released attempt lost its exact checkpoint: %+v", evidence.Attempt)
			}
			for _, test := range []struct {
				name     string
				mutation tracker.Mutation
			}{
				{"omitted fence", tracker.Mutation{IdempotencyKey: "omitted-fence"}},
				{"expired owner", tracker.Mutation{IdempotencyKey: "expired-owner", LeaseID: lease.ID, FencingToken: lease.FencingToken}},
			} {
				t.Run(test.name, func(t *testing.T) {
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/comments", worker, tracker.CreateComment{Mutation: test.mutation, Body: "stale mutation"}), http.StatusConflict)
					refuseEvidence(test.mutation)
				})
			}
			refuseEvidence(tracker.Mutation{LeaseID: replacement.ID, FencingToken: replacement.FencingToken})
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/comments", other, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: "new-owner", LeaseID: replacement.ID, FencingToken: replacement.FencingToken}, Body: "current owner"}), http.StatusOK)
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/comments", f.token, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: "operator"}, Body: "operator collaboration"}), http.StatusOK)
			for _, operation := range []string{"renew", "release", "events"} {
				t.Run("stale "+operation, func(t *testing.T) {
					url := f.base + "/leases/" + string(lease.ID) + "/" + operation
					var request any = tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, TTLSeconds: 90, Reason: "completed"}
					if operation == "events" {
						url = path + "/events"
						event.IdempotencyKey, event.Type, event.Data.Sequence, event.Data.Outcome, event.Data.Handoff = "late-finish", "run.finished", 3, "succeeded", nil
						request = event
					}
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, url, worker, request), http.StatusConflict)
				})
			}
			response := performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts?limit=1", other, nil)
			requireNativeStatus(t, response, http.StatusOK)
			var page tracker.Page[tracker.NativeAttempt]
			decodeHubResponse(t, response, &page)
			if len(page.Items) != 1 || page.Items[0].Status != "cancelled" || page.Items[0].Checkpoint == nil || page.Items[0].Checkpoint.EffectState != "ambiguous" || page.Items[0].Checkpoint.WorktreeState != "dirty" {
				t.Fatalf("recovery lost evidence: %#v", page)
			}
			next := nativeStartedEvent(replacement)
			next.IdempotencyKey = "replacement-start"
			next.Data.RunID = event.Data.RunID
			next.Data.Runtime = &tracker.NativeRuntimeObservation{LocalAttemptID: 168, Generation: 28, Phase: "rework", HeartbeatAt: now}
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", other, next), http.StatusOK)
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodGet, path+"/runtime?attempt_id=168", other, nil), http.StatusUnprocessableEntity)
			response = performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts?limit=1", other, nil)
			decodeHubResponse(t, response, &page)
			if page.NextCursor == "" {
				t.Fatal("attempt history was not paginated")
			}
			response = performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts?limit=1&cursor="+page.NextCursor, other, nil)
			requireNativeStatus(t, response, http.StatusOK)
			decodeHubResponse(t, response, &page)
			if len(page.Items) != 1 || page.Items[0].FencingToken != replacement.FencingToken || page.Items[0].Status != "running" {
				t.Fatalf("successor page = %#v", page)
			}
			response = performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts?direction=newest&limit=1", other, nil)
			requireNativeStatus(t, response, http.StatusOK)
			decodeHubResponse(t, response, &page)
			if len(page.Items) != 1 || page.Items[0].FencingToken != replacement.FencingToken || page.NextCursor == "" {
				t.Fatalf("newest attempt page = %#v", page)
			}
			response = performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts?direction=newest&limit=1&cursor="+url.QueryEscape(page.NextCursor), other, nil)
			requireNativeStatus(t, response, http.StatusOK)
			page = tracker.Page[tracker.NativeAttempt]{}
			decodeHubResponse(t, response, &page)
			if len(page.Items) != 1 || page.Items[0].FencingToken != lease.FencingToken || page.NextCursor != "" {
				t.Fatalf("older attempt page = %#v", page)
			}
			var recovery tracker.NativeRecovery
			decodeHubResponse(t, performHubAPIRequest(t, f.service, http.MethodGet, path+"?view=recovery", other, nil), &recovery)
			if len(recovery.Attempts) != 2 || recovery.Attempts[0].Checkpoint == nil || recovery.Attempts[0].Checkpoint.EffectState != "ambiguous" || string(recovery.Attempts[0].MachineID) != firstMachine || recovery.Attempts[1].AttemptID != next.Data.AttemptID || recovery.Attempts[1].Checkpoint != nil {
				t.Fatalf("fresh startup lost the previous owned checkpoint: %+v", recovery.Attempts)
			}
			if test.retained {
				sourceAttempt := recovery.SourceAttempt()
				if recovery.SourceAttemptID != event.Data.AttemptID || sourceAttempt == nil || !reflect.DeepEqual(sourceAttempt.Checkpoint, &wantCheckpoint) || recovery.ChangeDetail == nil || len(recovery.ChangeDetail.Versions) != 1 {
					t.Fatalf("successor lost retained source custody: %+v", recovery)
				}
				recoveredVersion := recovery.ChangeDetail.Versions[0]
				if recoveredVersion.ID != version.ID || !reflect.DeepEqual(recoveredVersion.Source, version.Source) {
					t.Fatal("recovery selected a different immutable source")
				}
				response := performHubAPIRequest(t, f.service, http.MethodGet, changePath+"/versions/"+recoveredVersion.ID+"/source", other, nil)
				requireNativeStatus(t, response, http.StatusOK)
				if !bytes.Equal(response.Body.Bytes(), bundle) {
					t.Fatal("successor retrieved different retained source bytes")
				}
				backend, err := workspace.NewLocalGitContext(t.Context(), workspace.LocalGitOptions{SourceRoot: successorCheckout, Root: filepath.Join(t.TempDir(), "workspaces"), AutoBranch: true, CommitIdentity: workspace.CommitIdentity{Name: "Recovery Fixture", Email: "recovery@example.invalid"}})
				if err != nil {
					t.Fatal(err)
				}
				restored, err := backend.Create(t.Context(), workspace.Issue{Identifier: "native#1", NativeRework: true, BaseRef: recoveredVersion.BaseSHA, Source: &workspace.ChangeSource{Version: recoveredVersion, Bundle: response.Body.Bytes()}})
				if err != nil {
					t.Fatalf("restore retained source on successor: %v", err)
				}
				if git(restored.Path, "rev-parse", "HEAD") != wantCheckpoint.HeadSHA {
					t.Fatal("restored source differs from checkpoint head")
				}
				content, err := os.ReadFile(filepath.Join(restored.Path, "source.txt"))
				if err != nil || string(content) != "retained recovery source\n" {
					t.Fatalf("restored source bytes=%q error=%v", content, err)
				}
			}
			if len(recovery.Discussion) != 2 || recovery.Discussion[1].Body != "operator collaboration" || len(recovery.History) != 0 {
				t.Fatalf("compact recovery lost current human context: %+v", recovery)
			}
		})
	}
}

func TestNativeWorkerMutationsRequireCurrentItemFence(t *testing.T) {
	t.Parallel()
	clock := &leaseTestClock{value: time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)}
	f := newNativeFixture(t, newClockedPostgresNativeServiceWithAdmin(t, Config{Clock: clock.Now}, postgresStartupTemplate.Database(t)), "", "fence")
	approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
	leased, other, fresh := f.create(t, "leased"), f.create(t, "other"), f.create(t, "fresh")
	runners := [2]runnerFixture{}
	for index := range runners {
		runners[index] = prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate)
		runners[index].enroll(t)
		runners[index].reportCapacity(t)
	}
	worker := runners[0].redemption.Credential
	claim := func(runner runnerFixture, item tracker.NativeWorkItemID, session string) tracker.NativeLease {
		t.Helper()
		response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", runner.redemption.Credential, tracker.NativeClaim{
			PolicyID: hubTestPolicy().ID, WorkItemID: item, MachineID: runner.binding.MachineID, SessionID: session,
			TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability},
		})
		requireNativeStatus(t, response, http.StatusOK)
		var lease tracker.NativeLease
		decodeHubResponse(t, response, &lease)
		return lease
	}
	path := f.base + "/work-items/" + string(leased.WorkItemID)
	released := claim(runners[0], leased.WorkItemID, "released-session")
	response := performHubAPIRequest(t, f.service, http.MethodPost, path+"/comments", worker, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: "owned-comment", LeaseID: released.ID, FencingToken: released.FencingToken}, Body: "worker progress"})
	requireNativeStatus(t, response, http.StatusOK)
	var owned tracker.NativeComment
	decodeHubResponse(t, response, &owned)
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(released.ID)+"/release", worker, tracker.NativeLeaseMutation{FencingToken: released.FencingToken, Reason: "completed"}), http.StatusNoContent)
	otherItem := claim(runners[0], other.WorkItemID, "other-session")
	claim(runners[1], leased.WorkItemID, "current-session")
	credential, _, err := f.service.authenticateAPIToken(t.Context(), worker, "", "")
	if err != nil {
		t.Fatal(err)
	}
	workerScope := hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: credential}
	attachmentID := conversation.NewAttachmentID()
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		return w.CreateAttachment(t.Context(), attachmentstore.Record{OrganizationID: f.project.OrganizationID, Kind: "attachment", Metadata: attachment.Metadata{ID: attachmentID, ProjectID: string(f.project.ID), Uploader: credential.ID, Name: "evidence.txt", ContentType: "text/plain", Size: 10, SHA256: strings.Repeat("a", 64), CreatedAt: clock.Now()}})
	}); err != nil {
		t.Fatal(err)
	}
	before := readWorkItem(t, f, leased.WorkItemID, "")
	for _, fence := range []struct {
		name     string
		mutation tracker.Mutation
	}{
		{"omitted", tracker.Mutation{}},
		{"released lease", tracker.Mutation{LeaseID: released.ID, FencingToken: released.FencingToken}},
		{"current lease on another item", tracker.Mutation{LeaseID: otherItem.ID, FencingToken: otherItem.FencingToken}},
	} {
		for _, test := range []struct {
			kind   string
			status int
			code   string
			apply  func(tracker.Mutation) (int, string)
		}{
			{"comment", http.StatusConflict, "stale_fencing_token", func(mutation tracker.Mutation) (int, string) {
				return nativeResponseCode(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/comments", worker, tracker.CreateComment{Mutation: mutation, Body: "stale comment"}))
			}},
			{"comment edit", http.StatusConflict, "stale_fencing_token", func(mutation tracker.Mutation) (int, string) {
				return nativeResponseCode(t, performHubAPIRequest(t, f.service, http.MethodPatch, path+"/comments/"+owned.ID, worker, tracker.UpdateComment{Mutation: mutation, ExpectedRevision: owned.Revision, Body: "stale comment edit"}))
			}},
			{"edit", http.StatusConflict, "stale_fencing_token", func(mutation tracker.Mutation) (int, string) {
				title := "Stale edit"
				return nativeResponseCode(t, performHubAPIRequest(t, f.service, http.MethodPatch, path, worker, tracker.UpdateIssue{Mutation: mutation, ExpectedRevision: before.Revision, Title: &title}))
			}},
			{"state change", map[bool]int{true: http.StatusUnprocessableEntity, false: http.StatusConflict}[fence.mutation.LeaseID == ""], map[bool]string{true: "invalid_request", false: "stale_fencing_token"}[fence.mutation.LeaseID == ""], func(mutation tracker.Mutation) (int, string) {
				return nativeResponseCode(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/workflow", worker, tracker.Transition{Mutation: mutation, ExpectedRevision: before.Revision, State: "Done", Reason: "worker_progress"}))
			}},
			{"attachment reference", http.StatusConflict, "stale_fencing_token", func(mutation tracker.Mutation) (int, string) {
				err := f.service.referenceCloudAttachmentCommand(t.Context(), workerScope, attachmentID, attachment.SourceReference{WorkItemID: string(leased.WorkItemID)}, mutation)
				if errors.Is(err, tracker.ErrStaleFencingToken) {
					return http.StatusConflict, "stale_fencing_token"
				}
				return 0, fmt.Sprint(err)
			}},
		} {
			t.Run(fence.name+"/"+test.kind, func(t *testing.T) {
				mutation := fence.mutation
				mutation.IdempotencyKey = strings.ReplaceAll(fence.name+"-"+test.kind, " ", "-")
				if status, code := test.apply(mutation); status != test.status || code != test.code {
					t.Fatalf("status=%d code=%s, want %d %s", status, code, test.status, test.code)
				}
			})
		}
	}
	after := readWorkItem(t, f, leased.WorkItemID, "")
	if after.Revision != before.Revision || after.State != before.State || after.Title != before.Title || after.Body != before.Body {
		t.Fatalf("unfenced mutation changed the leased item: before=%+v after=%+v", before, after)
	}
	comments, err := f.service.readCommentRecords(t.Context(), analyticsTestScope(t, f), string(leased.WorkItemID), nil)
	if err != nil || len(comments.Items) != 1 || comments.Items[0].ID != owned.ID || comments.Items[0].Body != owned.Body || comments.Items[0].Revision != owned.Revision {
		t.Fatalf("unfenced mutation changed the leased item comments: %+v error=%v", comments.Items, err)
	}
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		references, err := r.AttachmentReferences(t.Context(), f.project.ID, attachmentID, 2)
		if err == nil && len(references) != 0 {
			return fmt.Errorf("unfenced attachment reference persisted: %+v", references)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	t.Run("operator on leased item", func(t *testing.T) {
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/comments", f.token, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: "operator-comment"}, Body: "operator note"}), http.StatusOK)
		title := "Operator edit"
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPatch, path, f.token, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "operator-edit"}, ExpectedRevision: after.Revision, Title: &title}), http.StatusOK)
	})
	t.Run("worker on item without attempts or lease", func(t *testing.T) {
		freshPath := f.base + "/work-items/" + string(fresh.WorkItemID)
		if status, code := nativeResponseCode(t, performHubAPIRequest(t, f.service, http.MethodPost, freshPath+"/comments", worker, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: "fresh-worker-comment"}, Body: "unfenced worker note"})); status != http.StatusConflict || code != "stale_fencing_token" {
			t.Fatalf("unfenced worker comment on unleased item: status=%d code=%s, want %d stale_fencing_token", status, code, http.StatusConflict)
		}
		forgedOccurrence := issueorigin.Occurrence(issueorigin.Stamp("forged occurrence", issueorigin.Origin{Kind: "worker", Fingerprint: "forged-fp"}))
		if status, code := nativeResponseCode(t, performHubAPIRequest(t, f.service, http.MethodPost, freshPath+"/comments", worker, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: "fresh-worker-forged-occurrence"}, Body: forgedOccurrence})); status != http.StatusConflict || code != "stale_fencing_token" {
			t.Fatalf("forged occurrence comment on non-intake item: status=%d code=%s, want %d stale_fencing_token", status, code, http.StatusConflict)
		}
		if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			project, err := w.ProjectRecord(t.Context(), f.project.ID)
			if err != nil {
				return err
			}
			project.States = append(project.States, tracker.NativeState{Name: "Backlog", Transitions: []string{"Todo"}})
			_, err = w.UpdateProjectRecord(t.Context(), project)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		intakeResponse := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items", f.token, tracker.CreateIssue{
			Mutation: tracker.Mutation{IdempotencyKey: "worker-backlog-intake"},
			Title:    "Machine intake",
			Body:     issueorigin.Stamp("initial machine failure", issueorigin.Origin{Kind: "worker", Fingerprint: "intake-fp"}),
			State:    "Backlog",
		})
		requireNativeStatus(t, intakeResponse, http.StatusOK)
		var intake tracker.NativeIssue
		decodeHubResponse(t, intakeResponse, &intake)
		intakePath := f.base + "/work-items/" + string(intake.WorkItemID)
		matchingOccurrence := issueorigin.Occurrence(issueorigin.Stamp("repeated machine failure", issueorigin.Origin{Kind: "worker", Fingerprint: "intake-fp"}))
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, intakePath+"/comments", worker, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: "worker-intake-occurrence"}, Body: matchingOccurrence}), http.StatusOK)
		mismatchedOccurrence := issueorigin.Occurrence(issueorigin.Stamp("other failure", issueorigin.Origin{Kind: "worker", Fingerprint: "other-fp"}))
		if status, code := nativeResponseCode(t, performHubAPIRequest(t, f.service, http.MethodPost, intakePath+"/comments", worker, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: "worker-intake-mismatched-occurrence"}, Body: mismatchedOccurrence})); status != http.StatusConflict || code != "stale_fencing_token" {
			t.Fatalf("mismatched occurrence comment on intake item: status=%d code=%s, want %d stale_fencing_token", status, code, http.StatusConflict)
		}
		title := "Pre-attempt edit"
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPatch, freshPath, worker, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "fresh-edit"}, ExpectedRevision: fresh.Revision, Title: &title}), http.StatusOK)
		if err := f.service.referenceCloudAttachmentCommand(t.Context(), workerScope, attachmentID, attachment.SourceReference{WorkItemID: string(fresh.WorkItemID)}, tracker.Mutation{}); err != nil {
			t.Fatalf("pre-attempt attachment reference: %v", err)
		}
	})
}

func nativeResponseCode(t *testing.T, response *httptest.ResponseRecorder) (int, string) {
	t.Helper()
	var failure hubapi.NativeError
	if response.Code >= http.StatusBadRequest {
		decodeHubResponse(t, response, &failure)
	}
	return response.Code, failure.Code
}

func TestNativePreProviderCancellationValidation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		change func(*tracker.NativeRunData)
		valid  bool
	}{
		{name: "before runtime observation", valid: true},
		{name: "lease session identity", change: func(data *tracker.NativeRunData) { data.SessionID = "session_example" }, valid: true},
		{name: "after runtime observation", change: func(data *tracker.NativeRunData) {
			data.Runtime = &tracker.NativeRuntimeObservation{LocalAttemptID: 1, Generation: 1}
		}, valid: true},
		{name: "native runtime without local store", change: func(data *tracker.NativeRunData) {
			data.Runtime = &tracker.NativeRuntimeObservation{Generation: 1}
		}, valid: true},
		{name: "native setup failure without local store", change: func(data *tracker.NativeRunData) {
			data.Runtime = &tracker.NativeRuntimeObservation{Generation: 1}
			data.Outcome = "failed"
			data.TerminalFailure.ErrorClass = "workspace_hook"
		}, valid: true},
		{name: "negative local runtime identity", change: func(data *tracker.NativeRunData) {
			data.Runtime = &tracker.NativeRuntimeObservation{LocalAttemptID: -1, Generation: 1}
		}},
		{name: "partial runtime identity", change: func(data *tracker.NativeRunData) {
			data.Runtime = &tracker.NativeRuntimeObservation{LocalAttemptID: 1}
		}},
		{name: "missing failure", change: func(data *tracker.NativeRunData) { data.TerminalFailure = nil }},
		{name: "unobserved unrelated failure", change: func(data *tracker.NativeRunData) { data.TerminalFailure.ErrorClass = "workspace_hook" }},
		{name: "provider success", change: func(data *tracker.NativeRunData) { data.Outcome = "succeeded" }},
		{name: "unobserved setup failure", change: func(data *tracker.NativeRunData) { data.Outcome = "failed" }},
		{name: "later sequence", change: func(data *tracker.NativeRunData) { data.Sequence = 2 }},
		{name: "unobserved source", change: func(data *tracker.NativeRunData) { data.Handoff = nativeTestCheckpoint() }},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := tracker.NativeRunData{Sequence: 1, Outcome: "cancelled", TerminalFailure: &tracker.NativeTerminalFailure{
				ObservedAt: time.Now().UTC(), Stage: "pre_provider", ErrorClass: "lease_released", Error: "attempt cancelled before provider start; release reason: dispatch_deferred",
			}}
			if test.change != nil {
				test.change(&data)
			}
			if err := validateNativeExecution(data, "run.finished"); (err == nil) != test.valid {
				t.Fatalf("cancellation validation = %v, want valid %t", err, test.valid)
			}
		})
	}
}

func TestNativeDispositionValidation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		summary string
		valid   bool
	}{
		{"legacy empty summary", "", true},
		{"exact bound", strings.Repeat("x", workpad.MaxFinalSummaryBytes), true},
		{"oversized summary", strings.Repeat("x", workpad.MaxFinalSummaryBytes+1), false},
		{"invalid UTF-8 summary", string([]byte{0xff}), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := tracker.NativeRunData{Sequence: 2, Identity: &tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "test"}, Disposition: &tracker.NativeDisposition{Status: "blocked", ReasonCode: "instance_limitation", FinalSummary: test.summary}}
			if err := validateNativeExecution(data, "run.finished"); (err == nil) != test.valid {
				t.Fatalf("disposition validation = %v, want valid %t", err, test.valid)
			}
		})
	}
}

func TestNativeCheckpointValidation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		edit func(*tracker.NativeRunData)
	}{
		{"negative sequence", func(d *tracker.NativeRunData) { d.Sequence = -1 }},
		{"raw identity", func(d *tracker.NativeRunData) { d.Identity.Model = "raw prompt text" }},
		{"missing handoff", func(d *tracker.NativeRunData) { d.Handoff = nil }},
		{"unknown availability", func(d *tracker.NativeRunData) { d.Handoff.Availability = "probably" }},
		{"raw head", func(d *tracker.NativeRunData) { d.Handoff.HeadSHA = "/local/path" }},
		{"raw tree", func(d *tracker.NativeRunData) { d.Handoff.TreeSHA = "/local/tree" }},
		{"unbound effect", func(d *tracker.NativeRunData) { d.Handoff.ExternalEffect = "git_push" }},
		{"customer availability assertion", func(d *tracker.NativeRunData) {
			d.Handoff.Storage = "customer_store"
			d.ArtifactIDs = []string{hubapi.NewID("artifact")}
		}},
		{"untyped change", func(d *tracker.NativeRunData) {
			d.Handoff.Change = &tracker.NativeChangeReference{ChangeID: "https://example.com"}
		}},
		{"git checkpoint without commit", func(d *tracker.NativeRunData) {
			d.Handoff.Storage, d.Handoff.Ref, d.Handoff.TreeSHA = "git_ref", tracker.CheckpointRefPrefix+"wi_1", strings.Repeat("e", 40)
		}},
		{"git checkpoint outside the Detent namespace", func(d *tracker.NativeRunData) {
			d.Handoff.Storage, d.Handoff.Ref, d.Handoff.CommitSHA, d.Handoff.TreeSHA = "git_ref", "refs/heads/main", strings.Repeat("c", 40), strings.Repeat("e", 40)
		}},
		{"git checkpoint ref traversal", func(d *tracker.NativeRunData) {
			d.Handoff.Storage, d.Handoff.Ref, d.Handoff.CommitSHA, d.Handoff.TreeSHA = "git_ref", tracker.CheckpointRefPrefix+"..", strings.Repeat("c", 40), strings.Repeat("e", 40)
		}},
		{"local checkpoint claiming a git ref", func(d *tracker.NativeRunData) {
			d.Handoff.Ref, d.Handoff.CommitSHA, d.Handoff.TreeSHA = tracker.CheckpointRefPrefix+"wi_1", strings.Repeat("c", 40), strings.Repeat("e", 40)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := tracker.NativeRunData{Sequence: 2, Identity: &tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test"}, Handoff: nativeTestCheckpoint()}
			test.edit(&data)
			if err := validateNativeExecution(data, "run.checkpointed"); err == nil {
				t.Fatal("invalid checkpoint accepted")
			}
		})
	}
	t.Run("local checkpoint with committed tree", func(t *testing.T) {
		data := tracker.NativeRunData{Sequence: 2, Identity: &tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test"}, Handoff: nativeTestCheckpoint()}
		data.Handoff.HeadSHA = strings.Repeat("a", 40)
		data.Handoff.TreeSHA = strings.Repeat("b", 40)
		if err := validateNativeExecution(data, "run.checkpointed"); err != nil {
			t.Fatalf("local checkpoint with committed tree rejected: %v", err)
		}
	})
}

func TestNativeAttemptPageBounds(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Microsecond)
	f := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
	issue := f.create(t, "large-attempts")
	worker := f.worker(t, "worker")
	path := f.base + "/work-items/" + string(issue.WorkItemID)
	output := strings.Repeat("<", 64<<10)
	var fences []tracker.FencingToken
	var first tracker.NativeLease
	var firstAttempt string
	for index := range 51 {
		if index > 0 {
			lease := copyNativeAttemptFixture(t, f, worker, issue, first, firstAttempt, index)
			fences = append(fences, lease.FencingToken)
			continue
		}
		lease := claimNativeAttempt(t, f, worker, "machine", fmt.Sprintf("session-%d", index), issue.WorkItemID)
		first = lease
		start := nativeStartedEvent(lease)
		start.IdempotencyKey = fmt.Sprintf("start-%d", index)
		firstAttempt = start.Data.AttemptID
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker, start), http.StatusOK)
		checkpoint := start
		checkpoint.Type, checkpoint.IdempotencyKey, checkpoint.Data.Sequence = "run.checkpointed", fmt.Sprintf("checkpoint-%d", index), 2
		checkpoint.Data.Handoff = nativeTestCheckpoint()
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker, checkpoint), http.StatusOK)
		now = now.Add(time.Millisecond)
		finish := start
		finish.Type, finish.IdempotencyKey, finish.Data.Sequence, finish.Data.Outcome = "run.finished", fmt.Sprintf("finish-%d", index), 3, "succeeded"
		finish.Data.CompletionBody = "Completed attempt details\n\n```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: Confirm release\n```"
		finish.Data.Usage = []tracker.NativeUsage{{Provider: "codex", Model: "test-model", Input: 123, Output: 45, Currency: "USD"}}
		finish.Data.Disposition = &tracker.NativeDisposition{Status: "blocked", HumanAction: true, FinalSummary: strings.Repeat("x", workpad.MaxFinalSummaryBytes)}
		finish.Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "completed", HeartbeatAt: f.service.config.Clock(),
			Validation: &gate.CommandResult{Command: "focused test", HeadSHA: strings.Repeat("a", 40), TreeSHA: strings.Repeat("b", 40), DurationNS: 1, Output: output},
			Landing:    &tracker.NativeLandingReceipt{Waiting: true, HeadSHA: strings.Repeat("a", 40)}}
		if err := validateNativeRuntime(finish.Data.Runtime); err != nil {
			t.Fatalf("fixture is not a legitimate runtime: %v", err)
		}
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker, finish), http.StatusOK)
		var dispositionStatus string
		var dispositionHumanAction bool
		if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			attempt, err := r.Attempt(t.Context(), finish.Data.AttemptID)
			if err != nil {
				return err
			}
			dispositionHumanAction = hubapi.StringValue(attempt.ClaimDisposition) == "human_action"
			deltas, err := r.BoardDeltas(t.Context(), f.project.ID, 0, corestore.MaxPageSize)
			if err != nil {
				return err
			}
			for _, delta := range deltas {
				if delta.Topic == "human_action" && delta.EntityID == finish.Data.AttemptID && delta.Kind == "upsert" {
					dispositionStatus = delta.Status
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if dispositionStatus != "blocked" || !dispositionHumanAction {
			t.Fatalf("typed disposition=%s/%v", dispositionStatus, dispositionHumanAction)
		}
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/release", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
		fences = append(fences, lease.FencingToken)
	}
	var full []tracker.NativeAttempt
	for _, view := range []string{"detail", "blockers", "recorded_blockers"} {
		t.Run("view="+view, func(t *testing.T) {
			params := url.Values{"limit": {"100"}}
			if view != "" {
				params.Set("view", view)
			}
			var seen []tracker.FencingToken
			pages := 0
			for {
				response := performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts?"+params.Encode(), worker, nil)
				requireNativeStatus(t, response, http.StatusOK)
				budget := 1 << 20
				if view != "" && view != "detail" {
					budget = operatortool.WorkHistoryPageBytes
				}
				if response.Body.Len() > budget {
					t.Fatalf("page bytes=%d, budget=%d", response.Body.Len(), budget)
				}
				var page tracker.Page[tracker.NativeAttempt]
				decodeHubResponse(t, response, &page)
				pages++
				for _, attempt := range page.Items {
					seen = append(seen, attempt.FencingToken)
					if attempt.Status != "succeeded" || attempt.Identity == nil || attempt.WorkItemRevision != issue.Revision || attempt.StartedAt.IsZero() || attempt.Disposition == nil || !attempt.Disposition.HumanAction || len(attempt.Disposition.FinalSummary) != workpad.MaxFinalSummaryBytes || !reflect.DeepEqual(attempt.Checkpoint, nativeTestCheckpoint()) {
						t.Fatalf("lost authority/checkpoint at fence %d", attempt.FencingToken)
					}
					if view != "" && view != "detail" {
						if attempt.Runtime != nil || attempt.RuntimeFreshness != "unavailable" {
							t.Fatal("blocker projection included runtime")
						}
					} else {
						if attempt.Runtime == nil || attempt.Runtime.Validation.Output != output || attempt.Runtime.Landing == nil || !attempt.Runtime.Landing.Waiting || attempt.Runtime.Landing.HeadSHA != strings.Repeat("a", 40) {
							t.Fatal("full attempt lost validation or landing evidence")
						}
						full = append(full, attempt)
					}
				}
				if len(seen) > len(fences) {
					t.Fatal("repeated attempts")
				}
				if page.NextCursor == "" {
					break
				}
				if pages == 1 {
					replay := url.Values{"limit": {"1"}, "cursor": {page.NextCursor}}
					if view != "" {
						replay.Set("view", view)
					}
					r := performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts?"+replay.Encode(), worker, nil)
					requireNativeStatus(t, r, http.StatusOK)
					var next tracker.Page[tracker.NativeAttempt]
					decodeHubResponse(t, r, &next)
					if len(next.Items) != 1 || next.Items[0].FencingToken != fences[len(seen)] {
						t.Fatal("byte boundary skipped a fence")
					}
					if view == "blockers" {
						replay.Del("view")
					} else {
						replay.Set("view", "blockers")
					}
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts?"+replay.Encode(), worker, nil), http.StatusUnprocessableEntity)
				}
				params.Set("cursor", page.NextCursor)
			}
			if pages < 2 || !reflect.DeepEqual(seen, fences) {
				t.Fatalf("pages=%d, fences=%v, want=%v", pages, seen, fences)
			}
		})
	}
	if full == nil {
		t.Fatal("full attempt view returned no records")
	}
	ctx := changeOperatorContext(t, f.service, f.token, string(f.project.OrganizationID))
	for _, transport := range []string{"stdio", "http"} {
		for _, limit := range []int{1, 20, 200} {
			t.Run(fmt.Sprintf("work_runs/%s/%d", transport, limit), func(t *testing.T) {
				call := hostedContextProtocol(t, f.service, ctx, transport)
				args := map[string]any{"project_id": string(f.project.ID), "reference": string(issue.WorkItemID), "limit": limit}
				seen := 0
				for {
					raw := hostedContextData(t, call("tools/call", operatortool.WorkRuns, args), false)
					var result operatortool.WorkReadResult[tracker.Page[tracker.NativeAttempt]]
					if err := json.Unmarshal(raw, &result); err != nil {
						t.Fatal(err)
					}
					if len(raw) > operatortool.MaxResultBytes || len(result.Data.Items) == 0 || len(result.Data.Items) > limit {
						t.Fatalf("invalid run page: bytes=%d items=%d", len(raw), len(result.Data.Items))
					}
					for _, attempt := range result.Data.Items {
						if seen >= len(full) {
							t.Fatal("repeated attempts")
						}
						want := full[seen]
						want.Runtime = nil
						want.RuntimeFreshness = "unavailable"
						if !reflect.DeepEqual(attempt, want) {
							t.Fatalf("summary changed fields at attempt %d", seen)
						}
						seen++
					}
					if result.Data.NextCursor == "" {
						break
					}
					args["cursor"] = result.Data.NextCursor
				}
				if seen != len(full) {
					t.Fatalf("read %d attempts, want %d", seen, len(full))
				}
			})
		}
	}
	if len(full) == 0 {
		t.Fatal("missing full attempt fixtures")
	}
	raw, err := json.Marshal(tracker.Page[tracker.NativeAttempt]{Items: full})
	if err != nil || len(raw) <= 1<<20 {
		t.Fatalf("old count-only payload bytes=%d, error=%v", len(raw), err)
	}
	t.Logf("legitimate count-only attempt payload=%d bytes", len(raw))
	for _, query := range []string{"view=unknown", "view=blockers&view=blockers"} {
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts?"+query, worker, nil), http.StatusUnprocessableEntity)
	}
	response := performHubAPIRequest(t, f.service, http.MethodGet, path+"/history", worker, nil)
	requireNativeStatus(t, response, http.StatusOK)
	var detail tracker.Page[tracker.CollaborationEvent]
	decodeHubResponse(t, response, &detail)
	omitted := false
	for _, event := range detail.Items {
		if event.Type == "run.finished" && event.DataOmission != nil {
			omitted = true
		}
	}
	if !omitted {
		t.Fatal("fixture did not exercise large history data omission")
	}
	response = performHubAPIRequest(t, f.service, http.MethodGet, path+"/history?view=blockers&limit=100", worker, nil)
	requireNativeStatus(t, response, http.StatusOK)
	var projected tracker.Page[tracker.CollaborationEvent]
	decodeHubResponse(t, response, &projected)
	found := false
	for _, event := range projected.Items {
		if event.Type == "run.finished" && event.Data.Run != nil && event.Data.Run.FencingToken == first.FencingToken {
			found = event.DataOmission == nil && event.Data.Run.AttemptID != "" && event.Data.Run.Runtime == nil
		}
	}
	if !found {
		t.Fatal("blocker history omitted recorded run authority")
	}
	firstRun := full[0].NativeRunData
	edit := tracker.CollaborationEvent{ID: hubapi.NewID("evt"), OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, AggregateType: "issue", AggregateID: issue.WorkItemID, Type: "issue.edited", SchemaVersion: 1, Actor: tracker.Actor{Kind: "human", PrincipalID: "operator"}, RecordedAt: f.service.config.Clock(), Data: tracker.CollaborationData{Revision: 9, Run: &firstRun}}
	appendNativeAttemptHistoryFixture(t, f, edit)
	response = performHubAPIRequest(t, f.service, http.MethodGet, path+"/history?view=blockers&limit=100", worker, nil)
	requireNativeStatus(t, response, http.StatusOK)
	decodeHubResponse(t, response, &projected)
	found = false
	for _, event := range projected.Items {
		if event.Type == "issue.edited" {
			found = event.Data.Revision == 9 && event.Actor.Kind == "human" && event.DataOmission == nil
		}
	}
	if !found {
		t.Fatal("large human edit lost invalidating revision")
	}
	for _, query := range []string{"view=unknown", "view=blockers&view=blockers"} {
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodGet, path+"/history?"+query, worker, nil), http.StatusUnprocessableEntity)
	}
	response = performHubAPIRequest(t, f.service, http.MethodGet, path+"/history?view=blockers&limit=1", worker, nil)
	requireNativeStatus(t, response, http.StatusOK)
	decodeHubResponse(t, response, &projected)
	if projected.NextCursor == "" {
		t.Fatal("missing history continuation")
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodGet, path+"/history?cursor="+url.QueryEscape(projected.NextCursor), worker, nil), http.StatusUnprocessableEntity)
	oversized := full[0].NativeRunData
	oversized.Runtime.Validation.Output = strings.Repeat("<", 256<<10)
	encoded, err := json.Marshal(oversized)
	if err != nil {
		t.Fatal(err)
	}
	nativeAttemptListingPayload(t, f, full[0].AttemptID, encoded)
	response = performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts?view=detail&limit=1", worker, nil)
	requireNativeStatus(t, response, http.StatusUnprocessableEntity)
	if len(full) == 0 {
		t.Fatal("missing full attempt for oversized record identity check")
	}
	if !strings.Contains(response.Body.String(), string(issue.WorkItemID)) || !strings.Contains(response.Body.String(), full[0].AttemptID) {
		t.Fatal("oversized record refusal lost item or attempt identity")
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts?view=blockers&limit=1", worker, nil), http.StatusOK)
	oversized.CompletionBody = strings.Repeat("<", 64<<10)
	encoded, err = json.Marshal(oversized)
	if err != nil {
		t.Fatal(err)
	}
	nativeAttemptListingPayload(t, f, full[0].AttemptID, encoded)
	for _, view := range []string{"blockers", "recorded_blockers"} {
		t.Run("oversized_pagination/"+view, func(t *testing.T) {
			params := url.Values{"view": {view}, "limit": {"200"}}
			seen := 0
			for {
				response := performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts?"+params.Encode(), worker, nil)
				requireNativeStatus(t, response, http.StatusOK)
				if response.Body.Len() > operatortool.WorkHistoryPageBytes {
					t.Fatalf("page exceeded budget: %d", response.Body.Len())
				}
				var page tracker.Page[tracker.NativeAttempt]
				decodeHubResponse(t, response, &page)
				if len(page.Items) == 0 || seen == 0 && len(page.Items) < 2 {
					t.Fatal("oversized attempt prevented neighboring attempts from being returned")
				}
				for _, got := range page.Items {
					if seen >= len(full) {
						t.Fatal("repeated attempt")
					}
					want := full[seen]
					want.Runtime, want.RuntimeFreshness = nil, "unavailable"
					if view == "recorded_blockers" {
						want.Evidence, want.Unavailable = nil, []string{"evidence"}
					}
					if seen == 0 {
						want.CompletionBody, want.Usage = "", nil
						want.Unavailable = append(want.Unavailable, "completion_body", "usage")
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("attempt %d lost authority, checkpoint or unaffected detail", seen)
					}
					seen++
				}
				if page.NextCursor == "" {
					break
				}
				params.Set("cursor", page.NextCursor)
			}
			if seen != len(full) {
				t.Fatalf("returned %d attempts, want %d", seen, len(full))
			}
		})
	}
	response = performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts/"+full[0].AttemptID, worker, nil)
	requireNativeStatus(t, response, http.StatusOK)
	var retained tracker.NativeAttempt
	decodeHubResponse(t, response, &retained)
	if retained.CompletionBody != strings.Repeat("<", 64<<10) || retained.Runtime == nil || retained.Runtime.Validation.Output != strings.Repeat("<", 256<<10) || len(retained.Unavailable) != 0 {
		t.Fatal("projection changed retained attempt detail")
	}
	for _, transport := range []string{"stdio", "http"} {
		for _, limit := range []int{1, 20, 200} {
			t.Run(fmt.Sprintf("oversized_summary/%s/%d", transport, limit), func(t *testing.T) {
				call := hostedContextProtocol(t, f.service, ctx, transport)
				args := map[string]any{"project_id": string(f.project.ID), "reference": string(issue.WorkItemID), "limit": limit}
				raw := hostedContextData(t, call("tools/call", operatortool.WorkRuns, args), false)
				var result operatortool.WorkReadResult[tracker.Page[tracker.NativeAttempt]]
				if err := json.Unmarshal(raw, &result); err != nil {
					t.Fatal(err)
				}
				if len(raw) > operatortool.MaxResultBytes || len(result.Data.Items) == 0 {
					t.Fatalf("unbounded or empty summary: bytes=%d", len(raw))
				}
				got := result.Data.Items[0]
				want := full[0]
				want.Runtime, want.RuntimeFreshness = nil, "unavailable"
				want.CompletionBody, want.Usage = "", nil
				if !reflect.DeepEqual(got.Unavailable, []string{"completion_body", "usage"}) {
					t.Fatal("omitted attempt fields were not marked unavailable")
				}
				got.Unavailable = nil
				if !reflect.DeepEqual(got, want) {
					t.Fatal("oversized summary changed authority or checkpoint fields")
				}
			})
		}
	}
	other := newNativeFixture(t, f.service, f.project.OrganizationID, "other")
	denied := other.worker(t, "denied")
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts?view=blockers", denied, nil), http.StatusNotFound)
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodGet, path+"/history?view=blockers", denied, nil), http.StatusNotFound)
	var historyRecord eventstore.Event
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		rows, err := r.HistoryEvents(t.Context(), f.project.ID, issue.WorkItemID, 0, corestore.MaxPageSize)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.Type == "run.finished" {
				historyRecord = row
				return nil
			}
		}
		return corestore.ErrNotFound
	}); err != nil {
		t.Fatal(err)
	}
	historySource, err := eventstore.NewContent(f.service.RunDetailStore()).Event(t.Context(), historyRecord)
	if err != nil {
		t.Fatal(err)
	}
	for range 101 {
		historySource.ID, historySource.AggregateSequence = hubapi.NewID("evt"), 0
		appendNativeAttemptHistoryFixture(t, f, historySource)
	}
	started := time.Now()
	response = performHubAPIRequest(t, f.service, http.MethodGet, path+"/history?view=timeline&direction=newest&limit=100", worker, nil)
	t.Logf("newest timeline history page: elapsed=%s bytes=%d", time.Since(started), response.Body.Len())
	requireNativeStatus(t, response, http.StatusOK)
	var timeline tracker.Page[tracker.CollaborationEvent]
	decodeHubResponse(t, response, &timeline)
	if len(timeline.Items) != 100 || timeline.NextCursor == "" || response.Body.Len() > 100<<10 {
		t.Fatalf("timeline page rows=%d bytes=%d cursor=%t", len(timeline.Items), response.Body.Len(), timeline.NextCursor != "")
	}
	for _, event := range timeline.Items {
		if event.Data.Run != nil || event.DataOmission != nil {
			t.Fatal("timeline loaded large run detail instead of the event envelope")
		}
	}

}

func TestWorkRunsPaginatesAttemptsWithOver200EvidenceReferences(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Microsecond)
	f := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
	issue := f.create(t, "work-runs-evidence-pagination")
	worker := f.worker(t, "worker")
	path := f.base + "/work-items/" + string(issue.WorkItemID)

	const totalAttempts = 12
	var fences []tracker.FencingToken
	var attemptIDs []string
	var first tracker.NativeLease
	var firstAttempt string
	for index := range totalAttempts {
		if index > 0 {
			lease := copyNativeAttemptFixture(t, f, worker, issue, first, firstAttempt, index)
			fences = append(fences, lease.FencingToken)
			continue
		}
		lease := claimNativeAttempt(t, f, worker, "machine", fmt.Sprintf("session-%d", index), issue.WorkItemID)
		first = lease
		start := nativeStartedEvent(lease)
		start.IdempotencyKey = fmt.Sprintf("start-%d", index)
		firstAttempt = start.Data.AttemptID
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker, start), http.StatusOK)
		checkpoint := start
		checkpoint.Type, checkpoint.IdempotencyKey, checkpoint.Data.Sequence = "run.checkpointed", fmt.Sprintf("checkpoint-%d", index), 2
		checkpoint.Data.Handoff = nativeTestCheckpoint()
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker, checkpoint), http.StatusOK)
		now = now.Add(time.Millisecond)
		finish := start
		finish.Type, finish.IdempotencyKey, finish.Data.Sequence, finish.Data.Outcome = "run.finished", fmt.Sprintf("finish-%d", index), 3, "succeeded"
		finish.Data.CompletionBody = "Completed attempt details"
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker, finish), http.StatusOK)
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/release", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
		fences = append(fences, lease.FencingToken)
	}
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		workItem, err := r.WorkItem(t.Context(), f.project.ID, issue.WorkItemID)
		if err != nil {
			return err
		}
		page, err := r.AttemptPage(t.Context(), workItem.ID, leasestore.AttemptCursor{IssueID: workItem.ID, Oldest: true}, totalAttempts)
		if err != nil {
			return err
		}
		for _, attempt := range page.Items {
			attemptIDs = append(attemptIDs, attempt.ID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(attemptIDs) != totalAttempts {
		t.Fatalf("attemptIDs=%d, want %d", len(attemptIDs), totalAttempts)
	}

	credential, status, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(worker), "", "")
	if err != nil || status != http.StatusOK {
		t.Fatalf("worker auth status=%d: %v", status, err)
	}
	adminDB := nativeAttemptTestDatabase(t, f)
	seedEvidence := func(attemptID string, prefix string, count int) {
		t.Helper()
		_, err := adminDB.ExecContext(t.Context(), `INSERT INTO attachments (organization_id,project_id,id,uploader,name,content_type,size,sha256,created_at,work_item_id,evidence_attempt_id,evidence_caption)
			SELECT $1,$2,'att_'||$3||lpad(to_hex(i),28,'0'),$4,'evidence.txt','text/plain',1,repeat('a',64),$5,$6,$7,'Example evidence '||i FROM generate_series(1,$8::int) i`,
			f.project.OrganizationID, f.project.ID, prefix, credential.ID, now, issue.WorkItemID, attemptID, count)
		if err != nil {
			t.Fatal(err)
		}
	}
	seedEvidence(attemptIDs[0], "0001", 205)
	seedEvidence(attemptIDs[1], "0002", 3)
	seedEvidence(attemptIDs[5], "0003", 205)
	seedEvidence(attemptIDs[11], "0004", 205)

	oversized := tracker.NativeRunData{}
	if loaded, err := f.service.readNativeAttemptTenant(t.Context(), nativeAttemptListingScope(t, f), string(issue.WorkItemID), attemptIDs[2]); err != nil {
		t.Fatal(err)
	} else {
		oversized = loaded.NativeRunData
	}
	oversized.CompletionBody = strings.Repeat("<", 64<<10)
	encodedOversized, err := json.Marshal(oversized)
	if err != nil {
		t.Fatal(err)
	}
	nativeAttemptListingPayload(t, f, attemptIDs[2], encodedOversized)
	seedEvidence(attemptIDs[2], "0005", 205)

	ctx := changeOperatorContext(t, f.service, f.token, string(f.project.OrganizationID))
	call := hostedContextProtocol(t, f.service, ctx, "http")

	cases := []struct {
		name  string
		limit int
	}{
		{name: "limit_10", limit: 10},
		{name: "limit_50", limit: 50},
		{name: "default_limit", limit: 0},
	}
	var firstPageCursor string
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"project_id": string(f.project.ID), "reference": string(issue.WorkItemID)}
			if tc.limit > 0 {
				args["limit"] = tc.limit
			}
			var seenFences []tracker.FencingToken
			seenByID := make(map[string]tracker.NativeAttempt, totalAttempts)
			pages := 0
			for {
				raw := hostedContextData(t, call("tools/call", operatortool.WorkRuns, args), false)
				var result operatortool.WorkReadResult[tracker.Page[tracker.NativeAttempt]]
				if err := json.Unmarshal(raw, &result); err != nil {
					t.Fatal(err)
				}
				if len(raw) > operatortool.MaxResultBytes || len(result.Data.Items) == 0 {
					t.Fatalf("invalid run page: bytes=%d items=%d", len(raw), len(result.Data.Items))
				}
				if tc.limit > 0 && len(result.Data.Items) > tc.limit {
					t.Fatalf("page items=%d exceeded limit=%d", len(result.Data.Items), tc.limit)
				}
				pages++
				if pages == 1 && firstPageCursor == "" {
					firstPageCursor = result.Data.NextCursor
				}
				for _, attempt := range result.Data.Items {
					if _, dup := seenByID[attempt.AttemptID]; dup {
						t.Fatalf("duplicate attempt %s", attempt.AttemptID)
					}
					seenByID[attempt.AttemptID] = attempt
					seenFences = append(seenFences, attempt.FencingToken)
				}
				if result.Data.NextCursor == "" {
					break
				}
				args["cursor"] = result.Data.NextCursor
			}
			if pages < 2 {
				t.Fatalf("expected multiple pages, got %d", pages)
			}
			if !reflect.DeepEqual(seenFences, fences) {
				t.Fatalf("fences=%v, want=%v", seenFences, fences)
			}
			for _, id := range []string{attemptIDs[0], attemptIDs[5], attemptIDs[11]} {
				attempt := seenByID[id]
				if len(attempt.Evidence) == 0 || len(attempt.Evidence) > 200 || attempt.NextEvidenceAfter == "" || !slices.Contains(attempt.Unavailable, "evidence") {
					t.Fatalf("attempt %s evidence=%d next=%q unavailable=%v", id, len(attempt.Evidence), attempt.NextEvidenceAfter, attempt.Unavailable)
				}
			}
			small := seenByID[attemptIDs[1]]
			if len(small.Evidence) != 3 || small.NextEvidenceAfter != "" || slices.Contains(small.Unavailable, "evidence") {
				t.Fatalf("small evidence attempt changed: len=%d next=%q unavailable=%v", len(small.Evidence), small.NextEvidenceAfter, small.Unavailable)
			}
			projected := seenByID[attemptIDs[2]]
			if len(projected.Evidence) != 0 || projected.NextEvidenceAfter != "" || projected.CompletionBody != "" {
				t.Fatalf("oversized attempt did not strip evidence/completion: evidence=%d next=%q body=%d", len(projected.Evidence), projected.NextEvidenceAfter, len(projected.CompletionBody))
			}
			evidenceCount := 0
			for _, field := range projected.Unavailable {
				if field == "evidence" {
					evidenceCount++
				}
			}
			if evidenceCount != 1 {
				t.Fatalf("oversized attempt unavailable=%v, want single evidence entry", projected.Unavailable)
			}
		})
	}

	t.Run("limit_above_maximum", func(t *testing.T) {
		raw := hostedContextData(t, call("tools/call", operatortool.WorkRuns, map[string]any{
			"project_id": string(f.project.ID),
			"reference":  string(issue.WorkItemID),
			"limit":      operatortool.MaxItemLimit + 1,
		}), true)
		var refusal struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(raw, &refusal); err != nil {
			t.Fatal(err)
		}
		if refusal.Code != "invalid_request" || refusal.Message == "" {
			t.Fatalf("unexpected refusal: %s", raw)
		}
	})

	t.Run("authorization_preserved_on_cursor", func(t *testing.T) {
		if firstPageCursor == "" {
			t.Fatal("missing first page cursor")
		}
		other := newNativeFixture(t, f.service, f.project.OrganizationID, "other-evidence-pagination")
		denied := other.worker(t, "denied")
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts?view=blockers&limit=10", denied, nil), http.StatusNotFound)
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodGet, path+"/attempts?view=blockers&limit=10&cursor="+url.QueryEscape(firstPageCursor), denied, nil), http.StatusNotFound)
	})
}

func recordIncompleteCheckpointEvent(t *testing.T, f nativeFixture, owner runnerFixture, item tracker.NativeWorkItemID, run tracker.NativeRunData) {
	t.Helper()
	ctx := t.Context()
	organization, project := f.project.OrganizationID, f.project.ID
	run.MachineID, run.RunnerID, run.SessionID = owner.binding.MachineID, owner.binding.RunnerID, "lost-session"
	content := eventstore.NewContent(f.service.RunDetailStore())
	payload, err := content.PreparePayload(ctx, organization, historyTestJSON(t, run))
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, err := content.PreparePayload(ctx, organization, historyTestJSON(t, run.Handoff))
	if err != nil {
		t.Fatal(err)
	}
	run.Handoff = nil
	legacy, err := content.PrepareEvent(ctx, organization, historyTestJSON(t, tracker.CollaborationEvent{
		ID: hubapi.NewID("evt"), OrganizationID: organization, ProjectID: project, AggregateType: "issue", AggregateID: item,
		Type: "run.checkpointed", SchemaVersion: 1, RecordedAt: f.service.config.Clock(), Actor: tracker.Actor{Kind: "runner", PrincipalID: run.RunnerID}, Data: tracker.CollaborationData{Run: &run},
	}))
	if err != nil {
		t.Fatal(err)
	}
	legacy.PushKnown = false
	if err := f.service.config.TenantRepository.WriteTenant(ctx, organization, corestore.Serving, func(w tenantstore.Writer) error {
		if _, err := w.AppendEvent(ctx, legacy); err != nil {
			return err
		}
		_, err := w.RecordAttempt(ctx, leasestore.AttemptEvent{
			ID: run.AttemptID, RunID: run.RunID, Fence: leasestore.Fence{LeaseID: string(run.LeaseID), FencingToken: int64(run.FencingToken)},
			Sequence: run.Sequence, Status: "running", PayloadObjectKey: payload.Key, PayloadReference: payload,
			CheckpointObjectKey: &checkpoint.Key, CheckpointReference: checkpoint, CheckpointPreservesSource: new(true),
			Identity: leasestore.NewAttemptIdentity(run), WorkerCleanupRequired: new(true),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestNativeLeaseLossTerminalizesAttempts(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"superseded", "superseded missing event blob", "superseded missing push checkpoint", "superseded incomplete push event", "superseded after release with incomplete push event", "superseded missing both blobs", "superseded imported", "released", "expired repair", "released repair", "superseded repair", "revoked", "release rollback"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			releaseBeforeClaim := mode == "superseded after release with incomplete push event"
			incompleteEvent := mode == "superseded incomplete push event" || releaseBeforeClaim
			lostPush := mode == "superseded missing push checkpoint" || incompleteEvent
			damagedEvent := mode == "superseded missing event blob" || mode == "superseded missing both blobs" || lostPush
			clock := &leaseTestClock{value: time.Now().UTC().Add(-95 * time.Second).Truncate(time.Microsecond)}
			details := &memoryRunDetails{}
			f := newDefaultNativeFixture(t, Config{Clock: clock.Now, RunDetails: details})
			approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
			enroll := func() runnerFixture {
				t.Helper()
				runner := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
				runner.enroll(t)
				reportRunnerCapacity(t, f.service, f.base, runner.redemption.Credential, runner.binding.MachineID, "Example runner", runner.redemption.BackendIsolation, 2)
				return runner
			}
			owner := enroll()
			items := []tracker.NativeIssue{f.create(t, "Lost execution"), f.create(t, "Current execution")}
			claim := func(runner runnerFixture, item tracker.NativeWorkItemID, session string, ttl int64) tracker.NativeLease {
				t.Helper()
				request := tracker.NativeClaim{PolicyID: hubTestPolicy().ID, WorkItemID: item, MachineID: runner.binding.MachineID, SessionID: session, TTLSeconds: ttl, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}}
				response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", runner.redemption.Credential, request)
				requireNativeStatus(t, response, http.StatusOK)
				var lease tracker.NativeLease
				decodeHubResponse(t, response, &lease)
				return lease
			}
			leases := []tracker.NativeLease{
				claim(owner, items[0].WorkItemID, "lost-session", 90),
				claim(owner, items[1].WorkItemID, "current-session", 300),
			}
			lease := leases[0]
			organization, project := f.project.OrganizationID, f.project.ID
			repository := f.service.config.TenantRepository
			admin := nativeAttemptTestDatabase(t, f)
			var newerAttempt leasestore.Attempt
			if mode == "superseded imported" {
				if _, err := admin.ExecContext(ctx, `UPDATE leases SET released_at=$1,release_reason='released' WHERE organization_id=$2 AND lease_id=$3`,
					clock.Now(), organization, string(lease.ID)); err != nil {
					t.Fatal(err)
				}
				newerRunner := enroll()
				newer := claim(newerRunner, items[0].WorkItemID, "newer-session", 90)
				event := nativeStartedEvent(newer)
				event.IdempotencyKey = "start_newer"
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(items[0].WorkItemID)+"/events", newerRunner.redemption.Credential, event), http.StatusOK)
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(newer.ID)+"/release", newerRunner.redemption.Credential,
					tracker.NativeLeaseMutation{FencingToken: newer.FencingToken, Reason: "completed"}), http.StatusNoContent)
				if err := repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
					var err error
					newerAttempt, err = r.Attempt(ctx, event.Data.AttemptID)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if newer.FencingToken <= lease.FencingToken || newerAttempt.Status != "cancelled" {
					t.Fatalf("expected newer terminal attempt: %+v", newerAttempt)
				}
				if _, err := admin.ExecContext(ctx, `UPDATE leases SET released_at=NULL,release_reason='' WHERE organization_id=$1 AND lease_id=$2`,
					organization, string(lease.ID)); err != nil {
					t.Fatal(err)
				}
			}
			events := make([]tracker.NativeRunEvent, len(items))
			for i, item := range items {
				events[i] = nativeStartedEvent(leases[i])
				if i == 0 && damagedEvent {
					events[i].Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "implementation", WorkerLaunch: &tracker.NativeWorkerLaunch{
						PID: 123, ProcessStart: clock.Now(), ExecutionVersion: "example", ExecutionCommit: strings.Repeat("a", 40), ExecutionSHA256: strings.Repeat("b", 64), ControlVersion: "example", PolicyID: lease.PolicyID, Protocol: 1, SelectedAt: clock.Now(),
					}}
				}
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(item.WorkItemID)+"/events", owner.redemption.Credential, events[i]), http.StatusOK)
			}
			if lostPush {
				event := &events[0]
				event.Type, event.IdempotencyKey, event.Data.Sequence = "run.checkpointed", "pending-push", 2
				event.Data.Handoff = nativeTestCheckpoint()
				event.Data.Handoff.ExternalEffect, event.Data.Handoff.EffectState, event.Data.Handoff.EffectID = "git_push", "pending", hubapi.NewID("effect")
				event.Data.Handoff.HeadSHA, event.Data.Handoff.ExpectedHeadSHA = strings.Repeat("a", 40), strings.Repeat("b", 40)
				if incompleteEvent {
					recordIncompleteCheckpointEvent(t, f, owner, items[0].WorkItemID, event.Data)
				} else {
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(items[0].WorkItemID)+"/events", owner.redemption.Credential, event), http.StatusOK)
				}
			}
			if err := f.service.maintainBoardRecords(ctx); err != nil {
				t.Fatal(err)
			}

			switch mode {
			case "released", "release rollback":
				want := http.StatusNoContent
				if mode == "release rollback" {
					if _, err := admin.ExecContext(ctx, `CREATE FUNCTION reject_attempt_cancel() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'cancel failed'; END $$`); err != nil {
						t.Fatal(err)
					}
					if _, err := admin.ExecContext(ctx, `CREATE TRIGGER reject_attempt_cancel BEFORE UPDATE OF status ON native_attempts FOR EACH ROW WHEN (NEW.status = 'cancelled') EXECUTE FUNCTION reject_attempt_cancel()`); err != nil {
						t.Fatal(err)
					}
					want = http.StatusInternalServerError
				}
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/release", owner.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), want)
			case "revoked":
				if err := repository.WriteTenant(ctx, organization, corestore.Serving, func(w tenantstore.Writer) error {
					identity, err := w.RunnerIdentity(ctx, owner.binding.RunnerID)
					if err != nil {
						return err
					}
					return w.RevokeAccessCredential(ctx, identity.TokenID, clock.Now())
				}); err != nil {
					t.Fatal(err)
				}
				renewal := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/renew", owner.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, TTLSeconds: 90})
				requireNativeError(t, renewal, http.StatusUnauthorized, "unauthorized")
				late := nativeStartedEvent(lease)
				late.IdempotencyKey, late.Type, late.Data.Sequence, late.Data.RunID, late.Data.AttemptID = "late_revoked", "run.finished", 2, events[0].Data.RunID, events[0].Data.AttemptID
				late.Data.Outcome = "succeeded"
				requireNativeError(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(items[0].WorkItemID)+"/events", owner.redemption.Credential, late), http.StatusUnauthorized, "unauthorized")
				for i := range items {
					attempt, err := f.service.readNativeAttemptTenant(ctx, nativeAttemptListingScope(t, f), string(items[i].WorkItemID), events[i].Data.AttemptID)
					if err != nil || attempt.Status != "running" || !attempt.Current {
						t.Fatalf("item %d before expiry: status=%q current=%t error=%v", i, attempt.Status, attempt.Current, err)
					}
				}
				clock.Advance(leases[1].ExpiresAt.Sub(clock.Now()))
				requireLostLeaseAttemptsInterrupted(t, f, items, events, 0, 1)
				if err := repository.WriteTenant(ctx, organization, corestore.Serving, func(w tenantstore.Writer) error {
					return w.RequireProjectIdle(ctx, project, clock.Now())
				}); err != nil {
					t.Fatalf("lost attempts still hold the project active: %v", err)
				}
				replacement := enroll()
				for i := range items {
					claim(replacement, items[i].WorkItemID, fmt.Sprintf("replacement-session-%d", i), 90)
				}
			default:
				if !releaseBeforeClaim {
					clock.Advance(lease.ExpiresAt.Sub(clock.Now()))
				}
				if mode == "released repair" || mode == "superseded repair" {
					result, err := admin.ExecContext(ctx, `UPDATE leases SET released_at=$1, release_reason='released' WHERE organization_id=$2 AND lease_id=$3 AND fencing_token=$4`, clock.Now(), organization, string(lease.ID), int64(lease.FencingToken))
					if err != nil {
						t.Fatal(err)
					}
					if n, err := result.RowsAffected(); err != nil || n != 1 {
						t.Fatalf("seed one released lease: rows=%d error=%v", n, err)
					}
				}
				if damagedEvent {
					if err := repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
						event, err := r.LatestRunEvent(ctx, project, events[0].Data.AttemptID)
						if err != nil {
							return err
						}
						attempt, err := r.Attempt(ctx, event.AttemptID)
						if err != nil {
							return err
						}
						details.mu.Lock()
						defer details.mu.Unlock()
						if lostPush {
							if attempt.CheckpointObjectKey == nil {
								return errors.New("expected a pending push checkpoint")
							}
							delete(details.data, *attempt.CheckpointObjectKey)
						}
						if mode == "superseded missing both blobs" {
							delete(details.data, attempt.PayloadObjectKey)
						}
						if _, exists := details.data[event.PayloadObjectKey]; !exists {
							return errors.New("expected stored run event")
						}
						if !incompleteEvent {
							delete(details.data, event.PayloadObjectKey)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				if releaseBeforeClaim {
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/release", owner.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "released"}), http.StatusNoContent)
				}
				if strings.HasPrefix(mode, "superseded") {
					replacement := enroll()
					current := claim(replacement, items[0].WorkItemID, "replacement-session", 90)
					if current.FencingToken <= lease.FencingToken || int64(current.FencingToken) <= newerAttempt.FencingToken {
						t.Fatal("replacement reused fencing token")
					}
					if lostPush {
						recovered := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/"+string(items[0].WorkItemID)+"?view=recovery&projection=bounded", replacement.redemption.Credential, nil)
						requireNativeStatus(t, recovered, http.StatusOK)
						var recovery tracker.NativeRecovery
						decodeHubResponse(t, recovered, &recovery)
						if source := recovery.SourceAttempt(); source == nil || !source.Checkpoint.UncertainForgeEffect() || source.Checkpoint.EffectID != events[0].Data.Handoff.EffectID {
							t.Fatal("replacement lost the pending push from the surviving run")
						}
					}
					late := nativeStartedEvent(lease)
					late.IdempotencyKey, late.Type, late.Data.Sequence, late.Data.RunID, late.Data.AttemptID = "late_superseded", "run.finished", 2, events[0].Data.RunID, events[0].Data.AttemptID
					late.Data.Outcome = "succeeded"
					requireNativeError(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(items[0].WorkItemID)+"/events", owner.redemption.Credential, late), http.StatusConflict, "stale_fencing_token")
				}
				if !strings.HasPrefix(mode, "superseded") || mode == "superseded repair" {
					if err := repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
						now := clock.Now()
						usage, err := r.ClaimCapacityUsage(ctx, string(owner.binding.MachineID), owner.binding.RunnerID, project, now)
						if err != nil {
							return err
						}
						if usage.Host != 1 || usage.Runner != 1 || usage.Project != 1 {
							t.Errorf("stale attempt consumed capacity: %+v", usage)
						}
						fleet, err := r.(runnerstore.FleetReader).FleetLeases(ctx, now, 10)
						if err != nil {
							return err
						}
						var assigned []tracker.NativeWorkItemID
						for _, row := range fleet {
							if row.RunnerID == owner.binding.RunnerID {
								assigned = append(assigned, row.Lease.WorkItemID)
							}
						}
						if len(assigned) != 1 || assigned[0] != items[1].WorkItemID {
							t.Errorf("runner fleet leases=%v, want only live peer %s", assigned, items[1].WorkItemID)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					if err := f.service.maintainBoardRecords(ctx); err != nil {
						t.Fatal(err)
					}
					scope := nativeAttemptListingScope(t, f)
					board, err := f.service.readBoardRecordsFor(ctx, scope, url.Values{"include": {"board"}}, true)
					if err != nil {
						t.Fatal(err)
					}
					if mode != "superseded repair" {
						found := false
						for _, card := range board.Cards {
							if card.Issue.WorkItemID == items[0].WorkItemID {
								found = true
								if card.Execution != nil {
									t.Errorf("expired execution remained on board: %+v", card.Execution)
								}
							}
						}
						if !found {
							t.Error("expired work item missing from board")
						}
					}
					if board.Work == nil {
						t.Fatal("board summary missing")
					}
					running := 0
					for _, lane := range board.Work.Lanes {
						running += lane.Running
					}
					if running != 1 {
						t.Errorf("board counted stale attempts: running=%d", running)
					}
				}
				if mode == "expired repair" {
					scope := nativeAttemptListingScope(t, f)
					var issueID int64
					if err := repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
						item, err := r.WorkItem(ctx, project, items[0].WorkItemID)
						issueID = item.ID
						return err
					}); err != nil {
						t.Fatal(err)
					}
					prepared, err := f.service.prepareExpiredNativeLeaseCancellation(ctx, scope, issueID, false)
					if err != nil {
						t.Fatal(err)
					}
					if prepared == nil {
						t.Fatal("expired running attempt has no cancellation")
					}
					if err := repository.WriteTenant(ctx, organization, corestore.Serving, func(w tenantstore.Writer) error {
						_, err := w.ExpireWithCancellation(ctx, leasestore.Fence{LeaseID: string(lease.ID), FencingToken: int64(lease.FencingToken)}, prepared.AttemptCancellation())
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "released repair" {
					requireLostLeaseAttemptsInterrupted(t, f, items, events, 0)
					claim(enroll(), items[0].WorkItemID, "replacement-session", 90)
				}
			}

			if err := repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
				if newerAttempt.ID != "" {
					current, err := r.Attempt(ctx, newerAttempt.ID)
					if err != nil {
						return err
					}
					if !reflect.DeepEqual(current, newerAttempt) {
						t.Errorf("replacement changed newer terminal attempt: before=%+v after=%+v", newerAttempt, current)
					}
				}
				if mode == "release rollback" {
					stored, err := r.Lease(ctx, string(lease.ID))
					if err != nil {
						return err
					}
					if stored.ReleasedAt != nil {
						t.Error("lease release committed without attempt cancellation")
					}
				}
				for i, event := range events {
					attempt, err := r.Attempt(ctx, event.Data.AttemptID)
					if err != nil {
						return err
					}
					if i == 0 && damagedEvent && (attempt.WorkerCleanupRequired == nil || !*attempt.WorkerCleanupRequired) {
						t.Error("lost the former worker's cleanup requirement")
					}
					want := "running"
					if mode != "release rollback" && (i == 0 || mode == "revoked") {
						want = "cancelled"
					}
					if attempt.Status != want {
						t.Errorf("item %d stored status=%s, want %s", i, attempt.Status, want)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			scope := nativeAttemptListingScope(t, f)
			for i, event := range events {
				if mode == "release rollback" || i != 0 && mode != "revoked" {
					continue
				}
				attempt, err := f.service.readNativeAttemptTenant(ctx, scope, string(items[i].WorkItemID), event.Data.AttemptID)
				if err != nil {
					t.Errorf("read item %d retained attempt: %v", i, err)
					continue
				}
				if mode == "superseded missing event blob" && (attempt.Runtime == nil || attempt.Runtime.WorkerLaunch == nil || attempt.Runtime.WorkerLaunch.PID != 123 || !attempt.Runtime.WorkerLaunch.ProcessStart.Equal(event.Data.Runtime.WorkerLaunch.ProcessStart)) {
					t.Error("cancellation lost the former worker's launch identity")
				}
				if attempt.Outcome != "cancelled" || attempt.TerminalFailure == nil || attempt.TerminalFailure.ErrorClass != "lease_released" {
					t.Errorf("item %d missing typed lease cancellation: sequence=%d outcome=%q failure=%+v", i, attempt.Sequence, attempt.Outcome, attempt.TerminalFailure)
				}
			}
		})
	}
}

func requireLostLeaseAttemptsInterrupted(t *testing.T, f nativeFixture, items []tracker.NativeIssue, events []tracker.NativeRunEvent, lost ...int) {
	t.Helper()
	scope := nativeAttemptListingScope(t, f)
	for _, i := range lost {
		attempt, err := f.service.readNativeAttemptTenant(t.Context(), scope, string(items[i].WorkItemID), events[i].Data.AttemptID)
		if err != nil {
			t.Fatalf("read item %d lost attempt: %v", i, err)
		}
		if attempt.Status != "interrupted" || attempt.Current || attempt.ClaimReleasedAt == nil {
			t.Errorf("item %d lost lease still reported running: status=%q current=%t released=%v", i, attempt.Status, attempt.Current, attempt.ClaimReleasedAt)
		}
		if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			stored, err := r.Attempt(t.Context(), events[i].Data.AttemptID)
			if err == nil && (stored.Status != "running" || stored.Sequence != 1) {
				t.Errorf("item %d read rewrote the lost attempt: status=%s sequence=%d", i, stored.Status, stored.Sequence)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestExpiredLeaseCancellationWithoutRunEvent(t *testing.T) {
	t.Parallel()
	f := newDefaultNativeFixture(t, Config{})
	approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
	issue := f.create(t, "expired attempt without run evidence")
	organization, project := f.project.OrganizationID, f.project.ID
	claimed := claimNativeAttempt(t, f, f.worker(t, "worker"), "example-host", "session_example", issue.WorkItemID)
	var lease leasestore.Lease
	var issueID int64
	attemptID, runID := hubapi.NewID("attempt"), hubapi.NewID("run")
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		var err error
		lease, err = w.Lease(t.Context(), string(claimed.ID))
		if err != nil {
			return err
		}
		issueID = lease.IssueID
		_, err = w.RecordAttempt(t.Context(), leasestore.AttemptEvent{ID: attemptID, RunID: runID, Fence: leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, Sequence: 1, Status: "running", StartedAt: f.service.config.Clock().UTC(), PayloadObjectKey: "example/attempt"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := nativeAttemptTestDatabase(t, f).ExecContext(t.Context(), `UPDATE leases SET acquired_at=acquired_at-interval '3 minutes',renewed_at=renewed_at-interval '2 minutes',expires_at=expires_at-interval '2 minutes' WHERE organization_id=$1 AND lease_id=$2`, organization, lease.LeaseID); err != nil {
		t.Fatal(err)
	}
	prepared, err := f.service.prepareExpiredNativeLeaseCancellation(t.Context(), hubscope.NativeScope{Organization: organization, Project: project}, issueID, false)
	if err != nil || prepared == nil {
		t.Fatalf("expired attempt without run event: prepared=%v error=%v", prepared, err)
	}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.ExpireWithCancellation(t.Context(), leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, prepared.AttemptCancellation())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
		expired, err := r.Lease(t.Context(), lease.LeaseID)
		if err != nil {
			return err
		}
		attempt, err := r.Attempt(t.Context(), attemptID)
		if err != nil {
			return err
		}
		if expired.ReleasedAt == nil || expired.ReleaseReason != "expired" || attempt.Status != "cancelled" || attempt.Sequence != 2 {
			return fmt.Errorf("expiry lease=%+v attempt=%+v", expired, attempt)
		}
		event, err := r.LatestRunEvent(t.Context(), project, attemptID)
		if err != nil {
			return err
		}
		stored, err := eventstore.NewContent(f.service.RunDetailStore()).Event(t.Context(), event)
		if err != nil {
			return err
		}
		run := stored.Data.Run
		if event.Type != "run.finished" || stored.AggregateID != issue.WorkItemID || run == nil || run.AttemptID != attemptID || run.RunID != runID || run.Outcome != "cancelled" || run.Sequence != 2 || run.PolicyID != hubTestPolicy().ID || string(run.LeaseID) != lease.LeaseID || int64(run.FencingToken) != lease.FencingToken || run.TerminalFailure == nil {
			return fmt.Errorf("cancelled run event=%+v run=%+v", event, run)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
