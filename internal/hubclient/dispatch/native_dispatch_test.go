package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hostpressure"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/testsupport"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type acceptedDispatchScheduling struct {
	*Scheduler
	candidates []connector.Issue
}

func (s *acceptedDispatchScheduling) FetchCandidateIssues(context.Context, orchestrator.SchedulingRequest) ([]connector.Issue, error) {
	candidates := s.candidates
	s.candidates = nil
	return candidates, nil
}

type refusedDispatchAttempts struct {
	beforeStart func()
	starts      atomic.Int64
}

func (*refusedDispatchAttempts) WorkAttempt(context.Context, int64) (store.WorkAttempt, error) {
	return store.WorkAttempt{}, errors.New("attempt was not started")
}

func (*refusedDispatchAttempts) RecordWorkAttemptHeartbeat(context.Context, store.WorkAttemptHeartbeat) error {
	return errors.New("attempt was not started")
}

func (*refusedDispatchAttempts) CompleteWorkAttempt(context.Context, store.WorkAttemptCompletion) error {
	return errors.New("attempt was not started")
}

func (*refusedDispatchAttempts) ListActiveWorkAttempts(context.Context, store.WorkAttemptQuery) ([]store.WorkAttempt, error) {
	return nil, nil
}

func (*refusedDispatchAttempts) ListRecentTerminalWorkAttempts(context.Context, store.WorkAttemptHistoryQuery) ([]store.WorkAttempt, error) {
	return nil, nil
}

func (*refusedDispatchAttempts) TimeoutExpiredWorkAttempts(context.Context, store.WorkAttemptTimeout) ([]store.WorkAttempt, error) {
	return nil, nil
}

func (*refusedDispatchAttempts) RecordSchedulerDecision(context.Context, store.SchedulerDecision) (int64, error) {
	return 0, nil
}

func (*refusedDispatchAttempts) ListRecentSchedulerDecisions(context.Context, store.SchedulerDecisionQuery) ([]store.SchedulerDecision, error) {
	return nil, nil
}

func (s *refusedDispatchAttempts) StartWorkAttempt(context.Context, store.WorkAttemptStart) (int64, error) {
	s.starts.Add(1)
	s.beforeStart()
	return 0, errors.New("attempt store unavailable")
}

