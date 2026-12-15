package hubserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type probeClaimReleaseRaceRepository struct {
	tenantstore.Repository
	targetScope providercapacity.OutageScope
	beforeClaim chan struct{}
	resume      chan struct{}
	once        sync.Once
}

func (r *probeClaimReleaseRaceRepository) WriteTenant(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, fn func(tenantstore.Writer) error) error {
	return r.Repository.WriteTenant(ctx, organization, workload, func(w tenantstore.Writer) error {
		return fn(probeClaimReleaseRaceWriter{Writer: w, owner: r})
	})
}

func (r *probeClaimReleaseRaceRepository) ReadTenantSnapshot(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, fn func(tenantstore.Reader) error) error {
	return r.Repository.(tenantstore.SnapshotRepository).ReadTenantSnapshot(ctx, organization, workload, fn)
}

type probeClaimReleaseRaceWriter struct {
	tenantstore.Writer
	owner *probeClaimReleaseRaceRepository
}

func (w probeClaimReleaseRaceWriter) LockLease(ctx context.Context, leaseID string) (leasestore.Lease, error) {
	return w.Writer.(leasestore.FencedLeaseLocker).LockLease(ctx, leaseID)
}

func (w probeClaimReleaseRaceWriter) ClaimProviderOutageProbe(ctx context.Context, claim claimstore.ProviderOutageProbeClaim) (providercapacity.Outage, error) {
	if claim.Scope.Normalize() == w.owner.targetScope.Normalize() {
		w.owner.once.Do(func() { close(w.owner.beforeClaim) })
		select {
		case <-w.owner.resume:
		case <-ctx.Done():
			return providercapacity.Outage{}, ctx.Err()
		}
	}
	return w.Writer.ClaimProviderOutageProbe(ctx, claim)
}

type listOutagesClockAdvanceRepository struct {
	tenantstore.Repository
	onAfterList  func()
	onAfterWrite func()
}

func (r *listOutagesClockAdvanceRepository) ReadTenant(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, fn func(tenantstore.Reader) error) error {
	return r.Repository.ReadTenant(ctx, organization, workload, func(reader tenantstore.Reader) error {
		return fn(listOutagesClockAdvanceReader{Reader: reader, onAfterList: r.onAfterList})
	})
}

func (r *listOutagesClockAdvanceRepository) WriteTenant(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, fn func(tenantstore.Writer) error) error {
	err := r.Repository.WriteTenant(ctx, organization, workload, fn)
	if err == nil && r.onAfterWrite != nil {
		r.onAfterWrite()
	}
	return err
}

type listOutagesClockAdvanceReader struct {
	tenantstore.Reader
	onAfterList func()
}

func (r listOutagesClockAdvanceReader) ListProviderOutages(ctx context.Context) ([]providercapacity.Outage, error) {
	rows, err := r.Reader.ListProviderOutages(ctx)
	if err == nil && r.onAfterList != nil {
		r.onAfterList()
	}
	return rows, err
}

