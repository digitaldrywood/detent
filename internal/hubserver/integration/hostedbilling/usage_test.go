package hostedbilling_test

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/usagereport"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	maxNativeUsageEntries = 32
	browserUsageDays      = 3
	browserUsageBusy      = 25 * time.Minute
)

var browserUsageEntries = []struct {
	Provider, Model       string
	Input, Cached, Output int64
}{
	{Provider: "codex", Model: "gpt-6-astra", Input: 820_000, Cached: 610_000, Output: 41_000},
	{Provider: "claude", Model: "claude-opus-5", Input: 310_000, Cached: 180_000, Output: 22_500},
}

func usageTestPrices() hubserver.UsageConfig {
	return hubserver.UsageConfig{Currency: "USD", Prices: map[string]hubserver.UsagePrice{
		"gpt-6-astra":   {Input: 10, CachedInput: 1, Output: 40},
		"claude-opus-5": {Input: 20, CachedInput: 2, Output: 100},
	}}.Normalized()
}

func browserUsagePrices() hubserver.UsageConfig {
	return hubserver.UsageConfig{Currency: "USD", Prices: map[string]hubserver.UsagePrice{
		"gpt-6-astra":   {Input: 1.25, CachedInput: 0.125, Output: 10},
		"claude-opus-5": {Input: 5, CachedInput: 0.5, Output: 25},
	}}.Normalized()
}

func usageRound(value float64) float64 {
	return math.Round(value*10000) / 10000
}

func historyTestJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type usageHostedFixture struct {
	*browserHostedFixture
	prices hubserver.UsageConfig
}

func newUsageHostedFixture(t *testing.T, configure ...func(*hubserver.Config)) usageHostedFixture {
	t.Helper()
	prices := browserUsagePrices()
	opts := append([]func(*hubserver.Config){func(cfg *hubserver.Config) { cfg.Usage = &prices }}, configure...)
	f := usageHostedFixture{browserHostedFixture: newBrowserHostedFixture(t, opts...), prices: prices}
	f.seedUsage(t)
	return f
}

func (f usageHostedFixture) usage(t *testing.T, account, path string, status int) *httptest.ResponseRecorder {
	t.Helper()
	response := f.page(t, account, path)
	requireStatus(t, response, status)
	return response
}

func (f usageHostedFixture) enrollUsageRunner(t *testing.T) string {
	t.Helper()
	now := f.clock().UTC()
	later := now.Add(time.Hour)
	org := tracker.OrganizationID("org_browser_preview")
	machine := tracker.MachineID("machine_browser_preview_runner")
	if err := f.repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: org, ID: string(machine), Hostname: "example-runner", DisplayName: "Preview runner", Capacity: 2, Version: "test"}); err != nil {
			return err
		}
		for _, entity := range []struct{ id, name string }{{"runner_browser_preview", "Preview runner"}, {"runner_browser_preview_shared", "Shared runner"}} {
			token := "token_" + entity.id
			enrollment := "enrollment_" + entity.id
			if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: org, ID: token, Name: entity.name, Hash: apikey.HashToken(string(org) + token), Scope: "worker", NativeOnly: true, Kind: "service", ProjectAccess: "all", CreatedAt: now, UpdatedAt: now, ExpiresAt: &later}); err != nil {
				return err
			}
			if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{OrganizationID: org, ID: enrollment, RunnerID: entity.id, MachineID: machine, TokenHash: apikey.HashToken(string(org) + enrollment), Scope: "organization", SharedMachine: true, Operations: []string{"claim"}, CreatedAt: now, ExpiresAt: later, CreatedBy: "test_hub_admin"}); err != nil {
				return err
			}
			if err := w.RedeemRunnerEnrollment(t.Context(), enrollment, entity.id, machine, now); err != nil {
				return err
			}
			if err := w.CreateRunnerIdentity(t.Context(), runnerstore.Identity{OrganizationID: org, RunnerID: entity.id, MachineID: machine, TokenID: token, EnrollmentID: enrollment, Scope: "organization", Operations: []string{"claim"}, DisplayName: entity.name, CapacityLimit: 2, ReportedCapacity: 2, OS: "linux", Architecture: "arm64", CreatedAt: now, ExpiresAt: later, LastHeartbeatAt: now}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed the preview runner: %v", err)
	}
	return string(machine)
}

