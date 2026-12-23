package nativechange

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestNativeExecutionRecordUsage(t *testing.T) {
	t.Parallel()
	execution := &nativeExecution{}
	entry := tracker.NativeUsage{Provider: "codex", Model: "gpt-6-astra", Input: 100, CachedInput: 40, Output: 12, CostEstimate: 0.004, Currency: "USD"}
	// No identity yet: the usage is remembered, not reported.
	if err := execution.RecordUsage(t.Context(), entry); err != nil {
		t.Fatalf("RecordUsage() = %v, want nil", err)
	}
	if err := execution.RecordUsage(t.Context(), entry); err != nil {
		t.Fatalf("RecordUsage() = %v, want nil", err)
	}
	if len(execution.usageSources) != 1 || execution.usageSources[0].Input != 200 || execution.usageSources[0].Output != 24 {
		t.Fatalf("accumulated usage = %+v, want one entry of 200 input and 24 output", execution.usageSources)
	}
	// A provider or model the runner could not name is not usable usage.
	if err := execution.RecordUsage(t.Context(), tracker.NativeUsage{Input: 10}); err != nil {
		t.Fatalf("RecordUsage(nameless) = %v, want nil", err)
	}
	if len(execution.usageSources) != 1 {
		t.Fatalf("usage after a nameless report = %+v, want it unchanged", execution.usageSources)
	}
	first := procgroup.Usage{PeakMemoryBytes: 4096, UserCPUSeconds: 1.25, SystemCPUSeconds: 0.5, WallSeconds: 2}
	execution.RecordProcessUsage(first)
	snapshot := execution.data.ProcessUsage
	if snapshot == nil || *snapshot != first {
		t.Fatalf("recorded process usage = %+v, want %+v", snapshot, first)
	}
	execution.RecordProcessUsage(procgroup.Usage{PeakMemoryBytes: 2048, UserCPUSeconds: 2, SystemCPUSeconds: 0.25, WallSeconds: 3})
	want := procgroup.Usage{PeakMemoryBytes: 4096, UserCPUSeconds: 3.25, SystemCPUSeconds: 0.75, WallSeconds: 5}
	if got := execution.data.ProcessUsage; got == nil || *got != want {
		t.Fatalf("accumulated process usage = %+v, want %+v", got, want)
	}
	if *snapshot != first {
		t.Fatalf("earlier process usage changed to %+v, want %+v", *snapshot, first)
	}

}