func TestProviderOutagesAndProbeRecoveryAcrossRunnersAndTenantsPostgres(t *testing.T) {
	t.Parallel()

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	setNow := func(next time.Time) {
		clockMu.Lock()
		now = next
		clockMu.Unlock()
	}

	tenantA := newDefaultNativeFixture(t, Config{Clock: getNow})
	if err := tenantA.service.stopGitHubWebhookMaintenance(); err != nil {
		t.Fatal(err)
	}
	tenantB := newNativeFixture(t, tenantA.service, "org_first_second", "other-project")
	approveHubTestPolicy(t, tenantA.service, tenantA.base+"/policy", hubTestPolicy())
	approveHubTestPolicy(t, tenantB.service, tenantB.base+"/policy", hubTestPolicy())

	runnerA1 := prepareRunner(t, tenantA, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	runnerA1.enroll(t)
	runnerA1.reportCapacity(t)
	runnerA2 := prepareRunner(t, tenantA, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	runnerA2.enroll(t)
	runnerA2.reportCapacity(t)
	runnerB1 := prepareRunner(t, tenantB, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	runnerB1.enroll(t)
	runnerB1.reportCapacity(t)

	codexReport := func(at time.Time) providercapacity.Report {
		return providercapacity.Report{
			Provider:      "openai",
			Backend:       "codex",
			AccountAlias:  "local-openai",
			Models:        []string{"test-model"},
			MaxConcurrent: 4,
			Availability:  "available",
			ObservedAt:    at,
		}
	}
	claudeReport := func(at time.Time) providercapacity.Report {
		return providercapacity.Report{
			Provider:      "anthropic",
			Backend:       "claude_code",
			AccountAlias:  "local-anthropic",
			Models:        []string{"claude-model"},
			MaxConcurrent: 4,
			Availability:  "available",
			ObservedAt:    at,
		}
	}
	publishAll := func() {
		at := getNow()
		publishCapacity(t, tenantA, runnerA1, codexReport(at), claudeReport(at))
		publishCapacity(t, tenantA, runnerA2, codexReport(at), claudeReport(at))
		publishCapacity(t, tenantB, runnerB1, codexReport(at))
	}
	publishAll()

	issueA1 := tenantA.create(t, "tenant-a-codex-1")
	issueA2 := tenantA.create(t, "tenant-a-codex-2")
	issueAClaude := tenantA.create(t, "tenant-a-claude-unrelated")
	issueB1 := tenantB.create(t, "tenant-b-codex-1")

	claimFor := func(f nativeFixture, r runnerFixture, issue tracker.NativeIssue, backend, model, session string) *http.Response {
		t.Helper()
		claim := tracker.NativeClaim{
			PolicyID:      hubTestPolicy().ID,
			WorkItemID:    issue.WorkItemID,
			MachineID:     r.binding.MachineID,
			SessionID:     session,
			TTLSeconds:    90,
			ProtocolMajor: 2,
			Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
			ProviderCandidates: []tracker.NativeCapacityCandidate{{
				WorkItemID:  issue.WorkItemID,
				Revision:    issue.Revision,
				Requirement: providercapacity.Requirement{Role: "implement", Backend: backend, Model: model},
			}},
		}
		return performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, claim).Result()
	}

	codexScope := providercapacity.OutageScope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}

	// Subscription usage limits must have no role in eligibility.
	subResp := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:    "report",
		Scope:     codexScope,
		Kind:      "subscription_window_exhausted",
		ErrorType: "usage_limit",
		Billing:   "subscription",
		Reason:    "weekly subscription window",
	})
	requireNativeStatus(t, subResp, http.StatusOK)
	var listBefore tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, nil), &listBefore)
	if len(listBefore.Items) != 0 {
		t.Fatalf("subscription usage created outage rows: %+v", listBefore.Items)
	}

	// Runner A1 reports a provider HTTP 503 outage in Tenant A.
	var reportResp tracker.ProviderOutageMutationResponse
	rec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:    "report",
		Scope:     codexScope,
		Kind:      "http_503",
		ErrorType: "provider_outage",
		Reason:    "unexpected status 503",
	})
	requireNativeStatus(t, rec, http.StatusOK)
	decodeHubResponse(t, rec, &reportResp)
	if reportResp.Outage == nil || reportResp.Outage.NextProbeAt.IsZero() {
		t.Fatalf("reported outage missing NextProbeAt: %+v", reportResp)
	}
	wantNextProbe := getNow().Add(providercapacity.OutageProbeDelay)
	if !reportResp.Outage.NextProbeAt.Equal(wantNextProbe) {
		t.Fatalf("NextProbeAt = %s, want %s", reportResp.Outage.NextProbeAt, wantNextProbe)
	}

	// Tenant B is isolated and can still claim codex/openai work.
	var listB tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantB.service, http.MethodGet, tenantB.base+"/provider-outages", runnerB1.redemption.Credential, nil), &listB)
	if len(listB.Items) != 0 {
		t.Fatalf("tenant B saw tenant A outages: %+v", listB.Items)
	}
	if resp := claimFor(tenantB, runnerB1, issueB1, "codex", "test-model", "tenant-b-claim"); resp.StatusCode != http.StatusOK {
		t.Fatalf("tenant B codex claim status = %d, want 200", resp.StatusCode)
	}

	// Unrelated provider capacity (claude_code/anthropic) in Tenant A remains available.
	if resp := claimFor(tenantA, runnerA2, issueAClaude, "claude_code", "claude-model", "tenant-a-claude-claim"); resp.StatusCode != http.StatusOK {
		t.Fatalf("unrelated claude_code claim status = %d, want 200", resp.StatusCode)
	}

	// Before next_probe_at, codex/openai claims in Tenant A are deferred.
	if resp := claimFor(tenantA, runnerA2, issueA1, "codex", "test-model", "tenant-a-codex-early"); resp.StatusCode != http.StatusConflict {
		t.Fatalf("early codex claim status = %d, want 409", resp.StatusCode)
	}

	// Replacement process reads the same next eligible probe before deadline.
	var listWaiting tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listWaiting)
	if len(listWaiting.Items) != 1 || listWaiting.Items[0].ProbeEligible || listWaiting.Items[0].ProbeDueReason != "waiting_for_next_probe" || !listWaiting.Items[0].ProbeDueAt.Equal(wantNextProbe) {
		t.Fatalf("replacement waiting read = %+v, want waiting_for_next_probe at %s", listWaiting.Items, wantNextProbe)
	}

	// Advance controlled clock to next_probe_at; replacement process sees eligible probe and why it is due.
	setNow(wantNextProbe)
	publishAll()
	var listDue tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listDue)
	if len(listDue.Items) != 1 || !listDue.Items[0].ProbeEligible || listDue.Items[0].ProbeDueReason != "next_probe_due" || !strings.Contains(listDue.Items[0].ProbeExplanation, "Next probe deadline") {
		t.Fatalf("replacement due read = %+v, want eligible next_probe_due with explanation", listDue.Items)
	}

	// Runner A1 claims the due probe through the Hub claim owner.
	claim1Rec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/claims", runnerA1.redemption.Credential, tracker.NativeClaim{
		PolicyID:      hubTestPolicy().ID,
		WorkItemID:    issueA1.WorkItemID,
		MachineID:     runnerA1.binding.MachineID,
		SessionID:     "probe-claim-1",
		TTLSeconds:    90,
		ProtocolMajor: 2,
		Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
		ProviderCandidates: []tracker.NativeCapacityCandidate{{
			WorkItemID:  issueA1.WorkItemID,
			Revision:    issueA1.Revision,
			Requirement: providercapacity.Requirement{Role: "implement", Backend: "codex", Model: "test-model"},
		}},
	})
	requireNativeStatus(t, claim1Rec, http.StatusOK)
	var lease1 tracker.NativeLease
	decodeHubResponse(t, claim1Rec, &lease1)
	if lease1.ProviderReservation == nil || !strings.Contains(lease1.ProviderReservation.Reason, "Next probe deadline") {
		t.Fatalf("lease1 reservation = %+v, want probe due explanation", lease1.ProviderReservation)
	}
	if lease1.CapacityProbe == nil || lease1.CapacityProbe.Scope != codexScope || lease1.CapacityProbe.ProbeLeaseID != string(lease1.ID) || lease1.CapacityProbe.ProbeFencingToken != int64(lease1.FencingToken) || lease1.CapacityProbe.ProbeAttempts != 1 {
		t.Fatalf("lease1 capacity_probe = %+v, want codexScope lease %s token %d attempt 1", lease1.CapacityProbe, lease1.ID, lease1.FencingToken)
	}

	// Same claimed probe survives restart and blocks runner A2 from starting a second concurrent probe.
	setNow(wantNextProbe.Add(30 * time.Second))
	publishAll()
	var listClaimed tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listClaimed)
	if len(listClaimed.Items) != 1 {
		t.Fatalf("claimed outage list = %+v, want 1", listClaimed.Items)
	}
	claimed := listClaimed.Items[0]
	if claimed.ProbeEligible || claimed.ProbeDueReason != "probe_claimed" || claimed.ProbeIssueID != string(issueA1.WorkItemID) || claimed.ProbeRunnerID != runnerA1.binding.RunnerID || claimed.ProbeLeaseID != string(lease1.ID) || claimed.ProbeFencingToken != int64(lease1.FencingToken) || claimed.ProbeAttempts != 1 {
		t.Fatalf("claimed outage after restart = %+v, want runnerA1 lease %s token %d attempt 1", claimed, lease1.ID, lease1.FencingToken)
	}
	if resp := claimFor(tenantA, runnerA2, issueA2, "codex", "test-model", "concurrent-probe-refused"); resp.StatusCode != http.StatusConflict {
		t.Fatalf("concurrent probe claim status = %d, want 409", resp.StatusCode)
	}

	// Lease renewal extends probe expiry under the same fencing token.
	renewRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/leases/"+string(lease1.ID)+"/renew", runnerA1.redemption.Credential, tracker.NativeLeaseMutation{
		FencingToken: lease1.FencingToken,
		TTLSeconds:   120,
	})
	requireNativeStatus(t, renewRec, http.StatusOK)
	var renewed tracker.NativeLease
	decodeHubResponse(t, renewRec, &renewed)
	var listRenewed tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listRenewed)
	if !listRenewed.Items[0].ProbeExpiresAt.Equal(renewed.ExpiresAt) {
		t.Fatalf("ProbeExpiresAt after renew = %s, want %s", listRenewed.Items[0].ProbeExpiresAt, renewed.ExpiresAt)
	}

	// Advance controlled clock to the probe expiry boundary: expiry allows progress and explains why it is due.
	setNow(renewed.ExpiresAt)
	publishAll()
	var listExpired tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listExpired)
	if len(listExpired.Items) != 1 || !listExpired.Items[0].ProbeEligible || listExpired.Items[0].ProbeDueReason != "probe_claim_expired" {
		t.Fatalf("expired probe read = %+v, want eligible probe_claim_expired", listExpired.Items)
	}

	// Delayed claim_probe and late probe results from the expired owner at expiry before runner A2 claims must all be refused and leave the expired claim untouched.
	lateAtExpiryMutations := []tracker.ProviderOutageMutation{
		{
			Action:       "claim_probe",
			Scope:        codexScope,
			ProbeIssueID: string(issueA1.WorkItemID),
			LeaseID:      lease1.ID,
			FencingToken: int64(lease1.FencingToken),
		},
		{
			Action:       "release_probe",
			Scope:        codexScope,
			ProbeIssueID: string(issueA1.WorkItemID),
			LeaseID:      lease1.ID,
			FencingToken: int64(lease1.FencingToken),
			ProbeAttempt: 1,
		},
		{
			Action:          "defer_probe",
			Scope:           codexScope,
			ProbeIssueID:    string(issueA1.WorkItemID),
			LeaseID:         lease1.ID,
			FencingToken:    int64(lease1.FencingToken),
			ProbeAttempt:    1,
			LastProbeResult: "failed",
			LastProbeDetail: "late runner A1 defer at expiry",
		},
		{
			Action:        "report",
			Scope:         codexScope,
			Kind:          "http_503",
			ErrorType:     "provider_outage",
			Reason:        "late runner A1 probe 503 at expiry",
			CapacityProbe: true,
			ProbeIssueID:  string(issueA1.WorkItemID),
			LeaseID:       lease1.ID,
			FencingToken:  int64(lease1.FencingToken),
			ProbeAttempt:  1,
		},
		{
			Action:        "recover",
			Scope:         codexScope,
			CapacityProbe: true,
			ProbeIssueID:  string(issueA1.WorkItemID),
			LeaseID:       lease1.ID,
			FencingToken:  int64(lease1.FencingToken),
			ProbeAttempt:  1,
		},
	}
	for _, mutation := range lateAtExpiryMutations {
		lateRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, mutation)
		if lateRec.Code != http.StatusConflict {
			t.Fatalf("late %s at expiry before replacement claim status = %d, want 409 (body=%s)", mutation.Action, lateRec.Code, lateRec.Body.String())
		}
	}
	var listStillExpired tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listStillExpired)
	if len(listStillExpired.Items) != 1 ||
		!listStillExpired.Items[0].ProbeEligible ||
		listStillExpired.Items[0].ProbeDueReason != "probe_claim_expired" ||
		listStillExpired.Items[0].ProbeIssueID != string(issueA1.WorkItemID) ||
		listStillExpired.Items[0].ProbeLeaseID != string(lease1.ID) ||
		listStillExpired.Items[0].ProbeFencingToken != int64(lease1.FencingToken) ||
		listStillExpired.Items[0].ProbeAttempts != 1 ||
		!listStillExpired.Items[0].ProbeExpiresAt.Equal(renewed.ExpiresAt) ||
		!listStillExpired.Items[0].NextProbeAt.IsZero() {
		t.Fatalf("outage after late expired mutations = %+v, want unchanged expired claim at %s attempt 1", listStillExpired.Items, renewed.ExpiresAt)
	}

	// Runner A2 claims the next probe immediately after expiry.
	claim2Rec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/claims", runnerA2.redemption.Credential, tracker.NativeClaim{
		PolicyID:      hubTestPolicy().ID,
		WorkItemID:    issueA2.WorkItemID,
		MachineID:     runnerA2.binding.MachineID,
		SessionID:     "probe-claim-2",
		TTLSeconds:    90,
		ProtocolMajor: 2,
		Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
		ProviderCandidates: []tracker.NativeCapacityCandidate{{
			WorkItemID:  issueA2.WorkItemID,
			Revision:    issueA2.Revision,
			Requirement: providercapacity.Requirement{Role: "implement", Backend: "codex", Model: "test-model"},
		}},
	})
	requireNativeStatus(t, claim2Rec, http.StatusOK)
	var lease2 tracker.NativeLease
	decodeHubResponse(t, claim2Rec, &lease2)
	var listClaim2 tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, nil), &listClaim2)
	if len(listClaim2.Items) != 1 || listClaim2.Items[0].ProbeRunnerID != runnerA2.binding.RunnerID || listClaim2.Items[0].ProbeLeaseID != string(lease2.ID) || listClaim2.Items[0].ProbeAttempts != 2 {
		t.Fatalf("second probe claim = %+v, want runnerA2 lease %s attempt 2", listClaim2.Items, lease2.ID)
	}

	// Idempotent claim_probe for the already-granted native lease succeeds without incrementing attempts.
	idempotentRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
		Action:       "claim_probe",
		Scope:        codexScope,
		ProbeIssueID: string(issueA2.WorkItemID),
		LeaseID:      lease2.ID,
		FencingToken: int64(lease2.FencingToken),
	})
	requireNativeStatus(t, idempotentRec, http.StatusOK)
	var idempotentResp tracker.ProviderOutageMutationResponse
	decodeHubResponse(t, idempotentRec, &idempotentResp)
	if idempotentResp.Outage == nil || idempotentResp.Outage.ProbeAttempts != 2 || idempotentResp.Outage.ProbeLeaseID != string(lease2.ID) || idempotentResp.Outage.ProbeFencingToken != int64(lease2.FencingToken) {
		t.Fatalf("idempotent claim_probe = %+v, want lease2 attempt 2", idempotentResp.Outage)
	}

	// Late probe completions from expired owner runner A1 must not clear or alter runner A2's reservation.
	lateMutations := []tracker.ProviderOutageMutation{
		{
			Action:       "release_probe",
			Scope:        codexScope,
			ProbeIssueID: string(issueA1.WorkItemID),
			LeaseID:      lease1.ID,
			FencingToken: int64(lease1.FencingToken),
			ProbeAttempt: 1,
		},
		{
			Action:          "defer_probe",
			Scope:           codexScope,
			ProbeIssueID:    string(issueA1.WorkItemID),
			LeaseID:         lease1.ID,
			FencingToken:    int64(lease1.FencingToken),
			ProbeAttempt:    1,
			LastProbeResult: "failed",
			LastProbeDetail: "late runner A1 failure",
		},
		{
			Action:        "report",
			Scope:         codexScope,
			Kind:          "http_503",
			ErrorType:     "provider_outage",
			Reason:        "late runner A1 probe 503",
			CapacityProbe: true,
			ProbeIssueID:  string(issueA1.WorkItemID),
			LeaseID:       lease1.ID,
			FencingToken:  int64(lease1.FencingToken),
			ProbeAttempt:  1,
		},
		{
			Action:        "recover",
			Scope:         codexScope,
			CapacityProbe: true,
			ProbeIssueID:  string(issueA1.WorkItemID),
			LeaseID:       lease1.ID,
			FencingToken:  int64(lease1.FencingToken),
			ProbeAttempt:  1,
		},
	}
	for _, mutation := range lateMutations {
		lateRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, mutation)
		if lateRec.Code != http.StatusConflict {
			t.Fatalf("late %s from expired owner status = %d, want 409 (body=%s)", mutation.Action, lateRec.Code, lateRec.Body.String())
		}
	}
	var listAfterLate tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listAfterLate)
	if len(listAfterLate.Items) != 1 {
		t.Fatalf("outage list after late results = %+v, want 1", listAfterLate.Items)
	}
	retained := listAfterLate.Items[0]
	if retained.ProbeIssueID != string(issueA2.WorkItemID) || retained.ProbeRunnerID != runnerA2.binding.RunnerID || retained.ProbeLeaseID != string(lease2.ID) || retained.ProbeFencingToken != int64(lease2.FencingToken) || !retained.ProbeExpiresAt.Equal(lease2.ExpiresAt) || retained.ProbeAttempts != 2 {
		t.Fatalf("runner A2 reservation altered by late A1 result: %+v, want issue=%s runner=%s lease=%s token=%d expires=%s attempt=2", retained, issueA2.WorkItemID, runnerA2.binding.RunnerID, lease2.ID, lease2.FencingToken, lease2.ExpiresAt)
	}

	setNow(getNow().Add(time.Second))
	requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:    "report",
		Scope:     codexScope,
		Kind:      "http_503",
		ErrorType: "provider_outage",
	}), http.StatusOK)

	// Runner A2 observes success after the latest outage report and recovers under its existing probe ownership.
	successAt := getNow().Add(time.Second)
	setNow(successAt)
	recoverRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
		Action:        "recover",
		Scope:         codexScope,
		CapacityProbe: true,
		ObservedAt:    &successAt,
		ProbeIssueID:  string(issueA2.WorkItemID),
		LeaseID:       lease2.ID,
		FencingToken:  int64(lease2.FencingToken),
		ProbeAttempt:  2,
	})
	requireNativeStatus(t, recoverRec, http.StatusOK)
	var listAfterRecover tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, nil), &listAfterRecover)
	if len(listAfterRecover.Items) != 0 {
		t.Fatalf("outages after recovery = %+v, want empty", listAfterRecover.Items)
	}

	// Persisted live capacity observation (quota_read_unsupported) survives across replacement runners.
	resetAt := getNow().Add(30 * time.Minute)
	quotaRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:    "report",
		Scope:     codexScope,
		Kind:      "usage_limit",
		ErrorType: "usage_limit",
		Billing:   "metered",
		Reason:    "metered quota exhausted",
		ResetAt:   &resetAt,
	})
	requireNativeStatus(t, quotaRec, http.StatusOK)
	var quotaResp tracker.ProviderOutageMutationResponse
	decodeHubResponse(t, quotaRec, &quotaResp)
	if quotaResp.Outage == nil || quotaResp.Outage.ProbeDueReason != "waiting_for_provider_status" {
		t.Fatalf("initial metered outage = %+v, want waiting_for_provider_status", quotaResp.Outage)
	}
	setNow(quotaResp.Outage.NextProbeAt)
	quotaDetectedAt := quotaResp.Outage.DetectedAt
	quotaAttempts := quotaResp.Outage.ProbeAttempts
	quotaUpdatedAt := quotaResp.Outage.UpdatedAt
	obsRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:                "observe_status",
		Scope:                 codexScope,
		QuotaReadUnsupported:  true,
		LastProbeResult:       "status_unknown",
		LastProbeDetail:       "provider capacity read unavailable",
		ExpectedDetectedAt:    &quotaDetectedAt,
		ExpectedProbeAttempts: &quotaAttempts,
		ExpectedUpdatedAt:     &quotaUpdatedAt,
	})
	requireNativeStatus(t, obsRec, http.StatusOK)
	var listObserved tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listObserved)
	if len(listObserved.Items) != 1 || !listObserved.Items[0].QuotaReadUnsupported || listObserved.Items[0].ProbeAttempts != 1 || listObserved.Items[0].ProbeDueReason != "waiting_for_next_probe" || !listObserved.Items[0].NextProbeAt.Equal(quotaResp.Outage.ResumeAt) {
		t.Fatalf("replacement observed read = %+v, want quota_read_unsupported attempt 1 waiting_for_next_probe at %s", listObserved.Items, quotaResp.Outage.ResumeAt)
	}
	setNow(quotaResp.Outage.ResumeAt)
	publishAll()
	var listObservedDue tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, nil), &listObservedDue)
	if len(listObservedDue.Items) != 1 || !listObservedDue.Items[0].ProbeEligible || listObservedDue.Items[0].ProbeDueReason != "next_probe_due" {
		t.Fatalf("replacement observed due read = %+v, want eligible next_probe_due", listObservedDue.Items)
	}

	// Runner A1 observed this unowned decision before starting a live capacity read.
	// Before A1 delivers its result, runner A2 claims the due probe, fails, and commits a future retry deadline.
	observedBeforeRead := listObservedDue.Items[0]
	issueA3 := tenantA.create(t, "tenant-a-codex-3")
	claim3Rec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/claims", runnerA2.redemption.Credential, tracker.NativeClaim{
		PolicyID:      hubTestPolicy().ID,
		WorkItemID:    issueA3.WorkItemID,
		MachineID:     runnerA2.binding.MachineID,
		SessionID:     "probe-claim-3",
		TTLSeconds:    90,
		ProtocolMajor: 2,
		Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
		ProviderCandidates: []tracker.NativeCapacityCandidate{{
			WorkItemID:  issueA3.WorkItemID,
			Revision:    issueA3.Revision,
			Requirement: providercapacity.Requirement{Role: "implement", Backend: "codex", Model: "test-model"},
		}},
	})
	requireNativeStatus(t, claim3Rec, http.StatusOK)
	var lease3 tracker.NativeLease
	decodeHubResponse(t, claim3Rec, &lease3)

	setNow(getNow().Add(10 * time.Second))
	publishAll()
	deferRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
		Action:          "defer_probe",
		Scope:           codexScope,
		ProbeIssueID:    string(issueA3.WorkItemID),
		LeaseID:         lease3.ID,
		FencingToken:    int64(lease3.FencingToken),
		ProbeAttempt:    2,
		LastProbeResult: "failed",
		LastProbeDetail: "canary probe failed",
	})
	requireNativeStatus(t, deferRec, http.StatusOK)
	var deferResp tracker.ProviderOutageMutationResponse
	decodeHubResponse(t, deferRec, &deferResp)
	if deferResp.Outage == nil || deferResp.Outage.ProbeIssueID != "" || deferResp.Outage.ProbeAttempts != 2 || deferResp.Outage.NextProbeAt.IsZero() {
		t.Fatalf("deferred outage = %+v, want unowned attempt 2 with future NextProbeAt", deferResp.Outage)
	}

	// Runner A1 delivers its delayed live-status recovery bound to what it observed before the read.
	// It must be refused so runner A2's deferred deadline and failure reason survive.
	expectedDetectedAt := observedBeforeRead.DetectedAt
	expectedAttempts := observedBeforeRead.ProbeAttempts
	expectedUpdatedAt := observedBeforeRead.UpdatedAt
	delayedRecoverRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:                "recover",
		Scope:                 codexScope,
		CapacityProbe:         false,
		ExpectedDetectedAt:    &expectedDetectedAt,
		ExpectedProbeAttempts: &expectedAttempts,
		ExpectedUpdatedAt:     &expectedUpdatedAt,
	})
	if delayedRecoverRec.Code != http.StatusConflict {
		t.Fatalf("delayed live-status recover after defer status = %d, want 409 (body=%s)", delayedRecoverRec.Code, delayedRecoverRec.Body.String())
	}

	// A delayed observe_status with missing preconditions is refused and leaves runner A2's defer untouched.
	missingPrecondObsRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:               "observe_status",
		Scope:                codexScope,
		QuotaReadUnsupported: false,
		LastProbeResult:      "status_exhausted",
		LastProbeDetail:      "delayed status read without preconditions",
	})
	if missingPrecondObsRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("delayed observe_status without preconditions status = %d, want 422 (body=%s)", missingPrecondObsRec.Code, missingPrecondObsRec.Body.String())
	}

	// A delayed observe_status bound to the same stale read also leaves runner A2's defer untouched.
	delayedObsRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:                "observe_status",
		Scope:                 codexScope,
		QuotaReadUnsupported:  false,
		LastProbeResult:       "status_exhausted",
		LastProbeDetail:       "delayed status read",
		ExpectedDetectedAt:    &expectedDetectedAt,
		ExpectedProbeAttempts: &expectedAttempts,
		ExpectedUpdatedAt:     &expectedUpdatedAt,
	})
	requireNativeStatus(t, delayedObsRec, http.StatusOK)

	var listAfterDelayed tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, nil), &listAfterDelayed)
	if len(listAfterDelayed.Items) != 1 {
		t.Fatalf("outages after delayed live-status recover = %+v, want 1", listAfterDelayed.Items)
	}
	survived := listAfterDelayed.Items[0]
	if survived.ProbeIssueID != "" ||
		survived.ProbeAttempts != 2 ||
		!survived.NextProbeAt.Equal(deferResp.Outage.NextProbeAt) ||
		survived.LastProbeResult != "failed" ||
		survived.LastProbeDetail != "canary probe failed" ||
		survived.ProbeEligible ||
		survived.ProbeDueReason != "waiting_for_next_probe" {
		t.Fatalf("deferred decision altered by delayed live-status results: got %+v, want next=%s result=failed detail=%q attempts=2", survived, deferResp.Outage.NextProbeAt, "canary probe failed")
	}

	// Dispatch before runner A2's deferred deadline remains blocked.
	issueA4 := tenantA.create(t, "tenant-a-codex-4")
	if resp := claimFor(tenantA, runnerA1, issueA4, "codex", "test-model", "before-deferred-deadline"); resp.StatusCode != http.StatusConflict {
		t.Fatalf("claim before deferred deadline status = %d, want 409", resp.StatusCode)
	}

	// A fresh live-status recovery bound to the current committed decision succeeds and clears the outage.
	currentDetectedAt := survived.DetectedAt
	currentAttempts := survived.ProbeAttempts
	currentUpdatedAt := survived.UpdatedAt
	freshRecoverRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:                "recover",
		Scope:                 codexScope,
		CapacityProbe:         false,
		ExpectedDetectedAt:    &currentDetectedAt,
		ExpectedProbeAttempts: &currentAttempts,
		ExpectedUpdatedAt:     &currentUpdatedAt,
	})
	requireNativeStatus(t, freshRecoverRec, http.StatusOK)
	var listCleared tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listCleared)
	if len(listCleared.Items) != 0 {
		t.Fatalf("outages after fresh live-status recovery = %+v, want empty", listCleared.Items)
	}

	// Clearing a provider-specific outage preserves an overlapping backend-wide outage for replacement runners.
	backendWideScope := providercapacity.OutageScope{BackendID: "codex", BackendKind: "codex"}
	wideReport := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:    "report",
		Scope:     backendWideScope,
		Kind:      "usage_limit",
		ErrorType: "usage_limit",
		Billing:   "metered",
		Reason:    "backend-wide codex outage",
	})
	requireNativeStatus(t, wideReport, http.StatusOK)
	var wideReportResponse tracker.ProviderOutageMutationResponse
	decodeHubResponse(t, wideReport, &wideReportResponse)
	wide := wideReportResponse.Outage
	if wide == nil {
		t.Fatal("missing backend-wide outage after report")
	}
	setNow(wide.NextProbeAt)
	publishAll()
	specificReport := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:    "report",
		Scope:     codexScope,
		Kind:      "http_503",
		ErrorType: "provider_outage",
		Reason:    "provider-specific openai outage",
	})
	requireNativeStatus(t, specificReport, http.StatusOK)

	t.Run("wide status refresh with narrower outage", func(t *testing.T) {
		refresh := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:                "observe_status",
			Scope:                 backendWideScope,
			LastProbeResult:       "status_exhausted",
			ExpectedDetectedAt:    &wide.DetectedAt,
			ExpectedProbeAttempts: &wide.ProbeAttempts,
			ExpectedUpdatedAt:     &wide.UpdatedAt,
		})
		requireNativeStatus(t, refresh, http.StatusOK)
		var refreshed tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, refresh, &refreshed)
		var replacement tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &replacement)
		if len(replacement.Items) != 2 || replacement.Items[0].Scope != backendWideScope || replacement.Items[1].Scope != codexScope {
			t.Fatalf("replacement outage scopes = %+v, want wide and specific", replacement.Items)
		}
		replacementWide := replacement.Items[0]
		if refreshed.Outage == nil || *refreshed.Outage != replacementWide {
			t.Fatalf("status refresh = %+v, replacement wide outage = %+v", refreshed.Outage, replacementWide)
		}
		if replacementWide.ProbeAttempts != wide.ProbeAttempts+1 || replacementWide.ProbeDueReason != "waiting_for_provider_status" {
			t.Fatalf("refreshed wide outage = %+v, want a supported status read with sibling providers still waiting", replacementWide)
		}
		if replacement.Items[1].ProbeAttempts != 0 || replacement.Items[1].Kind != "http_503" {
			t.Fatalf("specific outage changed by wide status refresh: %+v", replacement.Items[1])
		}

		specific := replacement.Items[1]
		wrongScopeRecovery := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:                "recover",
			Scope:                 backendWideScope,
			ExpectedDetectedAt:    &specific.DetectedAt,
			ExpectedProbeAttempts: &specific.ProbeAttempts,
			ExpectedUpdatedAt:     &specific.UpdatedAt,
		})
		requireNativeStatus(t, wrongScopeRecovery, http.StatusConflict)

		sibling := codexReport(getNow())
		sibling.Provider = "other-provider"
		sibling.AccountAlias = "local-other-provider"
		sibling.Models = []string{"sibling-model"}
		for index, runner := range []runnerFixture{runnerA1, runnerA2} {
			publishCapacity(t, tenantA, runner, sibling)
			id := fmt.Sprintf("sibling-after-wide-refresh-%d", index)
			issue := tenantA.create(t, id)
			if resp := claimFor(tenantA, runner, issue, "codex", "sibling-model", id); resp.StatusCode != http.StatusConflict {
				t.Fatalf("runner %d sibling provider claim = %d, want 409", index+1, resp.StatusCode)
			}
		}
	})

	clearSpecificRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:      "clear",
		ScopeFilter: "codex/openai",
	})
	requireNativeStatus(t, clearSpecificRec, http.StatusOK)
	var clearSpecificResp tracker.ProviderOutageMutationResponse
	decodeHubResponse(t, clearSpecificRec, &clearSpecificResp)
	if len(clearSpecificResp.Cleared) != 1 || clearSpecificResp.Cleared[0].Scope != codexScope {
		t.Fatalf("provider-specific clear removed = %+v, want only %+v", clearSpecificResp.Cleared, codexScope)
	}

	var listAfterSpecificClear tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listAfterSpecificClear)
	if len(listAfterSpecificClear.Items) != 1 || listAfterSpecificClear.Items[0].Scope != backendWideScope || listAfterSpecificClear.Items[0].Reason != "backend-wide codex outage" {
		t.Fatalf("replacement read after provider-specific clear = %+v, want preserved backend-wide outage %+v", listAfterSpecificClear.Items, backendWideScope)
	}

	// Clear remaining outages before verifying stale report backoff, lease release fencing, and kind change expiry recovery.
	requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action: "clear",
	}), http.StatusOK)

	// 1. An ordinary outage report from a stale runner must derive NextProbeAt from PostgreSQL's stored attempt count.
	requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:    "report",
		Scope:     codexScope,
		Kind:      "http_503",
		ErrorType: "provider_outage",
		Reason:    "503 backoff test",
	}), http.StatusOK)
	var backoffOutage tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, nil), &backoffOutage)
	setNow(backoffOutage.Items[0].NextProbeAt)
	publishAll()

	// Complete two probe attempts (deferring both) so PostgreSQL holds probe_attempts=2.
	for attempt := 1; attempt <= 2; attempt++ {
		attemptIssue := tenantA.create(t, fmt.Sprintf("tenant-a-backoff-%d", attempt))
		claimRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/claims", runnerA1.redemption.Credential, tracker.NativeClaim{
			PolicyID:      hubTestPolicy().ID,
			WorkItemID:    attemptIssue.WorkItemID,
			MachineID:     runnerA1.binding.MachineID,
			SessionID:     fmt.Sprintf("backoff-attempt-%d", attempt),
			TTLSeconds:    90,
			ProtocolMajor: 2,
			Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
			ProviderCandidates: []tracker.NativeCapacityCandidate{{
				WorkItemID:  attemptIssue.WorkItemID,
				Revision:    attemptIssue.Revision,
				Requirement: providercapacity.Requirement{Role: "implement", Backend: "codex", Model: "test-model"},
			}},
		})
		requireNativeStatus(t, claimRec, http.StatusOK)
		var attemptLease tracker.NativeLease
		decodeHubResponse(t, claimRec, &attemptLease)

		setNow(getNow().Add(10 * time.Second))
		publishAll()
		deferAttemptRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:          "defer_probe",
			Scope:           codexScope,
			ProbeIssueID:    string(attemptIssue.WorkItemID),
			LeaseID:         attemptLease.ID,
			FencingToken:    int64(attemptLease.FencingToken),
			ProbeAttempt:    attempt,
			LastProbeResult: "failed",
			LastProbeDetail: fmt.Sprintf("attempt %d failed", attempt),
		})
		requireNativeStatus(t, deferAttemptRec, http.StatusOK)
		var deferAttemptResp tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, deferAttemptRec, &deferAttemptResp)
		if deferAttemptResp.Outage == nil || deferAttemptResp.Outage.ProbeAttempts != attempt {
			t.Fatalf("attempt %d defer = %+v, want ProbeAttempts=%d", attempt, deferAttemptResp.Outage, attempt)
		}
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/leases/"+string(attemptLease.ID)+"/release", runnerA1.redemption.Credential, tracker.NativeLeaseMutation{
			FencingToken: attemptLease.FencingToken,
			Reason:       "released",
		}), http.StatusNoContent)
		if attempt == 1 {
			setNow(deferAttemptResp.Outage.NextProbeAt)
			publishAll()
		}
	}

	reportNow := getNow().Add(time.Second)
	setNow(reportNow)
	publishAll()
	staleDeadline := reportNow.Add(providercapacity.OutageProbeDelayForAttempt(0))
	wantBackoffDeadline := reportNow.Add(providercapacity.OutageProbeDelayForAttempt(2))
	staleReportRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:      "report",
		Scope:       codexScope,
		Kind:        "http_503",
		ErrorType:   "provider_outage",
		Reason:      "stale cache 503 report",
		NextProbeAt: &staleDeadline,
	})
	requireNativeStatus(t, staleReportRec, http.StatusOK)
	var staleReportResp tracker.ProviderOutageMutationResponse
	decodeHubResponse(t, staleReportRec, &staleReportResp)
	if staleReportResp.Outage == nil || !staleReportResp.Outage.NextProbeAt.Equal(wantBackoffDeadline) || staleReportResp.Outage.ProbeAttempts != 2 {
		t.Fatalf("stale report outage = %+v, want NextProbeAt=%s (20m backoff) ProbeAttempts=2", staleReportResp.Outage, wantBackoffDeadline)
	}

	// At the stale runner's 5-minute deadline, replacement runner A2 must still see the outage as ineligible.
	setNow(staleDeadline)
	publishAll()
	var listAtStaleDeadline tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listAtStaleDeadline)
	if len(listAtStaleDeadline.Items) != 1 ||
		listAtStaleDeadline.Items[0].ProbeEligible ||
		listAtStaleDeadline.Items[0].ProbeDueReason != "waiting_for_next_probe" ||
		!listAtStaleDeadline.Items[0].ProbeDueAt.Equal(wantBackoffDeadline) ||
		listAtStaleDeadline.Items[0].ProbeAttempts != 2 {
		t.Fatalf("replacement at stale deadline = %+v, want ineligible waiting_for_next_probe due=%s attempts=2", listAtStaleDeadline.Items, wantBackoffDeadline)
	}
	issueAtStale := tenantA.create(t, "tenant-a-stale-deadline")
	if resp := claimFor(tenantA, runnerA2, issueAtStale, "codex", "test-model", "claim-at-stale-deadline"); resp.StatusCode != http.StatusConflict {
		t.Fatalf("replacement claim at stale runner deadline status = %d, want 409", resp.StatusCode)
	}

	// 2. Releasing the native item lease before expiry retires the probe and refuses a delayed recovery.
	setNow(wantBackoffDeadline)
	publishAll()
	leaseReleaseClaimRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/claims", runnerA2.redemption.Credential, tracker.NativeClaim{
		PolicyID:      hubTestPolicy().ID,
		WorkItemID:    issueAtStale.WorkItemID,
		MachineID:     runnerA2.binding.MachineID,
		SessionID:     "probe-release-before-expiry",
		TTLSeconds:    90,
		ProtocolMajor: 2,
		Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
		ProviderCandidates: []tracker.NativeCapacityCandidate{{
			WorkItemID:  issueAtStale.WorkItemID,
			Revision:    issueAtStale.Revision,
			Requirement: providercapacity.Requirement{Role: "implement", Backend: "codex", Model: "test-model"},
		}},
	})
	requireNativeStatus(t, leaseReleaseClaimRec, http.StatusOK)
	var releasedLease tracker.NativeLease
	decodeHubResponse(t, leaseReleaseClaimRec, &releasedLease)

	// Release the lease well before its expiry deadline.
	setNow(getNow().Add(10 * time.Second))
	publishAll()
	requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/leases/"+string(releasedLease.ID)+"/release", runnerA2.redemption.Credential, tracker.NativeLeaseMutation{
		FencingToken: releasedLease.FencingToken,
		Reason:       "released",
	}), http.StatusNoContent)

	// Delayed recovery from the released runner before the original lease deadline must be refused.
	delayedAfterLeaseReleaseRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
		Action:        "recover",
		Scope:         codexScope,
		CapacityProbe: true,
		ProbeIssueID:  string(issueAtStale.WorkItemID),
		LeaseID:       releasedLease.ID,
		FencingToken:  int64(releasedLease.FencingToken),
		ProbeAttempt:  3,
	})
	if delayedAfterLeaseReleaseRec.Code != http.StatusConflict {
		t.Fatalf("delayed recover after lease release status = %d, want 409 (body=%s)", delayedAfterLeaseReleaseRec.Code, delayedAfterLeaseReleaseRec.Body.String())
	}
	var listAfterLeaseRelease tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, nil), &listAfterLeaseRelease)
	if len(listAfterLeaseRelease.Items) != 1 || listAfterLeaseRelease.Items[0].ProbeIssueID != "" || listAfterLeaseRelease.Items[0].ProbeLeaseID != "" {
		t.Fatalf("outage after lease release and delayed recover = %+v, want unowned surviving outage", listAfterLeaseRelease.Items)
	}

	// 3. Ordinary metered capacity report replacing a claimed HTTP 503 outage kind allows live status read and recovery at expiry.
	kindChangeIssue := tenantA.create(t, "tenant-a-kind-change-1")
	kindClaimRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/claims", runnerA1.redemption.Credential, tracker.NativeClaim{
		PolicyID:      hubTestPolicy().ID,
		WorkItemID:    kindChangeIssue.WorkItemID,
		MachineID:     runnerA1.binding.MachineID,
		SessionID:     "probe-kind-change-1",
		TTLSeconds:    90,
		ProtocolMajor: 2,
		Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
		ProviderCandidates: []tracker.NativeCapacityCandidate{{
			WorkItemID:  kindChangeIssue.WorkItemID,
			Revision:    kindChangeIssue.Revision,
			Requirement: providercapacity.Requirement{Role: "implement", Backend: "codex", Model: "test-model"},
		}},
	})
	requireNativeStatus(t, kindClaimRec, http.StatusOK)
	var kindChangeLease tracker.NativeLease
	decodeHubResponse(t, kindClaimRec, &kindChangeLease)

	setNow(getNow().Add(10 * time.Second))
	publishAll()
	meteredResetAt := getNow().Add(30 * time.Minute)
	meteredReplaceRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
		Action:    "report",
		Scope:     codexScope,
		Kind:      "usage_limit",
		ErrorType: "usage_limit",
		Billing:   "metered",
		Reason:    "metered quota exhausted while 503 probe active",
		ResetAt:   &meteredResetAt,
	})
	requireNativeStatus(t, meteredReplaceRec, http.StatusOK)
	var meteredReplaceResp tracker.ProviderOutageMutationResponse
	decodeHubResponse(t, meteredReplaceRec, &meteredReplaceResp)
	if meteredReplaceResp.Outage == nil ||
		meteredReplaceResp.Outage.Kind != "usage_limit" ||
		meteredReplaceResp.Outage.ProbeIssueID != string(kindChangeIssue.WorkItemID) ||
		meteredReplaceResp.Outage.ProbeDueReason != "waiting_for_provider_status" {
		t.Fatalf("metered replacement of claimed 503 = %+v, want kind=usage_limit preserving active probe owner", meteredReplaceResp.Outage)
	}

	// Before expiry, live-status recovery must not bypass the active probe owner.
	beforeExpiryDet := meteredReplaceResp.Outage.DetectedAt
	beforeExpiryAtt := meteredReplaceResp.Outage.ProbeAttempts
	beforeExpiryUpd := meteredReplaceResp.Outage.UpdatedAt
	beforeExpiryRecover := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
		Action:                "recover",
		Scope:                 codexScope,
		CapacityProbe:         false,
		ExpectedDetectedAt:    &beforeExpiryDet,
		ExpectedProbeAttempts: &beforeExpiryAtt,
		ExpectedUpdatedAt:     &beforeExpiryUpd,
	})
	if beforeExpiryRecover.Code != http.StatusConflict {
		t.Fatalf("live-status recover before probe expiry status = %d, want 409 (body=%s)", beforeExpiryRecover.Code, beforeExpiryRecover.Body.String())
	}

	t.Run("delayed canary success preserves newer metered decision", func(t *testing.T) {
		metered := *meteredReplaceResp.Outage
		successAt := metered.LastObservedAt.Add(-time.Second)
		for _, observedAt := range []*time.Time{&successAt, nil} {
			recovery := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
				Action:        "recover",
				Scope:         codexScope,
				CapacityProbe: true,
				ObservedAt:    observedAt,
				ProbeIssueID:  string(kindChangeIssue.WorkItemID),
				LeaseID:       kindChangeLease.ID,
				FencingToken:  int64(kindChangeLease.FencingToken),
				ProbeAttempt:  metered.ProbeAttempts,
			})
			if recovery.Code != http.StatusConflict {
				t.Errorf("canary recovery with observed_at=%v returned %d, want 409", observedAt, recovery.Code)
			}
		}

		var replacement tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &replacement)
		if len(replacement.Items) != 1 || replacement.Items[0] != metered ||
			replacement.Items[0].ProbeDueReason != "waiting_for_provider_status" ||
			!replacement.Items[0].ProbeDueAt.Equal(meteredResetAt.Add(providercapacity.OutageResetJitter)) {
			t.Errorf("replacement after delayed success = %+v, want preserved metered decision %+v", replacement.Items, metered)
		}
		issue := tenantA.create(t, "tenant-a-replacement-after-delayed-success")
		if resp := claimFor(tenantA, runnerA2, issue, "codex", "test-model", "replacement-after-delayed-success"); resp.StatusCode != http.StatusConflict {
			t.Fatalf("replacement claim after delayed success = %d, want 409", resp.StatusCode)
		}
	})

	// At expiry (owner exited), replacement runner A2 reads waiting_for_provider_status and can record observe_status and recover.
	setNow(kindChangeLease.ExpiresAt)
	publishAll()
	var listAtKindExpiry tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listAtKindExpiry)
	if len(listAtKindExpiry.Items) != 1 ||
		listAtKindExpiry.Items[0].Kind != "usage_limit" ||
		listAtKindExpiry.Items[0].ProbeIssueID != string(kindChangeIssue.WorkItemID) ||
		listAtKindExpiry.Items[0].ProbeDueReason != "waiting_for_provider_status" {
		t.Fatalf("outage at kind-change expiry = %+v, want kind=usage_limit with expired probe owner", listAtKindExpiry.Items)
	}
	expiredObs := listAtKindExpiry.Items[0]
	expiredDet := expiredObs.DetectedAt
	expiredAtt := expiredObs.ProbeAttempts
	expiredUpd := expiredObs.UpdatedAt
	obsAtExpiryRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
		Action:                "observe_status",
		Scope:                 codexScope,
		QuotaReadUnsupported:  false,
		LastProbeResult:       "status_exhausted",
		LastProbeDetail:       "replacement live status read at expiry",
		ExpectedDetectedAt:    &expiredDet,
		ExpectedProbeAttempts: &expiredAtt,
		ExpectedUpdatedAt:     &expiredUpd,
	})
	requireNativeStatus(t, obsAtExpiryRec, http.StatusOK)
	var obsAtExpiryResp tracker.ProviderOutageMutationResponse
	decodeHubResponse(t, obsAtExpiryRec, &obsAtExpiryResp)
	if obsAtExpiryResp.Outage == nil ||
		obsAtExpiryResp.Outage.ProbeIssueID != "" ||
		obsAtExpiryResp.Outage.ProbeLeaseID != "" ||
		obsAtExpiryResp.Outage.ProbeAttempts != expiredAtt+1 ||
		obsAtExpiryResp.Outage.LastProbeResult != "status_exhausted" {
		t.Fatalf("observe_status at expiry = %+v, want cleared probe owner and incremented attempts", obsAtExpiryResp.Outage)
	}

	// Also verify direct live-status recover succeeds at expiry when kind changed from claimed 503 to metered usage_limit.
	requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action: "clear",
	}), http.StatusOK)
	requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:    "report",
		Scope:     codexScope,
		Kind:      "http_503",
		ErrorType: "provider_outage",
		Reason:    "503 before direct recovery kind change",
	}), http.StatusOK)
	var secondKindList tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, nil), &secondKindList)
	setNow(secondKindList.Items[0].NextProbeAt)
	publishAll()
	kindRecoverIssue := tenantA.create(t, "tenant-a-kind-change-recover")
	kindRecoverClaimRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/claims", runnerA1.redemption.Credential, tracker.NativeClaim{
		PolicyID:      hubTestPolicy().ID,
		WorkItemID:    kindRecoverIssue.WorkItemID,
		MachineID:     runnerA1.binding.MachineID,
		SessionID:     "probe-kind-change-recover",
		TTLSeconds:    90,
		ProtocolMajor: 2,
		Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
		ProviderCandidates: []tracker.NativeCapacityCandidate{{
			WorkItemID:  kindRecoverIssue.WorkItemID,
			Revision:    kindRecoverIssue.Revision,
			Requirement: providercapacity.Requirement{Role: "implement", Backend: "codex", Model: "test-model"},
		}},
	})
	requireNativeStatus(t, kindRecoverClaimRec, http.StatusOK)
	var kindRecoverLease tracker.NativeLease
	decodeHubResponse(t, kindRecoverClaimRec, &kindRecoverLease)

	setNow(getNow().Add(10 * time.Second))
	publishAll()
	meteredResetAt2 := getNow().Add(30 * time.Minute)
	meteredReplace2Rec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
		Action:    "report",
		Scope:     codexScope,
		Kind:      "usage_limit",
		ErrorType: "usage_limit",
		Billing:   "metered",
		Reason:    "metered quota exhausted before expiry recovery",
		ResetAt:   &meteredResetAt2,
	})
	requireNativeStatus(t, meteredReplace2Rec, http.StatusOK)
	var meteredReplace2Resp tracker.ProviderOutageMutationResponse
	decodeHubResponse(t, meteredReplace2Rec, &meteredReplace2Resp)

	setNow(kindRecoverLease.ExpiresAt)
	publishAll()
	recDet := meteredReplace2Resp.Outage.DetectedAt
	recAtt := meteredReplace2Resp.Outage.ProbeAttempts
	recUpd := meteredReplace2Resp.Outage.UpdatedAt
	liveRecoverAtExpiryRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
		Action:                "recover",
		Scope:                 codexScope,
		CapacityProbe:         false,
		ExpectedDetectedAt:    &recDet,
		ExpectedProbeAttempts: &recAtt,
		ExpectedUpdatedAt:     &recUpd,
	})
	requireNativeStatus(t, liveRecoverAtExpiryRec, http.StatusOK)
	var listAfterKindRecover tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listAfterKindRecover)
	if len(listAfterKindRecover.Items) != 0 {
		t.Fatalf("outages after live-status recovery at kind-change expiry = %+v, want empty", listAfterKindRecover.Items)
	}

	// 4. Delayed older HTTP 503 observation must not move NextProbeAt earlier than a committed defer.
	requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action: "clear",
	}), http.StatusOK)
	initialReportAt := getNow()
	requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:     "report",
		Scope:      codexScope,
		Kind:       "http_503",
		ErrorType:  "provider_outage",
		Reason:     "initial 503 at T0",
		ObservedAt: &initialReportAt,
	}), http.StatusOK)

	deferAt := initialReportAt.Add(6 * time.Minute)
	setNow(deferAt)
	publishAll()
	delayedDeferIssue := tenantA.create(t, "tenant-a-delayed-report-defer")
	delayedClaimRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/claims", runnerA1.redemption.Credential, tracker.NativeClaim{
		PolicyID:      hubTestPolicy().ID,
		WorkItemID:    delayedDeferIssue.WorkItemID,
		MachineID:     runnerA1.binding.MachineID,
		SessionID:     "delayed-report-defer-1",
		TTLSeconds:    90,
		ProtocolMajor: 2,
		Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
		ProviderCandidates: []tracker.NativeCapacityCandidate{{
			WorkItemID:  delayedDeferIssue.WorkItemID,
			Revision:    delayedDeferIssue.Revision,
			Requirement: providercapacity.Requirement{Role: "implement", Backend: "codex", Model: "test-model"},
		}},
	})
	requireNativeStatus(t, delayedClaimRec, http.StatusOK)
	var delayedLease tracker.NativeLease
	decodeHubResponse(t, delayedClaimRec, &delayedLease)

	laggingObservedAt := deferAt.Add(-15 * time.Minute)
	deferCommittedRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:          "defer_probe",
		Scope:           codexScope,
		ProbeIssueID:    string(delayedDeferIssue.WorkItemID),
		LeaseID:         delayedLease.ID,
		FencingToken:    int64(delayedLease.FencingToken),
		ProbeAttempt:    1,
		ObservedAt:      &laggingObservedAt,
		LastProbeResult: "failed",
		LastProbeDetail: "probe 1 failed at T0+6m with lagging runner clock",
	})
	requireNativeStatus(t, deferCommittedRec, http.StatusOK)
	var deferCommittedResp tracker.ProviderOutageMutationResponse
	decodeHubResponse(t, deferCommittedRec, &deferCommittedResp)
	wantDeferredDeadline := deferAt.Add(providercapacity.OutageProbeDelayForAttempt(1))
	if deferCommittedResp.Outage == nil || !deferCommittedResp.Outage.NextProbeAt.Equal(wantDeferredDeadline) || !deferCommittedResp.Outage.LastProbeAt.Equal(deferAt) {
		t.Fatalf("committed defer outage = %+v, want NextProbeAt=%s LastProbeAt=%s (Hub time, not lagging %s)", deferCommittedResp.Outage, wantDeferredDeadline, deferAt, laggingObservedAt)
	}
	requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/leases/"+string(delayedLease.ID)+"/release", runnerA1.redemption.Credential, tracker.NativeLeaseMutation{
		FencingToken: delayedLease.FencingToken,
		Reason:       "released",
	}), http.StatusNoContent)

	// Replacement runner A2 must be refused immediately after the lagging defer until the Hub deadline.
	var listAtLaggingDefer tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listAtLaggingDefer)
	if len(listAtLaggingDefer.Items) != 1 ||
		listAtLaggingDefer.Items[0].ProbeEligible ||
		listAtLaggingDefer.Items[0].ProbeDueReason != "waiting_for_next_probe" ||
		!listAtLaggingDefer.Items[0].ProbeDueAt.Equal(wantDeferredDeadline) {
		t.Fatalf("replacement immediately after lagging defer = %+v, want waiting_for_next_probe due=%s", listAtLaggingDefer.Items, wantDeferredDeadline)
	}
	issueAtLaggingDefer := tenantA.create(t, "tenant-a-lagging-defer-409")
	if resp := claimFor(tenantA, runnerA2, issueAtLaggingDefer, "codex", "test-model", "claim-at-lagging-defer"); resp.StatusCode != http.StatusConflict {
		t.Fatalf("replacement claim immediately after lagging defer status = %d, want 409", resp.StatusCode)
	}

	// Deliver another T0 observation after the committed defer; deadline must remain T0+16m, not T0+10m.
	setNow(initialReportAt.Add(7 * time.Minute))
	publishAll()
	delayedReportRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:     "report",
		Scope:      codexScope,
		Kind:       "http_503",
		ErrorType:  "provider_outage",
		Reason:     "delayed 503 from T0",
		ObservedAt: &initialReportAt,
	})
	requireNativeStatus(t, delayedReportRec, http.StatusOK)
	var delayedReportResp tracker.ProviderOutageMutationResponse
	decodeHubResponse(t, delayedReportRec, &delayedReportResp)
	if delayedReportResp.Outage == nil || !delayedReportResp.Outage.NextProbeAt.Equal(wantDeferredDeadline) || delayedReportResp.Outage.ProbeAttempts != 1 {
		t.Fatalf("delayed report outage = %+v, want preserved NextProbeAt=%s ProbeAttempts=1", delayedReportResp.Outage, wantDeferredDeadline)
	}

	// At T0+10m (the stale computed deadline), replacement runner A2 must still receive HTTP 409.
	setNow(initialReportAt.Add(providercapacity.OutageProbeDelayForAttempt(1)))
	publishAll()
	var listAtDelayedDeadline tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listAtDelayedDeadline)
	if len(listAtDelayedDeadline.Items) != 1 ||
		listAtDelayedDeadline.Items[0].ProbeEligible ||
		listAtDelayedDeadline.Items[0].ProbeDueReason != "waiting_for_next_probe" ||
		!listAtDelayedDeadline.Items[0].ProbeDueAt.Equal(wantDeferredDeadline) {
		t.Fatalf("replacement at T0+10m = %+v, want waiting_for_next_probe due=%s", listAtDelayedDeadline.Items, wantDeferredDeadline)
	}
	issueAtDelayedDeadline := tenantA.create(t, "tenant-a-delayed-deadline-409")
	if resp := claimFor(tenantA, runnerA2, issueAtDelayedDeadline, "codex", "test-model", "claim-at-delayed-10m"); resp.StatusCode != http.StatusConflict {
		t.Fatalf("replacement claim at T0+10m status = %d, want 409", resp.StatusCode)
	}

	// At the Hub deadline boundary, replacement runner A2 sees next_probe_due and can claim the probe.
	setNow(wantDeferredDeadline)
	publishAll()
	var listAtHubDeadline tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listAtHubDeadline)
	if len(listAtHubDeadline.Items) != 1 ||
		!listAtHubDeadline.Items[0].ProbeEligible ||
		listAtHubDeadline.Items[0].ProbeDueReason != "next_probe_due" ||
		!listAtHubDeadline.Items[0].ProbeDueAt.Equal(wantDeferredDeadline) {
		t.Fatalf("replacement at Hub defer deadline = %+v, want eligible next_probe_due at %s", listAtHubDeadline.Items, wantDeferredDeadline)
	}
	boundaryClaimResp := claimFor(tenantA, runnerA2, issueAtDelayedDeadline, "codex", "test-model", "claim-at-hub-deadline")
	if boundaryClaimResp.StatusCode != http.StatusOK {
		t.Fatalf("replacement claim at Hub defer deadline status = %d, want 200", boundaryClaimResp.StatusCode)
	}
	var boundaryLease tracker.NativeLease
	if err := json.NewDecoder(boundaryClaimResp.Body).Decode(&boundaryLease); err != nil {
		t.Fatalf("decode boundary claim lease: %v", err)
	}
	requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/leases/"+string(boundaryLease.ID)+"/release", runnerA2.redemption.Credential, tracker.NativeLeaseMutation{
		FencingToken: boundaryLease.FencingToken,
		Reason:       "released",
	}), http.StatusNoContent)

	// 5. Ordinary outage report with stale cached QuotaReadUnsupported=true must not reverse a newer supported capacity read.
	requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action: "clear",
	}), http.StatusOK)
	meteredFlagResetAt := getNow().Add(time.Hour)
	meteredFlagRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:    "report",
		Scope:     codexScope,
		Kind:      "usage_limit",
		ErrorType: "usage_limit",
		Billing:   "metered",
		Reason:    "metered quota flag test",
		ResetAt:   &meteredFlagResetAt,
	})
	requireNativeStatus(t, meteredFlagRec, http.StatusOK)
	var meteredFlagResp tracker.ProviderOutageMutationResponse
	decodeHubResponse(t, meteredFlagRec, &meteredFlagResp)

	// Runner A1 observes QuotaReadUnsupported=true.
	setNow(meteredFlagResp.Outage.NextProbeAt)
	publishAll()
	flagDet1 := meteredFlagResp.Outage.DetectedAt
	flagAtt1 := meteredFlagResp.Outage.ProbeAttempts
	flagUpd1 := meteredFlagResp.Outage.UpdatedAt
	obsUnsupportedRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:                "observe_status",
		Scope:                 codexScope,
		QuotaReadUnsupported:  true,
		LastProbeResult:       "status_unsupported",
		LastProbeDetail:       "runner A1 unsupported read",
		ExpectedDetectedAt:    &flagDet1,
		ExpectedProbeAttempts: &flagAtt1,
		ExpectedUpdatedAt:     &flagUpd1,
	})
	requireNativeStatus(t, obsUnsupportedRec, http.StatusOK)
	var obsUnsupportedResp tracker.ProviderOutageMutationResponse
	decodeHubResponse(t, obsUnsupportedRec, &obsUnsupportedResp)
	if obsUnsupportedResp.Outage == nil || !obsUnsupportedResp.Outage.QuotaReadUnsupported {
		t.Fatalf("after A1 observe_status = %+v, want QuotaReadUnsupported=true", obsUnsupportedResp.Outage)
	}

	// Runner A2 later completes a supported capacity read (QuotaReadUnsupported=false).
	setNow(getNow().Add(time.Minute))
	publishAll()
	flagDet2 := obsUnsupportedResp.Outage.DetectedAt
	flagAtt2 := obsUnsupportedResp.Outage.ProbeAttempts
	flagUpd2 := obsUnsupportedResp.Outage.UpdatedAt
	obsSupportedRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
		Action:                "observe_status",
		Scope:                 codexScope,
		QuotaReadUnsupported:  false,
		LastProbeResult:       "status_exhausted",
		LastProbeDetail:       "runner A2 supported read still exhausted",
		ExpectedDetectedAt:    &flagDet2,
		ExpectedProbeAttempts: &flagAtt2,
		ExpectedUpdatedAt:     &flagUpd2,
	})
	requireNativeStatus(t, obsSupportedRec, http.StatusOK)
	var obsSupportedResp tracker.ProviderOutageMutationResponse
	decodeHubResponse(t, obsSupportedRec, &obsSupportedResp)
	if obsSupportedResp.Outage == nil || obsSupportedResp.Outage.QuotaReadUnsupported {
		t.Fatalf("after A2 observe_status = %+v, want QuotaReadUnsupported=false", obsSupportedResp.Outage)
	}

	// Runner A1 sends an ordinary report carrying its stale cached QuotaReadUnsupported=true.
	setNow(getNow().Add(time.Second))
	publishAll()
	staleFlagReportRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:               "report",
		Scope:                codexScope,
		Kind:                 "usage_limit",
		ErrorType:            "usage_limit",
		Billing:              "metered",
		Reason:               "runner A1 stale ordinary report",
		ResetAt:              &meteredFlagResetAt,
		QuotaReadUnsupported: true,
	})
	requireNativeStatus(t, staleFlagReportRec, http.StatusOK)
	var staleFlagReportResp tracker.ProviderOutageMutationResponse
	decodeHubResponse(t, staleFlagReportRec, &staleFlagReportResp)
	if staleFlagReportResp.Outage == nil || staleFlagReportResp.Outage.QuotaReadUnsupported {
		t.Fatalf("after A1 stale report = %+v, want preserved QuotaReadUnsupported=false", staleFlagReportResp.Outage)
	}

	// At the next deadline, replacement runner A2 must still wait for live status, not admit a canary.
	setNow(staleFlagReportResp.Outage.NextProbeAt)
	publishAll()
	var listAfterStaleFlag tracker.ProviderOutageList
	decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listAfterStaleFlag)
	if len(listAfterStaleFlag.Items) != 1 ||
		listAfterStaleFlag.Items[0].QuotaReadUnsupported ||
		listAfterStaleFlag.Items[0].ProbeEligible ||
		listAfterStaleFlag.Items[0].ProbeDueReason != "waiting_for_provider_status" {
		t.Fatalf("replacement after stale QuotaReadUnsupported report = %+v, want QuotaReadUnsupported=false ineligible waiting_for_provider_status", listAfterStaleFlag.Items)
	}
	issueWaitingStatus := tenantA.create(t, "tenant-a-waiting-provider-status")
	if resp := claimFor(tenantA, runnerA2, issueWaitingStatus, "codex", "test-model", "claim-waiting-provider-status"); resp.StatusCode != http.StatusConflict {
		t.Fatalf("replacement canary claim while waiting_for_provider_status status = %d, want 409", resp.StatusCode)
	}
	t.Run("older 503 cannot reverse the newer metered decision", func(t *testing.T) {
		newer := listAfterStaleFlag.Items[0]
		olderAt := newer.LastObservedAt.Add(-time.Second)
		report := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:     "report",
			Scope:      codexScope,
			Kind:       "http_503",
			ErrorType:  "provider_outage",
			Reason:     "older provider error",
			Trigger:    "worker_failure",
			ObservedAt: &olderAt,
		})
		requireNativeStatus(t, report, http.StatusOK)
		var delayed tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, report, &delayed)
		var replacement tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &replacement)
		if delayed.Outage == nil || *delayed.Outage != newer || len(replacement.Items) != 1 || replacement.Items[0] != newer {
			t.Errorf("late report = %+v, replacement read = %+v, want preserved metered decision %+v", delayed.Outage, replacement.Items, newer)
		}

		if delayed.Outage != nil && delayed.Outage.NextProbeAt.After(getNow()) {
			setNow(delayed.Outage.NextProbeAt)
			publishAll()
		}
		issue := tenantA.create(t, "tenant-a-waiting-after-delayed-503")
		if resp := claimFor(tenantA, runnerA2, issue, "codex", "test-model", "claim-after-delayed-503"); resp.StatusCode != http.StatusConflict {
			t.Fatalf("replacement canary claim after delayed 503 = %d, want 409", resp.StatusCode)
		}
	})

	t.Run("older failure from active probe preserves newer metered decision", func(t *testing.T) {
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "clear",
		}), http.StatusOK)
		initial := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "report", Scope: codexScope, Kind: "http_503", ErrorType: "provider_outage",
		})
		requireNativeStatus(t, initial, http.StatusOK)
		var reported tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, initial, &reported)
		setNow(reported.Outage.NextProbeAt)
		publishAll()

		probeIssue := tenantA.create(t, "tenant-a-delayed-active-probe")
		claim := claimFor(tenantA, runnerA1, probeIssue, "codex", "test-model", "active-probe-before-metered")
		defer claim.Body.Close()
		if claim.StatusCode != http.StatusOK {
			t.Fatalf("initial canary claim = %d, want 200", claim.StatusCode)
		}
		var lease tracker.NativeLease
		if err := json.NewDecoder(claim.Body).Decode(&lease); err != nil {
			t.Fatal(err)
		}

		failedAt := getNow().Add(time.Second)
		meteredAt := failedAt.Add(time.Second)
		setNow(meteredAt)
		resetAt := meteredAt.Add(time.Hour)
		metered := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "report", Scope: codexScope, Kind: "usage_limit", ErrorType: "usage_limit", Billing: "metered",
			Reason: "newer metered exhaustion", Trigger: "provider_status", ResetAt: &resetAt,
		})
		requireNativeStatus(t, metered, http.StatusOK)
		var meteredDecision tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, metered, &meteredDecision)
		if meteredDecision.Outage == nil || meteredDecision.Outage.ProbeLeaseID != string(lease.ID) {
			t.Fatalf("metered report did not preserve active probe lease: %+v", meteredDecision.Outage)
		}

		setNow(meteredAt.Add(time.Second))
		result := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "report", Scope: codexScope, CapacityProbe: true, Kind: "http_503", ErrorType: "provider_outage",
			Reason: "delayed probe 503", ObservedAt: &failedAt, ProbeIssueID: string(probeIssue.WorkItemID),
			LeaseID: lease.ID, FencingToken: int64(lease.FencingToken), ProbeAttempt: 1,
		})
		requireNativeStatus(t, result, http.StatusOK)
		var finished tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, result, &finished)
		want := *meteredDecision.Outage
		got := finished.Outage
		if got == nil || got.Kind != want.Kind || got.Reason != want.Reason || got.Trigger != want.Trigger ||
			!got.LastObservedAt.Equal(want.LastObservedAt) || !got.ResetAt.Equal(want.ResetAt) ||
			!got.ResumeAt.Equal(want.ResumeAt) || !got.NextProbeAt.Equal(want.NextProbeAt) ||
			got.ProbeLeaseID != "" || got.ProbeIssueID != "" || got.ProbeFencingToken != 0 ||
			got.ProbeAttempts != want.ProbeAttempts || !got.LastProbeAt.Equal(failedAt) ||
			got.LastProbeResult != "capacity_exhausted" || got.LastProbeDetail != "delayed probe 503" {
			t.Errorf("finalized probe = %+v, want retained metered decision %+v with failure recorded and ownership cleared", got, want)
		}

		setNow(meteredAt.Add(10 * time.Minute))
		publishAll()
		var replacement tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &replacement)
		if len(replacement.Items) != 1 || replacement.Items[0].ProbeEligible ||
			replacement.Items[0].ProbeDueReason != "waiting_for_provider_status" ||
			!replacement.Items[0].ProbeDueAt.Equal(want.ResumeAt) ||
			replacement.Items[0].ProbeExplanation == "" {
			t.Errorf("replacement at the former 503 deadline = %+v, want waiting_for_provider_status at %s", replacement.Items, want.ResumeAt)
		}
		issue := tenantA.create(t, "tenant-a-replacement-after-delayed-probe")
		if resp := claimFor(tenantA, runnerA2, issue, "codex", "test-model", "replacement-after-delayed-probe"); resp.StatusCode != http.StatusConflict {
			t.Fatalf("replacement claim after delayed probe failure = %d, want 409", resp.StatusCode)
		}
	})

	t.Run("lagging clock failed probe report preserves hub backoff deadline", func(t *testing.T) {
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "clear",
		}), http.StatusOK)

		outageAt := getNow()
		initial := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:    "report",
			Scope:     codexScope,
			Kind:      "http_503",
			ErrorType: "provider_outage",
			Reason:    "initial 503 before lagging probe",
		})
		requireNativeStatus(t, initial, http.StatusOK)
		var reported tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, initial, &reported)
		if reported.Outage == nil || !reported.Outage.NextProbeAt.Equal(outageAt.Add(providercapacity.OutageProbeDelay)) {
			t.Fatalf("initial 503 outage = %+v, want NextProbeAt=%s", reported.Outage, outageAt.Add(providercapacity.OutageProbeDelay))
		}

		claimAt := reported.Outage.NextProbeAt
		setNow(claimAt)
		publishAll()

		probeIssue := tenantA.create(t, "tenant-a-lagging-report-probe")
		claim := claimFor(tenantA, runnerA1, probeIssue, "codex", "test-model", "lagging-report-probe-claim")
		defer claim.Body.Close()
		if claim.StatusCode != http.StatusOK {
			t.Fatalf("initial canary claim = %d, want 200", claim.StatusCode)
		}
		var lease tracker.NativeLease
		if err := json.NewDecoder(claim.Body).Decode(&lease); err != nil {
			t.Fatal(err)
		}

		laggingObservedAt := claimAt.Add(-15 * time.Minute)
		result := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:        "report",
			Scope:         codexScope,
			CapacityProbe: true,
			Kind:          "http_503",
			ErrorType:     "provider_outage",
			Reason:        "lagging runner immediate 503",
			ObservedAt:    &laggingObservedAt,
			ProbeIssueID:  string(probeIssue.WorkItemID),
			LeaseID:       lease.ID,
			FencingToken:  int64(lease.FencingToken),
			ProbeAttempt:  1,
		})
		requireNativeStatus(t, result, http.StatusOK)
		var finished tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, result, &finished)
		wantDeadline := claimAt.Add(providercapacity.OutageProbeDelayForAttempt(1))
		if finished.Outage == nil ||
			finished.Outage.ProbeIssueID != "" ||
			finished.Outage.ProbeLeaseID != "" ||
			finished.Outage.ProbeAttempts != 1 ||
			!finished.Outage.NextProbeAt.Equal(wantDeadline) ||
			!finished.Outage.ResumeAt.Equal(wantDeadline) ||
			finished.Outage.ProbeEligible ||
			finished.Outage.ProbeDueReason != "waiting_for_next_probe" ||
			!finished.Outage.ProbeDueAt.Equal(wantDeadline) {
			t.Fatalf("lagging probe failure response = %+v, want unowned attempt 1 waiting_for_next_probe until %s", finished.Outage, wantDeadline)
		}

		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/leases/"+string(lease.ID)+"/release", runnerA1.redemption.Credential, tracker.NativeLeaseMutation{
			FencingToken: lease.FencingToken,
			Reason:       "released",
		}), http.StatusNoContent)

		var replacementAtReport tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &replacementAtReport)
		if len(replacementAtReport.Items) != 1 ||
			replacementAtReport.Items[0].ProbeEligible ||
			replacementAtReport.Items[0].ProbeDueReason != "waiting_for_next_probe" ||
			!replacementAtReport.Items[0].NextProbeAt.Equal(wantDeadline) ||
			!replacementAtReport.Items[0].ProbeDueAt.Equal(wantDeadline) ||
			replacementAtReport.Items[0].ProbeAttempts != 1 {
			t.Fatalf("replacement read after lagging probe report = %+v, want waiting_for_next_probe until %s", replacementAtReport.Items, wantDeadline)
		}
		beforeDeadlineIssue := tenantA.create(t, "tenant-a-lagging-report-before-deadline")
		if resp := claimFor(tenantA, runnerA2, beforeDeadlineIssue, "codex", "test-model", "lagging-report-claim-immediate"); resp.StatusCode != http.StatusConflict {
			t.Fatalf("replacement claim immediately after lagging probe report = %d, want 409", resp.StatusCode)
		}

		setNow(wantDeadline.Add(-time.Second))
		publishAll()
		if resp := claimFor(tenantA, runnerA2, beforeDeadlineIssue, "codex", "test-model", "lagging-report-claim-before-boundary"); resp.StatusCode != http.StatusConflict {
			t.Fatalf("replacement claim before deadline boundary = %d, want 409", resp.StatusCode)
		}

		setNow(wantDeadline)
		publishAll()
		var replacementAtBoundary tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &replacementAtBoundary)
		if len(replacementAtBoundary.Items) != 1 ||
			!replacementAtBoundary.Items[0].ProbeEligible ||
			replacementAtBoundary.Items[0].ProbeDueReason != "next_probe_due" ||
			!replacementAtBoundary.Items[0].ProbeDueAt.Equal(wantDeadline) {
			t.Fatalf("replacement read at deadline boundary = %+v, want eligible next_probe_due at %s", replacementAtBoundary.Items, wantDeadline)
		}
		boundaryClaim := claimFor(tenantA, runnerA2, beforeDeadlineIssue, "codex", "test-model", "lagging-report-claim-at-boundary")
		defer boundaryClaim.Body.Close()
		if boundaryClaim.StatusCode != http.StatusOK {
			t.Fatalf("replacement claim at deadline boundary = %d, want 200", boundaryClaim.StatusCode)
		}
		var boundaryLease tracker.NativeLease
		if err := json.NewDecoder(boundaryClaim.Body).Decode(&boundaryLease); err != nil {
			t.Fatal(err)
		}
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/leases/"+string(boundaryLease.ID)+"/release", runnerA2.redemption.Credential, tracker.NativeLeaseMutation{
			FencingToken: boundaryLease.FencingToken,
			Reason:       "released",
		}), http.StatusNoContent)
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "clear",
		}), http.StatusOK)
	})

	t.Run("lagging clock initial report preserves hub backoff deadline", func(t *testing.T) {
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "clear",
		}), http.StatusOK)

		hubNow := getNow()
		runnerNow := hubNow.Add(-10 * time.Minute)
		laggingDeadline := runnerNow.Add(providercapacity.OutageProbeDelay)
		wantDeadline := hubNow.Add(providercapacity.OutageProbeDelay)

		initial := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:      "report",
			Scope:       codexScope,
			Kind:        "http_503",
			ErrorType:   "provider_outage",
			Reason:      "lagging runner initial 503",
			ObservedAt:  &runnerNow,
			ResumeAt:    &laggingDeadline,
			NextProbeAt: &laggingDeadline,
		})
		requireNativeStatus(t, initial, http.StatusOK)
		var reported tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, initial, &reported)
		if reported.Outage == nil ||
			!reported.Outage.NextProbeAt.Equal(wantDeadline) ||
			!reported.Outage.ResumeAt.Equal(wantDeadline) ||
			reported.Outage.ProbeEligible ||
			reported.Outage.ProbeDueReason != "waiting_for_next_probe" ||
			!reported.Outage.ProbeDueAt.Equal(wantDeadline) {
			t.Fatalf("lagging initial report response = %+v, want waiting_for_next_probe until %s (not lagging %s)", reported.Outage, wantDeadline, laggingDeadline)
		}

		var replacementAtReport tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &replacementAtReport)
		if len(replacementAtReport.Items) != 1 ||
			replacementAtReport.Items[0].ProbeEligible ||
			replacementAtReport.Items[0].ProbeDueReason != "waiting_for_next_probe" ||
			!replacementAtReport.Items[0].NextProbeAt.Equal(wantDeadline) ||
			!replacementAtReport.Items[0].ProbeDueAt.Equal(wantDeadline) {
			t.Fatalf("replacement read after lagging initial report = %+v, want waiting_for_next_probe until %s", replacementAtReport.Items, wantDeadline)
		}

		issue := tenantA.create(t, "tenant-a-lagging-initial-report")
		if resp := claimFor(tenantA, runnerA2, issue, "codex", "test-model", "lagging-initial-claim-immediate"); resp.StatusCode != http.StatusConflict {
			t.Fatalf("replacement claim immediately after lagging initial report = %d, want 409", resp.StatusCode)
		}

		setNow(wantDeadline.Add(-time.Second))
		publishAll()
		if resp := claimFor(tenantA, runnerA2, issue, "codex", "test-model", "lagging-initial-claim-before-boundary"); resp.StatusCode != http.StatusConflict {
			t.Fatalf("replacement claim before Hub deadline = %d, want 409", resp.StatusCode)
		}

		setNow(wantDeadline)
		publishAll()
		var replacementAtBoundary tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &replacementAtBoundary)
		if len(replacementAtBoundary.Items) != 1 ||
			!replacementAtBoundary.Items[0].ProbeEligible ||
			replacementAtBoundary.Items[0].ProbeDueReason != "next_probe_due" ||
			!replacementAtBoundary.Items[0].ProbeDueAt.Equal(wantDeadline) {
			t.Fatalf("replacement read at Hub deadline = %+v, want eligible next_probe_due at %s", replacementAtBoundary.Items, wantDeadline)
		}

		boundaryClaim := claimFor(tenantA, runnerA2, issue, "codex", "test-model", "lagging-initial-claim-at-boundary")
		defer boundaryClaim.Body.Close()
		if boundaryClaim.StatusCode != http.StatusOK {
			t.Fatalf("replacement claim at Hub deadline = %d, want 200", boundaryClaim.StatusCode)
		}
		var boundaryLease tracker.NativeLease
		if err := json.NewDecoder(boundaryClaim.Body).Decode(&boundaryLease); err != nil {
			t.Fatal(err)
		}
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/leases/"+string(boundaryLease.ID)+"/release", runnerA2.redemption.Credential, tracker.NativeLeaseMutation{
			FencingToken: boundaryLease.FencingToken,
			Reason:       "released",
		}), http.StatusNoContent)
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "clear",
		}), http.StatusOK)
	})

	t.Run("list read crossing probe deadline evaluates and stamps server time after read", func(t *testing.T) {
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "clear",
		}), http.StatusOK)

		outageAt := getNow()
		initial := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:     "report",
			Scope:      codexScope,
			Kind:       "http_503",
			ErrorType:  "provider_outage",
			Reason:     "503 before slow list read",
			ObservedAt: &outageAt,
		})
		requireNativeStatus(t, initial, http.StatusOK)
		var reported tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, initial, &reported)
		if reported.Outage == nil || reported.Outage.NextProbeAt.IsZero() {
			t.Fatalf("initial report response = %+v, want non-zero NextProbeAt", reported.Outage)
		}
		probeDeadline := reported.Outage.NextProbeAt

		readStartedAt := probeDeadline.Add(-3 * time.Second)
		readFinishedAt := probeDeadline.Add(2 * time.Second)
		setNow(readStartedAt)
		publishAll()

		var advanced sync.Once
		listService := cloneServiceWithTenantRepository(t, tenantA.service, &listOutagesClockAdvanceRepository{
			Repository: tenantA.service.config.TenantRepository,
			onAfterList: func() {
				advanced.Do(func() {
					setNow(readFinishedAt)
				})
			},
		})

		var listed tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, listService, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listed)
		if !listed.ServerTime.Equal(readFinishedAt) {
			t.Fatalf("listed ServerTime = %s, want post-read Hub time %s (read started at %s)", listed.ServerTime, readFinishedAt, readStartedAt)
		}
		if len(listed.Items) != 1 {
			t.Fatalf("listed Items len = %d, want 1", len(listed.Items))
		}
		got := listed.Items[0]
		if !got.ProbeEligible || got.ProbeDueReason != "next_probe_due" || !got.ProbeDueAt.Equal(probeDeadline) {
			t.Fatalf("listed probe decision = (eligible=%t, due=%s, reason=%q), want (true, %s, next_probe_due)", got.ProbeEligible, got.ProbeDueAt, got.ProbeDueReason, probeDeadline)
		}
		reevaluated := got.EvaluateProbe(listed.ServerTime)
		if !reevaluated.ProbeEligible || reevaluated.ProbeDueReason != "next_probe_due" || !reevaluated.ProbeDueAt.Equal(probeDeadline) {
			t.Fatalf("replacement evaluation at ServerTime = (eligible=%t, due=%s, reason=%q), want (true, %s, next_probe_due)", reevaluated.ProbeEligible, reevaluated.ProbeDueAt, reevaluated.ProbeDueReason, probeDeadline)
		}

		publishAll()
		issue := tenantA.create(t, "tenant-a-slow-list-crosses-deadline")
		claimResp := claimFor(tenantA, runnerA2, issue, "codex", "test-model", "slow-list-claim-at-read-finish")
		defer claimResp.Body.Close()
		if claimResp.StatusCode != http.StatusOK {
			t.Fatalf("replacement claim at read finish %s = %d, want 200", readFinishedAt, claimResp.StatusCode)
		}
		var lease tracker.NativeLease
		if err := json.NewDecoder(claimResp.Body).Decode(&lease); err != nil {
			t.Fatal(err)
		}
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/leases/"+string(lease.ID)+"/release", runnerA2.redemption.Credential, tracker.NativeLeaseMutation{
			FencingToken: lease.FencingToken,
			Reason:       "released",
		}), http.StatusNoContent)
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "clear",
		}), http.StatusOK)
	})

	t.Run("slow mutation write stamps post-write hub time and re-evaluates probe decision", func(t *testing.T) {
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "clear",
		}), http.StatusOK)

		writeStartedAt := getNow()
		writeFinishedAt := writeStartedAt.Add(5 * time.Second)
		var reportAdvanced sync.Once
		writeService := cloneServiceWithTenantRepository(t, tenantA.service, &listOutagesClockAdvanceRepository{
			Repository: tenantA.service.config.TenantRepository,
			onAfterWrite: func() {
				reportAdvanced.Do(func() {
					setNow(writeFinishedAt)
				})
			},
		})

		reportResp := performHubAPIRequest(t, writeService, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:     "report",
			Scope:      codexScope,
			Kind:       "http_503",
			ErrorType:  "provider_outage",
			Reason:     "503 with slow commit",
			ObservedAt: &writeStartedAt,
			ReportedAt: &writeStartedAt,
		})
		requireNativeStatus(t, reportResp, http.StatusOK)
		var reported tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, reportResp, &reported)
		if !reported.ServerTime.Equal(writeFinishedAt) {
			t.Fatalf("reported ServerTime = %s, want post-write Hub time %s (write started at %s)", reported.ServerTime, writeFinishedAt, writeStartedAt)
		}
		if reported.Outage == nil || reported.Outage.NextProbeAt.IsZero() {
			t.Fatalf("reported Outage = %+v, want non-zero NextProbeAt", reported.Outage)
		}
		committedDeadline := writeStartedAt.Add(providercapacity.OutageProbeDelay)
		if !reported.Outage.NextProbeAt.Equal(committedDeadline) {
			t.Fatalf("reported NextProbeAt = %s, want %s", reported.Outage.NextProbeAt, committedDeadline)
		}

		localSkew := -10 * time.Second
		reportingLocalNow := writeFinishedAt.Add(localSkew)
		reportingLocalDeadline := reported.Outage.NextProbeAt.Add(reportingLocalNow.Sub(reported.ServerTime))

		var listed tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &listed)
		if len(listed.Items) != 1 {
			t.Fatalf("listed Items len = %d, want 1", len(listed.Items))
		}
		replacementLocalNow := writeFinishedAt.Add(localSkew)
		replacementLocalDeadline := listed.Items[0].NextProbeAt.Add(replacementLocalNow.Sub(listed.ServerTime))
		if !reportingLocalDeadline.Equal(replacementLocalDeadline) {
			t.Fatalf("reporting local deadline = %s, want replacement local deadline %s (serverTime=%s vs %s)", reportingLocalDeadline, replacementLocalDeadline, reported.ServerTime, listed.ServerTime)
		}

		setNow(committedDeadline)
		claimStartedAt := committedDeadline
		claimFinishedAt := claimStartedAt.Add(3 * time.Second)
		var claimAdvanced sync.Once
		claimWriteService := cloneServiceWithTenantRepository(t, tenantA.service, &listOutagesClockAdvanceRepository{
			Repository: tenantA.service.config.TenantRepository,
			onAfterWrite: func() {
				claimAdvanced.Do(func() {
					setNow(claimFinishedAt)
				})
			},
		})
		claimResp := performHubAPIRequest(t, claimWriteService, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:          "claim_probe",
			Scope:           codexScope,
			ProbeIssueID:    "wi_slow_claim",
			ProbeTTLSeconds: 2,
		})
		requireNativeStatus(t, claimResp, http.StatusOK)
		var claimed tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, claimResp, &claimed)
		if !claimed.ServerTime.Equal(claimFinishedAt) {
			t.Fatalf("claimed ServerTime = %s, want post-write Hub time %s (claim started at %s)", claimed.ServerTime, claimFinishedAt, claimStartedAt)
		}
		if claimed.Outage == nil || !claimed.Outage.ProbeEligible || claimed.Outage.ProbeDueReason != "probe_claim_expired" {
			t.Fatalf("claimed Outage after slow commit crossing TTL = %+v, want ProbeEligible=true reason=probe_claim_expired", claimed.Outage)
		}

		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "clear",
		}), http.StatusOK)
	})

	t.Run("lagging clock probe owner recovery clears outage and preserves stale fencing", func(t *testing.T) {
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "clear",
		}), http.StatusOK)

		outageAt := getNow()
		initial := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:     "report",
			Scope:      codexScope,
			Kind:       "http_503",
			ErrorType:  "provider_outage",
			Reason:     "initial 503 before lagging probe recovery",
			ObservedAt: &outageAt,
		})
		requireNativeStatus(t, initial, http.StatusOK)
		var reported tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, initial, &reported)

		claimAt := reported.Outage.NextProbeAt
		setNow(claimAt)
		publishAll()

		probeIssue := tenantA.create(t, "tenant-a-lagging-recovery-probe")
		claim := claimFor(tenantA, runnerA2, probeIssue, "codex", "test-model", "lagging-recovery-probe-claim")
		defer claim.Body.Close()
		if claim.StatusCode != http.StatusOK {
			t.Fatalf("canary claim = %d, want 200", claim.StatusCode)
		}
		var lease tracker.NativeLease
		if err := json.NewDecoder(claim.Body).Decode(&lease); err != nil {
			t.Fatal(err)
		}

		recoverHubAt := claimAt.Add(10 * time.Second)
		setNow(recoverHubAt)
		laggingSuccessAt := recoverHubAt.Add(-10 * time.Minute)
		recoverRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
			Action:        "recover",
			Scope:         codexScope,
			CapacityProbe: true,
			ObservedAt:    &laggingSuccessAt,
			ProbeIssueID:  string(probeIssue.WorkItemID),
			LeaseID:       lease.ID,
			FencingToken:  int64(lease.FencingToken),
			ProbeAttempt:  1,
		})
		requireNativeStatus(t, recoverRec, http.StatusOK)
		var recoverResp tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, recoverRec, &recoverResp)
		if len(recoverResp.Cleared) != 1 {
			t.Fatalf("lagging probe recovery cleared = %+v, want 1 cleared outage", recoverResp.Cleared)
		}

		var replacementList tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, nil), &replacementList)
		if len(replacementList.Items) != 0 {
			t.Fatalf("outages after lagging probe recovery = %+v, want empty", replacementList.Items)
		}

		ordinaryIssue := tenantA.create(t, "tenant-a-ordinary-after-lagging-recovery")
		ordinaryClaim := claimFor(tenantA, runnerA1, ordinaryIssue, "codex", "test-model", "ordinary-claim-after-lagging-recovery")
		defer ordinaryClaim.Body.Close()
		if ordinaryClaim.StatusCode != http.StatusOK {
			t.Fatalf("ordinary claim after lagging probe recovery = %d, want 200", ordinaryClaim.StatusCode)
		}
		var ordinaryLease tracker.NativeLease
		if err := json.NewDecoder(ordinaryClaim.Body).Decode(&ordinaryLease); err != nil {
			t.Fatal(err)
		}
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/leases/"+string(ordinaryLease.ID)+"/release", runnerA1.redemption.Credential, tracker.NativeLeaseMutation{
			FencingToken: ordinaryLease.FencingToken,
			Reason:       "released",
		}), http.StatusNoContent)
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/leases/"+string(lease.ID)+"/release", runnerA2.redemption.Credential, tracker.NativeLeaseMutation{
			FencingToken: lease.FencingToken,
			Reason:       "released",
		}), http.StatusNoContent)

		// Intervening report after probe claim still fences a stale recovery from the lagging probe owner.
		secondOutageAt := getNow()
		secondInitial := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:     "report",
			Scope:      codexScope,
			Kind:       "http_503",
			ErrorType:  "provider_outage",
			Reason:     "second 503 before intervening report",
			ObservedAt: &secondOutageAt,
		})
		requireNativeStatus(t, secondInitial, http.StatusOK)
		var secondReported tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, secondInitial, &secondReported)

		secondClaimAt := secondReported.Outage.NextProbeAt
		setNow(secondClaimAt)
		publishAll()
		fencedProbeIssue := tenantA.create(t, "tenant-a-fenced-lagging-recovery-probe")
		fencedClaim := claimFor(tenantA, runnerA2, fencedProbeIssue, "codex", "test-model", "fenced-lagging-recovery-claim")
		defer fencedClaim.Body.Close()
		if fencedClaim.StatusCode != http.StatusOK {
			t.Fatalf("second canary claim = %d, want 200", fencedClaim.StatusCode)
		}
		var fencedLease tracker.NativeLease
		if err := json.NewDecoder(fencedClaim.Body).Decode(&fencedLease); err != nil {
			t.Fatal(err)
		}

		interveningAt := secondClaimAt.Add(10 * time.Second)
		setNow(interveningAt)
		resetAt := interveningAt.Add(time.Hour)
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:     "report",
			Scope:      codexScope,
			Kind:       "usage_limit",
			ErrorType:  "usage_limit",
			Billing:    "metered",
			Reason:     "intervening metered exhaustion",
			Trigger:    "provider_status",
			ResetAt:    &resetAt,
			ObservedAt: &interveningAt,
		}), http.StatusOK)

		setNow(interveningAt.Add(10 * time.Second))
		staleLaggingSuccessAt := interveningAt.Add(-9 * time.Minute)
		staleRecoverRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
			Action:        "recover",
			Scope:         codexScope,
			CapacityProbe: true,
			ObservedAt:    &staleLaggingSuccessAt,
			ProbeIssueID:  string(fencedProbeIssue.WorkItemID),
			LeaseID:       fencedLease.ID,
			FencingToken:  int64(fencedLease.FencingToken),
			ProbeAttempt:  1,
		})
		if staleRecoverRec.Code != http.StatusConflict {
			t.Fatalf("stale lagging recovery after intervening report status = %d, want 409 (body=%s)", staleRecoverRec.Code, staleRecoverRec.Body.String())
		}
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/leases/"+string(fencedLease.ID)+"/release", runnerA2.redemption.Credential, tracker.NativeLeaseMutation{
			FencingToken: fencedLease.FencingToken,
			Reason:       "released",
		}), http.StatusNoContent)
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "clear",
		}), http.StatusOK)
	})

	t.Run("lagging clock newer metered report overrides earlier 503 while delayed report stays rejected", func(t *testing.T) {
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "clear",
		}), http.StatusOK)

		firstAt := getNow()
		firstReport := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:     "report",
			Scope:      codexScope,
			Kind:       "http_503",
			ErrorType:  "provider_outage",
			Reason:     "runner A1 503",
			ObservedAt: &firstAt,
			ReportedAt: &firstAt,
		})
		requireNativeStatus(t, firstReport, http.StatusOK)
		var firstResp tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, firstReport, &firstResp)
		formerCanaryAt := firstResp.Outage.NextProbeAt

		secondHubAt := firstAt.Add(4 * time.Minute)
		setNow(secondHubAt)
		runnerBNow := secondHubAt.Add(-10 * time.Minute)
		resetAt := secondHubAt.Add(time.Hour)
		meteredReport := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
			Action:     "report",
			Scope:      codexScope,
			Kind:       "usage_limit",
			ErrorType:  "usage_limit",
			Billing:    "metered",
			Reason:     "runner A2 fresh metered exhaustion",
			Trigger:    "provider_status",
			ResetAt:    &resetAt,
			ObservedAt: &runnerBNow,
			ReportedAt: &runnerBNow,
		})
		requireNativeStatus(t, meteredReport, http.StatusOK)
		var meteredResp tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, meteredReport, &meteredResp)
		if meteredResp.Outage == nil ||
			meteredResp.Outage.Kind != "usage_limit" ||
			!meteredResp.Outage.LastObservedAt.Equal(secondHubAt) ||
			meteredResp.Outage.ProbeDueReason != "waiting_for_provider_status" {
			t.Fatalf("lagging fresh metered report = %+v, want usage_limit LastObservedAt=%s waiting_for_provider_status", meteredResp.Outage, secondHubAt)
		}

		// A genuinely delayed 503 from runner A2 (observed 5m before its current local clock) must not reverse the newer metered exhaustion.
		delayedObservedAt := runnerBNow.Add(-5 * time.Minute)
		delayedReport := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
			Action:     "report",
			Scope:      codexScope,
			Kind:       "http_503",
			ErrorType:  "provider_outage",
			Reason:     "genuinely delayed 503 from lagging runner",
			ObservedAt: &delayedObservedAt,
			ReportedAt: &runnerBNow,
		})
		requireNativeStatus(t, delayedReport, http.StatusOK)
		var delayedResp tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, delayedReport, &delayedResp)
		if delayedResp.Outage == nil || delayedResp.Outage.Kind != "usage_limit" || !delayedResp.Outage.LastObservedAt.Equal(secondHubAt) {
			t.Fatalf("delayed 503 from lagging runner = %+v, want preserved metered outage at %s", delayedResp.Outage, secondHubAt)
		}

		setNow(formerCanaryAt)
		publishAll()
		var replacement tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, nil), &replacement)
		if len(replacement.Items) != 1 ||
			replacement.Items[0].Kind != "usage_limit" ||
			replacement.Items[0].ProbeEligible ||
			replacement.Items[0].ProbeDueReason != "waiting_for_provider_status" {
			t.Fatalf("replacement read at former 503 canary deadline = %+v, want usage_limit waiting_for_provider_status", replacement.Items)
		}

		waitingIssue := tenantA.create(t, "tenant-a-two-clock-metered-waiting")
		if resp := claimFor(tenantA, runnerA1, waitingIssue, "codex", "test-model", "claim-at-former-503-canary"); resp.StatusCode != http.StatusConflict {
			t.Fatalf("replacement canary claim at former 503 deadline = %d, want 409", resp.StatusCode)
		}
		requireNativeStatus(t, performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "clear",
		}), http.StatusOK)
	})

	t.Run("lease-less probe reclamation fences previous attempt", func(t *testing.T) {
		scope := providercapacity.OutageScope{BackendID: "validator-codex", Provider: "openai"}
		mutate := func(runner runnerFixture, request tracker.ProviderOutageMutation, status int) tracker.ProviderOutageMutationResponse {
			t.Helper()
			request.Scope = scope
			rec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runner.redemption.Credential, request)
			requireNativeStatus(t, rec, status)
			var response tracker.ProviderOutageMutationResponse
			if status == http.StatusOK {
				decodeHubResponse(t, rec, &response)
			}
			return response
		}
		report := mutate(runnerA1, tracker.ProviderOutageMutation{Action: "report", Kind: "http_503", ErrorType: "provider_outage"}, http.StatusOK)
		setNow(report.Outage.NextProbeAt)
		claim := tracker.ProviderOutageMutation{Action: "claim_probe", ProbeIssueID: "validator:example-issue", ProbeTTLSeconds: 10}
		first := mutate(runnerA1, claim, http.StatusOK)
		setNow(first.Outage.ProbeExpiresAt)
		second := mutate(runnerA1, claim, http.StatusOK)
		if second.Outage == nil || second.Outage.ProbeAttempts != 2 || !second.Outage.ProbeExpiresAt.Equal(getNow().Add(10*time.Second)) {
			t.Fatalf("reclaimed probe = %+v, want attempt 2 and new expiry", second.Outage)
		}

		for _, attempt := range []int{0, 1} {
			mutate(runnerA1, tracker.ProviderOutageMutation{Action: "release_probe", ProbeClaimID: first.Outage.ProbeClaimID, ProbeIssueID: claim.ProbeIssueID, ProbeAttempt: attempt}, http.StatusConflict)
		}
		var replacement tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &replacement)
		for _, row := range replacement.Items {
			if row.Scope == scope && row == *second.Outage {
				mutate(runnerA1, tracker.ProviderOutageMutation{Action: "release_probe", ProbeClaimID: second.Outage.ProbeClaimID, ProbeIssueID: claim.ProbeIssueID, ProbeAttempt: 2}, http.StatusOK)
				return
			}
		}
		t.Fatalf("replacement probe decision = %+v, want unchanged attempt 2 %+v", replacement.Items, second.Outage)
	})

	t.Run("credential change persists immediate probe deadline for replacement and fences live claim", func(t *testing.T) {
		scope := providercapacity.OutageScope{BackendID: "cred-codex", BackendKind: "codex", Provider: "openai"}
		mutate := func(runner runnerFixture, request tracker.ProviderOutageMutation, status int) tracker.ProviderOutageMutationResponse {
			t.Helper()
			request.Scope = scope
			rec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runner.redemption.Credential, request)
			requireNativeStatus(t, rec, status)
			var response tracker.ProviderOutageMutationResponse
			if status == http.StatusOK {
				decodeHubResponse(t, rec, &response)
			}
			return response
		}
		report := mutate(runnerA1, tracker.ProviderOutageMutation{
			Action:    "report",
			Kind:      "http_503",
			ErrorType: "provider_outage",
			Reason:    "upstream 503",
		}, http.StatusOK)
		if report.Outage == nil || report.Outage.ProbeEligible {
			t.Fatalf("initial report = %+v, want non-eligible outage", report.Outage)
		}
		// Advance to first probe, claim and defer so ProbeAttempts=1 and NextProbeAt is in the future.
		setNow(report.Outage.NextProbeAt)
		firstClaim := mutate(runnerA1, tracker.ProviderOutageMutation{
			Action:          "claim_probe",
			ProbeIssueID:    "issue-cred-1",
			ProbeTTLSeconds: 60,
		}, http.StatusOK)
		setNow(getNow().Add(10 * time.Second))
		deferred := mutate(runnerA1, tracker.ProviderOutageMutation{
			Action:          "defer_probe",
			ProbeClaimID:    firstClaim.Outage.ProbeClaimID,
			ProbeIssueID:    "issue-cred-1",
			ProbeAttempt:    firstClaim.Outage.ProbeAttempts,
			LastProbeResult: "failed",
			LastProbeDetail: "setup error",
		}, http.StatusOK)
		if deferred.Outage == nil || deferred.Outage.ProbeAttempts != 1 || !deferred.Outage.NextProbeAt.After(getNow()) {
			t.Fatalf("deferred outage = %+v, want ProbeAttempts=1 and future NextProbeAt", deferred.Outage)
		}

		// Credential change on runner A1 moves NextProbeAt to now and resets ProbeAttempts to 0 in PostgreSQL.
		changedAt := getNow().Add(5 * time.Second)
		setNow(changedAt)
		scheduled := mutate(runnerA1, tracker.ProviderOutageMutation{Action: "credential_changed"}, http.StatusOK)
		if scheduled.Outage == nil || !scheduled.Outage.NextProbeAt.Equal(changedAt) || scheduled.Outage.ProbeAttempts != 0 || !scheduled.Outage.ProbeEligible || scheduled.Outage.ProbeDueReason != "next_probe_due" {
			t.Fatalf("credential_changed outage = %+v, want immediate eligible next_probe_due at %s with 0 attempts", scheduled.Outage, changedAt)
		}

		// Replacement runner A2 immediately reads the persisted immediate deadline and attempt reset.
		var replacement tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &replacement)
		var found *providercapacity.Outage
		for i := range replacement.Items {
			if replacement.Items[i].Scope == scope {
				found = &replacement.Items[i]
				break
			}
		}
		if found == nil || !found.NextProbeAt.Equal(changedAt) || found.ProbeAttempts != 0 || !found.ProbeEligible || found.ProbeDueReason != "next_probe_due" {
			t.Fatalf("replacement read after credential_changed = %+v, want immediate eligible probe at %s with 0 attempts", found, changedAt)
		}

		// Runner A1 claims the due probe; a subsequent credential_changed must leave the live claim fenced.
		liveClaim := mutate(runnerA1, tracker.ProviderOutageMutation{
			Action:          "claim_probe",
			ProbeIssueID:    "issue-cred-live",
			ProbeTTLSeconds: 120,
		}, http.StatusOK)
		if liveClaim.Outage == nil || liveClaim.Outage.ProbeIssueID != "issue-cred-live" || liveClaim.Outage.ProbeAttempts != 1 {
			t.Fatalf("live claim = %+v, want issue-cred-live attempt 1", liveClaim.Outage)
		}
		setNow(changedAt.Add(10 * time.Second))
		fenced := mutate(runnerA2, tracker.ProviderOutageMutation{Action: "credential_changed"}, http.StatusOK)
		if fenced.Outage != nil {
			t.Fatalf("credential_changed during live claim = %+v, want nil (fenced)", fenced.Outage)
		}
		var afterFenced tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &afterFenced)
		var stillLive *providercapacity.Outage
		for i := range afterFenced.Items {
			if afterFenced.Items[i].Scope == scope {
				stillLive = &afterFenced.Items[i]
				break
			}
		}
		if stillLive == nil || stillLive.ProbeEligible || stillLive.ProbeDueReason != "probe_claimed" || stillLive.ProbeIssueID != "issue-cred-live" || stillLive.ProbeAttempts != 1 || !stillLive.ProbeExpiresAt.Equal(liveClaim.Outage.ProbeExpiresAt) {
			t.Fatalf("outage after fenced credential_changed = %+v, want live claim %+v preserved", stillLive, liveClaim.Outage)
		}
		mutate(runnerA1, tracker.ProviderOutageMutation{Action: "clear", ScopeFilter: scope.BackendID}, http.StatusOK)
	})

	t.Run("stale release after expiry and credential change cannot clear reclaimed probe", func(t *testing.T) {
		scope := providercapacity.OutageScope{BackendID: "validator-cred-reset", BackendKind: "codex", Provider: "openai"}
		mutate := func(runner runnerFixture, request tracker.ProviderOutageMutation, status int) tracker.ProviderOutageMutationResponse {
			t.Helper()
			request.Scope = scope
			rec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runner.redemption.Credential, request)
			requireNativeStatus(t, rec, status)
			var response tracker.ProviderOutageMutationResponse
			if status == http.StatusOK {
				decodeHubResponse(t, rec, &response)
			}
			return response
		}
		report := mutate(runnerA1, tracker.ProviderOutageMutation{
			Action:    "report",
			Kind:      "http_503",
			ErrorType: "provider_outage",
			Reason:    "upstream 503",
		}, http.StatusOK)
		setNow(report.Outage.NextProbeAt)
		claim := tracker.ProviderOutageMutation{
			Action:          "claim_probe",
			ProbeIssueID:    "validator:cred-reset-issue",
			ProbeTTLSeconds: 10,
		}
		first := mutate(runnerA1, claim, http.StatusOK)
		if first.Outage == nil || first.Outage.ProbeAttempts != 1 || first.Outage.ProbeClaimID == "" {
			t.Fatalf("first claim = %+v, want attempt 1 with durable claim ID", first.Outage)
		}

		// First probe expires, credential_changed resets probe_attempts to 0, and the same runner reclaims the same issue as attempt 1.
		setNow(first.Outage.ProbeExpiresAt)
		scheduled := mutate(runnerA1, tracker.ProviderOutageMutation{Action: "credential_changed"}, http.StatusOK)
		if scheduled.Outage == nil || scheduled.Outage.ProbeAttempts != 0 || scheduled.Outage.ProbeClaimID != "" || !scheduled.Outage.ProbeEligible {
			t.Fatalf("credential_changed after expiry = %+v, want eligible attempt 0 with cleared claim ID", scheduled.Outage)
		}
		second := mutate(runnerA1, tracker.ProviderOutageMutation{
			Action:          "claim_probe",
			ProbeIssueID:    claim.ProbeIssueID,
			ProbeTTLSeconds: 20,
		}, http.StatusOK)
		if second.Outage == nil || second.Outage.ProbeAttempts != 1 || second.Outage.ProbeClaimID == "" || second.Outage.ProbeClaimID == first.Outage.ProbeClaimID || !second.Outage.ProbeExpiresAt.Equal(getNow().Add(20*time.Second)) {
			t.Fatalf("reclaimed probe after credential_changed = %+v, want attempt 1 with distinct claim ID (first=%q) and 20s expiry", second.Outage, first.Outage.ProbeClaimID)
		}

		// A delayed release from the expired attempt 1 (with its stale claim ID or omitted claim ID) must return 409 and leave the replacement claim and its expiry intact for runner A2.
		for _, staleClaimID := range []string{"", first.Outage.ProbeClaimID} {
			mutate(runnerA1, tracker.ProviderOutageMutation{
				Action:       "release_probe",
				ProbeClaimID: staleClaimID,
				ProbeIssueID: claim.ProbeIssueID,
				ProbeAttempt: first.Outage.ProbeAttempts,
			}, http.StatusConflict)
		}

		var replacement tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &replacement)
		var preserved *providercapacity.Outage
		for i := range replacement.Items {
			if replacement.Items[i].Scope == scope {
				preserved = &replacement.Items[i]
				break
			}
		}
		if preserved == nil || *preserved != *second.Outage || !preserved.ProbeExpiresAt.Equal(second.Outage.ProbeExpiresAt) {
			t.Fatalf("replacement read after stale release = %+v, want preserved claim %+v", preserved, second.Outage)
		}
		mutate(runnerA1, tracker.ProviderOutageMutation{
			Action:       "release_probe",
			ProbeClaimID: second.Outage.ProbeClaimID,
			ProbeIssueID: claim.ProbeIssueID,
			ProbeAttempt: second.Outage.ProbeAttempts,
		}, http.StatusOK)
		mutate(runnerA1, tracker.ProviderOutageMutation{Action: "clear", ScopeFilter: scope.BackendID}, http.StatusOK)
	})

	t.Run("observe status uses hub clock even when runner clock is ahead", func(t *testing.T) {
		scope := providercapacity.OutageScope{BackendID: "metered-clock-skew", BackendKind: "codex", Provider: "openai"}
		mutate := func(runner runnerFixture, request tracker.ProviderOutageMutation, status int) tracker.ProviderOutageMutationResponse {
			t.Helper()
			request.Scope = scope
			rec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runner.redemption.Credential, request)
			requireNativeStatus(t, rec, status)
			var response tracker.ProviderOutageMutationResponse
			if status == http.StatusOK {
				decodeHubResponse(t, rec, &response)
			}
			return response
		}
		resetAt := getNow().Add(30 * time.Minute)
		report := mutate(runnerA1, tracker.ProviderOutageMutation{
			Action:    "report",
			Kind:      "usage_limit",
			ErrorType: "usage_limit",
			Billing:   "metered",
			Reason:    "metered quota exhausted",
			ResetAt:   &resetAt,
		}, http.StatusOK)
		if report.Outage == nil {
			t.Fatal("initial metered outage was nil")
		}

		// Advance Hub clock to the first live-status read deadline.
		obsHubNow := report.Outage.NextProbeAt
		setNow(obsHubNow)

		// Runner A1's local clock is 15 minutes ahead of Hub time and sends skewed ObservedAt and NextProbeAt.
		skewedRunnerNow := obsHubNow.Add(15 * time.Minute)
		skewedNextProbeAt := skewedRunnerNow.Add(providercapacity.OutageProbeDelay)
		detectedAt := report.Outage.DetectedAt
		attempts := report.Outage.ProbeAttempts
		updatedAt := report.Outage.UpdatedAt
		obsResp := mutate(runnerA1, tracker.ProviderOutageMutation{
			Action:                "observe_status",
			ObservedAt:            &skewedRunnerNow,
			NextProbeAt:           &skewedNextProbeAt,
			QuotaReadUnsupported:  false,
			LastProbeResult:       "status_exhausted",
			LastProbeDetail:       "still exhausted",
			ExpectedDetectedAt:    &detectedAt,
			ExpectedProbeAttempts: &attempts,
			ExpectedUpdatedAt:     &updatedAt,
		}, http.StatusOK)
		wantNext := obsHubNow.Add(providercapacity.OutageProbeDelay)
		if obsResp.Outage == nil || !obsResp.Outage.LastProbeAt.Equal(obsHubNow) || !obsResp.Outage.NextProbeAt.Equal(wantNext) {
			t.Fatalf("observe_status response = %+v, want LastProbeAt=%s NextProbeAt=%s (Hub + 5m, not skewed %s)", obsResp.Outage, obsHubNow, wantNext, skewedNextProbeAt)
		}

		// Replacement runner A2 reads from PostgreSQL and sees the next read due 5 minutes after the observation on Hub time.
		var replacement tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &replacement)
		var found *providercapacity.Outage
		for i := range replacement.Items {
			if replacement.Items[i].Scope == scope {
				found = &replacement.Items[i]
				break
			}
		}
		if found == nil || !found.LastProbeAt.Equal(obsHubNow) || !found.NextProbeAt.Equal(wantNext) || found.ProbeAttempts != 1 || found.LastProbeResult != "status_exhausted" {
			t.Fatalf("replacement read after skewed observe_status = %+v, want LastProbeAt=%s NextProbeAt=%s attempt 1 status_exhausted", found, obsHubNow, wantNext)
		}

		// Five minutes later on the Hub clock, the next status read is due on the replacement runner.
		setNow(wantNext)
		var dueList tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &dueList)
		var due *providercapacity.Outage
		for i := range dueList.Items {
			if dueList.Items[i].Scope == scope {
				due = &dueList.Items[i]
				break
			}
		}
		if due == nil || !due.NextProbeAt.Equal(wantNext) || due.NextProbeAt.After(dueList.ServerTime) {
			t.Fatalf("replacement read at Hub + 5m = %+v (server_time=%s), want NextProbeAt=%s due", due, dueList.ServerTime, wantNext)
		}
		mutate(runnerA1, tracker.ProviderOutageMutation{Action: "clear", ScopeFilter: scope.BackendID}, http.StatusOK)
	})

	t.Run("wide probe failure and defer derive backoff from owned row not narrower outage", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			finish func(mutate func(runnerFixture, providercapacity.OutageScope, tracker.ProviderOutageMutation, int) tracker.ProviderOutageMutationResponse, wideScope providercapacity.OutageScope, claimed providercapacity.Outage) tracker.ProviderOutageMutationResponse
		}{
			{
				name: "report_probe_failure",
				finish: func(mutate func(runnerFixture, providercapacity.OutageScope, tracker.ProviderOutageMutation, int) tracker.ProviderOutageMutationResponse, wideScope providercapacity.OutageScope, claimed providercapacity.Outage) tracker.ProviderOutageMutationResponse {
					return mutate(runnerA1, wideScope, tracker.ProviderOutageMutation{
						Action:        "report",
						CapacityProbe: true,
						Kind:          "http_503",
						Reason:        "wide outage still failing on attempt 2",
						ProbeClaimID:  claimed.ProbeClaimID,
						ProbeIssueID:  claimed.ProbeIssueID,
						ProbeAttempt:  claimed.ProbeAttempts,
					}, http.StatusOK)
				},
			},
			{
				name: "defer_probe",
				finish: func(mutate func(runnerFixture, providercapacity.OutageScope, tracker.ProviderOutageMutation, int) tracker.ProviderOutageMutationResponse, wideScope providercapacity.OutageScope, claimed providercapacity.Outage) tracker.ProviderOutageMutationResponse {
					return mutate(runnerA1, wideScope, tracker.ProviderOutageMutation{
						Action:          "defer_probe",
						ProbeClaimID:    claimed.ProbeClaimID,
						ProbeIssueID:    claimed.ProbeIssueID,
						ProbeAttempt:    claimed.ProbeAttempts,
						LastProbeResult: "failed",
						LastProbeDetail: "wide probe deferred on attempt 2",
					}, http.StatusOK)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				backendID := "overlap-" + tc.name
				wideScope := providercapacity.OutageScope{BackendID: backendID, BackendKind: "codex"}
				narrowScope := providercapacity.OutageScope{BackendID: backendID, BackendKind: "codex", Provider: "openai"}
				mutate := func(runner runnerFixture, scope providercapacity.OutageScope, request tracker.ProviderOutageMutation, status int) tracker.ProviderOutageMutationResponse {
					t.Helper()
					request.Scope = scope
					rec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runner.redemption.Credential, request)
					requireNativeStatus(t, rec, status)
					var response tracker.ProviderOutageMutationResponse
					if status == http.StatusOK {
						decodeHubResponse(t, rec, &response)
					}
					return response
				}
				findOutage := func(runner runnerFixture, target providercapacity.OutageScope) *providercapacity.Outage {
					t.Helper()
					var list tracker.ProviderOutageList
					decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runner.redemption.Credential, nil), &list)
					for i := range list.Items {
						if list.Items[i].Scope == target {
							return &list.Items[i]
						}
					}
					return nil
				}

				initial := mutate(runnerA1, wideScope, tracker.ProviderOutageMutation{
					Action: "report",
					Kind:   "http_503",
					Reason: "backend-wide 503",
				}, http.StatusOK)
				if initial.Outage == nil {
					t.Fatal("initial wide outage was nil")
				}

				setNow(initial.Outage.NextProbeAt)
				claim1 := mutate(runnerA1, wideScope, tracker.ProviderOutageMutation{
					Action:       "claim_probe",
					ProbeIssueID: "wi_wide_attempt_1",
				}, http.StatusOK)
				if claim1.Outage == nil || claim1.Outage.ProbeAttempts != 1 {
					t.Fatalf("claim1 = %+v, want attempt 1", claim1.Outage)
				}
				fail1 := mutate(runnerA1, wideScope, tracker.ProviderOutageMutation{
					Action:        "report",
					CapacityProbe: true,
					Kind:          "http_503",
					Reason:        "wide outage failed attempt 1",
					ProbeClaimID:  claim1.Outage.ProbeClaimID,
					ProbeIssueID:  claim1.Outage.ProbeIssueID,
					ProbeAttempt:  claim1.Outage.ProbeAttempts,
				}, http.StatusOK)
				if fail1.Outage == nil {
					t.Fatal("fail1 outage was nil")
				}

				setNow(fail1.Outage.NextProbeAt)
				claim2 := mutate(runnerA1, wideScope, tracker.ProviderOutageMutation{
					Action:       "claim_probe",
					ProbeIssueID: "wi_wide_attempt_2",
				}, http.StatusOK)
				if claim2.Outage == nil || claim2.Outage.ProbeAttempts != 2 {
					t.Fatalf("claim2 = %+v, want attempt 2", claim2.Outage)
				}

				narrow := mutate(runnerA1, narrowScope, tracker.ProviderOutageMutation{
					Action: "report",
					Kind:   "http_503",
					Reason: "new provider-specific 503 with zero attempts",
				}, http.StatusOK)
				if narrow.Outage == nil || narrow.Outage.ProbeAttempts != 0 {
					t.Fatalf("narrow outage = %+v, want attempt 0", narrow.Outage)
				}

				finishAt := getNow()
				wantNext := finishAt.Add(20 * time.Minute)
				finished := tc.finish(mutate, wideScope, *claim2.Outage)
				if finished.Outage == nil || finished.Outage.Scope != wideScope || finished.Outage.ProbeAttempts != 2 || !finished.Outage.NextProbeAt.Equal(wantNext) {
					t.Fatalf("%s response = %+v, want wide scope attempt 2 NextProbeAt=%s (20m)", tc.name, finished.Outage, wantNext)
				}

				setNow(finishAt.Add(10 * time.Minute))
				atMin10 := findOutage(runnerA2, wideScope)
				if atMin10 == nil || atMin10.ProbeEligible || atMin10.ProbeDueReason != "waiting_for_next_probe" || !atMin10.NextProbeAt.Equal(wantNext) || atMin10.ProbeAttempts != 2 {
					t.Fatalf("replacement runner at minute 10 = %+v, want held until %s", atMin10, wantNext)
				}

				setNow(wantNext)
				atMin20 := findOutage(runnerA2, wideScope)
				if atMin20 == nil || !atMin20.ProbeEligible || atMin20.ProbeDueReason != "next_probe_due" || !atMin20.NextProbeAt.Equal(wantNext) {
					t.Fatalf("replacement runner at minute 20 = %+v, want eligible at %s", atMin20, wantNext)
				}

				mutate(runnerA1, wideScope, tracker.ProviderOutageMutation{Action: "clear", ScopeFilter: backendID}, http.StatusOK)
			})
		}
	})

	t.Run("multibyte outage reason spanning clamp boundary persists valid utf8", func(t *testing.T) {
		scope := providercapacity.OutageScope{BackendID: "utf8-clamp-backend", BackendKind: "codex", Provider: "openai"}
		prefix := strings.Repeat("a", 1022)
		multibyteReason := prefix + "—upstream-gateway-timeout"
		rec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action: "report",
			Scope:  scope,
			Kind:   "http_503",
			Reason: multibyteReason,
		})
		requireNativeStatus(t, rec, http.StatusOK)
		var resp tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, rec, &resp)
		if resp.Outage == nil || !utf8.ValidString(resp.Outage.Reason) || len(resp.Outage.Reason) > 1024 || resp.Outage.Reason != prefix {
			t.Fatalf("report response = %+v, want valid UTF-8 clamped reason %q (len=%d)", resp.Outage, prefix, len(prefix))
		}

		var replacement tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &replacement)
		var found *providercapacity.Outage
		for i := range replacement.Items {
			if replacement.Items[i].Scope == scope {
				found = &replacement.Items[i]
				break
			}
		}
		if found == nil || !utf8.ValidString(found.Reason) || found.Reason != prefix {
			t.Fatalf("replacement read after multibyte reason = %+v, want persisted reason %q", found, prefix)
		}
		clearRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:      "clear",
			ScopeFilter: scope.BackendID,
		})
		requireNativeStatus(t, clearRec, http.StatusOK)
	})

	t.Run("concurrent lease release leaves no active probe owned by released lease", func(t *testing.T) {
		raceScope := providercapacity.OutageScope{BackendID: "probe-release-race-backend", BackendKind: "codex", Provider: "openai"}
		raceIssue := tenantA.create(t, "tenant-a-probe-release-race")

		reportRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
			Action:    "report",
			Scope:     raceScope,
			Kind:      "http_503",
			ErrorType: "provider_outage",
			Reason:    "race test outage",
		})
		requireNativeStatus(t, reportRec, http.StatusOK)
		var reported tracker.ProviderOutageMutationResponse
		decodeHubResponse(t, reportRec, &reported)
		if reported.Outage == nil || reported.Outage.NextProbeAt.IsZero() {
			t.Fatalf("reported race outage missing NextProbeAt: %+v", reported)
		}

		setNow(reported.Outage.NextProbeAt)
		publishAll()

		claimRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/claims", runnerA1.redemption.Credential, tracker.NativeClaim{
			PolicyID:      hubTestPolicy().ID,
			WorkItemID:    raceIssue.WorkItemID,
			MachineID:     runnerA1.binding.MachineID,
			SessionID:     "probe-release-race-session",
			TTLSeconds:    300,
			ProtocolMajor: 2,
			Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
			ProviderCandidates: []tracker.NativeCapacityCandidate{{
				WorkItemID:  raceIssue.WorkItemID,
				Revision:    raceIssue.Revision,
				Requirement: providercapacity.Requirement{Role: "implement", Backend: "claude_code", Model: "claude-model"},
			}},
		})
		requireNativeStatus(t, claimRec, http.StatusOK)
		var raceLease tracker.NativeLease
		decodeHubResponse(t, claimRec, &raceLease)

		race := &probeClaimReleaseRaceRepository{
			Repository:  tenantA.service.config.TenantRepository,
			targetScope: raceScope,
			beforeClaim: make(chan struct{}),
			resume:      make(chan struct{}),
		}
		raceService := cloneServiceWithTenantRepository(t, tenantA.service, race)
		admin := hostedPostgresAdmin(t, tenantA.service)

		var resumeOnce sync.Once
		resumeClaim := func() { resumeOnce.Do(func() { close(race.resume) }) }

		claimDone := make(chan struct{})
		releaseDone := make(chan struct{})
		claimResp := make(chan *httptest.ResponseRecorder, 1)
		releaseErr := make(chan error, 1)
		releaseStarted := false
		defer func() {
			resumeClaim()
			<-claimDone
			if releaseStarted {
				<-releaseDone
			}
			clearRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
				Action:      "clear",
				ScopeFilter: raceScope.BackendID,
			})
			if clearRec.Code != http.StatusOK {
				t.Errorf("clear race outage status = %d, want 200", clearRec.Code)
			}
		}()

		go func() {
			defer close(claimDone)
			claimResp <- performHubAPIRequest(t, raceService, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
				Action:       "claim_probe",
				Scope:        raceScope,
				ProbeIssueID: string(raceIssue.WorkItemID),
				LeaseID:      raceLease.ID,
				FencingToken: int64(raceLease.FencingToken),
			})
		}()

		select {
		case <-race.beforeClaim:
		case rec := <-claimResp:
			t.Fatalf("claim_probe finished before probe write barrier: status=%d body=%s", rec.Code, rec.Body.String())
		}

		releaseStarted = true
		go func() {
			defer close(releaseDone)
			releaseErr <- tenantA.service.config.TenantRepository.WriteTenant(t.Context(), tenantA.project.OrganizationID, corestore.Background, func(w tenantstore.Writer) error {
				_, err := w.Release(t.Context(), leasestore.Fence{LeaseID: string(raceLease.ID), FencingToken: int64(raceLease.FencingToken)}, "cancelled")
				return err
			})
		}()

		releaseCompletedEarly := false
		testenv.WaitUntil(t, testenv.WaitContext(t, t.Context()), func() error {
			select {
			case <-releaseDone:
				releaseCompletedEarly = true
				return nil
			default:
			}
			var waiting bool
			if err := admin.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND wait_event_type='Lock' AND query LIKE '%MutateLeaseCommand%')`).Scan(&waiting); err != nil {
				return err
			}
			if !waiting {
				return fmt.Errorf("release has not reached the lease lock")
			}
			return nil
		})

		resumeClaim()
		cRec := <-claimResp
		if err := <-releaseErr; err != nil {
			t.Fatalf("concurrent lease release failed: %v", err)
		}
		if cRec.Code != http.StatusOK && cRec.Code != http.StatusConflict {
			t.Fatalf("claim_probe status = %d, want 200 or 409: %s", cRec.Code, cRec.Body.String())
		}
		if releaseCompletedEarly {
			t.Errorf("lease release committed before claim_probe released its lease lock")
		}

		var after tracker.ProviderOutageList
		decodeHubResponse(t, performHubAPIRequest(t, tenantA.service, http.MethodGet, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, nil), &after)
		var found *providercapacity.Outage
		for i := range after.Items {
			if after.Items[i].Scope == raceScope {
				found = &after.Items[i]
				break
			}
		}
		if found == nil {
			t.Fatalf("race outage missing after release: %+v", after.Items)
		}
		if found.ProbeLeaseID == string(raceLease.ID) || found.ProbeDueReason == "probe_claimed" || !found.ProbeEligible {
			t.Fatalf("completed release left active probe owned by released lease: %+v", found)
		}
	})

}

func TestProviderOutagePrecedenceMatchesHubClaimDecisionPostgres(t *testing.T) {
	t.Parallel()

	baseTime := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	tenant := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return baseTime }})
	if err := tenant.service.stopGitHubWebhookMaintenance(); err != nil {
		t.Fatal(err)
	}
	approveHubTestPolicy(t, tenant.service, tenant.base+"/policy", hubTestPolicy())

	runnerSpecific := prepareRunner(t, tenant, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	runnerSpecific.enroll(t)
	runnerSpecific.reportCapacity(t)
	specificReport := providercapacity.Report{
		Provider:      "openai",
		Backend:       "codex",
		AccountAlias:  "local-openai",
		Models:        []string{"test-model"},
		MaxConcurrent: 4,
		Availability:  "available",
		ObservedAt:    baseTime,
	}
	publishCapacity(t, tenant, runnerSpecific, specificReport)

	runnerOtherProvider := prepareRunner(t, tenant, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	runnerOtherProvider.enroll(t)
	runnerOtherProvider.reportCapacity(t)
	otherProviderReport := providercapacity.Report{
		Provider:      "azure",
		Backend:       "codex",
		AccountAlias:  "local-azure",
		Models:        []string{"test-model"},
		MaxConcurrent: 4,
		Availability:  "available",
		ObservedAt:    baseTime,
	}
	publishCapacity(t, tenant, runnerOtherProvider, otherProviderReport)

	wideScope := providercapacity.OutageScope{BackendID: "codex", BackendKind: "codex"}
	specificScope := providercapacity.OutageScope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}

	seedOutages := func(t *testing.T, wideNextProbe, specificNextProbe time.Time) {
		t.Helper()
		if err := tenant.service.config.TenantRepository.WriteTenant(t.Context(), tenant.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			for _, outage := range []providercapacity.Outage{
				{
					Scope:          wideScope,
					Kind:           "http_503",
					Reason:         "wide outage",
					DetectedAt:     baseTime.Add(-time.Minute),
					LastObservedAt: baseTime.Add(-time.Minute),
					ResumeAt:       wideNextProbe,
					NextProbeAt:    wideNextProbe,
					UpdatedAt:      baseTime.Add(-time.Minute),
				},
				{
					Scope:          specificScope,
					Kind:           "http_503",
					Reason:         "specific outage",
					DetectedAt:     baseTime.Add(-time.Minute),
					LastObservedAt: baseTime.Add(-time.Minute),
					ResumeAt:       specificNextProbe,
					NextProbeAt:    specificNextProbe,
					UpdatedAt:      baseTime.Add(-time.Minute),
				},
			} {
				if _, err := w.UpsertProviderOutage(t.Context(), outage); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed provider outages: %v", err)
		}
	}

	cases := []struct {
		name              string
		runner            runnerFixture
		report            providercapacity.Report
		wideNextProbe     time.Time
		specificNextProbe time.Time
		wantScope         providercapacity.OutageScope
		wantEligible      bool
		wantDueReason     string
		wantClaimStatus   int
	}{
		{
			name:              "advertised_provider_specific_due_beats_waiting_wide",
			runner:            runnerSpecific,
			report:            specificReport,
			wideNextProbe:     baseTime.Add(5 * time.Minute),
			specificNextProbe: baseTime,
			wantScope:         specificScope,
			wantEligible:      true,
			wantDueReason:     "next_probe_due",
			wantClaimStatus:   http.StatusOK,
		},
		{
			name:              "advertised_provider_specific_waiting_beats_due_wide",
			runner:            runnerSpecific,
			report:            specificReport,
			wideNextProbe:     baseTime,
			specificNextProbe: baseTime.Add(5 * time.Minute),
			wantScope:         specificScope,
			wantEligible:      false,
			wantDueReason:     "waiting_for_next_probe",
			wantClaimStatus:   http.StatusConflict,
		},
		{
			name:              "other_advertised_provider_wide_waiting_beats_due_specific",
			runner:            runnerOtherProvider,
			report:            otherProviderReport,
			wideNextProbe:     baseTime.Add(5 * time.Minute),
			specificNextProbe: baseTime,
			wantScope:         wideScope,
			wantEligible:      false,
			wantDueReason:     "waiting_for_next_probe",
			wantClaimStatus:   http.StatusConflict,
		},
		{
			name:              "other_advertised_provider_wide_due_beats_waiting_specific",
			runner:            runnerOtherProvider,
			report:            otherProviderReport,
			wideNextProbe:     baseTime,
			specificNextProbe: baseTime.Add(5 * time.Minute),
			wantScope:         wideScope,
			wantEligible:      true,
			wantDueReason:     "next_probe_due",
			wantClaimStatus:   http.StatusOK,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seedOutages(t, tc.wideNextProbe, tc.specificNextProbe)

			var listed tracker.ProviderOutageList
			decodeHubResponse(t, performHubAPIRequest(t, tenant.service, http.MethodGet, tenant.base+"/provider-outages", tc.runner.redemption.Credential, nil), &listed)
			selected, matched := providercapacity.SelectMatchingOutageForReport(listed.Items, tc.report)
			if !matched {
				t.Fatalf("SelectMatchingOutageForReport(%+v) matched=false", tc.report)
			}
			if selected.Scope != tc.wantScope {
				t.Fatalf("selected scope = %+v, want %+v", selected.Scope, tc.wantScope)
			}
			if selected.ProbeEligible != tc.wantEligible || selected.ProbeDueReason != tc.wantDueReason {
				t.Fatalf("selected probe decision = (eligible=%t, reason=%q), want (eligible=%t, reason=%q)",
					selected.ProbeEligible, selected.ProbeDueReason, tc.wantEligible, tc.wantDueReason)
			}

			issue := tenant.create(t, "precedence-"+tc.name)
			claimRec := performHubAPIRequest(t, tenant.service, http.MethodPost, tenant.base+"/claims", tc.runner.redemption.Credential, tracker.NativeClaim{
				PolicyID:      hubTestPolicy().ID,
				WorkItemID:    issue.WorkItemID,
				MachineID:     tc.runner.binding.MachineID,
				SessionID:     "sess-" + tc.name,
				TTLSeconds:    90,
				ProtocolMajor: 2,
				Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
				ProviderCandidates: []tracker.NativeCapacityCandidate{{
					WorkItemID:  issue.WorkItemID,
					Revision:    issue.Revision,
					Requirement: providercapacity.Requirement{Role: "implement", Backend: "codex", Model: "test-model"},
				}},
			})
			if claimRec.Code != tc.wantClaimStatus {
				t.Fatalf("Hub claim status = %d, want %d (body=%s)", claimRec.Code, tc.wantClaimStatus, claimRec.Body.String())
			}
			if tc.wantClaimStatus == http.StatusOK {
				var claimed tracker.NativeLease
				decodeHubResponse(t, claimRec, &claimed)
				if claimed.ProviderReservation == nil || claimed.ProviderReservation.Reason != selected.ProbeExplanation {
					t.Fatalf("Hub claim reservation = %+v, want reason %q", claimed.ProviderReservation, selected.ProbeExplanation)
				}
				if claimed.CapacityProbe == nil || claimed.CapacityProbe.Scope != tc.wantScope {
					t.Fatalf("Hub claim capacity_probe = %+v, want scope %+v", claimed.CapacityProbe, tc.wantScope)
				}
				if err := tenant.service.config.TenantRepository.WriteTenant(t.Context(), tenant.project.OrganizationID, corestore.Background, func(w tenantstore.Writer) error {
					_, err := w.Release(t.Context(), leasestore.Fence{LeaseID: string(claimed.ID), FencingToken: int64(claimed.FencingToken)}, "test_cleanup")
					return err
				}); err != nil {
					t.Fatalf("release claim lease: %v", err)
				}
				return
			}
			if !strings.Contains(claimRec.Body.String(), selected.ProbeExplanation) {
				t.Fatalf("Hub 409 body = %q, want selected explanation %q", claimRec.Body.String(), selected.ProbeExplanation)
			}
		})
	}
}
