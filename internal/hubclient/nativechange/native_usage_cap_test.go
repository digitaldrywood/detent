package nativechange

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hubclient/checkpoint"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/testsupport"
	"github.com/digitaldrywood/detent/internal/hubclient/nativechange/usage"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func newNativeUsageTestHub(t *testing.T) (*nativeChangeHub, func() (time.Time, time.Time)) {
	t.Helper()
	var nowNano atomic.Int64
	nowNano.Store(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).UnixNano())
	clock := func() time.Time {
		return time.Unix(0, nowNano.Load()).UTC()
	}
	config := hubserver.Config{
		InitialAdminToken: []byte(nativeChangeAdminToken),
		Conversation:      &hubserver.ConversationConfig{Enabled: true},
		Clock:             clock,
	}
	h := newNativeChangeHubConfigured(t, "In Review", []tracker.NativeState{
		{Name: "In Progress", Dispatchable: true, Transitions: []string{"Done"}},
		{Name: "Done", Terminal: true},
	}, true, false, config)
	nextTurn := func() (time.Time, time.Time) {
		from := time.Unix(0, nowNano.Add(int64(500*time.Millisecond))).UTC()
		to := time.Unix(0, nowNano.Add(int64(500*time.Millisecond))).UTC()
		return from, to
	}
	return h, nextTurn
}