func TestNativeAcceptedClaimDispatchRefusals(t *testing.T) {
	for _, refusal := range []string{"memory_pressure_high", "io_pressure_high", "cpu_pressure_high", "worker_host_unavailable", "work_attempt_start_failed"} {
		t.Run(refusal, func(t *testing.T) {
			h := newNativeChangeHubTransport(t, "Human Review", hubserverPlanStates(), true)
			fixtureClient(h.admin.Transport()).baseURL.Scheme = "https"
			identityPath := filepath.Join(t.TempDir(), "private", "identity.json")
			file, err := runnerauth.Initialize(identityPath, fixtureClient(h.admin.Transport()).baseURL.String())
			if err != nil {
				t.Fatal(err)
			}
			enrollment, err := h.admin.Transport().CreateRunnerEnrollment(t.Context(), h.organization, runnerauth.EnrollmentRequest{Binding: file.Identity.Binding, ProjectIDs: []tracker.ProjectID{h.project}, Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate}, TTLSeconds: 60})
			if err != nil {
				t.Fatal(err)
			}
			redemption := runnerauth.Redemption{Binding: file.Identity.Binding, Credential: file.Credential, Hostname: "example", DisplayName: "Example runner", Capacity: 2, Version: "test", BackendIsolation: isolation.Report{"codex": {isolation.Sandbox, isolation.NativeTrusted}}}
			if err := fixtureRunnerRequest(t, h.admin.Transport(), enrollment.Token, http.MethodPost, "/api/v2/organizations/"+string(h.organization)+"/runner-enrollments/redeem", redemption, &file.Identity); err != nil {
				t.Fatal(err)
			}
			if err := runnerauth.Save(identityPath, file); err != nil {
				t.Fatal(err)
			}
			client, err := newTestClient(t, Config{URL: file.HubURL, IdentityFile: identityPath, HTTPClient: &http.Client{Transport: h.failChanges}})
			if err != nil {
				t.Fatal(err)
			}
			h.native, err = client.Native(h.organization, h.project)
			if err != nil {
				t.Fatal(err)
			}
			h.scheduler, err = newTestScheduler(client, SchedulerConfig{OrganizationID: h.organization, NativeProjects: map[string]tracker.ProjectID{"local": h.project}, Machine: Machine{ID: file.Identity.MachineID, Hostname: redemption.Hostname, Capacity: 2, Version: "test", BackendIsolation: redemption.BackendIsolation}, HeartbeatInterval: 30 * time.Second, LeaseTTL: 90 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			unrelated := h.createInProgress(t, "Unrelated execution")
			h.claim(t, unrelated.ID)
			active := h.scheduler.RunExecution(unrelated.ID).(fixtureLifecycle)
			if err := active.Start(t.Context(), tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
				t.Fatal(err)
			}
			active.SetDiffSource(nativeChangeDiff(nativeChangeFixtureHead("c")))
			checkpoint := tracker.NativeCheckpoint{Resume: "fresh_checkout", Storage: "local_only", Availability: "available", WorktreeState: "clean", HeadSHA: nativeChangeFixtureHead("c"), ExternalEffect: "none", EffectState: "none"}
			if err := active.Checkpoint(t.Context(), checkpoint); err != nil {
				t.Fatal(err)
			}
			var stopped atomic.Bool
			if err := active.KeepWorker(func(context.Context) error { stopped.Store(true); return nil }, nil); err != nil {
				t.Fatal(err)
			}
			before, err := h.admin.Recovery(t.Context(), tracker.NativeWorkItemID(unrelated.ID))
			if err != nil || len(before.Attempts) != 1 || before.Attempts[0].Checkpoint == nil {
				t.Fatalf("retained source setup: %+v, %v", before.Attempts, err)
			}
			item := createIndependentNativeIssue(t, h.admin, tracker.CreateIssue{Mutation: nativeMutationKey(), Title: "Accepted dispatch candidate", Body: issueContractTestSections, State: "Todo"})
			issue := h.claim(t, string(item.WorkItemID))
			if refusal == "work_attempt_start_failed" && h.scheduler.RunExecution(issue.ID) == nil {
				t.Fatal("could not allocate a native execution before the startup refusal")
			}
			lease := h.scheduler.nativeClaims[issue.ID].lease
			var releaseMu sync.Mutex
			var releases []tracker.NativeLeaseMutation
			fixtureClient(client).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
				if strings.HasSuffix(request.URL.Path, "/release") {
					data, err := io.ReadAll(request.Body)
					if err != nil {
						return nil, err
					}
					request.Body = io.NopCloser(bytes.NewReader(data))
					var mutation tracker.NativeLeaseMutation
					if err := json.Unmarshal(data, &mutation); err != nil {
						return nil, err
					}
					if !strings.HasSuffix(request.URL.Path, "/leases/"+string(lease.ID)+"/release") || mutation.FencingToken != lease.FencingToken || mutation.Reason != "released" || mutation.CancelAttempt || !h.scheduler.now().Before(lease.ExpiresAt) {
						t.Errorf("release changed lease authority or expired: path=%s mutation=%+v", request.URL.Path, mutation)
					}
					releaseMu.Lock()
					releases = append(releases, mutation)
					releaseMu.Unlock()
				}
				return h.failChanges.RoundTrip(request)
			}))
			attempts := &refusedDispatchAttempts{beforeStart: func() {
				h.scheduler.mu.Lock()
				defer h.scheduler.mu.Unlock()
				if execution := h.scheduler.nativeClaims[issue.ID].execution; execution == nil || execution.CompletionData().Identity != nil {
					t.Error("startup did not reach an allocated, unstarted native execution")
				}
			}}
			if refusal == "worker_host_unavailable" {
				h.scheduler.prepareProject = func(context.Context, string) error { return errors.New("execution artifact unavailable") }
			}
			readPressure := func(kind string) func(context.Context) (hostpressure.Sample, error) {
				return func(context.Context) (hostpressure.Sample, error) {
					sample := hostpressure.Sample{ObservedAt: time.Now()}
					if refusal == kind {
						sample.Some.Avg10, sample.Some.Avg60, sample.Full.Avg10 = 99, 99, 99
					}
					return sample, nil
				}
			}
			orch, err := orchestrator.New(orchestrator.Config{Project: scheduler.ProjectCandidate{ID: "local"}, Policy: h.descriptor, Plan: gate.PlanConfig{Enabled: true, Review: gate.PlanReviewAutomated}, PollInterval: time.Hour, MaxConcurrentAgents: 2, ActiveStates: []string{"Todo", "In Progress"}, TerminalStates: []string{"Done"}, MemoryPressureSomeAvg60Max: 1, IOPressureFullAvg10Max: 1, CPUPressureSomeAvg10Max: 1}, orchestrator.Dependencies{Connector: h.connector, Scheduling: &acceptedDispatchScheduling{Scheduler: h.scheduler, candidates: []connector.Issue{issue}}, Runner: orchestrator.FakeRunner{}, WorkAttempts: attempts, ReadMemoryPressure: readPressure("memory_pressure_high"), ReadIOPressure: readPressure("io_pressure_high"), ReadCPUPressure: readPressure("cpu_pressure_high"), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			if err != nil {
				t.Fatal(err)
			}
			beforeRefusal := time.Now().UTC().Truncate(time.Microsecond)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- orch.Run(ctx) }()
			t.Cleanup(func() {
				cancel()
				if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
					t.Error(err)
				}
			})
			var state orchestrator.State
			testenv.WaitUntil(t, t.Context(), func() error {
				state, err = orch.State(t.Context())
				if err != nil {
					return err
				}
				if state.LastRefreshAt.IsZero() {
					return errors.New("initial dispatch tick has not finished")
				}
				return nil
			})
			afterRefusal := time.Now().UTC().Add(time.Microsecond)
			releaseMu.Lock()
			releaseCount := len(releases)
			releaseMu.Unlock()
			if releaseCount != 1 {
				t.Fatalf("remote releases=%d starts=%d decisions=%+v; want exact fenced release before expiry", releaseCount, attempts.starts.Load(), state.SchedulerDecisions)
			}
			if _, err := h.native.ValidateLease(t.Context(), lease); err == nil {
				t.Fatal("idle accepted claim remains valid on the Hub")
			}
			found := false
			for _, decision := range state.SchedulerDecisions {
				if decision.IssueID == issue.ID && decision.Result == "skipped" && decision.Reason == refusal {
					found = true
				}
			}
			if !found {
				t.Fatalf("missing refusal %q: %+v", refusal, state.SchedulerDecisions)
			}
			if refusal == "work_attempt_start_failed" && attempts.starts.Load() != 1 {
				t.Fatal("durable startup failure was not exercised")
			}
			candidate, err := h.admin.Recovery(t.Context(), lease.WorkItemID)
			if err != nil || len(candidate.Attempts) != 0 || len(state.Running) != 0 {
				t.Fatalf("refusal started an unexpected execution: attempts=%+v running=%+v error=%v", candidate.Attempts, state.Running, err)
			}
			wantStage := tracker.StartRefusalStageDispatch
			if refusal == "work_attempt_start_failed" {
				wantStage = tracker.StartRefusalStageWorkAttemptStart
			}
			wantEvidenceID := fmt.Sprintf("dispatch_refusal:%s:%s:%s:%d", h.organization, h.project, lease.ID, lease.FencingToken)
			if len(candidate.StartRefusals) != 1 {
				t.Fatalf("start refusals = %+v, want 1 receipt", candidate.StartRefusals)
			}
			gotReceipt := candidate.StartRefusals[0]
			if gotReceipt.Reservation != lease.ID || gotReceipt.RunnerID != file.Identity.RunnerID || gotReceipt.WorkItemID != lease.WorkItemID || gotReceipt.Generation != lease.FencingToken || gotReceipt.Stage != wantStage || gotReceipt.Signature != refusal || gotReceipt.RefusedAt.Before(beforeRefusal) || gotReceipt.RefusedAt.After(afterRefusal) || gotReceipt.EvidenceID != wantEvidenceID {
				t.Fatalf("start refusal receipt = %+v, want reservation=%s runner=%s item=%s generation=%d stage=%s signature=%s refused_at in [%s, %s] evidence=%s", gotReceipt, lease.ID, file.Identity.RunnerID, lease.WorkItemID, lease.FencingToken, wantStage, refusal, beforeRefusal, afterRefusal, wantEvidenceID)
			}
			h.scheduler.mu.Lock()
			_, stillAccepted := h.scheduler.nativeClaims[issue.ID]
			h.scheduler.mu.Unlock()
			if stillAccepted {
				t.Fatal("released idle claim remains in the dispatch owner")
			}
			after, err := h.admin.Recovery(t.Context(), tracker.NativeWorkItemID(unrelated.ID))
			if err != nil || !reflect.DeepEqual(before.Attempts, after.Attempts) || stopped.Load() {
				t.Fatalf("unrelated execution or retained source changed: %+v, %v", after.Attempts, err)
			}
			if _, err := h.native.ValidateLease(t.Context(), active.Recovery().Lease); err != nil {
				t.Fatalf("unrelated lease lost: %v", err)
			}
		})
	}
}

