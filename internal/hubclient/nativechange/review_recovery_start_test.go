package nativechange

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/testsupport"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestNativePostImplementReservedStartAndReworkTransfer(t *testing.T) {
	t.Parallel()

	auditReq := providercapacity.Requirement{Role: runner.RoleSecurityAudit, Backend: "codex", Model: "codex-audit"}
	codeReq := providercapacity.Requirement{Role: runner.RoleCode, Backend: "antigravity", Model: "agy-code"}
	newReports := func(agyReady bool) []providercapacity.Report {
		observedAt := time.Now().UTC()
		reports := []providercapacity.Report{{
			Provider:           "openai",
			Backend:            "codex",
			AccountAlias:       "acct-codex",
			SharedAccountAlias: "team-codex",
			Models:             []string{"codex-audit"},
			MaxConcurrent:      2,
			Availability:       "available",
			ObservedAt:         observedAt,
		}}
		if agyReady {
			reports = append(reports, providercapacity.Report{
				Provider:           "google",
				Backend:            "antigravity",
				AccountAlias:       "acct-agy",
				SharedAccountAlias: "team-agy",
				Models:             []string{"agy-code"},
				MaxConcurrent:      2,
				Availability:       "available",
				ObservedAt:         observedAt,
			})
		}
		return reports
	}

	for _, tc := range []struct {
		name      string
		bootstrap bool
		agyReady  bool
	}{
		{name: "direct_start_and_refused_transfer", bootstrap: false, agyReady: false},
		{name: "direct_start_and_accepted_transfer", bootstrap: false, agyReady: true},
		{name: "worker_bootstrap_and_refused_transfer", bootstrap: true, agyReady: false},
		{name: "worker_bootstrap_and_accepted_transfer", bootstrap: true, agyReady: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newNativeChangeHub(t, true)
			fixtureClient(h.admin.Transport()).baseURL.Scheme = "https"
			identityPath := filepath.Join(t.TempDir(), "private", "identity.json")
			file, err := runnerauth.Initialize(identityPath, "https://native-hub.test")
			if err != nil {
				t.Fatal(err)
			}
			enrollment, err := h.admin.Transport().CreateRunnerEnrollment(t.Context(), h.organization, runnerauth.EnrollmentRequest{
				Binding:    file.Identity.Binding,
				ProjectIDs: []tracker.ProjectID{h.project},
				Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events},
				TTLSeconds: 60,
			})
			if err != nil {
				t.Fatal(err)
			}
			machine := Machine{
				BackendIsolation: isolation.Report{
					"codex":       {isolation.Sandbox, isolation.NativeTrusted},
					"antigravity": {isolation.Sandbox, isolation.NativeTrusted},
				},
				ID:          file.Identity.MachineID,
				Hostname:    "example",
				DisplayName: "Review runner",
				Capacity:    2,
				Version:     "test",
			}
			var identity runnerauth.Identity
			if err := fixtureRunnerRequest(t, h.admin.Transport(), enrollment.Token, http.MethodPost, "/api/v2/organizations/"+string(h.organization)+"/runner-enrollments/redeem", runnerauth.Redemption{
				BackendIsolation: machine.BackendIsolation,
				Binding:          file.Identity.Binding,
				Credential:       file.Credential,
				Hostname:         machine.Hostname,
				DisplayName:      machine.DisplayName,
				Capacity:         machine.Capacity,
				Version:          machine.Version,
			}, &identity); err != nil {
				t.Fatal(err)
			}
			testsupport.NativeChangeWrite(t, h.config, func(w tenantstore.Writer) error {
				return w.UpdateRunnerCapacityConfig(t.Context(), identity.RunnerID, runnerauth.CapacityConfig{
					Revision:     strings.Repeat("a", 64),
					LocalLimit:   2,
					ClientLimit:  2,
					RuntimeLimit: 2,
					ObservedAt:   time.Now().UTC(),
				})
			})
			file.Identity = identity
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
			var agyReady atomic.Bool
			agyReady.Store(tc.agyReady)
			h.scheduler, err = newTestScheduler(client, SchedulerConfig{
				OrganizationID:    h.organization,
				NativeProjects:    map[string]tracker.ProjectID{"local": h.project},
				Machine:           machine,
				HeartbeatInterval: time.Second,
				LeaseTTL:          90 * time.Second,
				ProviderReports: func(context.Context) ([]providercapacity.Report, error) {
					return newReports(agyReady.Load()), nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			issue := h.createInProgress(t, tc.name)
			request := orchestrator.SchedulingRequest{
				Policy:         h.descriptor,
				ProjectID:      "local",
				WorkflowStates: []string{"In Progress"},
				ProviderRequirement: func(context.Context, connector.Issue, []providercapacity.Report) (providercapacity.Requirement, error) {
					return auditReq, nil
				},
			}
			candidates, err := h.scheduler.FetchCandidateIssues(t.Context(), request)
			if err != nil || len(candidates) != 1 || candidates[0].ID != issue.ID {
				t.Fatalf("FetchCandidateIssues = (%v, %v), want [%s]", candidates, err, issue.ID)
			}
			if _, err := h.scheduler.AdoptClaim(t.Context(), candidates[0], time.Now().UTC()); err != nil {
				t.Fatalf("AdoptClaim = %v", err)
			}
			execution := h.scheduler.RunExecution(issue.ID).(*nativeExecution)

			if tc.bootstrap {
				observedAt := time.Now().UTC().Truncate(time.Microsecond)
				ok, err := execution.RegisterAttemptWorker(t.Context(), tracker.NativeAttemptWorker{PID: 4242, PGID: 4242, StartedAt: observedAt, StartKey: "wk-1"}, tracker.NativeRuntimeObservation{Phase: "implementation", HeartbeatAt: observedAt})
				if err != nil || !ok {
					t.Fatalf("RegisterAttemptWorker = (%t, %v), want (true, nil)", ok, err)
				}
			}
			auditIdentity := tracker.NativeExecutionIdentity{Role: auditReq.Role, Backend: auditReq.Backend, Model: auditReq.Model}
			if err := execution.Start(t.Context(), auditIdentity); err != nil {
				t.Fatalf("Start(audit reservation) = %v", err)
			}
			driftIdentity := auditIdentity
			driftIdentity.ReasoningEffort = "high"
			if err := execution.Start(t.Context(), driftIdentity); err == nil || !strings.Contains(err.Error(), "native execution identity changed during an attempt") {
				t.Fatalf("Start(same-role drift) = %v, want identity changed error", err)
			}
			if !tc.agyReady {
				if err := execution.SetPhaseProvider(t.Context(), codeReq); !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
					t.Fatalf("SetPhaseProvider(unavailable code) = %v, want ErrExecutionAuthorityUnavailable", err)
				}
				return
			}
			if err := execution.SetPhaseProvider(t.Context(), codeReq); err != nil {
				t.Fatalf("SetPhaseProvider(available code) = %v", err)
			}
			if permit := execution.ProviderCapacity(); permit == nil || permit.Requirement != codeReq {
				t.Fatalf("ProviderCapacity after transfer = %+v, want %+v", permit, codeReq)
			}
			codeIdentity := tracker.NativeExecutionIdentity{Role: codeReq.Role, Backend: codeReq.Backend, Model: codeReq.Model, ReasoningEffort: "high"}
			if err := execution.Start(t.Context(), codeIdentity); err != nil {
				t.Fatalf("Start(retry after audit->code transfer) = %v", err)
			}
			if err := execution.Start(t.Context(), codeIdentity); err != nil {
				t.Fatalf("Start(identical replay after audit->code transfer) = %v", err)
			}
			postTransferDrift := codeIdentity
			postTransferDrift.ReasoningEffort = "low"
			if err := execution.Start(t.Context(), postTransferDrift); err == nil || !strings.Contains(err.Error(), "native execution identity changed during an attempt") {
				t.Fatalf("Start(post-transfer same-role drift) = %v, want identity changed error", err)
			}
			if execution.data.Identity == nil || *execution.data.Identity != auditIdentity {
				t.Fatalf("sequence-1 identity = %+v, want %+v", execution.data.Identity, auditIdentity)
			}
			wrongModelIdentity := tracker.NativeExecutionIdentity{Role: codeReq.Role, Backend: codeReq.Backend, Model: "wrong-code-model"}
			if err := execution.Start(t.Context(), wrongModelIdentity); err == nil {
				t.Fatal("Start(wrong model after audit->code transfer) = nil, want error")
			}
			replayed, err := execution.claim.source.NativeClient().SetLeaseProviderPhase(t.Context(), execution.claim.lease, 90, tracker.NativeProviderPhaseMutation{
				Expected:    auditReq,
				Requirement: codeReq,
				Sequence:    execution.data.Sequence,
			})
			if err != nil {
				t.Fatalf("SetLeaseProviderPhase(replay audit->code) = %v", err)
			}
			if replayed.ProviderReservation == nil || replayed.ProviderReservation.Requirement != codeReq {
				t.Fatalf("replayed ProviderReservation = %+v, want %+v", replayed.ProviderReservation, codeReq)
			}
			var policyErr *APIError
			if _, err := execution.claim.source.NativeClient().SetLeaseProviderPhase(t.Context(), execution.claim.lease, 90, tracker.NativeProviderPhaseMutation{
				Expected:    codeReq,
				Requirement: providercapacity.Requirement{},
				Sequence:    execution.data.Sequence,
			}); !errors.As(err, &policyErr) || policyErr.Code != "policy_mismatch" {
				t.Fatalf("SetLeaseProviderPhase(empty release on non-planning project) = %v, want policy_mismatch", err)
			}
			renewed, err := execution.claim.source.NativeClient().Renew(t.Context(), execution.claim.lease, 90)
			if err != nil {
				t.Fatalf("Renew after refused empty release = %v", err)
			}
			if renewed.ProviderReservation == nil || renewed.ProviderReservation.Requirement != codeReq {
				t.Fatalf("live code reservation changed after refused empty release: %+v", renewed.ProviderReservation)
			}
		})
	}
}