func (f usageHostedFixture) seedUsage(t *testing.T) {
	t.Helper()
	now := f.clock().UTC()
	machine := f.enrollUsageRunner(t)
	org, project := tracker.OrganizationID("org_browser_preview"), tracker.ProjectID(f.project)
	var issueRow int64
	var nativeID tracker.NativeWorkItemID
	if err := f.admin.QueryRowContext(t.Context(), "SELECT id,native_id FROM issues WHERE organization_id=$1 AND project_id=$2 ORDER BY id LIMIT 1", org, project).Scan(&issueRow, &nativeID); err != nil {
		t.Fatalf("the browser fixture has no issue to seed usage against: %v", err)
	}
	content := eventstore.NewContent(f.details)
	for day := range browserUsageDays {
		stamp := now.AddDate(0, 0, -day)
		for index, entry := range browserUsageEntries {
			cost, _, found := f.prices.Estimate(entry.Model, entry.Input, entry.Cached, entry.Output)
			if !found {
				t.Fatalf("fixture price table does not price %s", entry.Model)
			}
			attemptID := fmt.Sprintf("attempt_browser_usage_%d_%d", day, index)
			leaseID := "lease_" + attemptID
			started := stamp.Add(-browserUsageBusy)
			if _, err := f.admin.ExecContext(t.Context(), `INSERT INTO native_attempt_runs(organization_id,run_id,issue_id)VALUES($1,$2,$3)`, org, "run_"+attemptID, issueRow); err != nil {
				t.Fatal(err)
			}
			var fencing int64
			if err := f.admin.QueryRowContext(t.Context(), `INSERT INTO leases(organization_id,lease_id,issue_id,machine_id,session_id,work_item_revision,expires_at,acquired_at,renewed_at,released_at)VALUES($1,$2,$3,$4,$5,1,$6::timestamptz+interval '1 hour',$7,$6,NULL)RETURNING fencing_token`, org, leaseID, issueRow, machine, "session_"+leaseID, stamp, started).Scan(&fencing); err != nil {
				t.Fatalf("seed usage lease: %v", err)
			}
			data := tracker.NativeRunData{RunID: "run_" + attemptID, AttemptID: attemptID, FencingToken: tracker.FencingToken(fencing), LeaseID: tracker.LeaseID(leaseID), MachineID: tracker.MachineID(machine), RunnerID: "runner_browser_preview", Sequence: 1, Outcome: "succeeded"}
			raw, err := json.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}
			ref, err := content.PreparePayload(t.Context(), org, raw)
			if err != nil {
				t.Fatal(err)
			}
			event, err := content.PrepareEvent(t.Context(), org, historyTestJSON(t, tracker.CollaborationEvent{ID: "event_" + attemptID, OrganizationID: org, ProjectID: project, AggregateID: nativeID, Type: "run.finished", SchemaVersion: 1, Actor: tracker.Actor{Kind: "runner", PrincipalID: "runner_browser_preview"}, RecordedAt: stamp, Data: tracker.CollaborationData{Run: &data}}))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.admin.ExecContext(t.Context(), `INSERT INTO native_attempts(organization_id,project_id,id,issue_id,lease_id,fencing_token,run_id,sequence,status,work_item_revision,dispatch_generation,payload_object_key,started_at,started_at_submicro_ns,updated_at)VALUES($1,$2,$3,$4,$5,$6,$7,1,'succeeded',1,1,$8,$9,$10,$11)`, org, project, attemptID, issueRow, leaseID, fencing, data.RunID, ref.Key, started.Truncate(time.Microsecond), started.Nanosecond()%1000, stamp); err != nil {
				t.Fatalf("seed usage attempt: %v", err)
			}
			if err := f.repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				if _, err := w.RegisterArchiveObject(t.Context(), artifactstore.ArchiveObject{OrganizationID: org, ID: "archive_" + ref.SHA256, Reference: ref, CreatedAt: stamp}); err != nil {
					return err
				}
				if err := w.AssignRunnerLease(t.Context(), runnerstore.LeaseAssignment{OrganizationID: org, LeaseID: leaseID, RunnerID: "runner_browser_preview", AssignedAt: started}); err != nil {
					return err
				}
				_, err := w.AppendEvent(t.Context(), event)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.admin.ExecContext(t.Context(), `UPDATE leases SET released_at=$3 WHERE organization_id=$1 AND lease_id=$2`, org, leaseID, stamp); err != nil {
				t.Fatalf("seed usage release: %v", err)
			}
			if _, err := f.admin.ExecContext(t.Context(), `INSERT INTO attempt_usage(organization_id,project_id,attempt_id,period,provider,model,input,cached_input,output,cost_estimate,currency,updated_at,usage_origin,usage_input_total,usage_cached_input_total,usage_output_total,usage_cost_total,usage_sequence)VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'USD',$11,'current',$7,$8,$9,$10,1)`, org, project, attemptID, stamp.UTC().Truncate(time.Hour), entry.Provider, entry.Model, entry.Input, entry.Cached, entry.Output, cost, stamp); err != nil {
				t.Fatalf("seed usage: %v", err)
			}
		}
	}
}

