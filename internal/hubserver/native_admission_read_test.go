package hubserver

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/explain"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/issuecontract"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestNativeAdmissionExplanation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name               string
		label              string
		body               string
		contract           string
		contractReason     string
		noRunner           bool
		reason             string
		dependency         bool
		extraDependencies  int
		ignoreDependencies bool
		privateDependency  bool
		intake             bool
		context            bool
		heartbeat          bool
		another            bool
		observation        string
		policy             string
		provider           string
		stale              bool
		oldVersion         bool
		outcome            string
		code               string
		unavailable        string
		authority          string
		status             int
		nondispatchable    bool
		terminal           bool
	}{
		{name: "workflow state exclusion is actionable", heartbeat: true, nondispatchable: true, outcome: "skipped", code: "inactive_state", reason: "Native workflow state Todo is not dispatchable"},
		{name: "terminal workflow state exclusion is actionable", heartbeat: true, terminal: true, outcome: "skipped", code: "inactive_state", reason: "Native workflow state Todo is terminal"},
		{name: "stored observation cannot survive revoked credential", heartbeat: true, authority: "revoked", status: http.StatusUnauthorized},
		{name: "stored observation cannot survive removed grant", heartbeat: true, authority: "grant", status: http.StatusNotFound},
		{name: "another runner can admit after first runner selector refusal", heartbeat: true, another: true, label: "excluded", outcome: "skipped", code: "no_claimable_work"},
		{name: "hosted heartbeat selector refusal", heartbeat: true, label: "excluded", outcome: "skipped", code: "no_claimable_work"},
		{name: "hosted heartbeat admissible", heartbeat: true, outcome: "ready"},
		{name: "missing issue contract remains claimable", heartbeat: true, contract: "missing", outcome: "ready"},
		{name: "unconfirmed issue contract remains claimable", heartbeat: true, contract: "unconfirmed", outcome: "ready"},
		{name: "no dispatch marker refuses", heartbeat: true, body: "<!-- detent:no-dispatch -->", outcome: "skipped", code: "no_claimable_work", reason: "The issue contains detent:no-dispatch; remove the marker to permit dispatch"},
		{name: "exempt issue contract stays eligible", heartbeat: true, contract: "exempt", outcome: "ready"},
		{name: "unrelated heartbeat cannot freshen selectors", heartbeat: true, observation: "stale", outcome: "unknown", unavailable: "runner_specific_candidate_selection"},
		{name: "routing change cannot restamp selector revision", heartbeat: true, observation: "revision", outcome: "unknown", unavailable: "runner_specific_candidate_selection"},
		{name: "stored old policy remains eligible", heartbeat: true, observation: "policy", outcome: "ready"},
		{name: "future selector observation is unknown", heartbeat: true, observation: "future", outcome: "unknown", unavailable: "runner_specific_candidate_selection"},
		{name: "another project observation is not inherited", heartbeat: true, observation: "project", outcome: "unknown", unavailable: "runner_specific_candidate_selection"},
		{name: "known native label refusal", label: "excluded", context: true, outcome: "skipped", code: "no_claimable_work"},
		{name: "admissible native item", label: "ordinary", context: true, outcome: "ready"},
		{name: "ordinary label alone proves no refusal", label: "ordinary", outcome: "unknown", unavailable: "runner_specific_candidate_selection"},
		{name: "human owned label refuses before missing provider requirement", label: "human-owned", heartbeat: true, provider: "unknown", outcome: "skipped", code: "inactive_state"},
		{name: "hosted unfinished dependency refuses", heartbeat: true, dependency: true, outcome: "skipped", code: "no_claimable_work"},
		{name: "multiple unfinished dependencies retain evidence", heartbeat: true, dependency: true, extraDependencies: 1, outcome: "skipped", code: "no_claimable_work"},
		{name: "dependency evidence remains bounded", heartbeat: true, dependency: true, extraDependencies: 100, outcome: "skipped", code: "no_claimable_work", unavailable: "unresolved_dependencies"},
		{name: "dependency and intake retain unknown other exclusions", heartbeat: true, dependency: true, intake: true, outcome: "skipped", code: "no_claimable_work"},
		{name: "optional unfinished dependency permits candidate", heartbeat: true, dependency: true, ignoreDependencies: true, outcome: "ready"},
		{name: "optional dependency cannot explain intake refusal", heartbeat: true, dependency: true, ignoreDependencies: true, intake: true, outcome: "skipped", code: "no_claimable_work", unavailable: "native_candidate_exclusion"},
		{name: "private dependency retains generic refusal", heartbeat: true, dependency: true, privateDependency: true, outcome: "skipped", code: "no_claimable_work", unavailable: "native_candidate_exclusion"},
		{name: "typed human task refuses without label or selectors", body: "```detent-human\nschema: 1\nkey: operator-task\naction: Record measured costs\nowner: operator\ncompletion_criteria: Provide measurement evidence\napproval_constraint: No purchases authorized\n```", outcome: "skipped", code: "inactive_state"},
		{name: "tracking epic refuses", label: "epic", context: true, outcome: "skipped", code: "inactive_state"},
		{name: "approved runner selector refusal", policy: "wrong-runner", outcome: "skipped", code: "selector_no_match"},
		{name: "stale runner policy remains eligible", context: true, policy: "stale", outcome: "ready"},
		{name: "unknown provider allows concurrency but needs model context", context: true, provider: "unknown", outcome: "unknown", unavailable: "provider_candidate_requirement"},
		{name: "stale provider exhaustion is unknown", context: true, provider: "stale", outcome: "unknown", unavailable: "provider_candidate_requirement"},
		{name: "exhausted provider does not gate admission", context: true, provider: "exhausted", outcome: "unknown", unavailable: "provider_candidate_requirement"},
		{name: "stale heartbeat refuses", context: true, stale: true, outcome: "skipped", code: "runner_offline"},
		{name: "old runner version refuses", context: true, oldVersion: true, outcome: "skipped", code: "unavailable"},
		{name: "removed runner project grant", context: true, authority: "grant", status: http.StatusNotFound},
		{name: "revoked runner credential", context: true, authority: "revoked", status: http.StatusUnauthorized},
		{name: "operator cannot assert runner selectors", context: true, authority: "operator", status: http.StatusUnprocessableEntity},
		{name: "bounded selector context", context: true, authority: "oversized", status: http.StatusUnprocessableEntity},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			now := time.Now().UTC().Truncate(time.Microsecond)
			f := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				project, err := w.ProjectRecord(t.Context(), f.project.ID)
				if err != nil {
					return err
				}
				project.Core.RequireDependencies = true
				_, err = w.UpdateProjectRecord(t.Context(), project)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			r := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
			var other runnerFixture
			if test.another {
				other = prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
				if other.binding.RunnerID < r.binding.RunnerID {
					r, other = other, r
				}
			}
			if !test.noRunner {
				r.enroll(t)
			}
			issue := f.create(t, "native candidate")
			var blockers []tracker.NativeIssue
			if test.dependency {
				blockerFixture := f
				if test.privateDependency {
					blockerFixture = newNativeFixture(t, f.service, f.project.OrganizationID, "private-dependency")
				}
				for index := range 1 + test.extraDependencies {
					blocker := blockerFixture.create(t, "unfinished blocker "+strconv.Itoa(index))
					blockers = append(blockers, blocker)
					if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
						return w.SetRelationship(t.Context(), corestore.Relationship{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: issue.WorkItemID, RelatedProjectID: blocker.ProjectID, RelatedWorkItemID: blocker.WorkItemID, Type: "dependency", Direction: "blocked_by"}, "add", now)
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if test.ignoreDependencies {
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					project, err := w.ProjectRecord(t.Context(), f.project.ID)
					if err != nil {
						return err
					}
					project.Core.RequireDependencies = false
					_, err = w.UpdateProjectRecord(t.Context(), project)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if test.intake {
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					imports, ok := w.(projectstore.GitHubImportWriter)
					if !ok {
						return errors.New("GitHub import writer unavailable")
					}
					record, err := imports.CreateGitHubImport(t.Context(), projectstore.GitHubImport{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, ID: hubapi.NewID("import"), IssueNumber: 1, Stage: "issue", Status: "pending", ObservedAt: now})
					if err != nil {
						return err
					}
					record.WorkItemID, record.IntakePending = string(issue.WorkItemID), true
					_, err = imports.UpdateGitHubImport(t.Context(), record)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			labelValues := []string{}
			if test.label != "" {
				labelValues = append(labelValues, test.label)
			}
			body := "private-body /private/runner credential-sentinel" + issueContractTestSections
			if test.contract == "missing" || test.contract == "exempt" {
				body = "private-body /private/runner credential-sentinel"
			}
			if test.body != "" {
				body += "\n" + test.body
			}
			issue = writeAdmissionIssue(t, f, issue, func(value *tracker.NativeIssue) {
				value.Body, value.Labels = body, labelValues
				if test.contract == "unconfirmed" || test.contract == "exempt" {
					value.IssueContract = &issuecontract.State{Exempt: test.contract == "exempt"}
				} else {
					if value.IssueContract == nil {
						value.IssueContract = &issuecontract.State{}
					}
					value.IssueContract.ConfirmedSections = config.IssueContractSectionDigests(body)
				}
			})
			descriptor := hubTestPolicy()
			if test.policy == "wrong-runner" {
				descriptor.Requirements.RunnerID = runnerauth.NewBinding().RunnerID
				descriptor = descriptor.WithID()
			}
			approveHubTestPolicy(t, f.service, f.base+"/policy", descriptor)
			plan := hubrecords.NativeClaimPlan{Issue: issue, Descriptor: descriptor}
			evaluation, err := nativeRuntimeIssueContractEvaluation(plan)
			if err != nil {
				t.Fatal(err)
			}
			wantAllowed := !strings.Contains(strings.ToLower(test.body), "detent:no-dispatch")
			if evaluation.Allowed != wantAllowed || nativeClaimIssueContractAllowed(plan) != wantAllowed {
				t.Fatalf("claim and explanation contract disagree: evaluation=%+v allowed=%t", evaluation, wantAllowed)
			}
			if test.nondispatchable || test.terminal {
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					project, err := w.ProjectRecord(t.Context(), f.project.ID)
					if err != nil {
						return err
					}
					for index := range project.States {
						if project.States[index].Name == issue.State {
							project.States[index].Dispatchable = false
							project.States[index].Terminal = test.terminal
						}
					}
					_, err = w.UpdateProjectRecord(t.Context(), project)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if test.provider != "" {
				report := capacityReport(now)
				report.Availability = test.provider
				if test.provider == "stale" {
					report.Availability = "exhausted"
					report.ObservedAt = now.Add(-providercapacity.MaxAge)
				}
				publishCapacity(t, f, r, report)
			}
			if test.stale {
				now = now.Add(runnerauth.HeartbeatTimeout)
			}
			if test.oldVersion {
				f.service.config.Version = "v9.0.0"
				if _, err := nativeAttemptTestDatabase(t, f).ExecContext(t.Context(), "UPDATE machines SET version='v0.117.55' WHERE organization_id=$1 AND id=$2", f.project.OrganizationID, r.binding.MachineID); err != nil {
					t.Fatal(err)
				}
			}
			var historyBefore int
			if err := nativeAttemptTestDatabase(t, f).QueryRowContext(t.Context(), "SELECT count(*) FROM collaboration_events WHERE organization_id=$1", f.project.OrganizationID).Scan(&historyBefore); err != nil {
				t.Fatal(err)
			}
			path := f.base + "/work-items/" + string(issue.WorkItemID) + "/runtime"
			current := tracker.NativeAdmissionContext{ObservedAt: now, PolicyID: descriptor.ID, WorkflowStates: []string{"Todo"}, LabelExclude: []string{"excluded"}}
			if test.policy == "stale" {
				current.PolicyID = "policy_stale"
			}
			if test.authority == "oversized" {
				current.LabelExclude = []string{strings.Repeat("x", 8192)}
			}
			if test.heartbeat {
				before := performHubAPIRequest(t, f.service, http.MethodGet, path, f.token, nil)
				requireNativeStatus(t, before, http.StatusOK)
				var baseline tracker.NativeRuntimeEvidence
				decodeHubResponse(t, before, &baseline)
				baselineOutcome := "unknown"
				if test.reason != "" || test.label == "human-owned" || (test.dependency && !test.ignoreDependencies) || test.intake {
					baselineOutcome = "skipped"
				}
				if baseline.Scheduling.Outcome != baselineOutcome || len(baseline.Admission) != 1 || baseline.Admission[0].SelectorObservedAt != nil {
					t.Fatalf("unknown selectors were invented: %#v", baseline)
				}
				if _, err := nativeAttemptTestDatabase(t, f).ExecContext(t.Context(), "UPDATE machines SET sprite_name='preserved' WHERE organization_id=$1 AND id=$2", f.project.OrganizationID, r.binding.MachineID); err != nil {
					t.Fatal(err)
				}
				context := current
				switch test.observation {
				case "stale":
					context.ObservedAt = now.Add(-runnerauth.HeartbeatTimeout)
				case "policy":
					context.PolicyID = "policy_old"
				case "future":
					context.ObservedAt = now.Add(time.Second)
				}
				payload := map[string]any{"display_name": "Runner", "capacity": 2, "version": "test", "backend_isolation": r.redemption.BackendIsolation, "admission": map[string]any{"context": context, "runner_revision": 1}}
				heartbeat := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/machines/"+string(r.binding.MachineID)+"/heartbeat", r.redemption.Credential, payload)
				requireNativeStatus(t, heartbeat, http.StatusOK)
				var preserved string
				if err := nativeAttemptTestDatabase(t, f).QueryRowContext(t.Context(), "SELECT sprite_name FROM machines WHERE organization_id=$1 AND id=$2", f.project.OrganizationID, r.binding.MachineID).Scan(&preserved); err != nil || preserved != "preserved" {
					t.Fatalf("heartbeat overwrote existing metadata: %q %v", preserved, err)
				}
				if test.observation == "revision" {
					if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
						identity, err := w.RunnerIdentity(t.Context(), r.binding.RunnerID)
						if err != nil {
							return err
						}
						identity.Tags = append(identity.Tags, "changed-routing")
						return w.UpdateRunnerRouting(t.Context(), identity.Revision, identity)
					}); err != nil {
						t.Fatal(err)
					}
				}
				if test.observation == "project" {
					if _, err := nativeAttemptTestDatabase(t, f).ExecContext(t.Context(), "DELETE FROM runner_native_admission_observations WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3", f.project.OrganizationID, r.binding.RunnerID, f.project.ID); err != nil {
						t.Fatal(err)
					}
					observationProject := newNativeFixture(t, f.service, f.project.OrganizationID, "other-admission-observation")
					if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
						identity, err := w.RunnerIdentity(t.Context(), r.binding.RunnerID)
						if err != nil {
							return err
						}
						return w.ReplaceRunnerAdmissionObservation(t.Context(), r.binding.RunnerID, observationProject.project.ID, tracker.NativeAdmissionObservation{RunnerRevision: identity.Revision, ReceivedAt: now, Context: current})
					}); err != nil {
						t.Fatal(err)
					}
				}
				if test.another {
					other.enroll(t)
					permitted := current
					permitted.LabelExclude = nil
					otherPayload := map[string]any{"display_name": "Runner", "capacity": 2, "version": "test", "backend_isolation": other.redemption.BackendIsolation, "admission": map[string]any{"context": permitted, "runner_revision": 1}}
					otherHeartbeat := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/machines/"+string(other.binding.MachineID)+"/heartbeat", other.redemption.Credential, otherPayload)
					requireNativeStatus(t, otherHeartbeat, http.StatusOK)
				}
				delete(payload, "admission")
				heartbeat = performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/machines/"+string(r.binding.MachineID)+"/heartbeat", r.redemption.Credential, payload)
				requireNativeStatus(t, heartbeat, http.StatusOK)
			}
			if test.context {
				raw, err := json.Marshal(current)
				if err != nil {
					t.Fatal(err)
				}
				path += "?admission=" + url.QueryEscape(string(raw))
			}
			token := r.redemption.Credential
			if test.noRunner {
				token = f.token
			}
			switch test.authority {
			case "grant":
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					identity, err := w.RunnerIdentity(t.Context(), r.binding.RunnerID)
					if err != nil {
						return err
					}
					return w.DeleteAccessTokenGrant(t.Context(), identity.TokenID, f.project.ID)
				}); err != nil {
					t.Fatal(err)
				}
			case "revoked":
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					identity, err := w.RunnerIdentity(t.Context(), r.binding.RunnerID)
					if err != nil {
						return err
					}
					return w.RevokeAccessCredential(t.Context(), identity.TokenID, now)
				}); err != nil {
					t.Fatal(err)
				}
			case "operator":
				token = f.token
			}
			response := performHubAPIRequest(t, f.service, http.MethodGet, path, token, nil)
			if test.status != 0 {
				requireNativeStatus(t, response, test.status)
				for _, secret := range []string{string(issue.WorkItemID), r.binding.RunnerID, "credential-sentinel", "private-body", r.redemption.Credential} {
					if strings.Contains(response.Body.String(), secret) {
						t.Fatalf("denied admission leaked evidence: %s", response.Body)
					}
				}
				if test.heartbeat {
					response := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/"+string(issue.WorkItemID)+"/runtime", f.token, nil)
					requireNativeStatus(t, response, http.StatusOK)
					var current tracker.NativeRuntimeEvidence
					decodeHubResponse(t, response, &current)
					for _, admission := range current.Admission {
						if admission.Outcome == "ready" || admission.SelectorObservedAt != nil {
							t.Fatalf("retired authority still supplied selectors: %#v", current)
						}
					}
				}
				return
			}
			requireNativeStatus(t, response, http.StatusOK)
			var evidence tracker.NativeRuntimeEvidence
			decodeHubResponse(t, response, &evidence)
			if test.contractReason != "" {
				explanation := explain.FromNativeEvidence(evidence)
				if evidence.Scheduling.Outcome != "skipped" || evidence.Scheduling.Reason != test.contractReason || explanation.Eligibility.Current == nil || explanation.Eligibility.Current.Reason != test.contractReason {
					t.Fatalf("issue contract hidden by runner availability: scheduling=%+v current=%+v", evidence.Scheduling, explanation.Eligibility.Current)
				}
			}
			if test.noRunner {
				if len(evidence.Admission) != 0 || len(evidence.Capacity) != 0 {
					t.Fatalf("unenrolled runner became admission evidence: %+v", evidence)
				}
				return
			}
			if len(evidence.Admission) != 1+map[bool]int{false: 0, true: 1}[test.another] {
				t.Fatalf("admission is unavailable: %#v", evidence)
			}
			a := evidence.Admission[0]
			var expectedDependencies []tracker.NativeDependency
			if test.dependency && !test.ignoreDependencies && !test.privateDependency {
				for _, blocker := range blockers {
					expectedDependencies = append(expectedDependencies, tracker.NativeDependency{Dispatchable: true, Number: blocker.Number, Title: blocker.Title, WebURL: blocker.WebURL, Identifier: string(blocker.ProjectID) + "#" + strconv.Itoa(blocker.Number), ID: blocker.WorkItemID, ProjectID: blocker.ProjectID, State: blocker.State, Terminal: false})
				}
				slices.SortFunc(expectedDependencies, func(a, b tracker.NativeDependency) int { return strings.Compare(string(a.ID), string(b.ID)) })
				expectedDependencies = expectedDependencies[:min(100, len(expectedDependencies))]
			}
			if !reflect.DeepEqual(a.UnresolvedDependencies, expectedDependencies) {
				t.Fatalf("candidate dependency evidence=%#v want=%#v", a.UnresolvedDependencies, expectedDependencies)
			}
			if len(expectedDependencies) > 0 && !slices.Contains(a.Unavailable, "other_native_candidate_exclusions") {
				t.Fatalf("dependency presented as sole exclusion: %#v", a)
			}
			if test.privateDependency && strings.Contains(response.Body.String(), string(blockers[0].WorkItemID)) {
				t.Fatal("private dependency escaped its grant")
			}
			if a.RunnerID != r.binding.RunnerID || a.RunnerRevision < 1 || a.PolicyID != descriptor.ID || a.Outcome != test.outcome || a.ReasonCode != test.code || !a.ObservedAt.Equal(now) || a.Source != "native_claim_candidate_snapshot" {
				t.Fatalf("admission=%#v", a)
			}
			if test.reason != "" && (a.Reason != test.reason || evidence.Scheduling.Reason != test.reason) {
				t.Fatalf("contract refusal is not actionable: admission=%#v scheduling=%#v", a, evidence.Scheduling)
			}
			if test.code == "inactive_state" && len(a.Unavailable) != 0 {
				t.Fatalf("known nonexecutable work became provider uncertainty: %#v", a)
			}
			if test.unavailable != "" && !slices.Contains(a.Unavailable, test.unavailable) {
				t.Fatalf("missing unavailable predicate: %#v", a)
			}
			if test.name == "known native label refusal" || test.name == "admissible native item" || test.name == "hosted heartbeat selector refusal" || test.name == "hosted heartbeat admissible" {
				if a.SelectorObservedAt == nil || !a.SelectorObservedAt.Equal(now) || a.SelectorSource != map[bool]string{false: "registered_runner_published_context", true: "registered_runner_heartbeat"}[test.heartbeat] {
					t.Fatalf("selector observation lost its source or freshness: %#v", a)
				}
			}
			explanation := explain.FromNativeEvidence(evidence)
			if test.code == "issue_contract_unsatisfied" {
				if explanation.Eligibility.Current == nil || explanation.Eligibility.Current.Reason != test.reason {
					t.Fatalf("contract reason lost: %+v", explanation.Eligibility.Current)
				}
			}
			if test.outcome == "skipped" && (len(explanation.Eligibility.Refusals) == 0 || !reflect.DeepEqual(explanation.Eligibility.Refusals[0].UnresolvedDependencies, expectedDependencies) || !slices.Equal(explanation.Eligibility.Refusals[0].Unavailable, a.Unavailable)) {
				t.Fatalf("explanation dropped current refusal evidence: %#v", explanation.Eligibility)
			}
			if explanation.Eligibility.Latest != nil || evidence.LatestDecision != nil || !slices.Contains(evidence.Unavailable, "historical_scheduler_decision") || explanation.Eligibility.Source != explain.SourceAvailable {
				t.Fatalf("snapshot became history: %#v", explanation.Eligibility)
			}
			if test.another {
				if evidence.Scheduling.Outcome != "ready" || evidence.Admission[1].RunnerID != other.binding.RunnerID || evidence.Admission[1].Outcome != "ready" || evidence.Admission[1].ReasonCode != "" {
					t.Fatalf("one runner refusal poisoned another runner: %#v", evidence)
				}
			} else if test.outcome == "skipped" {
				if explanation.Eligibility.State != explain.EligibilityRefused || len(explanation.Eligibility.Refusals) != 1 || explanation.Eligibility.Refusals[0].Historical || explanation.Eligibility.Refusals[0].ReasonCode != test.code || explanation.Eligibility.Refusals[0].RunnerID != r.binding.RunnerID {
					t.Fatalf("refusal missing from explanation: %#v", explanation.Eligibility)
				}
			} else if len(explanation.Eligibility.Refusals) != 0 || evidence.Scheduling.Outcome != test.outcome {
				t.Fatalf("admissible or unknown candidate became refused: %#v", explanation.Eligibility)
			}
			if !test.context {
				ctx := changeOperatorContext(t, f.service, f.token, string(f.project.OrganizationID))
				call := hostedContextProtocol(t, f.service, ctx, "http")
				data := hostedContextData(t, call("tools/call", operatortool.ExplainItem, map[string]any{"project_id": string(f.project.ID), "reference": strconv.Itoa(issue.Number)}), false)
				var projected explain.IssueExplanation
				if err := json.Unmarshal(data, &projected); err != nil {
					t.Fatal(err)
				}
				if projected.Eligibility.State != explanation.Eligibility.State || len(projected.Eligibility.Refusals) != len(explanation.Eligibility.Refusals) {
					t.Fatalf("MCP admission differs: %s", data)
				}
				if test.outcome == "skipped" && (len(projected.Eligibility.Refusals) == 0 || !reflect.DeepEqual(projected.Eligibility.Refusals[0].UnresolvedDependencies, expectedDependencies) || !projected.Eligibility.Refusals[0].At.Equal(now) || projected.Eligibility.Refusals[0].Historical || !slices.Equal(projected.Eligibility.Refusals[0].Unavailable, a.Unavailable)) {
					t.Fatalf("MCP dropped current dependency evidence: %s", data)
				}
				if test.privateDependency && strings.Contains(string(data), string(blockers[0].WorkItemID)) {
					t.Fatal("MCP leaked private dependency")
				}
				if test.name == "hosted heartbeat admissible" || test.label == "human-owned" || test.dependency {
					drainTestNativeBoard(t, f.service)
					for _, name := range []string{operatortool.Dashboard, operatortool.BoardState} {
						data := hostedContextData(t, call("tools/call", name, map[string]any{"project_id": string(f.project.ID)}), false)
						var board nativeBoardResult
						queued := 1
						if !test.privateDependency {
							queued += len(blockers)
						}
						if err := json.Unmarshal(data, &board); err != nil || board.Counts.QueuedInventory != queued || board.Counts.Running != 0 || board.Counts.ClosedInventory != 0 || board.EligibilityTool != operatortool.ExplainItem || !slices.Contains(board.Unavailable, "aggregate_dispatch_readiness") {
							t.Fatalf("native inventory confused with admission: %s err=%v", data, err)
						}
						if test.extraDependencies >= 100 && (!board.Truncated || len(board.Projects) != 1 || board.Projects[0].Board.NextCursor == "" || !board.Projects[0].Board.Work.Truncated) {
							t.Fatalf("bounded board dropped continuation evidence: %s", data)
						}
					}
				}
			}
			for _, secret := range []string{"private-body", "/private/runner", "credential-sentinel", r.redemption.Credential, f.token} {
				if strings.Contains(response.Body.String(), secret) {
					t.Fatalf("private evidence escaped: %s", secret)
				}
			}
			var historyAfter, leases int
			if err := nativeAttemptTestDatabase(t, f).QueryRowContext(t.Context(), "SELECT count(*) FROM collaboration_events WHERE organization_id=$1", f.project.OrganizationID).Scan(&historyAfter); err != nil {
				t.Fatal(err)
			}
			if err := nativeAttemptTestDatabase(t, f).QueryRowContext(t.Context(), "SELECT count(*) FROM leases WHERE organization_id=$1", f.project.OrganizationID).Scan(&leases); err != nil || historyAfter != historyBefore || leases != 0 {
				t.Fatalf("explanation wrote scheduling state: history=%d/%d leases=%d error=%v", historyBefore, historyAfter, leases, err)
			}
			if test.dependency && !test.ignoreDependencies && !test.intake && !test.privateDependency && test.extraDependencies < 100 {
				for _, blocker := range blockers {
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(blocker.WorkItemID)+"/workflow", f.token, tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "finish-" + string(blocker.WorkItemID)}, ExpectedRevision: 1, State: "Done", Reason: "user_requested"}), http.StatusOK)
				}
				now = now.Add(time.Second)
				ctx := changeOperatorContext(t, f.service, f.token, string(f.project.OrganizationID))
				call := hostedContextProtocol(t, f.service, ctx, "http")
				data := hostedContextData(t, call("tools/call", operatortool.ExplainItem, map[string]any{"project_id": string(f.project.ID), "reference": strconv.Itoa(issue.Number)}), false)
				var restored explain.IssueExplanation
				if err := json.Unmarshal(data, &restored); err != nil {
					t.Fatal(err)
				}
				if restored.Eligibility.State != explain.EligibilityEligible || len(restored.Eligibility.Refusals) != 0 || !restored.ObservedAt.Equal(now) || len(restored.NativeRuntime.Admission[0].UnresolvedDependencies) != 0 {
					t.Fatalf("finished dependencies did not restore current eligibility: %s", data)
				}
			}
			if test.reason != "" || test.contract == "exempt" || test.name == "admissible native item" || test.name == "known native label refusal" || (test.dependency && !test.intake && !test.privateDependency && test.extraDependencies < 100) {
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					return w.UpdateRunnerCapacityConfig(t.Context(), r.binding.RunnerID, runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 2, ClientLimit: 2, RuntimeLimit: 2, Manageable: true, ObservedAt: now})
				}); err != nil {
					t.Fatal(err)
				}
				claim := tracker.NativeClaim{PolicyID: descriptor.ID, WorkItemID: issue.WorkItemID, MachineID: r.binding.MachineID, SessionID: "candidate-parity", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}, WorkflowStates: current.WorkflowStates, LabelExclude: current.LabelExclude}
				response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, claim)
				status := http.StatusOK
				if test.code != "" && !test.dependency {
					status = http.StatusConflict
				}
				requireNativeStatus(t, response, status)
				claimCode := test.code
				if test.nondispatchable || test.terminal {
					claimCode = "no_claimable_work"
				}
				if status == http.StatusConflict && !strings.Contains(response.Body.String(), `"code":"`+claimCode+`"`) {
					t.Fatalf("explanation disagrees with claim refusal: %s", response.Body)
				}
				if test.reason != "" && !test.nondispatchable && !test.terminal {
					response = performHubAPIRequest(t, f.service, http.MethodGet, path, f.token, nil)
					requireNativeStatus(t, response, http.StatusOK)
					var recorded tracker.NativeRuntimeEvidence
					decodeHubResponse(t, response, &recorded)
					if recorded.LatestDecision == nil || recorded.LatestDecision.Data.Decision == nil {
						t.Fatal("claim refusal was not recorded")
					}
					decision := recorded.LatestDecision.Data.Decision
					if decision.Source != "native_claim_eligibility" || decision.Reason != test.reason || decision.WorkItemRevision != issue.Revision || !decision.At.Equal(now) {
						t.Fatalf("recorded refusal disagrees with current explanation: %#v", decision)
					}
				}
			}
		})
	}
}

