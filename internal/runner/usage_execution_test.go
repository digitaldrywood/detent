package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

// The runner reports what a turn spent to the execution, which accumulates
// the attempt total.

type recordingUsageExecution struct {
	stubExecution
	entries []tracker.NativeUsage
	err     error
}

func (e *recordingUsageExecution) RecordUsage(_ context.Context, entry tracker.NativeUsage) error {
	e.entries = append(e.entries, entry)
	return e.err
}

func TestTurnUsageEntry(t *testing.T) {
	t.Parallel()
	paid, zero := int64(1000), int64(0)
	cases := []struct {
		name         string
		backendKind  string
		sessionModel string
		result       RunResult
		want         tracker.NativeUsage
		wantReported bool
	}{
		{
			name: "codex turn", backendKind: "codex", sessionModel: "gpt-6-astra",
			result: RunResult{Tokens: TokenTotals{InputTokens: 1200, CachedInputTokens: 900, OutputTokens: 340}},
			want:   tracker.NativeUsage{Provider: "codex", Model: "gpt-6-astra", Input: 1200, CachedInput: 900, Output: 340, Currency: "USD"},
		},
		{
			name: "claude code turn", backendKind: "claude_code", sessionModel: "claude-opus-5",
			result: RunResult{Tokens: TokenTotals{InputTokens: 10, OutputTokens: 2}},
			want:   tracker.NativeUsage{Provider: "claude", Model: "claude-opus-5", Input: 10, Output: 2, Currency: "USD"},
		},
		{
			name: "the resolved model wins over the requested one", backendKind: "codex", sessionModel: "auto",
			result: RunResult{Model: "gpt-5.6-sol", Tokens: TokenTotals{InputTokens: 5, OutputTokens: 1}},
			want:   tracker.NativeUsage{Provider: "codex", Model: "gpt-5.6-sol", Input: 5, Output: 1, Currency: "USD"},
		},

		{name: "metered cost and token estimate remain separate", backendKind: "claude_code", sessionModel: "model", result: RunResult{BillingMode: "metered", ReportedCostMicros: &paid, CostSource: "backend_result", Tokens: TokenTotals{InputTokens: 10}}, want: tracker.NativeUsage{Provider: "claude", Model: "model", BillingMode: "metered", ReportedCostMicros: &paid, CostSource: "backend_result", Input: 10, Currency: "USD"}},
		{name: "subscription preserves raw cost without changing mode", backendKind: "claude_code", sessionModel: "model", result: RunResult{BillingMode: "subscription", ReportedCostMicros: &paid, CostSource: "backend_result", Tokens: TokenTotals{InputTokens: 10}}, want: tracker.NativeUsage{Provider: "claude", Model: "model", BillingMode: "subscription", ReportedCostMicros: &paid, CostSource: "backend_result", Input: 10, Currency: "USD"}},
		{name: "explicit zero cost with no tokens is reportable", backendKind: "codex", sessionModel: "model", result: RunResult{BillingMode: "metered", ReportedCostMicros: &zero, CostSource: "runner_report"}, want: tracker.NativeUsage{Provider: "codex", Model: "model", BillingMode: "metered", ReportedCostMicros: &zero, CostSource: "runner_report", Currency: "USD"}},
		{name: "a turn that spent nothing", backendKind: "codex", sessionModel: "gpt-6-astra"},
		{name: "no model to name", backendKind: "codex", result: RunResult{Tokens: TokenTotals{InputTokens: 5}}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, ok := turnUsageEntry(test.result, test.sessionModel, test.backendKind, func(string, int64, int64, int64, string) float64 { return 0 }, false)
			if ok != (test.want != tracker.NativeUsage{}) {
				t.Fatalf("turnUsageEntry() reported = %t, want %t", ok, !ok)
			}
			if ok && !reflect.DeepEqual(got, test.want) {
				t.Fatalf("turnUsageEntry() = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestTurnUsageEntryPricesTheTurn(t *testing.T) {
	t.Parallel()
	result := RunResult{Tokens: TokenTotals{InputTokens: 1000, CachedInputTokens: 400, OutputTokens: 100}}
	var sawModel, sawKind string
	var sawInput, sawCached, sawOutput int64
	entry, ok := turnUsageEntry(result, "gpt-6-astra", "codex", func(model string, input, cached, output int64, kind string) float64 {
		sawModel, sawKind, sawInput, sawCached, sawOutput = model, kind, input, cached, output
		return 0.125
	}, false)
	if !ok {
		t.Fatal("turnUsageEntry() reported nothing for a turn that spent tokens")
	}
	if entry.CostEstimate != 0.125 || entry.Currency != "USD" {
		t.Fatalf("entry cost = %v %s, want 0.125 USD", entry.CostEstimate, entry.Currency)
	}
	if sawModel != "gpt-6-astra" || sawKind != "codex" || sawInput != 1000 || sawCached != 400 || sawOutput != 100 {
		t.Fatalf("pricing saw (%q, %d, %d, %d, %q)", sawModel, sawInput, sawCached, sawOutput, sawKind)
	}
}

func TestReportTurnUsage(t *testing.T) {
	t.Parallel()
	execution := &recordingUsageExecution{}
	result := RunResult{Tokens: TokenTotals{InputTokens: 10, OutputTokens: 2}}
	reporter := &turnUsageReporter{sourceID: "text_1", startedAt: time.Now().UTC()}
	if err := reporter.report(t.Context(), execution, result, "gpt-6-astra", "codex", func(string, int64, int64, int64, string) float64 { return 0.5 }, false); err != nil {
		t.Fatalf("report() error = %v", err)
	}
	if len(execution.entries) != 1 {
		t.Fatalf("recorded %d entries, want 1", len(execution.entries))
	}
	if execution.entries[0].Provider != "codex" || execution.entries[0].CostEstimate != 0.5 || execution.entries[0].SourceID != "text_1" || execution.entries[0].UsageKind != "incremental" {
		t.Fatalf("recorded %+v", execution.entries[0])
	}
	if err := (&turnUsageReporter{sourceID: "text_2", startedAt: time.Now().UTC()}).report(t.Context(), stubExecution{}, result, "gpt-6-astra", "codex", func(string, int64, int64, int64, string) float64 { return 0 }, false); err != nil {
		t.Fatalf("non-usage execution returned %v", err)
	}
	if err := (&turnUsageReporter{sourceID: "text_3", startedAt: time.Now().UTC()}).report(t.Context(), nil, result, "gpt-6-astra", "codex", func(string, int64, int64, int64, string) float64 { return 0 }, false); err != nil {
		t.Fatalf("nil execution returned %v", err)
	}

	failing := &recordingUsageExecution{err: errors.New("hub refused")}
	failedReporter := &turnUsageReporter{sourceID: "text_4", startedAt: time.Now().UTC()}
	if err := failedReporter.report(t.Context(), failing, result, "gpt-6-astra", "codex", nil, false); !errors.Is(err, failing.err) {
		t.Fatalf("refused usage report did not fail execution: %v", err)
	}
	if err := failedReporter.report(t.Context(), failing, result, "gpt-6-astra", "codex", nil, false); !errors.Is(err, failing.err) {
		t.Fatalf("repeated refused usage report did not fail execution: %v", err)
	}
	if len(failing.entries) != 2 || failing.entries[0].Revision != failing.entries[1].Revision || failing.entries[0].SourceID != failing.entries[1].SourceID {
		t.Fatalf("a refused report recorded %+v, want 2 attempts with identical receipt identity", failing.entries)
	}
}

func TestTurnUsageReporter(t *testing.T) {
	for _, test := range []struct {
		name           string
		started        bool
		refused        bool
		finished       bool
		model          string
		source         string
		want           int
		wantError      bool
		authorityError bool
	}{
		{name: "finished provider session", started: true, finished: true, model: "model", source: "session_42", want: 1},
		{name: "started but refused", started: true, refused: true, finished: true, model: "model", source: "session_42"},
		{name: "zero receipt authority refused", started: true, finished: true, model: "model", source: "session_42", want: 1, wantError: true, authorityError: true},
		{name: "refused start", refused: true, finished: true, model: "model", source: "session_42"},
		{name: "no observed start", finished: true, model: "model", source: "session_42"},
		{name: "running zero usage", started: true, model: "auto", source: "session_42"},
		{name: "no model", started: true, finished: true, source: "session_42"},
		{name: "no session identity", started: true, finished: true, model: "model", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			execution := &recordingUsageExecution{}
			if test.authorityError {
				execution.err = ErrExecutionAuthorityUnavailable
			}
			reporter := turnUsageReporter{sourceID: test.source, startedAt: time.Now()}
			result := RunResult{TurnStarted: test.started, TurnStartRefused: test.refused}
			err := reporter.report(t.Context(), execution, result, test.model, "codex", nil, test.finished)
			if (err != nil) != test.wantError || len(execution.entries) != test.want {
				t.Fatalf("zero usage entries = %+v, error = %v; want %d entries, error %t", execution.entries, err, test.want, test.wantError)
			}
			if test.authorityError && !errors.Is(err, ErrExecutionAuthorityUnavailable) {
				t.Fatalf("lost authority refusal: %v", err)
			}
			if test.want == 1 && !test.wantError {
				if err := reporter.report(t.Context(), execution, result, test.model, "codex", nil, true); err != nil || len(execution.entries) != 1 {
					t.Fatalf("zero usage replay = %+v, error = %v", execution.entries, err)
				}
				result.Tokens.InputTokens = 10
				if err := reporter.report(t.Context(), execution, result, test.model, "codex", nil, true); err != nil || len(execution.entries) != 2 || execution.entries[1].Input != 10 || execution.entries[1].Revision != 2 || execution.entries[1].SourceID != test.source {
					t.Fatalf("later usage = %+v, error = %v", execution.entries, err)
				}
			}
		})
	}
	t.Run("final resolved model replaces silent alias", func(t *testing.T) {
		execution := &recordingUsageExecution{}
		reporter := turnUsageReporter{sourceID: "session_42", startedAt: time.Now()}
		result := RunResult{TurnStarted: true}
		if err := reporter.report(t.Context(), execution, result, "auto", "codex", nil, false); err != nil || len(execution.entries) != 0 {
			t.Fatalf("unresolved running usage = %+v, error = %v", execution.entries, err)
		}
		result.Model = "resolved-model"
		if err := reporter.report(t.Context(), execution, result, "auto", "codex", nil, true); err != nil || len(execution.entries) != 1 || execution.entries[0].Model != "resolved-model" {
			t.Fatalf("final resolved usage = %+v, error = %v", execution.entries, err)
		}
	})
	execution := &recordingUsageExecution{}
	reporter := turnUsageReporter{sourceID: "session_42", startedAt: time.Now()}
	price := func(_ string, input, _, output int64, _ string) float64 { return float64(input+output) / 1000 }
	result := RunResult{Tokens: TokenTotals{InputTokens: 100, OutputTokens: 10}}
	reporter.report(t.Context(), execution, result, "test-model", "codex", price, false)
	if len(execution.entries) != 1 || execution.entries[0].Input != 100 || execution.entries[0].CostEstimate <= 0 {
		t.Fatalf("running turn usage = %+v", execution.entries)
	}
	reporter.report(t.Context(), execution, result, "test-model", "codex", price, false)
	result.Tokens.InputTokens, result.Tokens.OutputTokens = 150, 15
	reporter.report(t.Context(), execution, result, "test-model", "codex", price, false)
	paid := int64(25000)
	result.ReportedCostMicros, result.CostSource = &paid, "provider"
	reporter.report(t.Context(), execution, result, "test-model", "codex", price, false)
	if len(execution.entries) != 3 || execution.entries[2].Input != 150 || execution.entries[2].Output != 15 || execution.entries[2].ReportedCostMicros == nil || *execution.entries[2].ReportedCostMicros != paid {
		t.Fatalf("cumulative turn observations lost final totals: %+v", execution.entries)
	}
	if execution.entries[0].SourceID != execution.entries[2].SourceID || execution.entries[2].Revision <= execution.entries[0].Revision {
		t.Fatalf("usage observation identity changed: %+v", execution.entries)
	}
	failing := &recordingUsageExecution{err: ErrExecutionAuthorityUnavailable}
	reporter = turnUsageReporter{sourceID: "session_42", startedAt: time.Now()}
	if err := reporter.report(t.Context(), failing, result, "test-model", "codex", price, false); !errors.Is(err, ErrExecutionAuthorityUnavailable) {
		t.Fatalf("revoked usage publication did not fail execution: %v", err)
	}
	result.Tokens.InputTokens, result.Tokens.OutputTokens = 175, 18
	if err := reporter.report(t.Context(), failing, result, "test-model", "codex", price, false); !errors.Is(err, ErrExecutionAuthorityUnavailable) {
		t.Fatalf("revoked usage refusal was lost: %v", err)
	}
	if len(failing.entries) != 2 || failing.entries[0].SourceID != failing.entries[1].SourceID || failing.entries[1].Input != 175 || failing.entries[1].Output != 18 {
		t.Fatalf("failed observation was not reconciled by stable identity: %+v", failing.entries)
	}
	t.Run("multi-turn session usage tracks resumed baseline, live totals, models, and reported costs", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			verifyErr       error
			retryMode       RetryMode
			resumeState     store.AgentResumeState
			turnOneTokens   []AgentTokenUsage
			turnTwoModel    string
			turnTwoTokens   AgentTokenUsage
			turnOneCost     *int64
			turnTwoCost     *int64
			wantTurnTwoIn   int64
			wantTotalIn     int64
			wantLiveTurnTwo int64
		}{
			{
				name:            "resumed thread without Last breakdown avoids overcounting",
				turnOneTokens:   []AgentTokenUsage{{InputTokens: 100, TotalTokens: 100, ThreadTotal: &AgentTokenCounts{InputTokens: 100, TotalTokens: 100}}},
				turnTwoModel:    "model-a",
				turnTwoTokens:   AgentTokenUsage{InputTokens: 130, TotalTokens: 130, ThreadTotal: &AgentTokenCounts{InputTokens: 130, TotalTokens: 130}},
				wantTurnTwoIn:   30,
				wantTotalIn:     130,
				wantLiveTurnTwo: 130,
			},
			{
				name: "stale intermediate ThreadTotal followed by final delta advances baseline",
				turnOneTokens: []AgentTokenUsage{
					{InputTokens: 80, TotalTokens: 80, ThreadTotal: &AgentTokenCounts{InputTokens: 80, TotalTokens: 80}},
					{InputTokens: 100, TotalTokens: 100},
				},
				turnTwoModel:    "model-a",
				turnTwoTokens:   AgentTokenUsage{InputTokens: 130, TotalTokens: 130, ThreadTotal: &AgentTokenCounts{InputTokens: 130, TotalTokens: 130}},
				wantTurnTwoIn:   30,
				wantTotalIn:     130,
				wantLiveTurnTwo: 130,
			},
			{
				name:            "resumed existing thread with historical tokens retains raw thread total baseline",
				retryMode:       RetryModeResume,
				resumeState:     store.AgentResumeState{DetentSessionID: 7, ProviderThreadID: "thread-1", ProviderSessionID: "provider-session-1"},
				turnOneTokens:   []AgentTokenUsage{{InputTokens: 1100, TotalTokens: 1100, ThreadTotal: &AgentTokenCounts{InputTokens: 1100, TotalTokens: 1100}, Last: &AgentTokenCounts{InputTokens: 100, TotalTokens: 100}}},
				turnTwoModel:    "model-a",
				turnTwoTokens:   AgentTokenUsage{InputTokens: 1130, TotalTokens: 1130, ThreadTotal: &AgentTokenCounts{InputTokens: 1130, TotalTokens: 1130}},
				wantTurnTwoIn:   30,
				wantTotalIn:     130,
				wantLiveTurnTwo: 130,
			},
			{
				name:            "fresh correction turn preserves separate model and reported cost",
				verifyErr:       ErrAgentResumeUnsupported,
				turnOneTokens:   []AgentTokenUsage{{InputTokens: 100, TotalTokens: 100, ThreadTotal: &AgentTokenCounts{InputTokens: 100, TotalTokens: 100}}},
				turnTwoModel:    "model-b",
				turnTwoTokens:   AgentTokenUsage{InputTokens: 30, TotalTokens: 30, ThreadTotal: &AgentTokenCounts{InputTokens: 30, TotalTokens: 30}},
				turnOneCost:     new(int64(500)),
				turnTwoCost:     new(int64(700)),
				wantTurnTwoIn:   30,
				wantTotalIn:     130,
				wantLiveTurnTwo: 130,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				info := workspace.Info{Path: t.TempDir(), Branch: "native"}
				dirty := workspace.RecoveryState{HeadSHA: "head-1", WorkspaceFingerprint: "dirty-1", TrackedPaths: []string{"example.go"}}
				ws := &completedExecutionWorkspace{
					retainedExecutionWorkspace: retainedExecutionWorkspace{
						fakeWorkspaceBackend: &fakeWorkspaceBackend{info: info, recoveryStates: []workspace.RecoveryState{dirty}},
					},
					finalizationErr: &workspace.SourceFinalizationIncomplete{Status: workspace.MergePrepareStatusDirty},
				}
				exec := &usageFinalizingExecution{retryStepExecution: &retryStepExecution{finalizingTestExecution: &finalizingTestExecution{}}}
				var sessionStore SessionStore
				wantSessionPrefix := "session_0"
				if tc.retryMode == RetryModeResume {
					checkpoint := executionCheckpoint(&dirty)
					remoteCheckpoint(&checkpoint)
					checkpoint.Resume = "resume_session"
					exec.recovery = tracker.NativeRecovery{
						Lease: tracker.NativeLease{ID: "lease-2", MachineID: "machine", FencingToken: 2},
						Attempts: []tracker.NativeAttempt{{
							NativeRunData: tracker.NativeRunData{
								AttemptID: "attempt-prev",
								MachineID: "machine",
								Identity:  &tracker.NativeExecutionIdentity{Role: RoleCode, Backend: config.DefaultAgentBackendID, Model: "provider_default"},
							},
							Status:     "interrupted",
							Checkpoint: &checkpoint,
						}},
					}
					sessionStore = &fakeSessionStore{resumeState: tc.resumeState}
				}
				var liveInputs []int64
				agent := &multiTurnUsageBackend{
					verifyErr: tc.verifyErr,
					turns: []multiTurnUsageSpec{
						{
							model:       "model-a",
							tokens:      tc.turnOneTokens,
							threadID:    "thread-1",
							sessionID:   "provider-session-1",
							costMicros:  tc.turnOneCost,
							costSource:  "provider",
							messageBody: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```",
						},
						{
							model:       tc.turnTwoModel,
							tokens:      []AgentTokenUsage{tc.turnTwoTokens},
							threadID:    "thread-1",
							sessionID:   "provider-session-1",
							costMicros:  tc.turnTwoCost,
							costSource:  "provider",
							messageBody: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```",
							after: func() {
								ws.finalizationErr = nil
								ws.onFinalize = func() {
									ws.recoveryStates[0] = workspace.RecoveryState{HeadSHA: "head-2", WorkspaceFingerprint: "clean-2"}
								}
							},
						},
					},
				}
				r, err := NewRunner(Dependencies{
					ProcessSource: emptyProcessSource,
					Workflow:      config.Workflow{Config: config.Config{}, Prompt: "Complete the native issue"},
					Workspace:     ws,
					AgentBackend:  agent,
					Store:         sessionStore,
				})
				if err != nil {
					t.Fatal(err)
				}
				result, err := r.Run(t.Context(), RunRequest{
					Execution:   exec,
					Issue:       connector.Issue{ID: "native", Identifier: "native#1", State: "In Progress"},
					Mode:        RunModeImplement,
					RetryMode:   tc.retryMode,
					ResumeState: tc.resumeState,
					OnUsageUpdate: func(u UsageUpdate) error {
						if u.Tokens.InputTokens > 0 {
							liveInputs = append(liveInputs, u.Tokens.InputTokens)
						}
						return nil
					},
				})
				if err != nil {
					t.Fatalf("r.Run() error = %v", err)
				}
				if result.Tokens.InputTokens != tc.wantTotalIn {
					t.Fatalf("result.Tokens.InputTokens = %d, want %d", result.Tokens.InputTokens, tc.wantTotalIn)
				}
				if len(liveInputs) < 2 || liveInputs[len(liveInputs)-1] != tc.wantLiveTurnTwo {
					t.Fatalf("live OnUsageUpdate inputs = %v, want final %d", liveInputs, tc.wantLiveTurnTwo)
				}
				if len(exec.entries) != 2 {
					t.Fatalf("recorded usage entries = %+v, want 2 distinct turn entries", exec.entries)
				}
				first, second := exec.entries[0], exec.entries[1]
				if first.SourceID != wantSessionPrefix || second.SourceID != wantSessionPrefix+"_turn_2" {
					t.Fatalf("source IDs = %q, %q; want %s, %s_turn_2", first.SourceID, second.SourceID, wantSessionPrefix, wantSessionPrefix)
				}
				if first.Model != "model-a" || first.Input != 100 || second.Model != tc.turnTwoModel || second.Input != tc.wantTurnTwoIn {
					t.Fatalf("entries = %+v, want model-a:100 and %s:%d", exec.entries, tc.turnTwoModel, tc.wantTurnTwoIn)
				}
				if tc.turnOneCost != nil && (first.ReportedCostMicros == nil || *first.ReportedCostMicros != *tc.turnOneCost) {
					t.Fatalf("first ReportedCostMicros = %v, want %d", first.ReportedCostMicros, *tc.turnOneCost)
				}
				if tc.turnTwoCost != nil && (second.ReportedCostMicros == nil || *second.ReportedCostMicros != *tc.turnTwoCost) {
					t.Fatalf("second ReportedCostMicros = %v, want %d", second.ReportedCostMicros, *tc.turnTwoCost)
				}
			})
		}
		t.Run("fresh turn reusing provider IDs resets thread baseline before later resumed turn", func(t *testing.T) {
			info := workspace.Info{Path: t.TempDir(), Branch: "native"}
			dirty1 := workspace.RecoveryState{HeadSHA: "head-1", WorkspaceFingerprint: "dirty-1", TrackedPaths: []string{"example.go"}}
			dirty2 := workspace.RecoveryState{HeadSHA: "head-1", WorkspaceFingerprint: "dirty-2", TrackedPaths: []string{"example.go"}}
			ws := &completedExecutionWorkspace{
				retainedExecutionWorkspace: retainedExecutionWorkspace{
					fakeWorkspaceBackend: &fakeWorkspaceBackend{info: info, recoveryStates: []workspace.RecoveryState{dirty1}},
				},
				finalizationErr: &workspace.SourceFinalizationIncomplete{Status: workspace.MergePrepareStatusDirty},
			}
			exec := &usageFinalizingExecution{retryStepExecution: &retryStepExecution{finalizingTestExecution: &finalizingTestExecution{}}}
			var liveInputs []int64
			msg := "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
			agent := &multiTurnUsageBackend{
				verifyErrs: []error{ErrAgentResumeUnsupported, nil},
				turns: []multiTurnUsageSpec{
					{
						model:       "model-a",
						tokens:      []AgentTokenUsage{{InputTokens: 100, TotalTokens: 100, ThreadTotal: &AgentTokenCounts{InputTokens: 100, TotalTokens: 100}}},
						threadID:    "thread-1",
						sessionID:   "provider-session-1",
						messageBody: msg,
					},
					{
						model:       "model-a",
						tokens:      []AgentTokenUsage{{InputTokens: 30, TotalTokens: 30, ThreadTotal: &AgentTokenCounts{InputTokens: 30, TotalTokens: 30}}},
						threadID:    "thread-1",
						sessionID:   "provider-session-1",
						messageBody: msg,
						after: func() {
							ws.recoveryStates[0] = dirty2
						},
					},
					{
						model:       "model-a",
						tokens:      []AgentTokenUsage{{InputTokens: 40, TotalTokens: 40, ThreadTotal: &AgentTokenCounts{InputTokens: 40, TotalTokens: 40}}},
						threadID:    "thread-1",
						sessionID:   "provider-session-1",
						messageBody: msg,
						after: func() {
							ws.finalizationErr = nil
							ws.onFinalize = func() {
								ws.recoveryStates[0] = workspace.RecoveryState{HeadSHA: "head-2", WorkspaceFingerprint: "clean-2"}
							}
						},
					},
				},
			}
			r, err := NewRunner(Dependencies{
				ProcessSource: emptyProcessSource,
				Workflow:      config.Workflow{Config: config.Config{}, Prompt: "Complete the native issue"},
				Workspace:     ws,
				AgentBackend:  agent,
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := r.Run(t.Context(), RunRequest{
				Execution: exec,
				Issue:     connector.Issue{ID: "native", Identifier: "native#1", State: "In Progress"},
				Mode:      RunModeImplement,
				OnUsageUpdate: func(u UsageUpdate) error {
					if u.Tokens.InputTokens > 0 {
						liveInputs = append(liveInputs, u.Tokens.InputTokens)
					}
					return nil
				},
			})
			if err != nil {
				t.Fatalf("r.Run() error = %v", err)
			}
			if result.Tokens.InputTokens != 140 {
				t.Fatalf("result.Tokens.InputTokens = %d, want 140", result.Tokens.InputTokens)
			}
			if len(liveInputs) < 3 || liveInputs[len(liveInputs)-1] != 140 {
				t.Fatalf("live OnUsageUpdate inputs = %v, want final 140", liveInputs)
			}
			if len(exec.entries) != 3 || exec.entries[0].Input != 100 || exec.entries[1].Input != 30 || exec.entries[2].Input != 10 {
				t.Fatalf("recorded usage entries = %+v, want 100, 30, 10", exec.entries)
			}
			if exec.entries[0].SourceID != "session_0" || exec.entries[1].SourceID != "session_0_turn_2" || exec.entries[2].SourceID != "session_0_turn_3" {
				t.Fatalf("source IDs = %q, %q, %q; want session_0, session_0_turn_2, session_0_turn_3", exec.entries[0].SourceID, exec.entries[1].SourceID, exec.entries[2].SourceID)
			}
		})
	})
}

type usageFinalizingExecution struct {
	*retryStepExecution
	entries []tracker.NativeUsage
}

func (e *usageFinalizingExecution) RecordUsage(_ context.Context, entry tracker.NativeUsage) error {
	e.entries = append(e.entries, entry)
	return nil
}

type multiTurnUsageSpec struct {
	model       string
	tokens      []AgentTokenUsage
	threadID    string
	sessionID   string
	costMicros  *int64
	costSource  string
	messageBody string
	after       func()
	err         error
}

type multiTurnUsageBackend struct {
	verifyErr   error
	verifyErrs  []error
	verifyCalls int
	turns       []multiTurnUsageSpec
	calls       int
}

func (b *multiTurnUsageBackend) VerifyResume(_ context.Context, _ AgentProcessRequest, _ AgentResume) error {
	if len(b.verifyErrs) > 0 {
		idx := min(b.verifyCalls, len(b.verifyErrs)-1)
		b.verifyCalls++
		return b.verifyErrs[idx]
	}
	return b.verifyErr
}

func (b *multiTurnUsageBackend) RunTurn(_ context.Context, _ AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	idx := min(b.calls, len(b.turns)-1)
	b.calls++
	spec := b.turns[idx]
	if onUpdate != nil {
		for _, tokens := range spec.tokens {
			if err := onUpdate(AgentUpdate{Type: AgentUpdateTokenUsage, Model: spec.model, Tokens: tokens}); err != nil {
				return AgentTurnResult{}, err
			}
		}
		if err := onUpdate(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: spec.messageBody}); err != nil {
			return AgentTurnResult{}, err
		}
		if err := onUpdate(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"}); err != nil {
			return AgentTurnResult{}, err
		}
	}
	if spec.after != nil {
		spec.after()
	}
	return AgentTurnResult{
		ThreadID:           spec.threadID,
		SessionID:          spec.sessionID,
		TurnID:             "turn",
		ReportedCostMicros: spec.costMicros,
		CostSource:         spec.costSource,
	}, spec.err
}

// stubExecution satisfies Execution without doing anything, so a test can
// add only the capability it is about.
type stubExecution struct{}

func (stubExecution) Guard(ctx context.Context) (context.Context, func(), error) {
	return ctx, func() {}, nil
}
func (stubExecution) Validate(context.Context) error                               { return nil }
func (stubExecution) Start(context.Context, tracker.NativeExecutionIdentity) error { return nil }
func (stubExecution) Checkpoint(context.Context, tracker.NativeCheckpoint) error   { return nil }
func (stubExecution) Finish(context.Context, string) error                         { return nil }
func (stubExecution) Recovery() tracker.NativeRecovery                             { return tracker.NativeRecovery{} }

type lostAckUsageExecution struct {
	stubExecution
	dropFirst        error
	dropCount        int
	failBeforeCharge bool
	attempts         []tracker.NativeUsage
	charges          map[string]tracker.NativeUsage
	chargeCount      int
	completions      int
}

func (e *lostAckUsageExecution) RecordUsage(_ context.Context, entry tracker.NativeUsage) error {
	e.attempts = append(e.attempts, entry)
	drops := e.dropCount
	if drops == 0 && e.dropFirst != nil {
		drops = 1
	}
	if e.failBeforeCharge && len(e.attempts) <= drops && e.dropFirst != nil {
		return e.dropFirst
	}
	if e.charges == nil {
		e.charges = make(map[string]tracker.NativeUsage)
	}
	if entry.SourceID != "" {
		key := entry.Provider + "\x00" + entry.Model + "\x00" + entry.SourceID
		if prev, ok := e.charges[key]; ok {
			entry.Input = max(entry.Input, prev.Input)
			entry.Output = max(entry.Output, prev.Output)
			entry.Revision = max(entry.Revision, prev.Revision)
		} else {
			e.chargeCount++
		}
		e.charges[key] = entry
	} else {
		e.chargeCount++
		key := entry.Provider + "\x00" + entry.Model
		prev := e.charges[key]
		entry.Input += prev.Input
		entry.Output += prev.Output
		e.charges[key] = entry
	}
	if len(e.attempts) <= drops && e.dropFirst != nil {
		return e.dropFirst
	}
	return nil
}

func (e *lostAckUsageExecution) Finish(_ context.Context, _ string) error {
	e.completions++
	return nil
}

func TestUsageLostAckReconcilesWithoutSecondModelInvocation(t *testing.T) {
	t.Parallel()
	t.Run("text turn keeps output and reconciles single charge on lost ack", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			backend := &multiTurnUsageBackend{
				turns: []multiTurnUsageSpec{{
					model:       "model-a",
					tokens:      []AgentTokenUsage{{InputTokens: 100, OutputTokens: 20, TotalTokens: 120}},
					messageBody: "valid answer",
				}},
			}
			r, err := NewRunner(Dependencies{
				Workflow: config.Workflow{Config: config.Config{
					Agents: config.Agents{Routes: []config.AgentRoute{{Name: "default", Backend: "codex", Default: true}}},
				}},
				Workspace:    &fakeWorkspaceBackend{},
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}
			exec := &lostAckUsageExecution{dropFirst: context.DeadlineExceeded}
			text, _, err := r.generateTextTurnResult(t.Context(), backend, AgentTurnRequest{
				Workspace: t.TempDir(),
				TempDir:   t.TempDir(),
				Model:     "model-a",
				TextOnly:  true,
				ReadOnly:  true,
			}, exec, config.AgentBackendCodex, 1024, nil)
			if err != nil {
				t.Fatalf("generateTextTurnResult() error = %v, want nil", err)
			}
			if text != "valid answer" {
				t.Fatalf("generateTextTurnResult() text = %q, want %q", text, "valid answer")
			}
			if backend.calls != 1 {
				t.Fatalf("backend.calls = %d, want 1", backend.calls)
			}
			if len(exec.attempts) != 2 {
				t.Fatalf("usage attempts = %d, want 2 (initial lost ack + retry)", len(exec.attempts))
			}
			if exec.attempts[0].SourceID == "" || exec.attempts[0].SourceID != exec.attempts[1].SourceID || exec.attempts[0].Revision != exec.attempts[1].Revision || exec.attempts[0].UsageKind != "incremental" {
				t.Fatalf("usage retry did not preserve idempotent identity: %+v", exec.attempts)
			}
			if exec.chargeCount != 1 {
				t.Fatalf("recorded chargeCount = %d, want 1", exec.chargeCount)
			}
			got := exec.charges["codex\x00model-a\x00"+exec.attempts[0].SourceID]
			if got.Input != 100 || got.Output != 20 {
				t.Fatalf("recorded charge = %+v, want input=100 output=20", got)
			}
		})
	})

	t.Run("oversized text turn stays in isolated limit repair path after lost ack", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			backend := &multiTurnUsageBackend{
				turns: []multiTurnUsageSpec{{
					model:       "model-a",
					tokens:      []AgentTokenUsage{{InputTokens: 50, OutputTokens: 10, TotalTokens: 60}},
					messageBody: strings.Repeat("x", 100),
				}},
			}
			r, err := NewRunner(Dependencies{
				Workflow: config.Workflow{Config: config.Config{
					Agents: config.Agents{Routes: []config.AgentRoute{{Name: "default", Backend: "codex", Default: true}}},
				}},
				Workspace:    &fakeWorkspaceBackend{},
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}
			exec := &lostAckUsageExecution{dropFirst: context.DeadlineExceeded}
			_, _, err = r.generateTextTurnResult(t.Context(), backend, AgentTurnRequest{
				Workspace: t.TempDir(),
				TempDir:   t.TempDir(),
				Model:     "model-a",
				TextOnly:  true,
				ReadOnly:  true,
			}, exec, config.AgentBackendCodex, 16, nil)
			if !isIsolatedGeneratedTextLimitError(err) {
				t.Fatalf("generateTextTurnResult() error = %T (%v), want isolated generated text limit error", err, err)
			}
			if backend.calls != 1 || exec.chargeCount != 1 {
				t.Fatalf("backend.calls=%d chargeCount=%d, want 1 and 1", backend.calls, exec.chargeCount)
			}
		})
	})

	t.Run("coding turn keeps completion and reconciles single charge on lost ack", func(t *testing.T) {
		t.Parallel()
		backend := &multiTurnUsageBackend{
			turns: []multiTurnUsageSpec{{
				model:       "model-a",
				tokens:      []AgentTokenUsage{{InputTokens: 120, OutputTokens: 30, TotalTokens: 150}},
				messageBody: "implemented cleanly",
			}},
		}
		r, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			Workflow: config.Workflow{Config: config.Config{
				Agents: config.Agents{Routes: []config.AgentRoute{{Name: "default", Backend: "codex", Default: true}}},
			}},
			Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
			AgentBackend: backend,
		})
		if err != nil {
			t.Fatal(err)
		}
		exec := &lostAckUsageExecution{
			dropFirst: io.ErrUnexpectedEOF,
		}
		result, err := r.Run(t.Context(), RunRequest{
			Execution: exec,
			Issue:     connector.Issue{ID: "native", Identifier: "owner/repository#1", State: "In Progress"},
			Mode:      RunModeImplement,
		})
		if err != nil {
			t.Fatalf("r.Run() error = %v, want nil", err)
		}
		if result.FinalMessage != "implemented cleanly" {
			t.Fatalf("FinalMessage = %q, want %q", result.FinalMessage, "implemented cleanly")
		}
		if backend.calls != 1 {
			t.Fatalf("backend.calls = %d, want 1", backend.calls)
		}
		if len(exec.attempts) != 2 {
			t.Fatalf("usage attempts = %d, want 2", len(exec.attempts))
		}
		if exec.attempts[0].SourceID != exec.attempts[1].SourceID || exec.attempts[0].Revision != exec.attempts[1].Revision {
			t.Fatalf("coding usage retry changed identity: %+v", exec.attempts)
		}
		if exec.chargeCount != 1 {
			t.Fatalf("chargeCount = %d, want 1", exec.chargeCount)
		}
	})

	t.Run("authority refusal fails immediately without retry", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			exec := &lostAckUsageExecution{dropFirst: ErrExecutionAuthorityUnavailable}
			reporter := turnUsageReporter{sourceID: "session_99", startedAt: time.Now()}
			err := reporter.report(t.Context(), exec, RunResult{Tokens: TokenTotals{InputTokens: 10, OutputTokens: 2}}, "model-a", "codex", nil, true)
			if !errors.Is(err, ErrExecutionAuthorityUnavailable) {
				t.Fatalf("report() error = %v, want ErrExecutionAuthorityUnavailable", err)
			}
			if len(exec.attempts) != 1 {
				t.Fatalf("authority refusal retried %d times, want 1 attempt", len(exec.attempts))
			}
		})
	})

	t.Run("text turn preserves output after four transient failures without authorizing next turn or dropping charge", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			backend := &multiTurnUsageBackend{
				turns: []multiTurnUsageSpec{
					{
						model:       "model-a",
						tokens:      []AgentTokenUsage{{InputTokens: 100, OutputTokens: 20, TotalTokens: 120}},
						messageBody: "completed text preserved",
					},
					{
						model:       "model-a",
						tokens:      []AgentTokenUsage{{InputTokens: 50, OutputTokens: 5, TotalTokens: 55}},
						messageBody: "second turn must not run while pending",
					},
				},
			}
			r, err := NewRunner(Dependencies{
				Workflow: config.Workflow{Config: config.Config{
					Agents: config.Agents{Routes: []config.AgentRoute{{Name: "default", Backend: "codex", Default: true}}},
				}},
				Workspace:    &fakeWorkspaceBackend{},
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}
			exec := &lostAckUsageExecution{dropFirst: context.DeadlineExceeded, dropCount: 8}
			req := AgentTurnRequest{
				Workspace: t.TempDir(),
				TempDir:   t.TempDir(),
				Model:     "model-a",
				TextOnly:  true,
				ReadOnly:  true,
			}
			var pending pendingUsageBuffer
			runCtx := withPendingUsageBuffer(t.Context(), &pending)
			text, _, err := r.generateTextTurnResult(runCtx, backend, req, exec, config.AgentBackendCodex, 1024, nil)
			if err != nil {
				t.Fatalf("generateTextTurnResult() error = %v, want nil (preserve completed output)", err)
			}
			if text != "completed text preserved" {
				t.Fatalf("text = %q, want %q", text, "completed text preserved")
			}
			if backend.calls != 1 || len(exec.attempts) != usageReportMaxAttempts {
				t.Fatalf("backend.calls=%d attempts=%d, want 1 and %d", backend.calls, len(exec.attempts), usageReportMaxAttempts)
			}
			// While accounting is still failing, a second turn must not be authorized.
			if _, _, err := r.generateTextTurnResult(runCtx, backend, req, exec, config.AgentBackendCodex, 1024, nil); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("second turn error = %v, want context.DeadlineExceeded", err)
			}
			if backend.calls != 1 {
				t.Fatalf("backend.calls = %d, want 1 (unreconciled usage must block next turn)", backend.calls)
			}
			// Once the transient outage clears, reconciliation delivers the retained receipt with the same identity.
			if err := reconcilePendingUsage(runCtx, exec); err != nil {
				t.Fatalf("reconcilePendingUsage() error = %v, want nil", err)
			}
			if remaining := pending.snapshot(); len(remaining) != 0 {
				t.Fatalf("remaining pending receipts = %d, want 0", len(remaining))
			}
			if exec.chargeCount != 1 {
				t.Fatalf("chargeCount = %d, want 1", exec.chargeCount)
			}
			first := exec.attempts[0]
			last := exec.attempts[len(exec.attempts)-1]
			if first.SourceID == "" || first.SourceID != last.SourceID || first.Revision != last.Revision {
				t.Fatalf("reconciled receipt identity changed: first=%+v last=%+v", first, last)
			}
		})
	})

	t.Run("coding turn preserves completion after four transient usage failures and reconciles before finish", func(t *testing.T) {
		t.Parallel()
		backend := &multiTurnUsageBackend{
			turns: []multiTurnUsageSpec{{
				model:       "model-a",
				tokens:      []AgentTokenUsage{{InputTokens: 120, OutputTokens: 30, TotalTokens: 150}},
				messageBody: "implemented cleanly",
			}},
		}
		r, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			Workflow: config.Workflow{Config: config.Config{
				Agents: config.Agents{Routes: []config.AgentRoute{{Name: "default", Backend: "codex", Default: true}}},
			}},
			Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
			AgentBackend: backend,
		})
		if err != nil {
			t.Fatal(err)
		}
		exec := &lostAckUsageExecution{
			dropFirst: io.ErrUnexpectedEOF,
			dropCount: usageReportMaxAttempts,
		}
		result, err := r.Run(t.Context(), RunRequest{
			Execution: exec,
			Issue:     connector.Issue{ID: "native", Identifier: "owner/repository#1", State: "In Progress"},
			Mode:      RunModeImplement,
		})
		if err != nil {
			t.Fatalf("r.Run() error = %v, want nil", err)
		}
		if result.FinalMessage != "implemented cleanly" {
			t.Fatalf("FinalMessage = %q, want %q", result.FinalMessage, "implemented cleanly")
		}
		if backend.calls != 1 || exec.completions != 1 || exec.chargeCount != 1 {
			t.Fatalf("backend.calls=%d completions=%d chargeCount=%d, want 1/1/1", backend.calls, exec.completions, exec.chargeCount)
		}
		if len(exec.attempts) != usageReportMaxAttempts+1 {
			t.Fatalf("usage attempts = %d, want %d (4 turn attempts + 1 finish reconcile)", len(exec.attempts), usageReportMaxAttempts+1)
		}
		for i := 1; i < len(exec.attempts); i++ {
			if exec.attempts[i].SourceID != exec.attempts[0].SourceID || exec.attempts[i].Revision != exec.attempts[0].Revision {
				t.Fatalf("usage attempt %d changed receipt identity: %+v vs %+v", i, exec.attempts[i], exec.attempts[0])
			}
		}
		if len(result.PendingUsage) != 0 {
			t.Fatalf("result.PendingUsage = %d, want 0", len(result.PendingUsage))
		}
	})

	t.Run("coding turn sustained pre-write outage transfers pending receipt without premature finish and recovers cleanly", func(t *testing.T) {
		t.Parallel()
		backend := &multiTurnUsageBackend{
			turns: []multiTurnUsageSpec{{
				model:       "model-a",
				tokens:      []AgentTokenUsage{{InputTokens: 120, OutputTokens: 30, TotalTokens: 150}},
				messageBody: "implemented cleanly",
			}},
		}
		r, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			Workflow: config.Workflow{Config: config.Config{
				Agents: config.Agents{Routes: []config.AgentRoute{{Name: "default", Backend: "codex", Default: true}}},
			}},
			Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
			AgentBackend: backend,
		})
		if err != nil {
			t.Fatal(err)
		}
		exec := &lostAckUsageExecution{
			dropFirst:        io.ErrUnexpectedEOF,
			dropCount:        100,
			failBeforeCharge: true,
		}
		result, err := r.Run(t.Context(), RunRequest{
			Execution: exec,
			Issue:     connector.Issue{ID: "native", Identifier: "owner/repository#1", State: "In Progress"},
			Mode:      RunModeImplement,
		})
		if !errors.Is(err, ErrUsageReconciliationPending) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("r.Run() error = %v, want ErrUsageReconciliationPending wrapping io.ErrUnexpectedEOF", err)
		}
		if result.FinalMessage != "implemented cleanly" {
			t.Fatalf("FinalMessage = %q, want %q", result.FinalMessage, "implemented cleanly")
		}
		if backend.calls != 1 {
			t.Fatalf("backend.calls = %d, want 1", backend.calls)
		}
		if exec.completions != 0 {
			t.Fatalf("exec.completions = %d, want 0 before usage is recorded", exec.completions)
		}
		if exec.chargeCount != 0 {
			t.Fatalf("exec.chargeCount = %d, want 0 during sustained pre-write outage", exec.chargeCount)
		}
		if len(result.PendingUsage) != 1 {
			t.Fatalf("len(result.PendingUsage) = %d, want 1", len(result.PendingUsage))
		}
		if len(exec.attempts) != usageReportMaxAttempts*2 {
			t.Fatalf("usage attempts = %d, want %d", len(exec.attempts), usageReportMaxAttempts*2)
		}

		// Verify SSH transport preserves both completed output and pending receipt.
		wire, err := json.Marshal(NewSSHRunResponse(result, err))
		if err != nil {
			t.Fatalf("marshal SSHRunResponse: %v", err)
		}
		var decoded SSHRunResponse
		if err := json.Unmarshal(wire, &decoded); err != nil {
			t.Fatalf("unmarshal SSHRunResponse: %v", err)
		}
		if !errors.Is(decoded.Err(), ErrUsageReconciliationPending) {
			t.Fatalf("decoded SSH err = %v, want ErrUsageReconciliationPending", decoded.Err())
		}
		if got := WithoutPendingUsageError(decoded.Err()); got != nil {
			t.Fatalf("WithoutPendingUsageError(decoded.Err()) = %v, want nil", got)
		}
		if decoded.Result.FinalMessage != "implemented cleanly" || len(decoded.Result.PendingUsage) != 1 {
			t.Fatalf("decoded SSH result = %+v, want preserved FinalMessage and 1 PendingUsage", decoded.Result)
		}

		// Hub recovers: fenced completion retry reconciles pending usage, then finishes once.
		exec.dropFirst = nil
		if err := ReconcilePendingUsage(t.Context(), exec, &decoded.Result); err != nil {
			t.Fatalf("ReconcilePendingUsage() error = %v, want nil", err)
		}
		if err := exec.Finish(t.Context(), "succeeded"); err != nil {
			t.Fatalf("Finish() error = %v, want nil", err)
		}
		if backend.calls != 1 || exec.chargeCount != 1 || exec.completions != 1 || len(decoded.Result.PendingUsage) != 0 {
			t.Fatalf("after recovery: backend.calls=%d chargeCount=%d completions=%d pending=%d, want 1/1/1/0",
				backend.calls, exec.chargeCount, exec.completions, len(decoded.Result.PendingUsage))
		}
		got := exec.charges["codex\x00model-a\x00"+exec.attempts[0].SourceID]
		if got.Input != 120 || got.Output != 30 {
			t.Fatalf("recorded charge = %+v, want input=120 output=30", got)
		}
		last := exec.attempts[len(exec.attempts)-1]
		if last.SourceID != exec.attempts[0].SourceID || last.Revision != exec.attempts[0].Revision {
			t.Fatalf("reconciled receipt identity changed: first=%+v last=%+v", exec.attempts[0], last)
		}
	})

	t.Run("text turn fails closed on non-retryable billing refusal", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			backend := &multiTurnUsageBackend{
				turns: []multiTurnUsageSpec{{
					model:       "model-a",
					tokens:      []AgentTokenUsage{{InputTokens: 40, OutputTokens: 5, TotalTokens: 45}},
					messageBody: "should not succeed on billing refusal",
				}},
			}
			r, err := NewRunner(Dependencies{
				Workflow: config.Workflow{Config: config.Config{
					Agents: config.Agents{Routes: []config.AgentRoute{{Name: "default", Backend: "codex", Default: true}}},
				}},
				Workspace:    &fakeWorkspaceBackend{},
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}
			refusal := errors.New("budget refused")
			exec := &lostAckUsageExecution{dropFirst: refusal}
			_, _, err = r.generateTextTurnResult(t.Context(), backend, AgentTurnRequest{
				Workspace: t.TempDir(),
				TempDir:   t.TempDir(),
				Model:     "model-a",
				TextOnly:  true,
				ReadOnly:  true,
			}, exec, config.AgentBackendCodex, 1024, nil)
			if !errors.Is(err, refusal) {
				t.Fatalf("generateTextTurnResult() error = %v, want %v", err, refusal)
			}
			if len(exec.attempts) != 1 {
				t.Fatalf("non-retryable refusal retried %d times, want 1", len(exec.attempts))
			}
		})
	})

	t.Run("early exit on unretired provider transfers pending usage without relaxing retirement fencing", func(t *testing.T) {
		t.Parallel()
		backend := &multiTurnUsageBackend{
			turns: []multiTurnUsageSpec{{
				model:       "model-a",
				tokens:      []AgentTokenUsage{{InputTokens: 120, OutputTokens: 30, TotalTokens: 150}},
				messageBody: "partial output",
				err:         ErrProviderSessionUnretired,
			}},
		}
		r, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			Workflow: config.Workflow{Config: config.Config{
				Agents: config.Agents{Routes: []config.AgentRoute{{Name: "default", Backend: "codex", Default: true}}},
			}},
			Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
			AgentBackend: backend,
		})
		if err != nil {
			t.Fatal(err)
		}
		exec := &lostAckUsageExecution{
			dropFirst:        io.ErrUnexpectedEOF,
			dropCount:        100,
			failBeforeCharge: true,
		}
		result, err := r.Run(t.Context(), RunRequest{
			Execution: exec,
			Issue:     connector.Issue{ID: "native", Identifier: "owner/repository#1", State: "In Progress"},
			Mode:      RunModeImplement,
		})
		if !errors.Is(err, ErrProviderSessionUnretired) {
			t.Fatalf("r.Run() error = %v, want ErrProviderSessionUnretired", err)
		}
		if exec.completions != 0 {
			t.Fatalf("exec.completions = %d, want 0 (retirement fencing must prevent Finish)", exec.completions)
		}
		if len(result.PendingUsage) != 1 {
			t.Fatalf("len(result.PendingUsage) = %d, want 1", len(result.PendingUsage))
		}
		if result.PendingUsage[0].Input != 120 || result.PendingUsage[0].Output != 30 {
			t.Fatalf("result.PendingUsage[0] = %+v, want input=120 output=30", result.PendingUsage[0])
		}
	})
}