func (f usageHostedFixture) observeUsageRefusal(t *testing.T, attempt string, at time.Time) {
	t.Helper()
	org := tracker.OrganizationID("org_browser_preview")
	project := tracker.ProjectID(f.project)
	var item tracker.NativeWorkItemID
	var run, lease, machine string
	var sequence, fence int64
	if err := f.admin.QueryRowContext(t.Context(), `SELECT i.native_id,a.run_id,a.lease_id,l.machine_id,a.sequence,a.fencing_token FROM native_attempts a JOIN issues i ON i.organization_id=a.organization_id AND i.id=a.issue_id JOIN leases l ON l.organization_id=a.organization_id AND l.lease_id=a.lease_id WHERE a.organization_id=$1 AND a.project_id=$2 AND a.id=$3`, org, project, attempt).Scan(&item, &run, &lease, &machine, &sequence, &fence); err != nil {
		t.Fatal(err)
	}
	data := tracker.NativeRunData{AttemptID: attempt, RunID: run, LeaseID: tracker.LeaseID(lease), MachineID: tracker.MachineID(machine), FencingToken: tracker.FencingToken(fence), Sequence: sequence + 1, Outcome: "succeeded", Runtime: &tracker.NativeRuntimeObservation{Landing: &tracker.NativeLandingReceipt{RefusalKind: "conflict", ObservedAt: at}}}
	content := eventstore.NewContent(f.details)
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := content.PreparePayload(t.Context(), org, raw)
	if err != nil {
		t.Fatal(err)
	}
	event, err := content.PrepareEvent(t.Context(), org, historyTestJSON(t, tracker.CollaborationEvent{ID: fmt.Sprintf("refusal_%s_%d", attempt, sequence+1), OrganizationID: org, ProjectID: project, AggregateID: item, Type: "run.observed", SchemaVersion: 1, Actor: tracker.Actor{Kind: "runner", PrincipalID: "runner_browser_preview"}, RecordedAt: at, Data: tracker.CollaborationData{Run: &data}}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.ExecContext(t.Context(), `UPDATE native_attempts SET sequence=$4,payload_object_key=$5,updated_at=$6 WHERE organization_id=$1 AND project_id=$2 AND id=$3`, org, project, attempt, sequence+1, ref.Key, at); err != nil {
		t.Fatal(err)
	}
	if err := f.repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
		if _, err := w.RegisterArchiveObject(t.Context(), artifactstore.ArchiveObject{OrganizationID: org, ID: "archive_" + ref.SHA256, Reference: ref, CreatedAt: at}); err != nil {
			return err
		}
		_, err := w.AppendEvent(t.Context(), event)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func (f usageHostedFixture) appendSchedulerDecision(t *testing.T, item tracker.NativeWorkItemID, outcome string, at time.Time) {
	t.Helper()
	org := tracker.OrganizationID("org_browser_preview")
	project := tracker.ProjectID(f.project)
	content := eventstore.NewContent(f.details)
	event, err := content.PrepareEvent(t.Context(), org, historyTestJSON(t, tracker.CollaborationEvent{
		ID:             fmt.Sprintf("decision_%s_%d", outcome, at.UnixNano()),
		OrganizationID: org,
		ProjectID:      project,
		AggregateType:  "work_item",
		AggregateID:    item,
		Type:           "scheduler.decision",
		SchemaVersion:  1,
		Actor:          tracker.Actor{Kind: "system", PrincipalID: "scheduler"},
		RecordedAt:     at,
		Data:           tracker.CollaborationData{Decision: &tracker.NativeSchedulerDecision{Source: "native_claim", Outcome: outcome, Reason: "host_capacity", At: at}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.AppendEvent(t.Context(), event)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

type hostedReportsReport struct {
	Analytics struct {
		ProjectID string `json:"project_id"`
		Window    struct {
			From time.Time `json:"from"`
			To   time.Time `json:"to"`
		} `json:"window"`
	} `json:"analytics"`
	Throughput []json.RawMessage `json:"throughput"`
	Coverage   []json.RawMessage `json:"coverage"`
}

type diagnosticsReport struct {
	Findings     []json.RawMessage `json:"findings"`
	Ready        *int64            `json:"ready"`
	Skipped      *int64            `json:"skipped"`
	DetectorTick *time.Time        `json:"detector_tick"`
	SkipReasons  []struct {
		Reason string `json:"reason"`
		Count  int64  `json:"count"`
	} `json:"skip_reasons"`
	Refused []struct {
		Reason string `json:"reason"`
		Count  int    `json:"count"`
	} `json:"refused"`
	Capacity []struct {
		Slots float64 `json:"slots"`
	} `json:"capacity"`
	Coverage []struct {
		Observed *int64 `json:"observed"`
	} `json:"coverage"`
}

type claimedUsageAttempt struct {
	hubfixture.Native
	issue   tracker.NativeIssue
	worker  string
	lease   tracker.NativeLease
	attempt string
	run     string
}

func claimUsageAttempt(t *testing.T, f hubfixture.Native) claimedUsageAttempt {
	t.Helper()
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
	issue := f.Create(t, "work")
	worker := f.Worker(t, "worker")
	machine := tracker.MachineID("machine")
	if runner, ok := f.Runners[worker]; ok && runner.Identity.MachineID != "" {
		machine = runner.Identity.MachineID
	}
	report := map[string]any{
		"id":                machine,
		"hostname":          "machine",
		"display_name":      "Example runner",
		"version":           "test",
		"capacity":          10,
		"backend_isolation": isolation.Report{"codex": {isolation.Sandbox, isolation.NativeTrusted}},
	}
	requireStatus(t, bearerRequest(t, f.Hub.Handler(), http.MethodPost, f.Base+"/machines/register", worker, report), http.StatusOK)
	report["capacity_configuration"] = runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 10, ClientLimit: 10, RuntimeLimit: 10, Manageable: true, ObservedAt: f.Hub.Now()}
	requireStatus(t, bearerRequest(t, f.Hub.Handler(), http.MethodPost, f.Base+"/machines/"+string(machine)+"/heartbeat", worker, report), http.StatusOK)
	claim := tracker.NativeClaim{
		PolicyID:      hubfixture.Policy().ID,
		WorkItemID:    issue.WorkItemID,
		MachineID:     machine,
		SessionID:     hubapi.NewID("session"),
		TTLSeconds:    90,
		ProtocolMajor: 2,
		Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability},
	}
	response := bearerRequest(t, f.Hub.Handler(), http.MethodPost, f.Base+"/claims", worker, claim)
	requireStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	decodeJSON(t, response, &lease)
	started := hubfixture.StartedEvent(lease)
	return claimedUsageAttempt{
		Native:  f,
		issue:   issue,
		worker:  worker,
		lease:   lease,
		attempt: started.Data.AttemptID,
		run:     started.Data.RunID,
	}
}

func (c claimedUsageAttempt) eventsPath() string {
	return c.Base + "/work-items/" + string(c.issue.WorkItemID) + "/events"
}

func (c claimedUsageAttempt) start(t *testing.T) {
	t.Helper()
	event := hubfixture.StartedEvent(c.lease)
	event.Data.Identity.Model = "gpt-6-astra"
	event.Data.AttemptID, event.Data.RunID = c.attempt, c.run
	requireStatus(t, bearerRequest(t, c.Hub.Handler(), http.MethodPost, c.eventsPath(), c.worker, event), http.StatusOK)
}

func TestNativeRunEventRejectsInvalidUsage(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	c := claimUsageAttempt(t, f)
	path := f.Base + "/work-items/" + string(c.issue.WorkItemID)
	start := hubfixture.StartedEvent(c.lease)
	requireStatus(t, bearerRequest(t, f.Hub.Handler(), http.MethodPost, path+"/events", c.worker, start), http.StatusOK)
	base := start
	base.Type, base.Data.Sequence = "run.checkpointed", 2
	base.Data.Handoff = hubfixture.Checkpoint()

	many := make([]tracker.NativeUsage, 0, maxNativeUsageEntries+1)
	for i := range maxNativeUsageEntries + 1 {
		many = append(many, tracker.NativeUsage{Provider: "codex", Model: "model-" + string(rune('a'+i%26)) + string(rune('a'+i/26)), Input: 1})
	}
	cases := []struct {
		name    string
		usage   []tracker.NativeUsage
		onStart bool
		status  int
	}{
		{name: "no provider", usage: []tracker.NativeUsage{{Model: "gpt-6-astra", Input: 1}}, status: http.StatusUnprocessableEntity},
		{name: "no model", usage: []tracker.NativeUsage{{Provider: "codex", Input: 1}}, status: http.StatusUnprocessableEntity},
		{name: "negative tokens", usage: []tracker.NativeUsage{{Provider: "codex", Model: "gpt-6-astra", Input: -1}}, status: http.StatusUnprocessableEntity},
		{name: "negative cost", usage: []tracker.NativeUsage{{Provider: "codex", Model: "gpt-6-astra", CostEstimate: -1}}, status: http.StatusUnprocessableEntity},
		{name: "repeated model", usage: []tracker.NativeUsage{{Provider: "codex", Model: "gpt-6-astra", Input: 1}, {Provider: "codex", Model: "gpt-6-astra", Input: 2}}, status: http.StatusUnprocessableEntity},
		{name: "too many entries", usage: many, status: http.StatusUnprocessableEntity},
		{name: "usage on a started run", usage: []tracker.NativeUsage{{Provider: "codex", Model: "gpt-6-astra", Input: 1}}, onStart: true, status: http.StatusUnprocessableEntity},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			event := base
			if test.onStart {
				event = start
				event.Data.Handoff = nil
			}
			event.IdempotencyKey = "usage-" + test.name
			event.Data.Usage = test.usage
			requireStatus(t, bearerRequest(t, f.Hub.Handler(), http.MethodPost, path+"/events", c.worker, event), test.status)
		})
	}
	finished := base
	finished.Type, finished.IdempotencyKey, finished.Data.Outcome, finished.Data.Handoff = "run.finished", "usage-overlap", "failed", nil
	sessionFrom := time.Now().UTC()
	finished.Data.Usage = []tracker.NativeUsage{{Provider: "codex", Model: "gpt-6-astra", Input: 5, SourceID: "session_1", UsageKind: "incremental", Revision: 1, From: sessionFrom, To: sessionFrom.Add(time.Millisecond)}, {Provider: "codex", Model: "gpt-6-astra", Input: 2}}
	response := bearerRequest(t, f.Hub.Handler(), http.MethodPost, path+"/events", c.worker, finished)
	requireStatus(t, response, http.StatusUnprocessableEntity)
	var refusal struct {
		Details struct {
			Rejection tracker.PublicationRejection `json:"rejection"`
		} `json:"details"`
	}
	decodeJSON(t, response, &refusal)
	rejection := refusal.Details.Rejection
	if rejection.Category != "usage_validation" || rejection.Field != "data.usage" || rejection.Overlap == nil || rejection.Overlap.Model != "gpt-6-astra" || !rejection.Overlap.OtherPeriodStart.Equal(sessionFrom) && !rejection.Overlap.PeriodStart.Equal(sessionFrom) {
		t.Fatalf("overlapping usage rejection = %+v, want typed usage overlap for gpt-6-astra", rejection)
	}
}

func TestHostedUsageReportAccess(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.October, 13, 0, 0, 0, 0, time.UTC)
	f := newUsageHostedFixture(t)
	for _, account := range []string{"owner", "viewer"} {
		t.Run(account, func(t *testing.T) {
			var report usagereport.Report
			decodeJSON(t, f.usage(t, account, browserHostedOrganizationBase+"/usage?range=30d", http.StatusOK), &report)
			if report.Providers == nil || report.Daily == nil || report.Runners == nil || report.Limits == nil {
				t.Fatalf("report has a null collection: %+v", report)
			}
			if span := report.Range.To.Sub(report.Range.From); span <= 29*24*time.Hour || span > 30*24*time.Hour {
				t.Fatalf("range = %+v, want 30 days of hours", report.Range)
			}
		})
	}
	f.usage(t, "staff", browserHostedOrganizationBase+"/usage", http.StatusForbidden)
	f.usage(t, "owner", browserHostedOrganizationBase+"/usage?range=1y", http.StatusUnprocessableEntity)
	f.usage(t, "owner", browserHostedOrganizationBase+"/usage?project=proj_missing", http.StatusNotFound)
	f.usage(t, "", browserHostedOrganizationBase+"/usage", http.StatusUnauthorized)
	t.Run("reports", func(t *testing.T) {
		for _, account := range []string{"owner", "viewer"} {
			for _, window := range []string{"24h", "48h", "7d", "30d", "90d"} {
				var report hostedReportsReport
				decodeJSON(t, f.usage(t, account, browserHostedOrganizationBase+"/reports?project="+f.project+"&range="+window, http.StatusOK), &report)
				if report.Analytics.ProjectID != f.project || len(report.Throughput) == 0 || len(report.Coverage) == 0 {
					t.Fatalf("reports scope or coverage = %+v", report)
				}
			}
		}
		for _, hour := range []int{0, 10} {
			to := now.Add(time.Duration(hour) * time.Hour)
			fixture := newUsageHostedFixture(t, func(cfg *hubserver.Config) { cfg.Clock = func() time.Time { return to } })
			for _, days := range []int{30, 90} {
				t.Run(fmt.Sprintf("%dd/%02dh", days, hour), func(t *testing.T) {
					wantFrom := now.AddDate(0, 0, -days)
					if hour != 0 {
						wantFrom = wantFrom.AddDate(0, 0, 1)
					}
					var report hostedReportsReport
					path := fmt.Sprintf("%s/reports?project=%s&range=%dd", browserHostedOrganizationBase, fixture.project, days)
					decodeJSON(t, fixture.usage(t, "owner", path, http.StatusOK), &report)
					if window := report.Analytics.Window; !window.From.Equal(wantFrom) || !window.To.Equal(to) {
						t.Fatalf("window=%+v, want %s through %s", window, wantFrom, to)
					}
				})
			}
		}
		for _, request := range []struct {
			account, query string
			status         int
		}{
			{"", "?project=" + f.project + "&range=24h", http.StatusUnauthorized},
			{"staff", "?project=" + f.project + "&range=24h", http.StatusForbidden},
			{"owner", "?project=other&range=24h", http.StatusNotFound},
			{"owner", "?project=" + f.project + "&range=1y", http.StatusUnprocessableEntity},
		} {
			f.usage(t, request.account, browserHostedOrganizationBase+"/reports"+request.query, request.status)
		}
	})
	t.Run("diagnostics", func(t *testing.T) {
		for _, account := range []string{"owner", "viewer"} {
			var report diagnosticsReport
			decodeJSON(t, f.usage(t, account, browserHostedOrganizationBase+"/diagnostics?range=30d", http.StatusOK), &report)
			if report.Findings != nil || report.Ready != nil || report.DetectorTick != nil || report.Refused != nil {
				t.Fatalf("unrecorded diagnostics became measurements: %+v", report)
			}
			var slots float64
			for _, bucket := range report.Capacity {
				slots += bucket.Slots
			}
			if slots <= 0 || len(report.Coverage) != 9 {
				t.Fatalf("missing recorded lease capacity or coverage: %+v", report)
			}
		}
		f.usage(t, "", browserHostedOrganizationBase+"/diagnostics", http.StatusUnauthorized)
		f.usage(t, "staff", browserHostedOrganizationBase+"/diagnostics", http.StatusForbidden)
		f.usage(t, "owner", browserHostedOrganizationBase+"/diagnostics?range=1y", http.StatusUnprocessableEntity)
		now := f.clock().UTC().Add(-time.Minute)
		var item tracker.NativeWorkItemID
		if err := f.admin.QueryRowContext(t.Context(), "SELECT native_id FROM issues WHERE organization_id=$1 AND project_id=$2 ORDER BY id LIMIT 1", "org_browser_preview", f.project).Scan(&item); err != nil {
			t.Fatal(err)
		}
		for _, outcome := range []string{"ready", "skipped"} {
			f.appendSchedulerDecision(t, item, outcome, now)
		}
		f.observeUsageRefusal(t, "attempt_browser_usage_0_0", now)
		var report diagnosticsReport
		decodeJSON(t, f.usage(t, "owner", browserHostedOrganizationBase+"/diagnostics?range=24h", http.StatusOK), &report)
		if report.Ready == nil || *report.Ready != 1 || report.Skipped == nil || *report.Skipped != 1 || len(report.SkipReasons) != 1 || report.SkipReasons[0].Reason != "host_capacity" {
			t.Fatalf("recorded scheduler decisions missing: %+v", report)
		}
		if len(report.Refused) != 1 || report.Refused[0].Reason != "conflict" || report.Refused[0].Count != 1 || report.Coverage[7].Observed == nil || *report.Coverage[7].Observed != 1 {
			t.Fatalf("recorded landing refusal missing: %+v", report)
		}
		t.Run("repeated refusal remains counted after retry storm classification", func(t *testing.T) {
			for day := range browserUsageDays {
				for index := range browserUsageEntries {
					if day != 0 || index != 0 {
						f.observeUsageRefusal(t, fmt.Sprintf("attempt_browser_usage_%d_%d", day, index), now)
					}
				}
			}

			decodeJSON(t, f.usage(t, "owner", browserHostedOrganizationBase+"/diagnostics?range=24h", http.StatusOK), &report)
			if len(report.Refused) != 1 || report.Refused[0].Count != browserUsageDays*len(browserUsageEntries) {
				t.Fatalf("repeated refusal missing: %+v", report.Refused)
			}
		})
	})
}

func TestHostedUsageReportAggregatesStoredAttempts(t *testing.T) {
	t.Parallel()
	f := newUsageHostedFixture(t)
	var report usagereport.Report
	decodeJSON(t, f.usage(t, "owner", browserHostedOrganizationBase+"/usage?range=90d", http.StatusOK), &report)

	prices := f.prices
	var wantCost float64
	var wantTokens, wantCached, wantUncached, wantOutput int64
	var wantSavings float64
	for _, entry := range browserUsageEntries {
		cost, _, found := prices.Estimate(entry.Model, entry.Input, entry.Cached, entry.Output)
		if !found {
			t.Fatalf("price table does not price %s", entry.Model)
		}
		wantCost += cost * browserUsageDays
		wantTokens += (entry.Input + entry.Output) * browserUsageDays
		wantCached += entry.Cached * browserUsageDays
		wantUncached += (entry.Input - entry.Cached) * browserUsageDays
		wantOutput += entry.Output * browserUsageDays
		wantSavings += prices.CacheSaving(entry.Model, entry.Input, entry.Cached) * browserUsageDays
	}
	near := func(got, want float64) bool { return got-want < 1e-4 && want-got < 1e-4 }
	if !near(report.Total.Cost, wantCost) || report.Total.Tokens != wantTokens {
		t.Fatalf("total = %+v, want %v across %d tokens", report.Total, usageRound(wantCost), wantTokens)
	}
	if want := int64(browserUsageDays * len(browserUsageEntries)); report.Total.Sessions != want {
		t.Fatalf("total.sessions = %d, want %d", report.Total.Sessions, want)
	}
	if report.Totals.Processed != wantTokens || report.Totals.CachedInput != wantCached ||
		report.Totals.UncachedInput != wantUncached || report.Totals.Output != wantOutput {
		t.Fatalf("totals = %+v, want %d/%d/%d/%d", report.Totals, wantTokens, wantCached, wantUncached, wantOutput)
	}
	if !near(report.Totals.CacheSavings, wantSavings) {
		t.Fatalf("totals.cache_savings = %v, want %v", report.Totals.CacheSavings, usageRound(wantSavings))
	}
	if len(report.Providers) != len(browserUsageEntries) || len(report.Breakdown.ByModel) != len(browserUsageEntries) {
		t.Fatalf("providers = %+v, models = %+v", report.Providers, report.Breakdown.ByModel)
	}
	var share float64
	for _, provider := range report.Providers {
		share += provider.Share
	}
	if share < 0.999 || share > 1.001 {
		t.Fatalf("provider shares add up to %v, want 1", share)
	}
	if len(report.Runners) != 1 {
		t.Fatalf("runners = %+v, want the one enrolled runner", report.Runners)
	}
	runner := report.Runners[0]
	if runner.DisplayName != "Preview runner" || runner.Sessions != int64(browserUsageDays*len(browserUsageEntries)) {
		t.Fatalf("runner = %+v, want Preview runner with %d sessions", runner, browserUsageDays*len(browserUsageEntries))
	}
	if want := int64(browserUsageBusy.Seconds()) * runner.Sessions; runner.BusySeconds != want {
		t.Fatalf("runner.busy_seconds = %d, want %d", runner.BusySeconds, want)
	}
	if runner.CapacityUsed <= 0 || runner.CapacityUsed > 1 {
		t.Fatalf("runner.capacity_used = %v, want a share of the window", runner.CapacityUsed)
	}
	if !near(runner.Cost, wantCost) || runner.Tokens != wantTokens {
		t.Fatalf("runner totals = %+v, want %v across %d tokens", runner, usageRound(wantCost), wantTokens)
	}
	if len(report.Daily) != browserUsageDays || len(report.Breakdown.ByDay) != browserUsageDays {
		t.Fatalf("daily = %+v, breakdown.by_day = %+v, want %d days", report.Daily, report.Breakdown.ByDay, browserUsageDays)
	}
	for i := 1; i < len(report.Daily); i++ {
		if !report.Daily[i-1].Day.Before(report.Daily[i].Day.Time) {
			t.Fatalf("daily is not ascending: %+v", report.Daily)
		}
	}
	if report.Currency != "USD" {
		t.Fatalf("currency = %q, want USD", report.Currency)
	}
	var narrowed usagereport.Report
	decodeJSON(t, f.usage(t, "owner", browserHostedOrganizationBase+"/usage?range=90d&project="+f.privateProject, http.StatusOK), &narrowed)
	if narrowed.Total.Cost != 0 || narrowed.Total.Tokens != 0 || len(narrowed.Providers) != 0 {
		t.Fatalf("private project usage = %+v, want an empty report", narrowed.Total)
	}
	f.usage(t, "viewer", browserHostedOrganizationBase+"/usage?range=90d&project="+f.privateProject, http.StatusNotFound)
}

func TestRecordAttemptUsageAttributesIncrementsToTheirHour(t *testing.T) {
	t.Parallel()
	prices := usageTestPrices()
	evening := time.Date(2026, 9, 9, 23, 40, 0, 0, time.UTC)
	morning := time.Date(2026, 9, 10, 0, 20, 0, 0, time.UTC)
	clock := hubtest.NewClock(evening.Add(-time.Minute))
	h := hubfixture.Open(t, hubfixture.Config{Usage: &prices, Clock: clock.Now})
	reports := []struct {
		at    time.Time
		total tracker.NativeUsage
	}{
		{at: evening, total: tracker.NativeUsage{Provider: "codex", Model: "gpt-6-astra", Input: 1000, Output: 100, CostEstimate: 0.25, Currency: "USD"}},
		{at: morning, total: tracker.NativeUsage{Provider: "codex", Model: "gpt-6-astra", Input: 3000, Output: 300, CostEstimate: 0.75, Currency: "USD"}},
		{at: morning, total: tracker.NativeUsage{Provider: "codex", Model: "gpt-6-astra", Input: 3000, Output: 300, CostEstimate: 0.75, Currency: "USD"}},
	}
	for _, org := range []tracker.OrganizationID{"org_first", "org_first_second"} {
		t.Run(string(org), func(t *testing.T) {
			clock.Advance(evening.Add(-time.Minute).Sub(clock.Now()))
			f := claimUsageAttempt(t, hubfixture.NewNative(t, h, org, "usage-hour"))
			f.start(t)
			requireStatus(t, bearerRequest(t, h.Handler(), http.MethodPost, f.Base+"/leases/"+string(f.lease.ID)+"/renew", f.worker, tracker.NativeLeaseMutation{FencingToken: f.lease.FencingToken, TTLSeconds: 3600}), http.StatusOK)
			for i, report := range reports {
				clock.Advance(report.at.Sub(clock.Now()))
				event := hubfixture.StartedEvent(f.lease)
				event.Type, event.IdempotencyKey, event.OccurredAt = "run.checkpointed", fmt.Sprintf("usage-hour-%d", i), report.at
				event.Data.Identity.Model = "gpt-6-astra"
				event.Data.AttemptID, event.Data.RunID, event.Data.Sequence = f.attempt, f.run, int64(i+2)
				event.Data.Handoff = hubfixture.Checkpoint()
				event.Data.Usage = []tracker.NativeUsage{report.total}
				requireStatus(t, bearerRequest(t, h.Handler(), http.MethodPost, f.eventsPath(), f.worker, event), http.StatusOK)
			}
			want := map[string]int64{"2026-09-09T23:00:00Z": 1000, "2026-09-10T00:00:00Z": 2000}
			rows, err := h.Admin.QueryContext(t.Context(), `SELECT period,input FROM attempt_usage WHERE organization_id=$1 AND attempt_id=$2`, org, f.attempt)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			got := map[string]int64{}
			for rows.Next() {
				var period time.Time
				var input int64
				if err := rows.Scan(&period, &input); err != nil {
					t.Fatal(err)
				}
				got[period.UTC().Format(usagereport.PeriodLayout)] = input
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if len(got) != len(want) {
				t.Fatalf("periods=%v want=%v", got, want)
			}
			for period, input := range want {
				if got[period] != input {
					t.Fatalf("periods=%v want=%v", got, want)
				}
			}
		})
	}
}

func TestRecordAttemptUsageDelta(t *testing.T) {
	t.Parallel()
	prices := usageTestPrices()
	recordedAt := time.Date(2026, 9, 10, 9, 50, 0, 0, time.UTC)
	totalAt := time.Date(2026, 9, 10, 10, 10, 0, 0, time.UTC)
	clock := hubtest.NewClock(recordedAt.Add(-time.Minute))
	h := hubfixture.Open(t, hubfixture.Config{Usage: &prices, Clock: clock.Now})
	cases := []struct {
		name     string
		total    tracker.NativeUsage
		recorded tracker.NativeUsage
		dipped   tracker.NativeUsage
		want     tracker.NativeUsage
	}{
		{
			name:  "first report",
			total: tracker.NativeUsage{Model: "gpt-6-astra", Input: 1000, CachedInput: 400, Output: 100, CostEstimate: 0.25, Currency: "USD"},
			want:  tracker.NativeUsage{Input: 1000, CachedInput: 400, Output: 100, CostEstimate: 0.25},
		},
		{
			name:     "increment over recorded",
			total:    tracker.NativeUsage{Model: "gpt-6-astra", Input: 3000, CachedInput: 1200, Output: 300, CostEstimate: 0.75, Currency: "USD"},
			recorded: tracker.NativeUsage{Input: 1000, CachedInput: 400, Output: 100, CostEstimate: 0.25},
			want:     tracker.NativeUsage{Input: 2000, CachedInput: 800, Output: 200, CostEstimate: 0.5},
		},
		{
			name:     "redelivered total adds nothing",
			total:    tracker.NativeUsage{Model: "gpt-6-astra", Input: 1000, Output: 100, CostEstimate: 0.25, Currency: "USD"},
			recorded: tracker.NativeUsage{Input: 1000, Output: 100, CostEstimate: 0.25},
		},
		{
			name:     "total that went backwards is not debt",
			total:    tracker.NativeUsage{Model: "gpt-6-astra", Input: 500, Output: 50},
			recorded: tracker.NativeUsage{Input: 1000, Output: 100, CostEstimate: 0.25},
		},
		{
			name:     "total that rises again past its old high-water mark",
			total:    tracker.NativeUsage{Model: "gpt-6-astra", Input: 1300, Output: 130, CostEstimate: 0.325, Currency: "USD"},
			recorded: tracker.NativeUsage{Input: 1000, Output: 100, CostEstimate: 0.25, Currency: "USD"},
			dipped:   tracker.NativeUsage{Input: 500, Output: 50},
			want:     tracker.NativeUsage{Input: 300, Output: 30, CostEstimate: 0.075},
		},
		{
			name:     "unpriced increment priced by the hub",
			total:    tracker.NativeUsage{Model: "claude-opus-5", Input: 3_000_000, Output: 1_000_000},
			recorded: tracker.NativeUsage{Input: 2_000_000},
			want:     tracker.NativeUsage{Input: 1_000_000, Output: 1_000_000, CostEstimate: 20 + 100},
		},
		{
			name:  "foreign currency repriced by the hub",
			total: tracker.NativeUsage{Model: "gpt-6-astra", Input: 1_000_000, CostEstimate: 99, Currency: "EUR"},
			want:  tracker.NativeUsage{Input: 1_000_000, CostEstimate: 10},
		},
	}
	for i, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			clock.Advance(recordedAt.Add(-time.Minute).Sub(clock.Now()))
			org := []tracker.OrganizationID{"org_first", "org_first_second"}[i%2]
			f := claimUsageAttempt(t, hubfixture.NewNative(t, h, org, fmt.Sprintf("usage-delta-%d", i)))
			f.start(t)
			requireStatus(t, bearerRequest(t, h.Handler(), http.MethodPost, f.Base+"/leases/"+string(f.lease.ID)+"/renew", f.worker, tracker.NativeLeaseMutation{FencingToken: f.lease.FencingToken, TTLSeconds: 3600}), http.StatusOK)
			recorded, dipped, total := test.recorded, test.dipped, test.total
			recorded.Provider, recorded.Model, dipped.Provider, dipped.Model, total.Provider = "codex", test.total.Model, "codex", test.total.Model, "codex"
			type report struct {
				at    time.Time
				usage tracker.NativeUsage
			}
			var reports []report
			if test.recorded != (tracker.NativeUsage{}) {
				reports = append(reports, report{at: recordedAt, usage: recorded})
			}
			if test.dipped != (tracker.NativeUsage{}) {
				reports = append(reports, report{at: recordedAt.Add(5 * time.Minute), usage: dipped})
			}
			reports = append(reports, report{at: totalAt, usage: total})
			for j, report := range reports {
				clock.Advance(report.at.Sub(clock.Now()))
				event := hubfixture.StartedEvent(f.lease)
				event.Type, event.IdempotencyKey, event.OccurredAt = "run.checkpointed", fmt.Sprintf("usage-delta-%d-%d", i, j), report.at
				event.Data.Identity.Model = "gpt-6-astra"
				event.Data.AttemptID, event.Data.RunID, event.Data.Sequence = f.attempt, f.run, int64(j+2)
				event.Data.Handoff = hubfixture.Checkpoint()
				event.Data.Usage = []tracker.NativeUsage{report.usage}
				requireStatus(t, bearerRequest(t, h.Handler(), http.MethodPost, f.eventsPath(), f.worker, event), http.StatusOK)
			}
			rows, err := h.Admin.QueryContext(t.Context(), `SELECT input,cached_input,output,cost_estimate FROM attempt_usage WHERE organization_id=$1 AND attempt_id=$2 AND period=$3`, org, f.attempt, totalAt.Truncate(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var got tracker.NativeUsage
			for rows.Next() {
				var delta tracker.NativeUsage
				if err := rows.Scan(&delta.Input, &delta.CachedInput, &delta.Output, &delta.CostEstimate); err != nil {
					t.Fatal(err)
				}
				got.Input, got.CachedInput, got.Output, got.CostEstimate = got.Input+delta.Input, got.CachedInput+delta.CachedInput, got.Output+delta.Output, got.CostEstimate+delta.CostEstimate
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if diff := got.CostEstimate - test.want.CostEstimate; diff > 1e-9 || diff < -1e-9 {
				t.Fatalf("recorded delta cost = %v, want %v", got.CostEstimate, test.want.CostEstimate)
			}
			got.CostEstimate = test.want.CostEstimate
			if got != test.want {
				t.Fatalf("recorded delta = %+v, want %+v", got, test.want)
			}
			var highWater tracker.NativeUsage
			for _, report := range reports {
				highWater.Input, highWater.CachedInput, highWater.Output = max(highWater.Input, report.usage.Input), max(highWater.CachedInput, report.usage.CachedInput), max(highWater.Output, report.usage.Output)
			}
			var billed, counted tracker.NativeUsage
			if err := h.Admin.QueryRowContext(t.Context(), `SELECT coalesce(sum(input),0),coalesce(sum(cached_input),0),coalesce(sum(output),0) FROM attempt_usage WHERE organization_id=$1 AND attempt_id=$2`, org, f.attempt).Scan(&billed.Input, &billed.CachedInput, &billed.Output); err != nil {
				t.Fatal(err)
			}
			if err := h.Admin.QueryRowContext(t.Context(), `SELECT coalesce(sum(t.input_tokens),0),coalesce(sum(t.cached_input_tokens),0),coalesce(sum(t.output_tokens),0) FROM runner_issue_tokens t JOIN native_attempts a ON a.organization_id=t.organization_id AND a.issue_id=t.issue_id WHERE a.organization_id=$1 AND a.id=$2`, org, f.attempt).Scan(&counted.Input, &counted.CachedInput, &counted.Output); err != nil {
				t.Fatal(err)
			}
			if billed != highWater || counted != highWater {
				t.Fatalf("attempt usage billed=%+v runner tokens=%+v, want high-water %+v", billed, counted, highWater)
			}
		})
	}
}