func TestNativeUsageBudgetRefusalKeepsTurnLive(t *testing.T) {
	t.Parallel()
	for _, batched := range []bool{false, true} {
		name := "single event"
		if batched {
			name = "observation batch"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				var requests [][]byte
				var accepted []tracker.NativeRunEvent
				allowObservations := make(chan struct{})
				releaseObservations := sync.OnceFunc(func() { close(allowObservations) })
				defer releaseObservations()
				verdicts := 0
				client, err := newTestClient(t, Config{URL: "http://hub.example.test", TokenSource: func() string { return "worker" }, HTTPClient: &http.Client{Transport: executionRoundTrip(func(request *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(request.Body)
					if err != nil {
						return nil, err
					}
					jsonResponse := func(raw []byte) (*http.Response, error) {
						return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(raw)), Request: request}, nil
					}
					switch {
					case strings.HasSuffix(request.URL.Path, "/validate"):
						return jsonResponse([]byte("{}"))
					case strings.HasSuffix(request.URL.Path, "/progress"):
						var publication progresscheck.Publication
						if err := json.Unmarshal(body, &publication); err != nil {
							return nil, err
						}
						verdicts++
						raw, err := json.Marshal(progresscheck.RoundVerdict{RoundInput: publication.RoundInput, AttemptID: publication.AttemptID, PolicyID: publication.PolicyID})
						if err != nil {
							return nil, err
						}
						return jsonResponse(raw)
					}
					requests = append(requests, body)
					<-allowObservations
					var event tracker.NativeRunEvent
					if err := json.Unmarshal(body, &event); err != nil {
						return nil, err
					}
					if request.Method != http.MethodPost || !strings.HasSuffix(request.URL.Path, "/events") || len(event.Data.Usage) != 1 {
						return nil, errors.New("usage did not reach the event publication boundary")
					}
					if ctx.Err() != nil {
						return nil, context.Cause(ctx)
					}
					if len(requests) == 1 {
						return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": []string{"60"}}, Body: io.NopCloser(strings.NewReader(`{"code":"runner_request_budget"}`)), Request: request}, nil
					}
					accepted = append(accepted, event)
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"accepted":true}`)), Request: request}, nil
				})}})
				if err != nil {
					t.Fatal(err)
				}
				native, err := client.Native("org_example", "prj_example")
				if err != nil {
					t.Fatal(err)
				}
				descriptor := clientTestPolicy()
				lease := tracker.NativeLease{RunDetailBatching: batched, WorkItemID: "wi_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ID: "lease", FencingToken: 1, PolicyID: descriptor.ID}
				claim := nativeClaim{source: fixtureConnector(native), lease: lease, deadline: now.Add(time.Hour)}
				scheduler, err := newTestScheduler(client, SchedulerConfig{Now: time.Now, HeartbeatInterval: time.Second, LeaseTTL: time.Hour, Machine: Machine{ID: "machine", Hostname: "host", Version: "test", Capacity: 1}})
				if err != nil {
					t.Fatal(err)
				}
				fixtureInstallClaim(t, scheduler, claim, descriptor, "project")
				execution := &nativeExecution{scheduler: authority(scheduler), claim: claim, runtimePublishedAt: now, cancel: cancel, data: tracker.NativeRunData{AttemptID: "attempt_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RunID: "run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", LeaseID: lease.ID, FencingToken: lease.FencingToken, Sequence: 1, Identity: &tracker.NativeExecutionIdentity{Role: "code", Backend: "example", Model: "example-model"}, Runtime: &tracker.NativeRuntimeObservation{Phase: "implementation", HeartbeatAt: now}}}
				update := func(revision int64) {
					err := execution.RecordUsage(ctx, tracker.NativeUsage{Provider: "example", Model: "example-model", SourceID: "session_1", Revision: revision, Input: revision * 10, Output: revision})
					if err != nil {
						cancel(err)
						t.Fatalf("usage callback cancelled the live turn: %v", err)
					}
				}
				const count int64 = 50
				for revision := int64(1); revision <= count; revision++ {
					update(revision)
				}
				if len(requests) != 0 {
					t.Fatalf("%d usage updates made %d writes before an authoritative event", count, len(requests))
				}
				verdict := make(chan error, 1)
				go func() {
					verdict <- execution.publishRoundVerdict(ctx, progresscheck.RoundInput{RoundID: "round_1", Action: progresscheck.RoundDone})
				}()
				synctest.Wait()
				select {
				case err := <-verdict:
					releaseObservations()
					if err != nil || verdicts != 1 || len(requests) != 0 {
						t.Fatalf("usage-only verdict made %d observations and %d verdicts: %v", len(requests), verdicts, err)
					}
				default:
					t.Fatal("round verdict waited for a usage-only observation")
				}
				execution.RecordPipelineTiming(gate.PipelineTiming{
					ReceiptID: "timing_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Stage: "finalization", StartedAt: now, FinishedAt: now,
				})
				if err := execution.FlushRuntime(ctx); err != nil {
					t.Fatal(err)
				}
				if len(requests) != 2 || !bytes.Equal(requests[0], requests[1]) || len(accepted) != 1 {
					t.Fatalf("budget retry changed event identity or sent extra writes: requests=%d accepted=%d", len(requests), len(accepted))
				}
				if time.Since(now) != time.Minute || ctx.Err() != nil || execution.data.Outcome != "" {
					t.Fatalf("budget refusal ended the live turn: elapsed=%s cause=%v", time.Since(now), context.Cause(ctx))
				}
				if accepted[0].Data.Usage[0].Input != count*10 || execution.data.Usage[0].Input != count*10 {
					t.Fatalf("heartbeat lost cumulative usage: %+v", accepted[0])
				}
				update(count + 1)
				execution.storedSeq = execution.data.Sequence + 1
				if err := execution.append(ctx, "run.checkpointed", "", &tracker.NativeCheckpoint{Resume: "fresh_checkout"}); err != nil {
					t.Fatal(err)
				}
				last := accepted[len(accepted)-1]
				if ctx.Err() != nil || last.Type != "run.checkpointed" || last.Data.Usage[0].Input != (count+1)*10 {
					t.Fatalf("live turn could not checkpoint after refusal: %+v cause=%v", last, context.Cause(ctx))
				}
			})
		})
	}
}

func TestNativeUsageFinishThenReasonCorrectionDoesNotDoubleCount(t *testing.T) {
	t.Parallel()
	hub := newNativeChangeHub(t, true)
	source := hub.createInProgress(t, "Finish then reason correction usage")
	blocker, err := hub.admin.CreateIssue(t.Context(), tracker.CreateIssue{Mutation: nativeMutationKey(), Title: "Foundation", Body: "Foundation context", State: "Done"})
	if err != nil {
		t.Fatal(err)
	}
	dependent, err := hub.native.Issue(t.Context(), tracker.NativeWorkItemID(source.ID))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hub.admin.Dependency(t.Context(), dependent.WorkItemID, tracker.DependencyMutation{Mutation: nativeMutationKey(), ExpectedRevision: dependent.Revision, RelatedWorkItemID: blocker.WorkItemID, Operation: "add"}); err != nil {
		t.Fatal(err)
	}
	claimed := hub.claim(t, source.ID)
	execution := hub.scheduler.RunExecution(claimed.ID).(*nativeExecution)

	if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test"}); err != nil {
		t.Fatal(err)
	}
	startedPage, err := hub.admin.AttemptsDetailPage(t.Context(), dependent.WorkItemID, "", 100)
	if err != nil || len(startedPage.Items) != 1 {
		t.Fatalf("started attempts = %+v, err = %v", startedPage.Items, err)
	}
	t0 := startedPage.Items[0].StartedAt
	unit := time.Now().UTC().Sub(t0) / 10
	if unit < time.Microsecond {
		unit = time.Microsecond
	}
	var clockMu sync.Mutex
	var overrideNow time.Time
	setNow := func(at time.Time) {
		clockMu.Lock()
		overrideNow = at
		clockMu.Unlock()
	}
	execution.scheduler.now = func() time.Time {
		clockMu.Lock()
		at := overrideNow
		clockMu.Unlock()
		if !at.IsZero() {
			return at
		}
		return time.Now().UTC()
	}

	setNow(t0.Add(4 * unit))
	if err := execution.RecordUsage(t.Context(), tracker.NativeUsage{
		Provider: "codex", Model: "test", SourceID: "session_1", UsageKind: "incremental", Revision: 1,
		From: t0.Add(unit), Input: 100, Currency: "USD",
	}); err != nil {
		t.Fatal(err)
	}
	setNow(t0.Add(3 * unit))
	if err := execution.RecordUsage(t.Context(), tracker.NativeUsage{
		Provider: "codex", Model: "test", SourceID: "text_1", UsageKind: "incremental", Revision: 1,
		From: t0.Add(2 * unit), Input: 20, Currency: "USD",
	}); err != nil {
		t.Fatal(err)
	}

	var reasonCalls int
	var reasonMu sync.Mutex
	execution.SetDependencyReasonGenerator(func(ctx context.Context, _ string) (string, error) {
		reasonMu.Lock()
		reasonCalls++
		call := reasonCalls
		reasonMu.Unlock()
		if call == 1 {
			setNow(t0.Add(6 * unit))
			if err := execution.RecordUsage(ctx, tracker.NativeUsage{
				Provider: "codex", Model: "test", SourceID: "text_2", UsageKind: "incremental", Revision: 1,
				From: t0.Add(5 * unit), Input: 10, Currency: "USD",
			}); err != nil {
				return "", err
			}
			setNow(time.Time{})
		}
		return "Updated dependency reason.", nil
	})

	setNow(time.Time{})
	if err := execution.Finish(t.Context(), "succeeded"); err != nil {
		t.Fatal(err)
	}
	if err := execution.CloseWorkers(t.Context()); err != nil {
		t.Fatal(err)
	}

	attempts, err := hub.admin.AttemptsDetailPage(t.Context(), dependent.WorkItemID, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts.Items) != 1 {
		t.Fatalf("attempts = %d, want 1", len(attempts.Items))
	}
	var totalInput int64
	bySource := make(map[string]int64, len(attempts.Items[0].Usage))
	for _, row := range attempts.Items[0].Usage {
		totalInput += row.Input
		bySource[row.SourceID] = row.Input
	}
	if totalInput != 130 || bySource["session_1"] != 120 || bySource["text_2"] != 10 {
		t.Fatalf("stored usage = %+v (total=%d), want total=130 with session_1=120 and text_2=10", attempts.Items[0].Usage, totalInput)
	}
}

func TestNativeUsageFinishLostAckReconcilesSingleChargeAndCompletion(t *testing.T) {
	t.Parallel()
	hub := newNativeChangeHub(t, true)
	source := hub.createInProgress(t, "Finish lost ack reconciles single charge")
	dependent, err := hub.native.Issue(t.Context(), tracker.NativeWorkItemID(source.ID))
	if err != nil {
		t.Fatal(err)
	}
	claimed := hub.claim(t, source.ID)
	execution := hub.scheduler.RunExecution(claimed.ID).(*nativeExecution)

	if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test"}); err != nil {
		t.Fatal(err)
	}
	startedPage, err := hub.admin.AttemptsDetailPage(t.Context(), dependent.WorkItemID, "", 100)
	if err != nil || len(startedPage.Items) != 1 {
		t.Fatalf("started attempts = %+v, err = %v", startedPage.Items, err)
	}
	t0 := startedPage.Items[0].StartedAt
	unit := time.Now().UTC().Sub(t0) / 10
	if unit < time.Microsecond {
		unit = time.Microsecond
	}
	var clockMu sync.Mutex
	var overrideNow time.Time
	setNow := func(at time.Time) {
		clockMu.Lock()
		overrideNow = at
		clockMu.Unlock()
	}
	execution.scheduler.now = func() time.Time {
		clockMu.Lock()
		at := overrideNow
		clockMu.Unlock()
		if !at.IsZero() {
			return at
		}
		return time.Now().UTC()
	}

	setNow(t0.Add(4 * unit))
	if err := execution.RecordUsage(t.Context(), tracker.NativeUsage{
		Provider: "codex", Model: "test", SourceID: "session_1", UsageKind: "incremental", Revision: 1,
		From: t0.Add(unit), Input: 100, Currency: "USD",
	}); err != nil {
		t.Fatal(err)
	}
	setNow(t0.Add(3 * unit))
	if err := execution.RecordUsage(t.Context(), tracker.NativeUsage{
		Provider: "codex", Model: "test", SourceID: "text_1", UsageKind: "incremental", Revision: 1,
		From: t0.Add(2 * unit), Input: 20, Currency: "USD",
	}); err != nil {
		t.Fatal(err)
	}
	setNow(time.Time{})

	var finishMu sync.Mutex
	var finishKeys []string
	hook := func(request *http.Request, next http.RoundTripper) (*http.Response, error) {
		if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/events") {
			body, readErr := io.ReadAll(request.Body)
			if readErr != nil {
				return nil, readErr
			}
			request.Body = io.NopCloser(bytes.NewReader(body))
			var event tracker.NativeRunEvent
			if json.Unmarshal(body, &event) == nil && event.Type == "run.finished" {
				finishMu.Lock()
				finishKeys = append(finishKeys, event.IdempotencyKey)
				attempt := len(finishKeys)
				finishMu.Unlock()
				resp, roundErr := next.RoundTrip(request)
				if roundErr != nil {
					return nil, roundErr
				}
				if attempt == 1 {
					if resp.StatusCode != http.StatusOK {
						return resp, nil
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					return nil, io.ErrUnexpectedEOF
				}
				return resp, nil
			}
		}
		return next.RoundTrip(request)
	}
	hub.failChanges.onRoundTrip.Store(&hook)
	defer hub.failChanges.onRoundTrip.Store(nil)

	if err := execution.Finish(t.Context(), "succeeded"); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("first Finish() error = %v, want io.ErrUnexpectedEOF", err)
	}
	if err := execution.Finish(t.Context(), "succeeded"); err != nil {
		t.Fatalf("reconciling Finish() error = %v, want nil", err)
	}

	finishMu.Lock()
	keys := slices.Clone(finishKeys)
	finishMu.Unlock()
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("finish idempotency keys = %+v, want 2 identical keys (1 lost ack + 1 idempotent replay)", keys)
	}

	attempts, err := hub.admin.AttemptsDetailPage(t.Context(), dependent.WorkItemID, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts.Items) != 1 {
		t.Fatalf("attempts = %d, want 1", len(attempts.Items))
	}
	if attempts.Items[0].Status != "succeeded" {
		t.Fatalf("attempt status = %q, want succeeded", attempts.Items[0].Status)
	}
	var totalInput int64
	for _, row := range attempts.Items[0].Usage {
		totalInput += row.Input
	}
	if totalInput != 120 || len(attempts.Items[0].Usage) != 1 {
		t.Fatalf("stored usage after lost finish ack = %+v (total=%d), want single charge of 120", attempts.Items[0].Usage, totalInput)
	}
}