func TestNativeUsageOutboundBounding(t *testing.T) {
	t.Parallel()
	costPtr := func(v int64) *int64 { return &v }

	t.Run("sequential_35_batched_observations", func(t *testing.T) {
		t.Parallel()
		testSequentialUsageBounding(t, true)
	})
	t.Run("sequential_35_unbatched_observations", func(t *testing.T) {
		t.Parallel()
		testSequentialUsageBounding(t, false)
	})
	t.Run("mixed_billing_modes_interleaved_36", func(t *testing.T) {
		t.Parallel()
		h, nextTurn := newNativeUsageTestHub(t)
		issue := h.createInProgress(t, "interleaved billing modes")
		h.claim(t, issue.ID)
		execution := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test-model"}); err != nil {
			t.Fatal(err)
		}
		var wantMeteredIn, wantSubIn, wantMeteredCost int64
		for i := range 36 {
			mode := "metered"
			var reported *int64
			var coverage, source string
			if i%2 == 1 {
				mode = "subscription"
				wantSubIn += 10
			} else {
				wantMeteredIn += 10
				wantMeteredCost += 500
				reported = costPtr(500)
				coverage = "complete"
				source = "runner_report"
			}
			from, to := nextTurn()
			entry := tracker.NativeUsage{
				Provider:           "codex",
				Model:              "test-model",
				BillingMode:        mode,
				UsageKind:          "incremental",
				SourceID:           fmt.Sprintf("turn-%02d", i),
				Revision:           1,
				From:               from,
				To:                 to,
				ReportedAt:         to,
				Input:              10,
				CachedInput:        2,
				Output:             3,
				Currency:           "USD",
				ReportedCostMicros: reported,
				CostCoverage:       coverage,
				CostSource:         source,
			}
			if err := execution.RecordUsage(t.Context(), entry); err != nil {
				t.Fatalf("RecordUsage(%d) = %v", i, err)
			}
		}
		if err := execution.PrepareFinish(t.Context(), "succeeded", "completed with mixed modes", nil); err != nil {
			t.Fatal(err)
		}
		if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
			t.Fatalf("ReleaseClaim = %v", err)
		}
		evidence, err := h.admin.RuntimeEvidence(t.Context(), tracker.NativeWorkItemID(issue.ID), "")
		if err != nil {
			t.Fatal(err)
		}
		attempt := evidence.Attempt
		if attempt.Status != "succeeded" || attempt.TerminalFailure != nil {
			t.Fatalf("attempt failed: %+v", attempt)
		}
		if len(attempt.Usage) > usage.MaxOutboundEntries {
			t.Fatalf("usage count = %d, want <= %d", len(attempt.Usage), usage.MaxOutboundEntries)
		}
		var gotMeteredIn, gotSubIn, gotMeteredCost int64
		for _, u := range attempt.Usage {
			switch u.BillingMode {
			case "metered":
				gotMeteredIn += u.Input
				if u.ReportedCostMicros != nil {
					gotMeteredCost += *u.ReportedCostMicros
				}
			case "subscription":
				gotSubIn += u.Input
			default:
				t.Fatalf("unexpected billing mode %q in %+v", u.BillingMode, u)
			}
		}
		if gotMeteredIn != wantMeteredIn || gotSubIn != wantSubIn || gotMeteredCost != wantMeteredCost {
			t.Fatalf("totals = (metered=%d sub=%d cost=%d), want (%d %d %d)", gotMeteredIn, gotSubIn, gotMeteredCost, wantMeteredIn, wantSubIn, wantMeteredCost)
		}
		if _, ledgerTotal := testsupport.NativeChangeCostSourceTotals(t, h.config, attempt.AttemptID); ledgerTotal != wantMeteredCost {
			t.Fatalf("ledger cost_sources total = %d, want %d", ledgerTotal, wantMeteredCost)
		}
	})
	for _, tc := range []struct {
		name      string
		nextModel string
		wantRows  int
	}{
		{name: "finish_32_then_post_finish_correction_33_same_model", nextModel: "test-model", wantRows: 32},
		{name: "finish_32_then_post_finish_correction_33_other_model", nextModel: "other-model", wantRows: 33},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, nextTurn := newNativeUsageTestHub(t)
			issue := h.createInProgress(t, tc.name)
			h.claim(t, issue.ID)
			execution := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
			if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test-model"}); err != nil {
				t.Fatal(err)
			}
			for i := range 32 {
				from, to := nextTurn()
				if err := execution.RecordUsage(t.Context(), tracker.NativeUsage{
					Provider:           "codex",
					Model:              "test-model",
					BillingMode:        "metered",
					UsageKind:          "incremental",
					SourceID:           fmt.Sprintf("turn-%02d", i),
					Revision:           1,
					From:               from,
					To:                 to,
					ReportedAt:         to,
					Input:              10,
					Output:             5,
					Currency:           "USD",
					ReportedCostMicros: costPtr(100),
					CostCoverage:       "complete",
					CostSource:         "runner_report",
				}); err != nil {
					t.Fatalf("RecordUsage(%d) = %v", i, err)
				}
			}
			if err := execution.Finish(t.Context(), "succeeded"); err != nil {
				t.Fatalf("Finish(32) = %v", err)
			}
			before := append([]tracker.NativeUsage(nil), execution.usageSourcesLocked()...)
			from32, to32 := nextTurn()
			if err := execution.RecordUsage(t.Context(), tracker.NativeUsage{
				Provider:           "codex",
				Model:              tc.nextModel,
				BillingMode:        "metered",
				UsageKind:          "incremental",
				SourceID:           "turn-32",
				Revision:           1,
				From:               from32,
				To:                 to32,
				ReportedAt:         to32,
				Input:              25,
				Output:             7,
				Currency:           "USD",
				ReportedCostMicros: costPtr(250),
				CostCoverage:       "complete",
				CostSource:         "runner_report",
			}); err != nil {
				t.Fatalf("RecordUsage(32) = %v", err)
			}
			if err := execution.flushReasonUsage(t.Context(), before); err != nil {
				t.Fatalf("flushReasonUsage(33) = %v", err)
			}
			if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
				t.Fatalf("ReleaseClaim = %v", err)
			}
			evidence, err := h.admin.RuntimeEvidence(t.Context(), tracker.NativeWorkItemID(issue.ID), "")
			if err != nil {
				t.Fatal(err)
			}
			attempt := evidence.Attempt
			if attempt.Status != "succeeded" || attempt.TerminalFailure != nil {
				t.Fatalf("attempt failed: %+v", attempt)
			}
			rows, ledgerTotal := testsupport.NativeChangeCostSourceTotals(t, h.config, attempt.AttemptID)
			if rows != tc.wantRows || ledgerTotal != 32*100+250 {
				t.Fatalf("ledger cost_sources = (rows=%d total=%d), want (%d %d)", rows, ledgerTotal, tc.wantRows, 32*100+250)
			}
		})
	}
	for _, tc := range []struct {
		name     string
		sourceID string
		kind     string
		revision int64
		want     int64
	}{
		{name: "finish_35_folded_then_unsourced_reason_correction_same_model", want: 35*100 + 250},
		{name: "finish_35_folded_then_sourced_turn34_revision_same_model", sourceID: "turn-34", kind: "incremental", revision: 2, want: 35*100 + 150},
		{name: "finish_35_folded_then_sourced_turn00_revision_same_model", sourceID: "turn-00", kind: "incremental", revision: 2, want: 35*100 + 150},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, nextTurn := newNativeUsageTestHub(t)
			issue := h.createInProgress(t, tc.name)
			h.claim(t, issue.ID)
			execution := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
			if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test-model"}); err != nil {
				t.Fatal(err)
			}
			var turnTimes [35]struct{ from, to time.Time }
			for i := range 35 {
				from, to := nextTurn()
				turnTimes[i] = struct{ from, to time.Time }{from: from, to: to}
				if err := execution.RecordUsage(t.Context(), tracker.NativeUsage{
					Provider:           "codex",
					Model:              "test-model",
					BillingMode:        "metered",
					UsageKind:          "incremental",
					SourceID:           fmt.Sprintf("turn-%02d", i),
					Revision:           1,
					From:               from,
					To:                 to,
					ReportedAt:         to,
					Input:              10,
					Output:             5,
					Currency:           "USD",
					ReportedCostMicros: costPtr(100),
					CostCoverage:       "complete",
					CostSource:         "runner_report",
				}); err != nil {
					t.Fatalf("RecordUsage(%d) = %v", i, err)
				}
			}
			if err := execution.Finish(t.Context(), "succeeded"); err != nil {
				t.Fatalf("Finish(35) = %v", err)
			}
			before := append([]tracker.NativeUsage(nil), execution.usageSourcesLocked()...)
			correction := tracker.NativeUsage{
				Provider:           "codex",
				Model:              "test-model",
				BillingMode:        "metered",
				UsageKind:          tc.kind,
				SourceID:           tc.sourceID,
				Revision:           tc.revision,
				Input:              25,
				Output:             7,
				Currency:           "USD",
				ReportedCostMicros: costPtr(250),
				CostCoverage:       "complete",
				CostSource:         "runner_report",
			}
			switch tc.sourceID {
			case "turn-34":
				correction.From, correction.To, correction.ReportedAt = turnTimes[34].from, turnTimes[34].to, turnTimes[34].to
			case "turn-00":
				correction.From, correction.To, correction.ReportedAt = turnTimes[0].from, turnTimes[0].to, turnTimes[0].to
			}
			if err := execution.RecordUsage(t.Context(), correction); err != nil {
				t.Fatalf("RecordUsage(correction) = %v", err)
			}
			if err := execution.flushReasonUsage(t.Context(), before); err != nil {
				t.Fatalf("flushReasonUsage = %v", err)
			}
			if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
				t.Fatalf("ReleaseClaim = %v", err)
			}
			evidence, err := h.admin.RuntimeEvidence(t.Context(), tracker.NativeWorkItemID(issue.ID), "")
			if err != nil {
				t.Fatal(err)
			}
			attempt := evidence.Attempt
			if attempt.Status != "succeeded" || len(attempt.Usage) != usage.MaxOutboundEntries {
				t.Fatalf("attempt = status=%s usage_len=%d, want succeeded len=%d", attempt.Status, len(attempt.Usage), usage.MaxOutboundEntries)
			}
			var attemptCost int64
			for _, u := range attempt.Usage {
				if u.ReportedCostMicros != nil {
					attemptCost += *u.ReportedCostMicros
				}
			}
			if attemptCost != tc.want {
				t.Fatalf("attempt usage total cost = %d, want %d", attemptCost, tc.want)
			}
			rows, ledgerTotal := testsupport.NativeChangeCostSourceTotals(t, h.config, attempt.AttemptID)
			if rows != 32 || ledgerTotal != tc.want {
				t.Fatalf("ledger cost_sources = (rows=%d total=%d), want (32 %d)", rows, ledgerTotal, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name           string
		models         int
		dropFinishPost int
		restore        bool
	}{
		{name: "distinct_35_models_lossless", models: 35},
		{name: "distinct_35_models_lossless_lost_ack_first_chunk", models: 35, dropFinishPost: 1},
		{name: "distinct_65_models_lossless_lost_ack_middle_chunk", models: 65, dropFinishPost: 2},
		{name: "distinct_35_models_lossless_lost_ack_first_chunk_restore", models: 35, dropFinishPost: 1, restore: true},
		{name: "distinct_65_models_lossless_lost_ack_middle_chunk_restore", models: 65, dropFinishPost: 2, restore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, nextTurn := newNativeUsageTestHub(t)
			issue := h.createInProgress(t, tc.name)
			h.claim(t, issue.ID)
			execution := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
			if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "model-00"}); err != nil {
				t.Fatal(err)
			}
			client := execution.claim.source.NativeClient().Transport()
			next := fixtureClient(client).requests.Load()
			var maxObserved int
			var finishPosts int
			dropped := false
			fixtureClient(client).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
				if strings.HasSuffix(request.URL.Path, "/events") {
					body, err := io.ReadAll(request.Body)
					if err != nil {
						t.Fatal(err)
					}
					request.Body = io.NopCloser(strings.NewReader(string(body)))
					var ev tracker.NativeRunEvent
					if err := json.Unmarshal(body, &ev); err != nil {
						t.Fatal(err)
					}
					maxObserved = max(maxObserved, len(ev.Data.Usage))
					for _, prior := range ev.PriorEvents {
						maxObserved = max(maxObserved, len(prior.Data.Usage))
					}
					if ev.Type == "run.finished" {
						finishPosts++
						resp, err := next.RoundTrip(request)
						if err != nil {
							return nil, err
						}
						if tc.dropFinishPost > 0 && finishPosts == tc.dropFinishPost && resp.StatusCode == http.StatusOK && !dropped {
							dropped = true
							_ = resp.Body.Close()
							return nil, io.ErrUnexpectedEOF
						}
						return resp, nil
					}
				}
				return next.RoundTrip(request)
			}))
			for i := range tc.models {
				from, to := nextTurn()
				if err := execution.RecordUsage(t.Context(), tracker.NativeUsage{
					Provider:           "codex",
					Model:              fmt.Sprintf("model-%02d", i),
					BillingMode:        "metered",
					UsageKind:          "incremental",
					SourceID:           fmt.Sprintf("src-%02d", i),
					Revision:           1,
					From:               from,
					To:                 to,
					ReportedAt:         to,
					Input:              10,
					Currency:           "USD",
					ReportedCostMicros: costPtr(100),
					CostCoverage:       "complete",
					CostSource:         "runner_report",
				}); err != nil {
					t.Fatalf("RecordUsage(%d) = %v", i, err)
				}
			}
			if err := execution.PrepareFinish(t.Context(), "succeeded", "completed with distinct models", nil); err != nil {
				t.Fatal(err)
			}
			if tc.dropFinishPost > 0 {
				if err := execution.Finish(t.Context(), "succeeded"); err == nil {
					t.Fatalf("expected lost-ack error on finish post %d", tc.dropFinishPost)
				}
				if tc.restore {
					saved := execution.CompletionState()
					if len(saved) == 0 {
						t.Fatal("CompletionState returned empty snapshot")
					}
					if _, err := h.scheduler.RestoreCompletion(t.Context(), orchestrator.SchedulingRequest{Policy: h.descriptor, ProjectID: "local", WorkflowStates: []string{"Todo", "In Progress"}}, connector.Issue{ID: issue.ID, Identifier: issue.Identifier, State: "In Progress"}, saved); err != nil {
						t.Fatalf("RestoreCompletion = %v", err)
					}
					if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
						t.Fatalf("ReleaseClaim after restore = %v", err)
					}
				} else if err := execution.Finish(t.Context(), "succeeded"); err != nil {
					t.Fatalf("Finish retry = %v", err)
				}
			}
			if !tc.restore {
				if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
					t.Fatalf("ReleaseClaim = %v", err)
				}
			}
			if maxObserved > usage.MaxOutboundEntries {
				t.Fatalf("max outbound usage entries = %d, want <= %d", maxObserved, usage.MaxOutboundEntries)
			}
			evidence, err := h.admin.RuntimeEvidence(t.Context(), tracker.NativeWorkItemID(issue.ID), "")
			if err != nil {
				t.Fatal(err)
			}
			if evidence.Attempt.Status != "succeeded" || evidence.Attempt.TerminalFailure != nil {
				t.Fatalf("attempt failed: %+v", evidence.Attempt)
			}
			rows, ledgerTotal := testsupport.NativeChangeCostSourceTotals(t, h.config, evidence.Attempt.AttemptID)
			if rows != tc.models || ledgerTotal != int64(tc.models)*100 {
				t.Fatalf("ledger cost_sources = (rows=%d total=%d), want (%d %d)", rows, ledgerTotal, tc.models, int64(tc.models)*100)
			}
		})
	}
	t.Run("distinct_35_models_failed_diff_503_then_retry", func(t *testing.T) {
		t.Parallel()
		h, nextTurn := newNativeUsageTestHub(t)
		issue := h.createInProgress(t, "distinct 35 models failed diff 503")
		h.claim(t, issue.ID)
		execution := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		execution.diffSource = func(context.Context) (tracker.AttemptDiffRequest, bool) {
			return tracker.AttemptDiffRequest{
				BaseSHA: strings.Repeat("a", 40),
				HeadSHA: strings.Repeat("b", 40),
				Files:   []tracker.AttemptDiffFile{},
			}, true
		}
		if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "model-00"}); err != nil {
			t.Fatal(err)
		}
		for i := range 35 {
			from, to := nextTurn()
			if err := execution.RecordUsage(t.Context(), tracker.NativeUsage{
				Provider:           "codex",
				Model:              fmt.Sprintf("model-%02d", i),
				BillingMode:        "metered",
				UsageKind:          "incremental",
				SourceID:           fmt.Sprintf("src-%02d", i),
				Revision:           1,
				From:               from,
				To:                 to,
				ReportedAt:         to,
				Input:              10,
				Currency:           "USD",
				ReportedCostMicros: costPtr(100),
				CostCoverage:       "complete",
				CostSource:         "runner_report",
			}); err != nil {
				t.Fatalf("RecordUsage(%d) = %v", i, err)
			}
		}
		if err := execution.PrepareFinish(t.Context(), "failed", "failed with 35 models", nil); err != nil {
			t.Fatal(err)
		}
		client := execution.claim.source.NativeClient().Transport()
		next := fixtureClient(client).requests.Load()
		var failDiff atomic.Bool
		failDiff.Store(true)
		fixtureClient(client).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
			if failDiff.Load() && strings.HasSuffix(request.URL.Path, "/diff") {
				payload, _ := json.Marshal(map[string]any{"code": "unavailable", "message": "temporary diff outage"})
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(payload))), Request: request}, nil
			}
			return next.RoundTrip(request)
		}))
		if err := execution.Finish(t.Context(), "failed"); err == nil {
			t.Fatal("first Finish(failed) = nil, want transient diff 503 error")
		}
		failDiff.Store(false)
		if err := execution.Finish(t.Context(), "failed"); err != nil {
			t.Fatalf("retry Finish(failed) = %v", err)
		}
		if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
			t.Fatalf("ReleaseClaim = %v", err)
		}
		evidence, err := h.admin.RuntimeEvidence(t.Context(), tracker.NativeWorkItemID(issue.ID), "")
		if err != nil || evidence.Attempt == nil {
			t.Fatalf("RuntimeEvidence = %+v, %v", evidence, err)
		}
		if evidence.Attempt.Status != "failed" {
			t.Fatalf("attempt status = %s, want failed", evidence.Attempt.Status)
		}
		rows, ledgerTotal := testsupport.NativeChangeCostSourceTotals(t, h.config, evidence.Attempt.AttemptID)
		if rows != 35 || ledgerTotal != 35*100 {
			t.Fatalf("ledger cost_sources = (rows=%d total=%d), want (35 %d)", rows, ledgerTotal, 35*100)
		}
	})
	t.Run("deferred_checkpoint_flush_does_not_recurse_on_error", func(t *testing.T) {
		t.Parallel()
		h, _ := newNativeUsageTestHub(t)
		issue := h.createInProgress(t, "deferred checkpoint no recursion")
		h.claim(t, issue.ID)
		execution := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test-model"}); err != nil {
			t.Fatal(err)
		}
		client := execution.claim.source.NativeClient().Transport()
		next := fixtureClient(client).requests.Load()
		var checkpointPosts atomic.Int32
		fixtureClient(client).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/events") {
				if checkpointPosts.Add(1) > 1 {
					return nil, io.ErrUnexpectedEOF
				}
			}
			return next.RoundTrip(request)
		}))
		execution.mu.Lock()
		execution.deferredCheckpoint = &checkpoint.DeferredRunCheckpoint{
			Handoff: tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: strings.Repeat("a", 40), ExternalEffect: "none", EffectState: "none"},
		}
		err := execution.flush(t.Context())
		execution.mu.Unlock()
		if err != nil {
			t.Fatalf("flush = %v, want nil (single checkpoint post)", err)
		}
		if got := checkpointPosts.Load(); got != 1 {
			t.Fatalf("checkpoint posts = %d, want 1", got)
		}
	})
}