func writeAdmissionIssue(t *testing.T, f nativeFixture, issue tracker.NativeIssue, change func(*tracker.NativeIssue)) tracker.NativeIssue {
	t.Helper()
	row, _, err := f.service.ReadWorkItemRecord(t.Context(), hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: hubapi.APICredential{Scope: hubapi.APIScopeAdmin}}, string(issue.WorkItemID))
	if err != nil {
		t.Fatal(err)
	}
	change(&issue)
	issue.Revision++
	issue.UpdatedAt = f.service.config.Clock()
	issue.LastActivityAt = issue.UpdatedAt
	fields, err := f.service.PrepareWorkItemFields(t.Context(), f.project.OrganizationID, hubrecords.WorkItemRecordPlan{Issue: issue})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(issue)
	if err != nil {
		t.Fatal(err)
	}
	content := eventstore.NewContent(f.service.RunDetailStore())
	version, err := content.PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: issue.WorkItemID, RecordID: string(issue.WorkItemID), Revision: int64(issue.Revision)}, raw)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(tracker.CollaborationEvent{ID: hubapi.NewID("event"), OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, AggregateType: "work_item", AggregateID: issue.WorkItemID, Type: "issue.edited", SchemaVersion: 1, Actor: issue.Actor, RecordedAt: issue.UpdatedAt, Data: tracker.CollaborationData{Revision: issue.Revision, Fields: []string{"body", "labels"}}})
	if err != nil {
		t.Fatal(err)
	}
	event, err := content.PrepareEvent(t.Context(), f.project.OrganizationID, data)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		row.Title = issue.Title
		row.BodyObjectKey = &fields.Body
		row.IssueContractObjectKey = fields.Contract
		row.ReportContextObjectKey = fields.Report
		row.WorkflowStateName = &issue.State
		row.NativeUpdatedAt = issue.UpdatedAt
		row.UpdatedAt = issue.UpdatedAt
		row.LastActivityAt = issue.LastActivityAt
		updated, err := w.UpdateWorkItem(t.Context(), row)
		if err != nil {
			return err
		}
		if updated.Revision != int64(issue.Revision) {
			return corestore.ErrRevisionConflict
		}
		if _, err := w.CreateCollaborationVersion(t.Context(), version); err != nil {
			return err
		}
		if err := w.SetWorkItemLabels(t.Context(), f.project.ID, issue.WorkItemID, issue.Labels); err != nil {
			return err
		}
		if _, err := w.AppendEvent(t.Context(), event); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return readWorkItem(t, f, issue.WorkItemID, "")
}