type countingProviderRunner struct {
	starts *atomic.Int64
}

func (r countingProviderRunner) Run(context.Context, runner.RunRequest) (runner.RunResult, error) {
	r.starts.Add(1)
	return runner.RunResult{FinalState: runner.FinalStateCompleted}, nil
}

func TestNativePreStartRefusalReceiptsRoundTrip(t *testing.T) {
	database := testsupport.DispatchPostgresDatabaseAlways(t)
	h := newNativeChangeHubConfigured(t, "Human Review", hubserverPlanStates(), true, false, testsupport.DispatchPostgresOrganizationConfigAlways(t, hubserver.Config{Conversation: &hubserver.ConversationConfig{Enabled: true}}, database))
	fixtureClient(h.admin.Transport()).baseURL.Scheme = "https"
	identityPath := filepath.Join(t.TempDir(), "private", "identity.json")
	file, err := runnerauth.Initialize(identityPath, fixtureClient(h.admin.Transport()).baseURL.String())
	if err != nil {
		t.Fatal(err)
	}
	enrollment, err := h.admin.Transport().CreateRunnerEnrollment(t.Context(), h.organization, runnerauth.EnrollmentRequest{Binding: file.Identity.Binding, ProjectIDs: []tracker.ProjectID{h.project}, Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate}, TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	redemption := runnerauth.Redemption{Binding: file.Identity.Binding, Credential: file.Credential, Hostname: "example", DisplayName: "Example runner", Capacity: 2, Version: "test", BackendIsolation: isolation.Report{"codex": {isolation.Sandbox, isolation.NativeTrusted}}}
	if err := fixtureRunnerRequest(t, h.admin.Transport(), enrollment.Token, http.MethodPost, "/api/v2/organizations/"+string(h.organization)+"/runner-enrollments/redeem", redemption, &file.Identity); err != nil {
		t.Fatal(err)
	}
	if err := runnerauth.Save(identityPath, file); err != nil {
		t.Fatal(err)
	}

	var dropNextReleaseResponse atomic.Bool
	var releaseRequests atomic.Int64
	client, err := newTestClient(t, Config{URL: file.HubURL, IdentityFile: identityPath, HTTPClient: &http.Client{Transport: h.failChanges}})
	if err != nil {
		t.Fatal(err)
	}
	fixtureClient(client).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
		if strings.HasSuffix(request.URL.Path, "/release") {
			releaseRequests.Add(1)
			resp, err := h.failChanges.RoundTrip(request)
			if err == nil && dropNextReleaseResponse.CompareAndSwap(true, false) {
				_ = resp.Body.Close()
				return nil, io.ErrUnexpectedEOF
			}
			return resp, err
		}
		return h.failChanges.RoundTrip(request)
	}))
	h.native, err = client.Native(h.organization, h.project)
	if err != nil {
		t.Fatal(err)
	}
	h.scheduler, err = newTestScheduler(client, SchedulerConfig{OrganizationID: h.organization, NativeProjects: map[string]tracker.ProjectID{"local": h.project}, Machine: Machine{ID: file.Identity.MachineID, Hostname: redemption.Hostname, Capacity: 2, Version: "test", BackendIsolation: redemption.BackendIsolation}, HeartbeatInterval: 30 * time.Second, LeaseTTL: 90 * time.Second})
	if err != nil {
		t.Fatal(err)
	}

	item := createIndependentNativeIssue(t, h.admin, tracker.CreateIssue{Mutation: nativeMutationKey(), Title: "Pre-start refusal target", Body: issueContractTestSections, State: "Todo"})

	runRefusedTick := func(issue connector.Issue, refusal string) {
		t.Helper()
		if refusal == "worker_host_unavailable" {
			h.scheduler.prepareProject = func(context.Context, string) error { return errors.New("execution artifact unavailable") }
		} else {
			h.scheduler.prepareProject = nil
		}
		readPressure := func(kind string) func(context.Context) (hostpressure.Sample, error) {
			return func(context.Context) (hostpressure.Sample, error) {
				sample := hostpressure.Sample{ObservedAt: time.Now()}
				if refusal == kind {
					sample.Some.Avg10, sample.Some.Avg60, sample.Full.Avg10 = 99, 99, 99
				}
				return sample, nil
			}
		}
		var providerStarts atomic.Int64
		attempts := &refusedDispatchAttempts{}
		orch, err := orchestrator.New(orchestrator.Config{Project: scheduler.ProjectCandidate{ID: "local"}, Policy: h.descriptor, Plan: gate.PlanConfig{Enabled: true, Review: gate.PlanReviewAutomated}, PollInterval: time.Hour, MaxConcurrentAgents: 2, ActiveStates: []string{"Todo", "In Progress"}, TerminalStates: []string{"Done"}, MemoryPressureSomeAvg60Max: 1, IOPressureFullAvg10Max: 1, CPUPressureSomeAvg10Max: 1}, orchestrator.Dependencies{Connector: h.connector, Scheduling: &acceptedDispatchScheduling{Scheduler: h.scheduler, candidates: []connector.Issue{issue}}, Runner: countingProviderRunner{starts: &providerStarts}, WorkAttempts: attempts, ReadMemoryPressure: readPressure("memory_pressure_high"), ReadIOPressure: readPressure("io_pressure_high"), ReadCPUPressure: readPressure("cpu_pressure_high"), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- orch.Run(ctx) }()
		testenv.WaitUntil(t, t.Context(), func() error {
			state, err := orch.State(t.Context())
			if err != nil {
				return err
			}
			if state.LastRefreshAt.IsZero() {
				return errors.New("dispatch tick has not finished")
			}
			return nil
		})
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if providerStarts.Load() != 0 || attempts.starts.Load() != 0 {
			t.Fatalf("refusal %q started provider: provider=%d attempts=%d", refusal, providerStarts.Load(), attempts.starts.Load())
		}
	}

	// 1) First reserved start denied before provider creation with a lost HTTP response.
	firstIssue := h.claim(t, string(item.WorkItemID))
	firstLease := h.scheduler.nativeClaims[firstIssue.ID].lease
	dropNextReleaseResponse.Store(true)
	beforeFirst := time.Now().UTC().Truncate(time.Microsecond)
	runRefusedTick(firstIssue, "memory_pressure_high")
	afterFirst := time.Now().UTC().Add(time.Microsecond)
	if releaseRequests.Load() < 2 {
		t.Fatalf("release requests after lost response = %d, want >= 2", releaseRequests.Load())
	}

	// 2) Second reserved start denied before provider creation with a different signature.
	secondIssue := h.claim(t, string(item.WorkItemID))
	secondLease := h.scheduler.nativeClaims[secondIssue.ID].lease
	if secondLease.ID == firstLease.ID || secondLease.FencingToken == firstLease.FencingToken {
		t.Fatalf("second reservation did not advance: first=%+v second=%+v", firstLease, secondLease)
	}
	beforeSecond := time.Now().UTC().Truncate(time.Microsecond)
	runRefusedTick(secondIssue, "worker_host_unavailable")
	afterSecond := time.Now().UTC().Add(time.Microsecond)

	// Verify exact 2 receipts and 0 provider attempts.
	recovery, err := h.admin.Recovery(t.Context(), item.WorkItemID)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovery.Attempts) != 0 {
		t.Fatalf("pre-start refusals invented attempts: %+v", recovery.Attempts)
	}
	if len(recovery.StartRefusals) != 2 {
		t.Fatalf("start refusals = %+v, want exactly 2", recovery.StartRefusals)
	}
	byReservation := map[tracker.LeaseID]tracker.NativeStartRefusalReceipt{}
	for _, receipt := range recovery.StartRefusals {
		byReservation[receipt.Reservation] = receipt
	}
	for _, want := range []struct {
		lease     tracker.NativeLease
		signature string
		before    time.Time
		after     time.Time
	}{
		{firstLease, "memory_pressure_high", beforeFirst, afterFirst},
		{secondLease, "worker_host_unavailable", beforeSecond, afterSecond},
	} {
		got, ok := byReservation[want.lease.ID]
		if !ok {
			t.Fatalf("missing receipt for reservation %s in %+v", want.lease.ID, recovery.StartRefusals)
		}
		wantEvidence := fmt.Sprintf("dispatch_refusal:%s:%s:%s:%d", h.organization, h.project, want.lease.ID, want.lease.FencingToken)
		if got.RunnerID != file.Identity.RunnerID || got.WorkItemID != item.WorkItemID || got.Generation != want.lease.FencingToken || got.Stage != tracker.StartRefusalStageDispatch || got.Signature != want.signature || got.RefusedAt.Before(want.before) || got.RefusedAt.After(want.after) || got.EvidenceID != wantEvidence {
			t.Fatalf("receipt mismatch: got=%+v want reservation=%s runner=%s item=%s generation=%d signature=%s refused_at in [%s, %s] evidence=%s", got, want.lease.ID, file.Identity.RunnerID, item.WorkItemID, want.lease.FencingToken, want.signature, want.before, want.after, wantEvidence)
		}
	}
	firstReceipt := byReservation[firstLease.ID]

	// Refusal receipt grants no execution authority.
	if _, err := h.native.ValidateLease(t.Context(), firstLease); err == nil {
		t.Fatal("refused reservation still grants lease authority")
	}

	// Ordinary non-refusal release of an unstarted reservation leaves no refusal receipt.
	h.scheduler.prepareProject = nil
	ordinaryIssue := h.claim(t, string(item.WorkItemID))
	if err := h.scheduler.ReleaseClaim(t.Context(), ordinaryIssue.ID, "orchestrator_release"); err != nil {
		t.Fatalf("ordinary unstarted release failed: %v", err)
	}
	afterOrdinary, err := h.admin.Recovery(t.Context(), item.WorkItemID)
	if err != nil || len(afterOrdinary.StartRefusals) != 2 || len(afterOrdinary.Attempts) != 0 {
		t.Fatalf("ordinary release mutated refusal count: refusals=%d attempts=%d err=%v", len(afterOrdinary.StartRefusals), len(afterOrdinary.Attempts), err)
	}

	// 3) Reserve a third start, reopen the Hub and controller client, and repeat report #1.
	thirdIssue := h.claim(t, string(item.WorkItemID))
	thirdLease := h.scheduler.nativeClaims[thirdIssue.ID].lease
	reopenedAdmin := h.reopen(t)
	restartedClient, err := newTestClient(t, Config{URL: file.HubURL, IdentityFile: identityPath, HTTPClient: &http.Client{Transport: h.failChanges}})
	if err != nil {
		t.Fatal(err)
	}
	restartedNative, err := restartedClient.Native(h.organization, h.project)
	if err != nil {
		t.Fatal(err)
	}
	if err := restartedNative.ReleaseWithRefusal(t.Context(), firstLease, "released", &tracker.NativePreStartRefusal{
		Stage:     tracker.StartRefusalStageDispatch,
		Signature: "MEMORY_PRESSURE_HIGH",
		RefusedAt: time.Now().UTC().Add(time.Minute),
	}); err != nil {
		t.Fatalf("replayed refusal after Hub and controller restart failed: %v", err)
	}
	// Duplicate refusal must never release another lease (thirdLease stays valid) and must preserve the original receipt.
	if _, err := restartedNative.ValidateLease(t.Context(), thirdLease); err != nil {
		t.Fatalf("duplicate refusal released active third lease: %v", err)
	}
	afterReplay, err := reopenedAdmin.Recovery(t.Context(), item.WorkItemID)
	if err != nil || len(afterReplay.StartRefusals) != 2 || len(afterReplay.Attempts) != 0 {
		t.Fatalf("after replay recovery: refusals=%d attempts=%d err=%v", len(afterReplay.StartRefusals), len(afterReplay.Attempts), err)
	}
	var replayedFirst tracker.NativeStartRefusalReceipt
	for _, receipt := range afterReplay.StartRefusals {
		if receipt.Reservation == firstLease.ID {
			replayedFirst = receipt
		}
	}
	if !reflect.DeepEqual(replayedFirst, firstReceipt) {
		t.Fatalf("first receipt mutated on replay: got=%+v want=%+v", replayedFirst, firstReceipt)
	}
	// Conflicting signature replay on firstLease must be rejected.
	if err := restartedNative.ReleaseWithRefusal(t.Context(), firstLease, "released", &tracker.NativePreStartRefusal{
		Stage:     tracker.StartRefusalStageDispatch,
		Signature: "cpu_pressure_high",
		RefusedAt: time.Now().UTC(),
	}); err == nil {
		t.Fatal("conflicting refusal replay succeeded")
	}

	// 4) Stale generation has no effect.
	staleLease := thirdLease
	staleLease.FencingToken = thirdLease.FencingToken - 1
	if err := restartedNative.ReleaseWithRefusal(t.Context(), staleLease, "released", &tracker.NativePreStartRefusal{
		Stage:     tracker.StartRefusalStageDispatch,
		Signature: "cpu_pressure_high",
		RefusedAt: time.Now().UTC(),
	}); err == nil {
		t.Fatal("stale generation refusal succeeded")
	}
	if _, err := restartedNative.ValidateLease(t.Context(), thirdLease); err != nil {
		t.Fatalf("stale generation refusal affected active third lease: %v", err)
	}

	// 5) Another populated tenant in the same PostgreSQL database has no effect in either direction.
	other := newNativeChangeHubConfigured(t, "Human Review", hubserverPlanStates(), true, false, testsupport.DispatchPostgresOrganizationConfigAlways(t, hubserver.Config{Conversation: &hubserver.ConversationConfig{Enabled: true}}, database))
	fixtureClient(other.admin.Transport()).baseURL.Scheme = "https"
	otherItem := createIndependentNativeIssue(t, other.admin, tracker.CreateIssue{Mutation: nativeMutationKey(), Title: "Other tenant item", Body: issueContractTestSections, State: "Todo"})
	otherIdentityPath := filepath.Join(t.TempDir(), "other", "identity.json")
	otherFile, err := runnerauth.Initialize(otherIdentityPath, fixtureClient(other.admin.Transport()).baseURL.String())
	if err != nil {
		t.Fatal(err)
	}
	otherEnrollment, err := other.admin.Transport().CreateRunnerEnrollment(t.Context(), other.organization, runnerauth.EnrollmentRequest{Binding: otherFile.Identity.Binding, ProjectIDs: []tracker.ProjectID{other.project}, Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate}, TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	otherRedemption := runnerauth.Redemption{Binding: otherFile.Identity.Binding, Credential: otherFile.Credential, Hostname: "other-example", DisplayName: "Other runner", Capacity: 2, Version: "test", BackendIsolation: isolation.Report{"codex": {isolation.Sandbox, isolation.NativeTrusted}}}
	if err := fixtureRunnerRequest(t, other.admin.Transport(), otherEnrollment.Token, http.MethodPost, "/api/v2/organizations/"+string(other.organization)+"/runner-enrollments/redeem", otherRedemption, &otherFile.Identity); err != nil {
		t.Fatal(err)
	}
	requireHTTPStatus := func(label string, err error, allowed ...int) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s succeeded unexpectedly", label)
		}
		var statusErr interface{ HTTPStatusCode() int }
		if !errors.As(err, &statusErr) {
			t.Fatalf("%s returned non-HTTP error %v", label, err)
		}
		got := statusErr.HTTPStatusCode()
		for _, code := range allowed {
			if got == code {
				return
			}
		}
		t.Fatalf("%s HTTP status = %d, want one of %v (err=%v)", label, got, allowed, err)
	}
	ownReleasePath := "/api/v2/organizations/" + string(h.organization) + "/projects/" + string(h.project) + "/leases/" + string(thirdLease.ID) + "/release"
	requireHTTPStatus("other tenant runner releasing first tenant lease", fixtureRunnerRequest(t, reopenedAdmin.Transport(), otherFile.Credential, http.MethodPost, ownReleasePath, tracker.NativeLeaseMutation{
		FencingToken: thirdLease.FencingToken,
		Reason:       "released",
		PreStartRefusal: &tracker.NativePreStartRefusal{
			Stage:     tracker.StartRefusalStageDispatch,
			Signature: "cpu_pressure_high",
			RefusedAt: time.Now().UTC(),
		},
	}, nil), http.StatusUnauthorized, http.StatusForbidden)
	otherReleasePath := "/api/v2/organizations/" + string(other.organization) + "/projects/" + string(other.project) + "/leases/" + string(thirdLease.ID) + "/release"
	requireHTTPStatus("first tenant runner releasing under other tenant route", fixtureRunnerRequest(t, other.admin.Transport(), file.Credential, http.MethodPost, otherReleasePath, tracker.NativeLeaseMutation{
		FencingToken: thirdLease.FencingToken,
		Reason:       "released",
		PreStartRefusal: &tracker.NativePreStartRefusal{
			Stage:     tracker.StartRefusalStageDispatch,
			Signature: "cpu_pressure_high",
			RefusedAt: time.Now().UTC(),
		},
	}, nil), http.StatusUnauthorized, http.StatusForbidden)
	requireHTTPStatus("other tenant authenticated runner targeting first tenant lease ID", fixtureRunnerRequest(t, other.admin.Transport(), otherFile.Credential, http.MethodPost, otherReleasePath, tracker.NativeLeaseMutation{
		FencingToken: thirdLease.FencingToken,
		Reason:       "released",
		PreStartRefusal: &tracker.NativePreStartRefusal{
			Stage:     tracker.StartRefusalStageDispatch,
			Signature: "cpu_pressure_high",
			RefusedAt: time.Now().UTC(),
		},
	}, nil), http.StatusNotFound, http.StatusConflict)
	if _, err := restartedNative.ValidateLease(t.Context(), thirdLease); err != nil {
		t.Fatalf("cross-tenant refusal affected active third lease: %v", err)
	}
	otherRecovery, err := other.admin.Recovery(t.Context(), otherItem.WorkItemID)
	if err != nil || len(otherRecovery.StartRefusals) != 0 || len(otherRecovery.Attempts) != 0 {
		t.Fatalf("other tenant recovery contaminated: refusals=%+v attempts=%+v err=%v", otherRecovery.StartRefusals, otherRecovery.Attempts, err)
	}

	// 6) Secrets / command arguments in refusal signature are rejected.
	if err := restartedNative.ReleaseWithRefusal(t.Context(), thirdLease, "released", &tracker.NativePreStartRefusal{
		Stage:     tracker.StartRefusalStageDispatch,
		Signature: "exec --token=secret123",
		RefusedAt: time.Now().UTC(),
	}); err == nil {
		t.Fatal("refusal containing command arguments/secrets was accepted")
	}
	if _, err := restartedNative.ValidateLease(t.Context(), thirdLease); err != nil {
		t.Fatalf("invalid signature refusal affected active third lease: %v", err)
	}

	// Still exact 2 receipts and 0 attempts before healthy start.
	beforeHealthy, err := h.admin.Recovery(t.Context(), item.WorkItemID)
	if err != nil || len(beforeHealthy.StartRefusals) != 2 || len(beforeHealthy.Attempts) != 0 {
		t.Fatalf("before healthy start: refusals=%d attempts=%d err=%v", len(beforeHealthy.StartRefusals), len(beforeHealthy.Attempts), err)
	}

	// 7) Healthy start remains distinguishable and cannot record a pre-start refusal once started.
	exec := h.scheduler.RunExecution(thirdIssue.ID).(fixtureLifecycle)
	if err := exec.Start(t.Context(), tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
		t.Fatalf("healthy start failed: %v", err)
	}
	if err := restartedNative.ReleaseWithRefusal(t.Context(), thirdLease, "released", &tracker.NativePreStartRefusal{
		Stage:     tracker.StartRefusalStageDispatch,
		Signature: "memory_pressure_high",
		RefusedAt: time.Now().UTC(),
	}); err == nil {
		t.Fatal("pre-start refusal succeeded after healthy attempt started")
	}
	afterHealthy, err := h.admin.Recovery(t.Context(), item.WorkItemID)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterHealthy.Attempts) != 1 || len(afterHealthy.StartRefusals) != 2 {
		t.Fatalf("after healthy start: attempts=%d refusals=%d, want 1 attempt and 2 refusals", len(afterHealthy.Attempts), len(afterHealthy.StartRefusals))
	}
	if afterHealthy.Attempts[0].LeaseID != thirdLease.ID {
		t.Fatalf("healthy attempt lease = %s, want %s", afterHealthy.Attempts[0].LeaseID, thirdLease.ID)
	}
}