func testSequentialUsageBounding(t *testing.T, batching bool) {
	t.Helper()
	h, nextTurn := newNativeUsageTestHub(t)
	issue := h.createInProgress(t, fmt.Sprintf("sequential 35 batching=%t", batching))
	h.claim(t, issue.ID)
	execution := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
	execution.claim.lease.RunDetailBatching = batching
	if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test-model"}); err != nil {
		t.Fatal(err)
	}
	client := execution.claim.source.NativeClient().Transport()
	next := fixtureClient(client).requests.Load()
	var maxObserved int
	var finishedPosts int
	fixtureClient(client).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
		if strings.HasSuffix(request.URL.Path, "/events") {
			body, err := io.ReadAll(request.Body)
			if err != nil {
				t.Fatal(err)
			}
			request.Body = io.NopCloser(strings.NewReader(string(body)))
			var ev tracker.NativeRunEvent
			if err := json.Unmarshal(body, &ev); err != nil {
				t.Fatal(err)
			}
			maxObserved = max(maxObserved, len(ev.Data.Usage))
			for _, prior := range ev.PriorEvents {
				maxObserved = max(maxObserved, len(prior.Data.Usage))
			}
			if ev.Type == "run.finished" {
				finishedPosts++
			}
		}
		return next.RoundTrip(request)
	}))
	var wantIn, wantCached, wantOut, wantCost int64
	for i := range 35 {
		from, to := nextTurn()
		cost := int64(100 + i)
		wantIn += int64(10 + i)
		wantCached += 2
		wantOut += 4
		wantCost += cost
		if err := execution.RecordUsage(t.Context(), tracker.NativeUsage{
			Provider:           "codex",
			Model:              "test-model",
			BillingMode:        "metered",
			UsageKind:          "incremental",
			SourceID:           fmt.Sprintf("turn-%02d", i),
			Revision:           1,
			From:               from,
			To:                 to,
			ReportedAt:         to,
			Input:              int64(10 + i),
			CachedInput:        2,
			Output:             4,
			Currency:           "USD",
			ReportedCostMicros: &cost,
			CostCoverage:       "complete",
			CostSource:         "runner_report",
		}); err != nil {
			t.Fatalf("RecordUsage(%d) = %v", i, err)
		}
		if i == 33 {
			execution.mu.Lock()
			err := execution.append(t.Context(), "run.observed", "", nil)
			execution.mu.Unlock()
			if err != nil {
				t.Fatalf("append observed(%d) = %v", i, err)
			}
		}
	}
	if err := execution.PrepareFinish(t.Context(), "succeeded", "completed 35 turns", nil); err != nil {
		t.Fatal(err)
	}
	if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
		t.Fatalf("ReleaseClaim = %v", err)
	}
	if maxObserved > usage.MaxOutboundEntries {
		t.Fatalf("max outbound usage entries = %d, want <= %d", maxObserved, usage.MaxOutboundEntries)
	}
	if finishedPosts != 1 {
		t.Fatalf("run.finished posts = %d, want 1", finishedPosts)
	}
	evidence, err := h.admin.RuntimeEvidence(t.Context(), tracker.NativeWorkItemID(issue.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	attempt := evidence.Attempt
	if attempt.Status != "succeeded" || attempt.TerminalFailure != nil {
		t.Fatalf("attempt failed: %+v", attempt)
	}
	var gotIn, gotCached, gotOut, gotCost int64
	for _, u := range attempt.Usage {
		gotIn += u.Input
		gotCached += u.CachedInput
		gotOut += u.Output
		if u.ReportedCostMicros != nil {
			gotCost += *u.ReportedCostMicros
		}
	}
	if gotIn != wantIn || gotCached != wantCached || gotOut != wantOut || gotCost != wantCost {
		t.Fatalf("totals = (in=%d cached=%d out=%d cost=%d), want (%d %d %d %d)", gotIn, gotCached, gotOut, gotCost, wantIn, wantCached, wantOut, wantCost)
	}
	if _, ledgerTotal := testsupport.NativeChangeCostSourceTotals(t, h.config, attempt.AttemptID); ledgerTotal != wantCost {
		t.Fatalf("ledger cost_sources total = %d, want %d", ledgerTotal, wantCost)
	}
}

func TestNativeUsagePriorEventRejectionPreservesFinishCharges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		finishUsage bool
		dropAck     bool
	}{
		{name: "prior_invalid_preserves_valid_finish_charges", finishUsage: true},
		{name: "prior_invalid_with_empty_finish", finishUsage: false},
		{name: "lost_ack_replays_unchanged", finishUsage: true, dropAck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newNativeChangeHubTransport(t, "In Review", []tracker.NativeState{
				{Name: "In Progress", Dispatchable: true, Transitions: []string{"Done"}},
				{Name: "Done", Terminal: true},
			}, true)
			issue := h.createInProgress(t, tc.name)
			h.claim(t, issue.ID)
			execution := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
			execution.claim.lease.RunDetailBatching = true
			if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "test-model"}); err != nil {
				t.Fatal(err)
			}
			execution.mu.Lock()
			if err := execution.append(t.Context(), "run.observed", "", nil); err != nil {
				execution.mu.Unlock()
				t.Fatal(err)
			}
			if len(execution.observations) != 1 {
				execution.mu.Unlock()
				t.Fatalf("observations = %d, want 1", len(execution.observations))
			}
			badUsage := make([]tracker.NativeUsage, usage.MaxOutboundEntries+1)
			for i := range badUsage {
				badUsage[i] = tracker.NativeUsage{Provider: "codex", Model: fmt.Sprintf("bad-%02d", i), Input: 1, Currency: "USD"}
			}
			execution.observations[0].Data.Usage = badUsage
			if tc.finishUsage {
				cost := int64(750)
				execution.usageSources = []tracker.NativeUsage{{
					Provider:           "codex",
					Model:              "test-model",
					BillingMode:        "metered",
					Input:              42,
					Output:             9,
					Currency:           "USD",
					ReportedCostMicros: &cost,
					CostCoverage:       "complete",
					CostSource:         "runner_report",
				}}
			}
			execution.mu.Unlock()

			client := execution.claim.source.NativeClient().Transport()
			next := fixtureClient(client).requests.Load()
			var seen []tracker.NativeRunEvent
			droppedAck := false
			fixtureClient(client).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
				if strings.HasSuffix(request.URL.Path, "/events") {
					body, err := io.ReadAll(request.Body)
					if err != nil {
						t.Fatal(err)
					}
					request.Body = io.NopCloser(strings.NewReader(string(body)))
					var ev tracker.NativeRunEvent
					if err := json.Unmarshal(body, &ev); err != nil {
						t.Fatal(err)
					}
					seen = append(seen, ev)
					resp, err := next.RoundTrip(request)
					if err != nil {
						return nil, err
					}
					if tc.dropAck && len(seen) == 2 && resp.StatusCode == http.StatusOK && !droppedAck {
						droppedAck = true
						_ = resp.Body.Close()
						return nil, errors.New("simulated lost ack")
					}
					return resp, nil
				}
				return next.RoundTrip(request)
			}))

			if err := execution.PrepareFinish(t.Context(), "succeeded", "completed cleanly", nil); err != nil {
				t.Fatal(err)
			}
			if tc.dropAck {
				if err := execution.Finish(t.Context(), "succeeded"); err == nil {
					t.Fatal("expected simulated lost ack error on Finish")
				}
				if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
					t.Fatalf("ReleaseClaim after lost ack = %v", err)
				}
			} else if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
				t.Fatalf("ReleaseClaim = %v", err)
			}
			wantPosts := 2
			if tc.dropAck {
				wantPosts = 3
			}
			if len(seen) != wantPosts {
				t.Fatalf("event posts = %d, want %d", len(seen), wantPosts)
			}
			if seen[0].IdempotencyKey == seen[1].IdempotencyKey {
				t.Fatalf("expected rebuilt idempotency key after prior usage strip: %s", seen[1].IdempotencyKey)
			}
			if tc.dropAck && seen[1].IdempotencyKey != seen[2].IdempotencyKey {
				t.Fatalf("lost-ack replay changed idempotency key: %q -> %q", seen[1].IdempotencyKey, seen[2].IdempotencyKey)
			}
			evidence, err := h.admin.RuntimeEvidence(t.Context(), tracker.NativeWorkItemID(issue.ID), "")
			if err != nil {
				t.Fatal(err)
			}
			attempt := evidence.Attempt
			if attempt.Status != "succeeded" || attempt.TerminalFailure != nil {
				t.Fatalf("attempt failed: %+v", attempt)
			}
			if tc.finishUsage {
				if len(attempt.Usage) != 1 || attempt.Usage[0].Input != 42 || attempt.Usage[0].ReportedCostMicros == nil || *attempt.Usage[0].ReportedCostMicros != 750 {
					t.Fatalf("valid finish usage was lost: %+v", attempt.Usage)
				}
				if rows, ledgerTotal := testsupport.NativeChangeCostSourceTotals(t, h.config, attempt.AttemptID); rows != 1 || ledgerTotal != 750 {
					t.Fatalf("ledger cost_sources = (rows=%d total=%d), want (1 750)", rows, ledgerTotal)
				}
			}
		})
	}
	t.Run("non_matching_typed_overlap_keeps_unrelated_charges", func(t *testing.T) {
		t.Parallel()
		cost := int64(500)
		event := &tracker.NativeRunEvent{
			Type: "run.finished",
			Data: tracker.NativeRunData{
				AttemptID: "attempt_1",
				Sequence:  3,
				Usage: []tracker.NativeUsage{{
					Provider:           "codex",
					Model:              "keep-model",
					BillingMode:        "metered",
					Input:              10,
					Currency:           "USD",
					ReportedCostMicros: &cost,
					CostCoverage:       "complete",
					CostSource:         "runner_report",
				}},
			},
			PriorEvents: []tracker.NativeRunEvent{{
				Type: "run.observed",
				Data: tracker.NativeRunData{
					AttemptID: "attempt_1",
					Sequence:  2,
					Usage:     []tracker.NativeUsage{{Provider: "codex", Model: "keep-model", Input: 5, Currency: "USD"}},
				},
			}},
		}
		rejection := &tracker.PublicationRejection{
			Category: "usage_validation",
			Overlap:  &tracker.UsageOverlap{Provider: "codex", Model: "unrelated-model"},
		}
		if usage.StripRejectedBatch(event, rejection) {
			t.Fatal("usage.StripRejectedBatch = true for non-matching typed overlap, want false")
		}
		if len(event.Data.Usage) != 1 || len(event.PriorEvents[0].Data.Usage) != 1 {
			t.Fatalf("unrelated charges were dropped: finish=%+v prior=%+v", event.Data.Usage, event.PriorEvents[0].Data.Usage)
		}
	})
}
