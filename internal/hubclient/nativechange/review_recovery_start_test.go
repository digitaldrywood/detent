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
	"github.com/digitaldrywood/detent/internal/hubclient/internal/testsupport"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/orchestrator"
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