func TestWithoutPendingUsageErrorPreservesWrappedSiblings(t *testing.T) {
	t.Parallel()
	outage := &PendingUsageError{Err: errors.New("outage")}
	for _, tc := range []struct {
		name      string
		err       error
		wantNil   bool
		wantIs    error
		wantNotIs error
	}{
		{
			name:    "pure pending usage error",
			err:     outage,
			wantNil: true,
		},
		{
			name:    "single wrapper around pure pending usage error",
			err:     failedStep("validator", outage),
			wantNil: true,
		},
		{
			name:      "single wrapper around joined pending usage and worker reap error",
			err:       failedStep("validator", errors.Join(outage, ErrWorkerProcessReap)),
			wantIs:    ErrWorkerProcessReap,
			wantNotIs: ErrUsageReconciliationPending,
		},
		{
			name:      "single wrapper around joined pending usage and execution authority error",
			err:       failedStep("validator", errors.Join(outage, ErrExecutionAuthorityUnavailable)),
			wantIs:    ErrExecutionAuthorityUnavailable,
			wantNotIs: ErrUsageReconciliationPending,
		},
		{
			name:      "unrelated wrapped error stays intact",
			err:       failedStep("validator", ErrWorkerProcessReap),
			wantIs:    ErrWorkerProcessReap,
			wantNotIs: ErrUsageReconciliationPending,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := WithoutPendingUsageError(tc.err)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("WithoutPendingUsageError() = %v, want nil", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("WithoutPendingUsageError() = nil, want %v", tc.wantIs)
			}
			if !errors.Is(got, tc.wantIs) {
				t.Fatalf("WithoutPendingUsageError() = %v, want errors.Is(%v)", got, tc.wantIs)
			}
			if tc.wantNotIs != nil && errors.Is(got, tc.wantNotIs) {
				t.Fatalf("WithoutPendingUsageError() = %v, still matches %v", got, tc.wantNotIs)
			}
		})
	}
}