func TestNativeCandidateReadIsolatesUnsatisfiedIssueContract(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Microsecond)
	f := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
	r := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	r.enroll(t)
	r.reportCapacity(t)

	invalid := f.createIndependent(t, "Invalid release delivery contract item")
	invalid = writeAdmissionIssue(t, f, invalid, func(issue *tracker.NativeIssue) {
		issue.IssueContract = &issuecontract.State{ReleaseDelivery: &issuecontract.ReleaseDeliveryApproval{}}
	})
	valid := f.createIndependent(t, "Valid eligible candidate")

	preview := tracker.NativeCapacityPreview{NativeClaim: tracker.NativeClaim{
		PolicyID:      hubTestPolicy().ID,
		MachineID:     r.binding.MachineID,
		TTLSeconds:    90,
		ProtocolMajor: tracker.NativeProtocolMajor,
		Capabilities:  []string{"native_issues", "scoped_collaboration"},
	}}
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims/preview", r.redemption.Credential, preview)
	requireNativeStatus(t, response, http.StatusOK)
	var page tracker.NativeCapacityPage
	decodeHubResponse(t, response, &page)
	if !slices.ContainsFunc(page.Items, func(item tracker.NativeIssue) bool { return item.WorkItemID == valid.WorkItemID }) {
		t.Fatalf("candidate read omitted valid item %s: got %+v", valid.WorkItemID, page.Items)
	}
	if slices.ContainsFunc(page.Items, func(item tracker.NativeIssue) bool { return item.WorkItemID == invalid.WorkItemID }) {
		t.Fatalf("candidate read weakened contract enforcement and included invalid item %s", invalid.WorkItemID)
	}

	explainResp := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/"+string(invalid.WorkItemID)+"/runtime", f.token, nil)
	requireNativeStatus(t, explainResp, http.StatusOK)
	var evidence tracker.NativeRuntimeEvidence
	decodeHubResponse(t, explainResp, &evidence)
	explanation := explain.FromNativeEvidence(evidence)
	if explanation.Eligibility.State != explain.EligibilityRefused || len(explanation.Eligibility.Refusals) == 0 || explanation.Eligibility.Refusals[0].ReasonCode != "issue_contract_unsatisfied" {
		t.Fatalf("invalid item eligibility = %+v, want refused / issue_contract_unsatisfied", explanation.Eligibility)
	}
}