func TestNativePostImplementReservedResumeSettlesAndReviews(t *testing.T) {
	t.Parallel()

	const completeBody = "```detent-status\nschema: 1\nstatus: complete\nfinal_summary: Implemented change.\nblockers: []\nhuman_action: null\n```"

	for _, tc := range []struct {
		name      string
		role      string
		emptyDiff bool
	}{
		{name: "security_audit", role: runner.RoleSecurityAudit},
		{name: "review", role: runner.RoleReview},
		{name: "validator", role: runner.RoleValidator},
		{name: "security_audit_same_head_empty_diff", role: runner.RoleSecurityAudit, emptyDiff: true},
		{name: "review_same_head_empty_diff", role: runner.RoleReview, emptyDiff: true},
		{name: "validator_same_head_empty_diff", role: runner.RoleValidator, emptyDiff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newNativeChangeHub(t, true)
			prevPolicyID := h.descriptor.ID
			desc := h.descriptor
			desc.Gates.AutomatedReview = gate.AutomatedReviewRequired
			desc.Gates.SecurityAudit = true
			desc.Gates.Validator = true
			desc.ID = ""
			desc = desc.WithID()
			h.descriptor = desc
			if _, err := h.admin.ApproveProjectPolicy(t.Context(), policy.Change{ExpectedID: prevPolicyID, Policy: desc}); err != nil {
				t.Fatalf("ApproveProjectPolicy = %v", err)
			}

			issue := h.createInProgress(t, "Post-implement resume "+tc.name)
			item := tracker.NativeWorkItemID(issue.ID)
			head := nativeChangeFixtureHead("c")

			h.claim(t, issue.ID)
			first := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
			first.SetRepository(nativeChangeRepository)
			sourceCapture := func(ctx context.Context, base, sha string) (tracker.ChangeSourceCapture, error) {
				capture := nativeChangeSourceFixture(ctx, t, base, sha)
				capture.Patch = "diff --git a/README.md b/README.md\n+change\n"
				return capture, nil
			}
			first.SetChangeSource(sourceCapture)
			if err := first.Start(t.Context(), tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
				t.Fatalf("first.Start = %v", err)
			}
			cp := tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: head, ExternalEffect: "none", EffectState: "none"}
			first.SetDiffSource(nativeChangeDiff(head, "README.md"))
			if err := first.Checkpoint(t.Context(), cp); err != nil {
				t.Fatalf("first.Checkpoint = %v", err)
			}
			if err := first.PrepareFinish(t.Context(), "succeeded", completeBody, nil); err != nil {
				t.Fatalf("first.PrepareFinish = %v", err)
			}
			if first.change == nil || first.change.ChangeID == "" || first.change.VersionID == "" {
				t.Fatalf("first.change = %+v, want published change and version", first.change)
			}
			changeID, versionID := first.change.ChangeID, first.change.VersionID
			if err := first.Finish(t.Context(), "succeeded"); err != nil {
				t.Fatalf("first.Finish = %v", err)
			}
			if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
				t.Fatalf("ReleaseClaim = %v", err)
			}

			h.claim(t, issue.ID)
			resumed := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
			resumed.SetRepository(nativeChangeRepository)
			resumed.SetChangeSource(sourceCapture)
			if err := resumed.Start(t.Context(), tracker.NativeExecutionIdentity{Role: tc.role, Backend: "codex", Model: "test"}); err != nil {
				t.Fatalf("resumed.Start(%s) = %v", tc.role, err)
			}
			if tc.emptyDiff {
				resumed.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) {
					return tracker.AttemptDiffRequest{BaseSHA: head, HeadSHA: head, CommitBound: true}, true
				})
			} else {
				resumed.SetDiffSource(nativeChangeDiff(head, "README.md"))
			}
			if err := resumed.Checkpoint(t.Context(), cp); err != nil {
				t.Fatalf("resumed.Checkpoint = %v", err)
			}
			if err := resumed.PrepareFinish(t.Context(), "succeeded", completeBody, nil); err != nil {
				t.Fatalf("resumed.PrepareFinish = %v", err)
			}
			if resumed.change == nil || resumed.change.ChangeID != changeID || resumed.change.VersionID != versionID {
				t.Fatalf("resumed.change = %+v, want change=%s version=%s", resumed.change, changeID, versionID)
			}
			var got runner.NativeValidation
			var err error
			switch tc.role {
			case runner.RoleSecurityAudit:
				got, err = resumed.SecurityAuditVersion(t.Context())
			case runner.RoleReview:
				got, err = resumed.ReviewVersion(t.Context())
			case runner.RoleValidator:
				got, err = resumed.ValidatorVersion(t.Context())
			}
			if err != nil {
				t.Fatalf("%s version = %v", tc.role, err)
			}
			if got.Version == nil || got.Version.ID != versionID {
				t.Fatalf("%s version = %+v, want version %s", tc.role, got.Version, versionID)
			}
			if err := resumed.PrepareReview(t.Context(), tracker.NativeChangeReference{ChangeID: changeID, VersionID: versionID, HeadSHA: head}); err != nil {
				t.Fatalf("resumed.PrepareReview = %v", err)
			}
			if err := resumed.Finish(t.Context(), "succeeded"); err != nil {
				t.Fatalf("resumed.Finish = %v", err)
			}
			detail, err := h.admin.RuntimeChange(t.Context(), item, changeID)
			if err != nil {
				t.Fatalf("RuntimeChange = %v", err)
			}
			if len(detail.Versions) != 1 || detail.Change.CurrentVersion != versionID {
				t.Fatalf("versions = %d current=%s, want 1 version (%s)", len(detail.Versions), detail.Change.CurrentVersion, versionID)
			}
		})
	}
}
