package hubserver

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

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

	// Runner A2 recovers the outage with its claimed probe ownership; both runners see it cleared.
	recoverRec := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA2.redemption.Credential, tracker.ProviderOutageMutation{
		Action:        "recover",
		Scope:         codexScope,
		CapacityProbe: true,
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
		Kind:      "http_503",
		ErrorType: "provider_outage",
		Reason:    "backend-wide codex outage",
	})
	requireNativeStatus(t, wideReport, http.StatusOK)
	specificReport := performHubAPIRequest(t, tenantA.service, http.MethodPost, tenantA.base+"/provider-outages", runnerA1.redemption.Credential, tracker.ProviderOutageMutation{
		Action:    "report",
		Scope:     codexScope,
		Kind:      "http_503",
		ErrorType: "provider_outage",
		Reason:    "provider-specific openai outage",
	})
	requireNativeStatus(t, specificReport, http.StatusOK)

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
}
