package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimapi"
	"github.com/digitaldrywood/detent/internal/hubserver/claimsource"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/issuecontract"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestRunnerAllowedProviderEligibility(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name         string
		unavailable  int
		ready        bool
		contract     string
		landing      string
		providerPage bool
	}{
		{"unavailable project yields to ready project", 1, false, "", "", false},
		{"signed-out project yields to ready project", 1, false, "sign in", "", false},
		{"ready work beyond first candidate page wins", 100, true, "", "", false},
		{"invalid contract yields to ready project", 1, false, "missing", "", false},
		{"invalid contract yields to next candidate", 1, true, "missing", "", false},
		{"provider page beyond project quota", 50, true, "missing", "", true},
		{"lower project pending scan yields to higher project todo", claimPreparationLimit/2 + 1, false, "lower rank quota", "", false},
		{"provider page hydration exhaustion", 99, true, "hydration", "", true},
		{"provider page hydration beyond the candidate budget", 99, true, "hydration budget", "", true},
		{"rejected prefix beyond budget in one project", 125, true, "missing", "", false},
		{"rejected prefix beyond budget across projects", 125, false, "missing", "", false},
		{"hydration exhaustion advances to next candidate", 125, true, "hydration", "", false},
		{"policy changes revisit rejected candidates", 125, true, "policy", "", false},
		{"legacy checkpoint hydration cannot exhaust a candidate", 125, true, "checkpoints", "", false},
		{"dispatch marker yields to next candidate", 1, true, "marker", "", false},
		{"unknown legacy landing ceiling cannot strand another project", 0, false, "", "legacy owner", false},
		{"positive owner pin cannot prove a foreign incoming ceiling", 0, false, "", "pinned owner", false},
		{"native-only request preserves unknown foreign capacity", 0, false, "", "native-only request", false},
		{"all legacy cross-project claims preserve unbounded behavior", 0, false, "", "legacy request", false},
		{"unoccupied foreign landing retains project ranking", 0, false, "", "unoccupied", false},
		{"foreign landing yields while its shared provider is full", 0, false, "", "shared provider", false},
		{"foreign implementation yields while its shared provider is full", 0, false, "implementation", "shared provider", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			hydrationAttempts := map[string]int{"hydration": 1, "hydration budget": 1}[scenario.contract]
			now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
			details := &memoryRunDetails{}
			preferred := newNativeFixture(t, newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return now }, RunDetails: details}), "", "preferred-provider")
			var landing landingCapacityFixture
			if scenario.landing != "" {
				landing = newLandingCapacityFixture(t, preferred.service, "preferred-landings", true)
				preferred = landing.nativeFixture
			}
			general := newNativeFixture(t, preferred.service, preferred.project.OrganizationID, "general-provider")
			if scenario.unavailable > claimPreparationLimit && preferred.project.ID > general.project.ID {
				preferred, general = general, preferred
			}

			r := prepareRunner(t, preferred, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
			r.enroll(t)
			r.reportCapacity(t)
			routing := runnerauth.RoutingChange{ExpectedRevision: 1, Routing: runnerauth.Routing{DisplayName: "Provider runner", State: "active", CapacityLimit: 2, ProjectIDs: []tracker.ProjectID{preferred.project.ID, general.project.ID}}}
			requireNativeStatus(t, performHubAPIRequest(t, preferred.service, http.MethodPut, r.identityPath()+"/routing", testHubAdminToken, routing), http.StatusOK)
			if scenario.landing == "shared provider" {
				approveHubTestPolicy(t, preferred.service, general.base+"/policy", hubTestPolicy())
				if _, err := usagePostgresAdmin(t, preferred.service).ExecContext(t.Context(), "UPDATE projects SET scheduling_rank=1 WHERE id=$1", general.project.ID); err != nil {
					t.Fatal(err)
				}
				merge := capacityReport(now)
				merge.Models = []string{"gpt-6.1-sol"}
				merge.MaxConcurrent = 2
				other := capacityReport(now)
				other.Backend, other.AccountAlias, other.SharedAccountAlias = "other", "other", "other"
				publishCapacity(t, preferred, r, merge, other)

				capacityHolder := newNativeFixture(t, preferred.service, preferred.project.OrganizationID, "capacity-holder")
				approveHubTestPolicy(t, preferred.service, capacityHolder.base+"/policy", hubTestPolicy())
				owner := prepareRunner(t, capacityHolder, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
				owner.enroll(t)
				owner.reportCapacity(t)
				heldReport := merge
				heldReport.MaxConcurrent = 1
				publishCapacity(t, capacityHolder, owner, heldReport)
				occupied := capacityHolder.create(t, "other runner reserves the merge account")
				occupy := providerClaim(owner, occupied, "occupy")
				occupy.ProviderCandidates[0].Requirement.Model = merge.Models[0]
				response := performHubAPIRequest(t, preferred.service, http.MethodPost, capacityHolder.base+"/claims", owner.redemption.Credential, occupy)
				requireNativeStatus(t, response, http.StatusOK)
				var held tracker.NativeLease
				decodeHubResponse(t, response, &held)

				var next tracker.NativeIssue
				if scenario.contract == "implementation" {
					next = preferred.create(t, "implementation")
				} else {
					next = landing.ready(t, "reviewed landing")
				}
				claimPreferred := func(session string) *httptest.ResponseRecorder {
					if scenario.contract == "implementation" {
						request := providerClaim(r, next, session)
						request.PolicyID = landing.descriptor.ID
						request.ProviderCandidates[0].Requirement.Model = merge.Models[0]
						return performHubAPIRequest(t, preferred.service, http.MethodPost, preferred.base+"/claims", r.redemption.Credential, request)
					}
					landing.requirement = providercapacity.Requirement{Role: "merge", Backend: merge.Backend, Model: merge.Models[0]}
					return landing.claim(t, r, next, session, 1)
				}
				response = claimPreferred("preferred-while-full")
				requireNativeStatus(t, response, http.StatusConflict)
				if !strings.Contains(response.Body.String(), "provider_capacity") {
					t.Fatalf("reviewed landing did not wait for its provider: %s", response.Body.String())
				}

				item := general.create(t, "work with available provider")
				claimGeneral := func(session string) *httptest.ResponseRecorder {
					request := providerClaim(r, item, session)
					request.LandingCapacity = 1
					request.ProviderCandidates[0].Requirement.Backend = other.Backend
					return performHubAPIRequest(t, preferred.service, http.MethodPost, general.base+"/claims", r.redemption.Credential, request)
				}
				release := func(f nativeFixture, r runnerFixture, lease tracker.NativeLease) {
					t.Helper()
					requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/release",
						r.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "released"}), http.StatusNoContent)
				}
				response = claimGeneral("available provider")
				requireNativeStatus(t, response, http.StatusOK)
				var lower tracker.NativeLease
				decodeHubResponse(t, response, &lower)
				if lower.ProviderReservation == nil || lower.ProviderReservation.Backend != other.Backend {
					t.Fatalf("lower-ranked project did not reserve the free provider: %+v", lower)
				}
				release(general, r, lower)
				release(capacityHolder, owner, held)
				itemResponse := performHubAPIRequest(t, general.service, http.MethodGet, general.base+"/work-items/"+string(item.WorkItemID), general.token, nil)
				requireNativeStatus(t, itemResponse, http.StatusOK)
				decodeHubResponse(t, itemResponse, &item)
				response = claimGeneral("available landing regains precedence")
				requireNativeStatus(t, response, http.StatusConflict)
				if !strings.Contains(response.Body.String(), "no_claimable_work") {
					t.Fatalf("available landing did not regain precedence: %s", response.Body.String())
				}
				requireNativeStatus(t, claimPreferred("preferred-after-release"), http.StatusOK)
				return
			}
			if scenario.landing != "" {
				approveHubTestPolicy(t, preferred.service, general.base+"/policy", hubTestPolicy())
				owner := prepareRunner(t, preferred, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
				owner.enroll(t)
				owner.reportCapacity(t)
				first, next := landing.ready(t, "legacy owner"), landing.ready(t, "next landing")
				if scenario.landing != "unoccupied" {
					ownerCapacity := 0
					if scenario.landing == "pinned owner" || scenario.landing == "native-only request" {
						ownerCapacity = 3
					}
					requireNativeStatus(t, landing.claim(t, owner, first, "legacy-landing", ownerCapacity), http.StatusOK)
					requireNativeStatus(t, landing.claim(t, r, next, "bounded-landing", 1), http.StatusConflict)
				}
				if _, err := usagePostgresAdmin(t, preferred.service).ExecContext(t.Context(), "UPDATE projects SET scheduling_rank=1 WHERE id=$1", general.project.ID); err != nil {
					t.Fatal(err)
				}
				issue := general.create(t, "ready source work")
				claim := tracker.NativeClaim{LandingCapacity: 1, PolicyID: hubTestPolicy().ID, MachineID: r.binding.MachineID, SessionID: "general-source", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}}
				switch scenario.landing {
				case "native-only request":
					claim.LandingCapacity = 0
					claim.Capabilities = append(claim.Capabilities, tracker.NativeLandingCapacityCapability)
				case "legacy request":
					claim.LandingCapacity = 0
				}
				response := performHubAPIRequest(t, preferred.service, http.MethodPost, general.base+"/claims", r.redemption.Credential, claim)
				if scenario.landing == "legacy request" || scenario.landing == "unoccupied" {
					requireNativeStatus(t, response, http.StatusConflict)
					capacity := 1
					if scenario.landing == "legacy request" {
						capacity = 0
					}
					requireNativeStatus(t, landing.claim(t, r, next, "preferred-landing", capacity), http.StatusOK)
					return
				}
				requireNativeStatus(t, response, http.StatusOK)
				var lease tracker.NativeLease
				decodeHubResponse(t, response, &lease)
				if lease.WorkItemID != issue.WorkItemID {
					t.Fatalf("unproven competing landing stranded source work: %#v", lease)
				}
				response = performHubAPIRequest(t, preferred.service, http.MethodGet, preferred.base+"/work-items/"+string(next.WorkItemID)+"/runtime", preferred.token, nil)
				requireNativeStatus(t, response, http.StatusOK)
				var evidence tracker.NativeRuntimeEvidence
				decodeHubResponse(t, response, &evidence)
				if evidence.LatestDecision != nil && evidence.LatestDecision.Data.Decision != nil && evidence.LatestDecision.Data.Decision.Outcome == "skipped" {
					t.Fatalf("claim on another project wrote refusal event into foreign project: %#v", evidence.LatestDecision)
				}
				return
			}
			if _, err := usagePostgresAdmin(t, preferred.service).ExecContext(t.Context(), "UPDATE projects SET scheduling_rank=CASE WHEN id=$1 THEN 1 ELSE 2 END WHERE organization_id=$2", preferred.project.ID, preferred.project.OrganizationID); err != nil {
				t.Fatal(err)
			}
			for _, f := range []nativeFixture{preferred, general} {
				approveHubTestPolicy(t, preferred.service, f.base+"/policy", hubTestPolicy())
			}
			if scenario.contract == "" && !scenario.ready {
				requireNativeStatus(t, performHubAPIRequest(t, preferred.service, http.MethodPut, preferred.base+"/model-selection", testHubAdminToken, map[string]any{
					"idempotency_key":   "preferred-unavailable-backend",
					"expected_revision": "1",
					"selection": map[string]any{
						"stages": map[string]any{
							"code": map[string]any{"backend": config.AgentBackendClaudeCode, "model": "claude-sonnet-4-6"},
						},
					},
				}), http.StatusOK)
			}
			signedOutProject := scenario.contract == "sign in"
			var providerCandidates []tracker.NativeCapacityCandidate
			var rejected tracker.NativeIssue
			rejectedIDs := make(map[tracker.NativeWorkItemID]bool)
			for i := range scenario.unavailable {
				issue := preferred.create(t, fmt.Sprintf("unavailable candidate %d", i))
				if scenario.contract == "" {
					body := issue.Body + "\n```detent-agent\nschema: 1\nmodel: unavailable-model\n```\n"
					issue = updateSelectionFixtureBody(t, preferred, issue, body)
				}
				rejectedIDs[issue.WorkItemID] = true
				if i == 0 {
					rejected = issue
				}
				for range hydrationAttempts {
					recordSelectionFixtureAttempt(t, preferred, r, issue, "succeeded", nil)
				}
				if scenario.contract != "" && !signedOutProject {
					if scenario.contract == "policy" {
						issue = writeAdmissionIssue(t, preferred, issue, func(item *tracker.NativeIssue) {
							item.IssueContract = &issuecontract.State{ReleaseDelivery: &issuecontract.ReleaseDeliveryApproval{PolicyID: "stale"}}
						})
					} else {
						body := issue.Body + "\n<!-- detent:no-dispatch -->"
						issue = updateSelectionFixtureBody(t, preferred, issue, body)
					}
				}
				if scenario.providerPage {
					providerCandidates = append(providerCandidates, providerClaim(r, issue, "").ProviderCandidates[0])
				}
			}
			var preferredIssue tracker.NativeIssue
			if scenario.ready {
				preferredIssue = preferred.create(t, "ready after unavailable candidates")
				if scenario.contract == "checkpoints" {
					attemptIDs := make([]string, 0, 99)
					for range 99 {
						attemptIDs = append(attemptIDs, recordSelectionFixtureAttempt(t, preferred, r, preferredIssue, "failed", &tracker.NativeCheckpoint{Resume: "fresh_checkout", WorktreeState: "clean", Storage: "local_only", Availability: "available", ExternalEffect: "none", EffectState: "none"}))
					}
					placeholders := make([]string, len(attemptIDs))
					args := []any{preferred.project.OrganizationID, preferred.project.ID, preferredIssue.WorkItemID}
					for index, id := range attemptIDs {
						placeholders[index] = fmt.Sprintf("$%d", index+4)
						args = append(args, id)
					}
					result, err := usagePostgresAdmin(t, preferred.service).ExecContext(t.Context(), "UPDATE native_attempts SET checkpoint_preserves_source=NULL WHERE organization_id=$1 AND project_id=$2 AND issue_id=(SELECT id FROM issues WHERE organization_id=$1 AND project_id=$2 AND native_id=$3) AND checkpoint_object_key IS NOT NULL AND id IN ("+strings.Join(placeholders, ",")+")", args...)
					if err != nil {
						t.Fatal(err)
					}
					if count, err := result.RowsAffected(); err != nil || count != int64(len(attemptIDs)) {
						t.Fatalf("unknown checkpoint classifications = %d, want %d: %v", count, len(attemptIDs), err)
					}
				}

				if _, err := usagePostgresAdmin(t, preferred.service).ExecContext(t.Context(), "UPDATE issues SET native_created_at = $1 WHERE native_id = $2", now.Add(time.Second), preferredIssue.WorkItemID); err != nil {
					t.Fatal(err)
				}
			}
			var generalIssue tracker.NativeIssue
			if !scenario.providerPage {
				generalIssue = general.create(t, "available model")
			}
			if scenario.contract == "lower rank quota" {
				if _, err := usagePostgresAdmin(t, preferred.service).ExecContext(t.Context(), "UPDATE projects SET scheduling_rank=CASE WHEN id=$1 THEN 3 ELSE 1 END WHERE organization_id=$2", preferred.project.ID, preferred.project.OrganizationID); err != nil {
					t.Fatal(err)
				}
				for item := range rejectedIDs {
					setSelectionFixtureState(t, preferred, item, "In Progress")
				}
				if preferredIssue.WorkItemID != "" {
					preferredIssue = setSelectionFixtureState(t, preferred, preferredIssue.WorkItemID, "In Progress")
				}
			}
			if scenario.contract == "" || signedOutProject || scenario.providerPage {
				report := capacityReport(now)
				report.Models = append(report.Models, "gpt-6.1-sol")
				publishCapacity(t, preferred, r, report)
			}
			claim := providerClaim(r, generalIssue, "general-provider")
			if scenario.ready {
				claim.WorkItemID = ""
				claim.ProviderCandidates = append(claim.ProviderCandidates, providerClaim(r, preferredIssue, "").ProviderCandidates[0])
			}
			if scenario.contract != "" && !signedOutProject {
				claim.ProviderCandidates = nil
				claim.WorkItemID = ""
			}
			if scenario.providerPage {
				claim.ProviderCandidates = append(providerCandidates, providerClaim(r, preferredIssue, "").ProviderCandidates[0])
			}
			if signedOutProject {
				before := claim
				before.SessionID = "before-sign-out"
				response := performHubAPIRequest(t, preferred.service, http.MethodPost, general.base+"/claims", r.redemption.Credential, before)
				requireNativeStatus(t, response, http.StatusConflict)
				if !strings.Contains(response.Body.String(), "no_claimable_work") {
					t.Fatalf("preferred project did not take precedence: %s", response.Body.String())
				}
				checks := runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed",
					BackendSignIn: []runnerauth.BackendSignIn{
						{ID: "codex", Kind: "codex", Status: runnerauth.BackendSignInFailed},
						{ID: "design", Kind: "claude_code", Status: runnerauth.BackendSignedIn},
					}}
				heartbeat := preferred.base + "/machines/" + string(r.binding.MachineID) + "/heartbeat"
				response = performHubAPIRequest(t, preferred.service, http.MethodPost, heartbeat, r.redemption.Credential, map[string]any{
					"display_name": "Provider runner", "capacity": 2, "version": "test",
					"local_checks": checks, "backend_isolation": r.redemption.BackendIsolation,
				})
				requireNativeStatus(t, response, http.StatusOK)
			}
			if scenario.unavailable > claimPreparationLimit || scenario.providerPage {
				target, want := general, generalIssue
				if scenario.ready {
					target, want = preferred, preferredIssue
					if !scenario.providerPage || hydrationAttempts > 0 && scenario.contract != "hydration budget" {
						routing.ExpectedRevision = 2
						routing.ProjectIDs = []tracker.ProjectID{preferred.project.ID}
						requireNativeStatus(t, performHubAPIRequest(t, preferred.service, http.MethodPut, r.identityPath()+"/routing", testHubAdminToken, routing), http.StatusOK)
					}
				}
				if scenario.contract == "checkpoints" {
					claimed := false
					for attempt := range 4 {
						claim.SessionID = fmt.Sprintf("unclassified-checkpoints-%d", attempt)
						response := performHubAPIRequest(t, preferred.service, http.MethodPost, target.base+"/claims", r.redemption.Credential, claim)
						preferred.service.tokenUseWork.Wait()
						if response.Code == http.StatusOK {
							claimed = true
							break
						}
						requireNativeStatus(t, response, http.StatusConflict)
					}
					if !claimed {
						t.Fatal("clean legacy checkpoints never became claimable after off-path classification")
					}
					return
				}
				claimed := false
				for attempt := range 5 {
					claim.SessionID = fmt.Sprintf("bounded-%d", attempt)
					response := performHubAPIRequest(t, preferred.service, http.MethodPost, target.base+"/claims", r.redemption.Credential, claim)
					if response.Code == http.StatusConflict {
						continue
					}
					requireNativeStatus(t, response, http.StatusOK)
					var lease tracker.NativeLease
					decodeHubResponse(t, response, &lease)
					if lease.WorkItemID != want.WorkItemID {
						t.Fatalf("claimed %s, want %s", lease.WorkItemID, want.WorkItemID)
					}
					claimed = true
					break
				}
				if !claimed {
					t.Fatal("eligible candidate starved beyond the budget")
				}
				if scenario.providerPage {
					return
				}
				if scenario.contract == "policy" {
					workflow := config.Workflow{Config: config.Default()}
					workflow.Config.Tracker.Kind = config.TrackerHubNative
					workflow.Config.BacklogAdmission.TargetState = "In Progress"
					descriptor, err := config.ResolvePolicy(workflow)
					if err != nil {
						t.Fatal(err)
					}
					approveHubTestPolicy(t, preferred.service, preferred.base+"/policy", descriptor)
					claim.PolicyID = descriptor.ID
				} else {
					response := performHubAPIRequest(t, preferred.service, http.MethodGet, preferred.base+"/work-items/"+string(rejected.WorkItemID), preferred.token, nil)
					requireNativeStatus(t, response, http.StatusOK)
					var current tracker.NativeIssue
					decodeHubResponse(t, response, &current)
					updateSelectionFixtureBody(t, preferred, current, rejected.Body)
				}
				for attempt := range 6 {
					claim.SessionID = fmt.Sprintf("revised-%d", attempt)
					response := performHubAPIRequest(t, preferred.service, http.MethodPost, preferred.base+"/claims", r.redemption.Credential, claim)
					if response.Code == http.StatusConflict {
						continue
					}
					requireNativeStatus(t, response, http.StatusOK)
					var lease tracker.NativeLease
					decodeHubResponse(t, response, &lease)
					if scenario.contract == "policy" && !rejectedIDs[lease.WorkItemID] || scenario.contract != "policy" && lease.WorkItemID != rejected.WorkItemID {
						t.Fatalf("revised claim=%s, want %s", lease.WorkItemID, rejected.WorkItemID)
					}
					return
				}
				t.Fatal("historical refusal vetoed revised work")
			}
			response := performHubAPIRequest(t, preferred.service, http.MethodPost, general.base+"/claims", r.redemption.Credential, claim)
			if scenario.ready {
				requireNativeStatus(t, response, http.StatusConflict)
				claim = providerClaim(r, preferredIssue, "preferred-provider")
				if scenario.contract != "" {
					claim.ProviderCandidates = nil
					claim.WorkItemID = ""
				}
				response = performHubAPIRequest(t, preferred.service, http.MethodPost, preferred.base+"/claims", r.redemption.Credential, claim)
				generalIssue = preferredIssue
			}
			requireNativeStatus(t, response, http.StatusOK)
			var lease tracker.NativeLease
			decodeHubResponse(t, response, &lease)
			if lease.WorkItemID != generalIssue.WorkItemID || (scenario.contract == "" && lease.ProviderReservation == nil) {
				t.Fatalf("provider selection = %#v", lease)
			}
		})
	}
}

type claimSourceDetails struct {
	*memoryRunDetails
	mu          sync.Mutex
	checkpoints map[string]bool
	reads       int
	unreadable  string
	onRead      func()
}

func (d *claimSourceDetails) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	d.mu.Lock()
	onRead := d.onRead
	if d.checkpoints[ref.Key] {
		d.reads++
		d.onRead = nil
	} else {
		onRead = nil
	}
	unreadable := d.unreadable == ref.Key
	d.mu.Unlock()
	if onRead != nil {
		onRead()
	}
	if unreadable {
		return nil, artifact.ErrStorage
	}
	return d.memoryRunDetails.ReadDetail(ctx, organization, ref)
}

func (d *claimSourceDetails) checkpointReads() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reads
}

func TestClaimLegacySourceAllowsAnyRunner(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Postgres hubserver test in -short mode")
	}
	t.Parallel()
	cleanCheckpoint := func(index int) *tracker.NativeCheckpoint {
		return &tracker.NativeCheckpoint{Resume: "fresh_checkout", WorktreeState: "clean", Storage: "local_only", Availability: "available", ExternalEffect: "none", EffectState: "none", HeadSHA: fmt.Sprintf("%040x", index)}
	}
	dirtyCheckpoint := &tracker.NativeCheckpoint{Resume: "resume_session", WorktreeState: "dirty", Storage: "local_only", Availability: "available", ExternalEffect: "none", EffectState: "none", HeadSHA: strings.Repeat("a", 40)}
	for _, test := range []struct {
		name           string
		history        int
		soleCopy       bool
		noVersion      bool
		durableVersion bool
	}{
		{name: "clean legacy checkpoint dispatches with zero DB writebacks", history: 5},
		{name: "unbundled legacy version with dirty checkpoint", history: 1, soleCopy: true},
		{name: "versionless dirty legacy checkpoint", history: 1, soleCopy: true, noVersion: true},
		{name: "superseding durable version dispatches on any runner with zero checkpoint reads", history: 3, soleCopy: true, durableVersion: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
			details := &claimSourceDetails{memoryRunDetails: &memoryRunDetails{}, checkpoints: make(map[string]bool)}
			f := newNativeFixture(t, newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return now }, RunDetails: details}), "", "legacy-source")
			r := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
			r.enroll(t)
			r.reportCapacity(t)
			other := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
			other.enroll(t)
			other.reportCapacity(t)
			approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
			issue := f.create(t, "legacy source history")
			for index := range test.history {
				cp := cleanCheckpoint(index)
				if test.soleCopy {
					cp = dirtyCheckpoint
				}
				recordSelectionFixtureAttempt(t, f, r, issue, "failed", cp)
			}
			if test.soleCopy && !test.noVersion {
				path := f.base + "/work-items/" + string(issue.WorkItemID) + "/changes"
				response := performHubAPIRequest(t, f.service, http.MethodPost, path, f.token, tracker.CreateChange{Mutation: tracker.Mutation{IdempotencyKey: "legacy-chg"}, Title: "Legacy change"})
				requireNativeStatus(t, response, http.StatusOK)
				var change tracker.ChangeRequest
				decodeHubResponse(t, response, &change)
				cf := changeFixture{nativeFixture: f, issue: issue, change: change, path: path + "/" + change.ID}
				cf.publish(t, "legacy-ver", "", test.durableVersion)
			}
			admin := usagePostgresAdmin(t, f.service)
			rows, err := admin.QueryContext(t.Context(), "UPDATE native_attempts SET checkpoint_preserves_source=NULL WHERE organization_id=$1 AND checkpoint_object_key IS NOT NULL RETURNING checkpoint_object_key", f.project.OrganizationID)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var key string
				if err := rows.Scan(&key); err != nil {
					t.Fatal(err)
				}
				details.checkpoints[key] = true
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				t.Fatal(err)
			}
			unknown := func() int {
				t.Helper()
				var count int
				if err := admin.QueryRowContext(t.Context(), "SELECT count(*) FROM native_attempts WHERE organization_id=$1 AND checkpoint_object_key IS NOT NULL AND checkpoint_preserves_source IS NULL", f.project.OrganizationID).Scan(&count); err != nil {
					t.Fatal(err)
				}
				return count
			}
			claim := func(target runnerFixture, session string) *httptest.ResponseRecorder {
				return performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", target.redemption.Credential, tracker.NativeClaim{PolicyID: hubTestPolicy().ID, MachineID: target.binding.MachineID, SessionID: session, TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}})
			}
			beforeReads := details.checkpointReads()
			response := claim(other, "any-runner-claims")
			requireNativeStatus(t, response, http.StatusOK)
			var lease tracker.NativeLease
			decodeHubResponse(t, response, &lease)
			if lease.WorkItemID != issue.WorkItemID {
				t.Fatalf("claimed %s, want %s", lease.WorkItemID, issue.WorkItemID)
			}
			if gotReads := details.checkpointReads() - beforeReads; gotReads != 0 {
				t.Fatalf("superseding durable version read %d checkpoint objects, want 0", gotReads)
			}
			if remaining := unknown(); remaining != test.history {
				t.Fatalf("claim hot path mutated unknown checkpoints: got %d want %d", remaining, test.history)
			}
			if details.writerReads != 0 {
				t.Fatalf("checkpoint objects read under the claim writer: %d", details.writerReads)
			}
		})
	}
}

func TestRunnerRank2NotStarvedByUnclaimableRank1Prefix(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name             string
		rank1Unavailable int
		rank1Ready       bool
		wantRank2Claimed bool
	}{
		{
			name:             "rank 1 unclaimable prefix exceeding quota yields to rank 2",
			rank1Unavailable: claimPreparationLimit/2 + 5,
			rank1Ready:       false,
			wantRank2Claimed: true,
		},
		{
			name:             "rank 1 and rank 2 both claimable lets rank 1 win",
			rank1Unavailable: 3,
			rank1Ready:       true,
			wantRank2Claimed: false,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
			rank1 := newNativeFixture(t, newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return now }}), "", "rank1-project")
			rank2 := newNativeFixture(t, rank1.service, rank1.project.OrganizationID, "rank2-project")

			r := prepareRunner(t, rank1, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
			r.enroll(t)
			r.reportCapacity(t)
			routing := runnerauth.RoutingChange{
				ExpectedRevision: 1,
				Routing: runnerauth.Routing{
					DisplayName:   "Multi-project runner",
					State:         "active",
					CapacityLimit: 2,
					ProjectIDs:    []tracker.ProjectID{rank1.project.ID, rank2.project.ID},
					ProjectRanks:  map[tracker.ProjectID]int{rank1.project.ID: 1, rank2.project.ID: 2},
				},
			}
			requireNativeStatus(t, performHubAPIRequest(t, rank1.service, http.MethodPut, r.identityPath()+"/routing", testHubAdminToken, routing), http.StatusOK)
			for _, f := range []nativeFixture{rank1, rank2} {
				approveHubTestPolicy(t, rank1.service, f.base+"/policy", hubTestPolicy())
			}

			for i := range scenario.rank1Unavailable {
				issue := rank1.create(t, fmt.Sprintf("rank1 unavailable %d", i))
				updateSelectionFixtureBody(t, rank1, issue, issue.Body+"\n<!-- detent:no-dispatch -->")
			}
			var rank1Ready tracker.NativeIssue
			if scenario.rank1Ready {
				rank1Ready = rank1.create(t, "rank1 ready work")
			}
			rank2Ready := rank2.create(t, "rank2 ready work")

			claim := tracker.NativeClaim{
				PolicyID:      hubTestPolicy().ID,
				MachineID:     r.binding.MachineID,
				SessionID:     "rank2-attempt",
				TTLSeconds:    90,
				ProtocolMajor: 2,
				Capabilities:  []string{"native_issues", "scoped_collaboration"},
			}
			response := performHubAPIRequest(t, rank1.service, http.MethodPost, rank2.base+"/claims", r.redemption.Credential, claim)
			if scenario.wantRank2Claimed {
				requireNativeStatus(t, response, http.StatusOK)
				var lease tracker.NativeLease
				decodeHubResponse(t, response, &lease)
				if lease.WorkItemID != rank2Ready.WorkItemID {
					t.Fatalf("rank 2 claimed %s, want %s", lease.WorkItemID, rank2Ready.WorkItemID)
				}
				return
			}
			requireNativeStatus(t, response, http.StatusConflict)
			claim.SessionID = "rank1-attempt"
			response = performHubAPIRequest(t, rank1.service, http.MethodPost, rank1.base+"/claims", r.redemption.Credential, claim)
			requireNativeStatus(t, response, http.StatusOK)
			var lease tracker.NativeLease
			decodeHubResponse(t, response, &lease)
			if lease.WorkItemID != rank1Ready.WorkItemID {
				t.Fatalf("rank 1 claimed %s, want %s", lease.WorkItemID, rank1Ready.WorkItemID)
			}
		})
	}
}

func TestRunnerAllowedOrdering(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name                          string
		firstPriority, secondPriority int
		firstRank, secondRank         int
		firstAge, secondAge           time.Duration
		allowed                       string
		wantFirst                     bool
		firstLanding, secondLanding   string
		localWork                     bool
		firstRework, secondRework     bool
	}{
		{"allowlist filters higher priority", 1, 4, 0, 1, -time.Hour, time.Hour, "second", false, "", "", false, false, false},
		{"empty allowlist runs nothing", 1, 4, 0, 1, -time.Hour, time.Hour, "empty", false, "", "", false, false, false},
		{"project capacity yields to another project", 1, 4, 0, 1, -time.Hour, time.Hour, "project-full", false, "", "", false, false, false},
		{"project rank beats issue priority", 2, 1, 0, 1, -time.Hour, time.Hour, "both", true, "", "", false, false, false},
		{"targeted work item honors project rank", 2, 1, 1, 3, -time.Hour, time.Hour, "targeted", true, "", "", false, false, false},
		{"targeted lower project in progress yields", 3, 1, 3, 1, time.Hour, -time.Hour, "targeted-in-progress", false, "", "", false, false, false},
		{"targeted lower project rework yields", 3, 1, 3, 1, time.Hour, -time.Hour, "targeted", false, "", "", false, true, false},
		{"targeted lower project landing yields", 3, 1, 3, 1, time.Hour, -time.Hour, "targeted", false, "reviewed", "", false, false, false},
		{"single provider candidate honors project rank", 2, 1, 1, 3, -time.Hour, time.Hour, "single-provider", true, "", "", false, false, false},
		{"single provider lower project in progress yields", 3, 1, 3, 1, time.Hour, -time.Hour, "single-provider-in-progress", false, "", "", false, false, false},
		{"single provider lower project rework yields", 3, 1, 3, 1, time.Hour, -time.Hour, "single-provider", false, "", "", false, true, false},
		{"single provider lower project landing yields", 3, 1, 3, 1, time.Hour, -time.Hour, "single-provider", false, "reviewed", "", false, false, false},
		{"foreign provider candidate competes", 2, 1, 1, 2, -time.Hour, time.Hour, "provider", true, "", "", false, false, false},
		{"provider claim honors runner rank override", 1, 2, 1, 2, -time.Hour, time.Hour, "provider-override", false, "", "", false, false, false},
		{"project rank breaks priority ties", 2, 2, 0, 1, time.Hour, -time.Hour, "both", true, "", "", false, false, false},
		{"organization runner follows organization rank", 2, 1, 0, 1, -time.Hour, time.Hour, "organization", true, "", "", false, false, false},
		{"runner rank override wins", 1, 2, 0, 1, -time.Hour, time.Hour, "override", false, "", "", false, false, false},
		{"issue priority breaks equal ranks", 2, 1, 0, 0, -time.Hour, time.Hour, "both", false, "", "", false, false, false},
		{"age breaks remaining ties", 2, 2, 0, 0, time.Hour, -time.Hour, "both", false, "", "", false, false, false},
		{"P2 rework then P0 todo then reviewed landing", 3, 1, 0, 0, time.Hour, -time.Hour, "both", true, "reviewed", "", true, false, false},
		{"higher project todo beats lower project landing", 3, 1, 3, 1, -time.Hour, time.Hour, "both", false, "reviewed", "", false, false, false},
		{"higher project rework beats lower project landing", 3, 1, 3, 1, -time.Hour, time.Hour, "both", false, "reviewed", "", false, false, true},
		{"landings follow project rank", 1, 3, 1, 0, -time.Hour, time.Hour, "both", false, "reviewed", "reviewed", false, false, false},
		{"landing priority precedes creation", 3, 2, 0, 0, -time.Hour, time.Hour, "both", false, "reviewed", "reviewed", false, false, false},
		{"landing creation breaks priority ties", 3, 3, 0, 0, -time.Hour, time.Hour, "both", true, "reviewed", "reviewed", false, false, false},
		{"authorized recovery competes as implementation", 1, 3, 0, 0, -time.Hour, time.Hour, "recovery", true, "missing version", "", false, false, false},
		{"missing landing version yields to implementation", 1, 3, 0, 0, -time.Hour, time.Hour, "both", false, "missing version", "", false, false, false},
		{"unreviewed landing yields to implementation", 1, 3, 0, 0, -time.Hour, time.Hour, "both", false, "missing review", "", false, false, false},
		{"failed landing check yields to implementation", 1, 3, 0, 0, -time.Hour, time.Hour, "both", false, "failed check", "", false, false, false},
		{"P2 rework beats P0 todo at equal project ranks", 3, 1, 0, 0, time.Hour, -time.Hour, "both", true, "", "", false, true, false},
		{"higher project todo beats lower project rework", 3, 1, 3, 1, -time.Hour, time.Hour, "both", false, "", "", false, true, false},
		{"rework follows project rank", 1, 3, 1, 0, -time.Hour, time.Hour, "both", false, "", "", false, true, true},
		{"rework priority precedes creation", 3, 2, 0, 0, -time.Hour, time.Hour, "both", false, "", "", false, true, true},
		{"rework creation breaks priority ties", 3, 3, 0, 0, -time.Hour, time.Hour, "both", true, "", "", false, true, true},
		{"higher project todo beats lower project in progress", 3, 1, 3, 1, time.Hour, -time.Hour, "in-progress", false, "", "", false, false, false},
		{"higher project in progress beats lower project rework", 1, 3, 1, 3, -time.Hour, time.Hour, "in-progress", true, "", "", false, false, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			targetMode := strings.TrimSuffix(scenario.allowed, "-in-progress")
			first := newDefaultNativeFixture(t, Config{})
			second := newNativeFixture(t, first.service, first.project.OrganizationID, "second")
			if scenario.firstLanding != "" || scenario.secondLanding != "" {
				first = newLandingCapacityFixture(t, first.service, "first-landings", false).nativeFixture
				second = newLandingCapacityFixture(t, first.service, "second-landings", false).nativeFixture
			}
			ops := []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat}
			if scenario.allowed == "recovery" {
				ops = append(ops, runnerauth.Collaborate)
			}
			r := prepareRunner(t, first, ops...)
			r.enroll(t)
			r.reportCapacity(t)
			allowed := []tracker.ProjectID{first.project.ID, second.project.ID}
			if scenario.allowed == "second" {
				allowed = []tracker.ProjectID{second.project.ID}
			}
			if scenario.allowed == "empty" {
				allowed = []tracker.ProjectID{}
			}
			routing := runnerauth.RoutingChange{ExpectedRevision: 1, Routing: runnerauth.Routing{DisplayName: "Runner", State: "active", CapacityLimit: 1, ProjectIDs: allowed}}
			if scenario.allowed == "project-full" {
				routing.ProjectCapacityLimits = map[tracker.ProjectID]int{first.project.ID: 0, second.project.ID: 1}
			}
			if scenario.allowed == "organization" || scenario.allowed == "override" || scenario.allowed == "provider-override" {
				routing.Scope = "organization"
				routing.ProjectIDs = nil
			}
			if scenario.allowed == "override" || scenario.allowed == "provider-override" {
				routing.ProjectRanks = map[tracker.ProjectID]int{first.project.ID: 2, second.project.ID: 0}
			}
			requireNativeStatus(t, performHubAPIRequest(t, first.service, http.MethodPut, r.identityPath()+"/routing", testHubAdminToken, runnerRoutingRequest{RoutingChange: routing, IdempotencyKey: "ordering"}), http.StatusOK)
			descriptor := hubTestPolicy()
			now := first.service.config.Clock()
			issues := make(map[tracker.ProjectID]tracker.NativeIssue)
			for _, project := range []struct {
				fixture        nativeFixture
				priority, rank int
				age            time.Duration
				landing        string
				rework         bool
			}{
				{first, scenario.firstPriority, scenario.firstRank, scenario.firstAge, scenario.firstLanding, scenario.firstRework},
				{second, scenario.secondPriority, scenario.secondRank, scenario.secondAge, scenario.secondLanding, scenario.secondRework},
			} {
				approveHubTestPolicy(t, first.service, project.fixture.base+"/policy", descriptor)
				if project.rework || (scenario.localWork && project.fixture.project.ID == first.project.ID) {
					states := append(HostedProjectStates(), tracker.NativeState{Name: "Rework", Dispatchable: true, Transitions: []string{"In Progress"}})
					if err := first.service.config.TenantRepository.WriteTenant(t.Context(), first.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
						record, err := w.ProjectRecord(t.Context(), project.fixture.project.ID)
						if err != nil {
							return err
						}
						record.States = states
						_, err = w.UpdateProjectRecord(t.Context(), record)
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				issue := project.fixture.create(t, "ready")
				if (scenario.allowed == "in-progress" || strings.HasSuffix(scenario.allowed, "-in-progress")) && project.fixture.project.ID == first.project.ID {

					issue = setSelectionFixtureState(t, first, issue.WorkItemID, "In Progress")
				}
				if project.rework {
					issue = setSelectionFixtureState(t, project.fixture, issue.WorkItemID, "Rework")
				}
				if project.landing != "" && project.landing != "missing version" {
					f := project.fixture
					credential, status, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(f.token), "", "")
					if err != nil {
						t.Fatalf("operator credential status=%d error=%v", status, err)
					}
					principal := credential.ID
					rules := tracker.ChangeReviewPolicy{PolicyID: descriptor.ID, RequireReview: true, RequiredChecks: []tracker.ChangeCheckSpec{{Name: "test", PrincipalID: principal, WorkflowID: "ci.yml", WorkflowSHA256: policy.Digest([]byte("trusted CI")), Source: "independent", MaxAgeSeconds: 3600}}}
					requireNativeStatus(t, performHubAPIRequest(t, first.service, http.MethodPut, f.base+"/change-review-policy", testHubAdminToken, tracker.ApproveChangeReviewPolicy{Mutation: tracker.Mutation{IdempotencyKey: "rules"}, Policy: rules}), http.StatusOK)
					path := f.base + "/work-items/" + string(issue.WorkItemID) + "/changes"
					response := performHubAPIRequest(t, first.service, http.MethodPost, path, f.token, tracker.CreateChange{Mutation: tracker.Mutation{IdempotencyKey: "change"}, Title: "Ready change"})
					requireNativeStatus(t, response, http.StatusOK)
					var change tracker.ChangeRequest
					decodeHubResponse(t, response, &change)
					cf := changeFixture{nativeFixture: f, issue: issue, change: change, path: path + "/" + change.ID}
					version := cf.publish(t, "publish", "", true)
					if project.landing != "missing review" {
						requireNativeStatus(t, performHubAPIRequest(t, first.service, http.MethodPost, cf.path+"/versions/"+version.ID+"/reviews", f.token, tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: "approve"}, Decision: "approved"}), http.StatusOK)
					}
					check := changeTestResult(version)
					if project.landing == "failed check" {
						check.Conclusion = "failure"
					}
					requireNativeStatus(t, performHubAPIRequest(t, first.service, http.MethodPost, cf.path+"/versions/"+version.ID+"/checks", f.token, check), http.StatusOK)
					if status := cf.detail(t).Summary.Status; (status == "reviewed") != (project.landing == "reviewed") {
						t.Fatalf("landing summary = %s for %s", status, project.landing)
					}
				}
				if project.landing != "" {
					issue = setSelectionFixtureState(t, project.fixture, issue.WorkItemID, "Merging")
				}
				issues[project.fixture.project.ID] = issue
				for _, statement := range []struct {
					sql  string
					args []any
				}{
					{"UPDATE projects SET scheduling_rank = $1 WHERE id = $2", []any{project.rank, project.fixture.project.ID}},
					{"UPDATE queue_entries SET priority_override = $1 WHERE work_item_id = $2", []any{project.priority - 1, issue.WorkItemID}},
					{"UPDATE issues SET native_created_at = $1 WHERE native_id = $2", []any{now.Add(project.age), issue.WorkItemID}},
					{"UPDATE queue_entries SET created_at = $1, updated_at = GREATEST(updated_at, $1) WHERE work_item_id = $2", []any{now.Add(project.age), issue.WorkItemID}},
				} {
					if _, err := usagePostgresAdmin(t, first.service).ExecContext(t.Context(), statement.sql, statement.args...); err != nil {
						t.Fatal(err)
					}
				}
			}
			if scenario.localWork {
				for _, work := range []struct {
					state    string
					priority int
				}{{"Rework", 2}, {"Todo", 0}} {
					issue := first.create(t, work.state)
					setSelectionFixtureState(t, first, issue.WorkItemID, work.state)
					if _, err := usagePostgresAdmin(t, first.service).ExecContext(t.Context(), "UPDATE queue_entries SET priority_override=$1 WHERE work_item_id=$2", work.priority, issue.WorkItemID); err != nil {
						t.Fatal(err)
					}
					if work.state == "Rework" {
						issues[first.project.ID] = issue
					}
				}
				for _, selection := range []struct {
					runner bool
					want   []string
				}{
					{true, []string{"Rework", "Todo", "ready"}},
					{false, []string{"Todo", "ready", "Rework"}},
				} {
					scope := hubscope.NativeScope{Organization: first.project.OrganizationID, Project: first.project.ID}
					query := claimstore.CandidateQuery{ProjectID: scope.Project, Scope: string(scope.Project), RunnerSelection: selection.runner, AvailableAt: now, Limit: 1}
					for _, want := range selection.want {
						var page claimstore.CandidatePage
						var title string
						if err := first.service.config.TenantRepository.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
							var err error
							page, err = reader.CandidatePage(t.Context(), query)
							if err != nil {
								return err
							}
							if len(page.Items) != 1 {
								t.Fatalf("candidate page = %+v", page)
							}
							item, err := reader.WorkItem(t.Context(), scope.Project, page.Items[0].WorkItemID)
							title = item.Title
							return err
						}); err != nil {
							t.Fatal(err)
						}
						query.After = page.Next
						if title != want {
							t.Fatalf("candidate = %s, want %s", title, want)
						}
					}
				}
			}
			claim := tracker.NativeClaim{PolicyID: descriptor.ID, MachineID: r.binding.MachineID, SessionID: "ordering", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}}
			loser, winner := first, second
			if scenario.wantFirst {
				loser, winner = second, first
			}
			if scenario.allowed == "provider" || scenario.allowed == "provider-override" || targetMode == "single-provider" {
				report := capacityReport(now)
				report.Models = append(report.Models, "gpt-6.1-sol")
				publishCapacity(t, first, r, report)
				claim = providerClaim(r, issues[loser.project.ID], "lower-provider")
				claim.WorkItemID = ""
				claim.ProviderCandidates = append(claim.ProviderCandidates, providerClaim(r, issues[winner.project.ID], "").ProviderCandidates[0])
			}
			requestClaim := func(project nativeFixture) tracker.NativeClaim {
				if targetMode != "targeted" && targetMode != "single-provider" {
					return claim
				}
				preview := claim
				preview.WorkItemID, preview.ProviderCandidates = "", nil
				response := performHubAPIRequest(t, first.service, http.MethodPost, project.base+"/claims/preview", r.redemption.Credential, tracker.NativeCapacityPreview{NativeClaim: preview})
				requireNativeStatus(t, response, http.StatusOK)
				var page tracker.NativeCapacityPage
				decodeHubResponse(t, response, &page)
				for _, issue := range page.Items {
					if issue.WorkItemID != issues[project.project.ID].WorkItemID {
						continue
					}
					if targetMode == "single-provider" {
						target := providerClaim(r, issue, claim.SessionID)
						target.WorkItemID = ""
						return target
					}
					preview.WorkItemID = issue.WorkItemID
					return preview
				}
				t.Fatal("project preview omitted its claimable work")
				return tracker.NativeClaim{}
			}
			assertRunnerAdmissionFacts(t, first, r)
			assertRunnerAdmissionFacts(t, second, r)
			response := performHubAPIRequest(t, first.service, http.MethodPost, loser.base+"/claims", r.redemption.Credential, requestClaim(loser))
			if response.Code == http.StatusOK {
				t.Fatalf("lower-ranked or unauthorized project acquired work: %s", response.Body.String())
			}
			if scenario.firstLanding != "" && scenario.firstLanding != "reviewed" {
				requireNativeStatus(t, response, http.StatusConflict)
			}
			assertRunnerAdmissionFacts(t, first, r)
			if scenario.allowed == "provider" || scenario.allowed == "provider-override" {
				claim.SessionID = "higher-provider"
			}
			response = performHubAPIRequest(t, first.service, http.MethodPost, winner.base+"/claims", r.redemption.Credential, requestClaim(winner))
			if scenario.allowed == "empty" {
				if response.Code == http.StatusOK {
					t.Fatal("empty allowlist acquired work")
				}
			} else {
				requireNativeStatus(t, response, http.StatusOK)
				var lease tracker.NativeLease
				decodeHubResponse(t, response, &lease)
				if lease.WorkItemID != issues[winner.project.ID].WorkItemID {
					t.Fatalf("claimed %s, want %s", lease.WorkItemID, issues[winner.project.ID].WorkItemID)
				}
				if min(scenario.firstRank, scenario.secondRank) == 1 && max(scenario.firstRank, scenario.secondRank) == 3 {
					for round := range 2 {
						requireNativeStatus(t, performHubAPIRequest(t, first.service, http.MethodPost, winner.base+"/leases/"+string(lease.ID)+"/release", r.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "released"}), http.StatusNoContent)
						claim.SessionID = fmt.Sprintf("freed-slot-%d", round)
						response = performHubAPIRequest(t, first.service, http.MethodPost, loser.base+"/claims", r.redemption.Credential, requestClaim(loser))
						requireNativeStatus(t, response, http.StatusConflict)
						response = performHubAPIRequest(t, first.service, http.MethodPost, winner.base+"/claims", r.redemption.Credential, requestClaim(winner))
						requireNativeStatus(t, response, http.StatusOK)
						decodeHubResponse(t, response, &lease)
						if lease.WorkItemID != issues[winner.project.ID].WorkItemID {
							t.Fatalf("freed slot claimed %s, want %s", lease.WorkItemID, issues[winner.project.ID].WorkItemID)
						}
					}
				}
				if targetMode == "targeted" || targetMode == "single-provider" {
					requireNativeStatus(t, performHubAPIRequest(t, first.service, http.MethodPost, winner.base+"/leases/"+string(lease.ID)+"/release", r.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "released"}), http.StatusNoContent)
					setSelectionFixtureState(t, winner, issues[winner.project.ID].WorkItemID, "Done")
					claim.SessionID = "lower-project-fallback"
					response = performHubAPIRequest(t, first.service, http.MethodPost, loser.base+"/claims", r.redemption.Credential, requestClaim(loser))
					requireNativeStatus(t, response, http.StatusOK)
					decodeHubResponse(t, response, &lease)
					if lease.WorkItemID != issues[loser.project.ID].WorkItemID || targetMode == "single-provider" && lease.ProviderReservation == nil {
						t.Fatalf("fallback claim = %+v", lease)
					}
					assertRunnerAdmissionFacts(t, first, r)
				}
			}
		})
	}
}

func TestRunnerStatelessKeysetContinuationNoCursorWrites(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	f := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	r := prepareRunnerForScope(t, f, "organization", runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	r.redemption.Capacity = 4
	r.enroll(t)
	r.reportCapacity(t)
	approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
	seed := f.create(t, "ineligible prefix 0")
	updateSelectionFixtureBody(t, f, seed, seed.Body+"\n<!-- detent:no-dispatch -->")
	if _, err := usagePostgresAdmin(t, f.service).ExecContext(t.Context(), `
		INSERT INTO issues (
			last_activity_at, id, created_at, updated_at, revision, native_created_at, native_updated_at,
			event_sequence, organization_id, native_id, project_id, number, native_source_key, title,
			issue_type, priority, body_object_key, issue_contract_object_key, report_context_object_key,
			actor_kind, actor_principal_id, provenance_provider, provenance_external_id, archived,
			workflow_state_name, terminal_entered_at, archive_restored_at, archive_restore_known,
			source_revision, source_scheduled, source_observed_at
		)
		SELECT
			last_activity_at, nextval('public.issues_id_seq'), created_at, updated_at, revision,
			native_created_at, native_updated_at, event_sequence, organization_id,
			'wi_00000000000000000000' || lpad(g::text, 12, '0'), project_id, number + g, native_source_key,
			'ineligible prefix ' || g::text, issue_type, priority, body_object_key,
			issue_contract_object_key, report_context_object_key, actor_kind, actor_principal_id,
			provenance_provider, provenance_external_id, archived, workflow_state_name,
			terminal_entered_at, archive_restored_at, archive_restore_known,
			source_revision, source_scheduled, source_observed_at
		FROM issues, generate_series(1, 504) AS g
		WHERE organization_id = $1 AND native_id = $2
	`, f.project.OrganizationID, seed.WorkItemID); err != nil {
		t.Fatalf("seed ineligible prefix: %v", err)
	}
	if _, err := usagePostgresAdmin(t, f.service).ExecContext(t.Context(), `
		INSERT INTO queue_entries (
			organization_id, project_id, work_item_id, scope, state, rank, priority_override, created_at, updated_at
		)
		SELECT
			organization_id, project_id, 'wi_00000000000000000000' || lpad(g::text, 12, '0'),
			scope, state, rank || lpad(g::text, 6, '0'), priority_override, created_at, updated_at
		FROM queue_entries, generate_series(1, 504) AS g
		WHERE organization_id = $1 AND work_item_id = $2
	`, f.project.OrganizationID, seed.WorkItemID); err != nil {
		t.Fatalf("seed ineligible queue entries: %v", err)
	}
	if _, err := usagePostgresAdmin(t, f.service).ExecContext(t.Context(), `
		INSERT INTO issue_claim_facts (
			organization_id, project_id, work_item_id, author_login, repository, assignees, dispatch_wait_since
		)
		SELECT
			organization_id, project_id, 'wi_00000000000000000000' || lpad(g::text, 12, '0'),
			author_login, repository, assignees, dispatch_wait_since
		FROM issue_claim_facts, generate_series(1, 504) AS g
		WHERE organization_id = $1 AND work_item_id = $2
	`, f.project.OrganizationID, seed.WorkItemID); err != nil {
		t.Fatalf("seed ineligible claim facts: %v", err)
	}
	ready := f.create(t, "eligible after 505 ineligible prefix items")
	if _, err := usagePostgresAdmin(t, f.service).ExecContext(t.Context(), "UPDATE issues SET native_created_at = $1 WHERE native_id = $2", now.Add(time.Minute), ready.WorkItemID); err != nil {
		t.Fatal(err)
	}
	request := tracker.NativeClaim{PolicyID: hubTestPolicy().ID, MachineID: r.binding.MachineID, SessionID: "stateless-keyset-1", TTLSeconds: 60, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}}
	claimed := false
	for attempt := range 3 {
		if attempt > 0 {
			edit := f.create(t, fmt.Sprintf("concurrent edit %d", attempt))
			updateSelectionFixtureBody(t, f, edit, edit.Body+"\n<!-- detent:no-dispatch -->")
		}
		request.SessionID = fmt.Sprintf("stateless-keyset-%d", attempt)
		response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, request)
		if response.Code == http.StatusConflict {
			now = now.Add(6 * time.Second)
			continue
		}
		requireNativeStatus(t, response, http.StatusOK)
		var lease tracker.NativeLease
		decodeHubResponse(t, response, &lease)
		if lease.WorkItemID != ready.WorkItemID {
			t.Fatalf("claimed %s, want %s", lease.WorkItemID, ready.WorkItemID)
		}
		claimed = true
		break
	}
	if !claimed {
		t.Fatal("eligible item behind 505 rejected items was starved")
	}
	request.SessionID = "stateless-keyset-empty"
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, request), http.StatusConflict)
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
		_, err := reader.SelectionCursor(t.Context(), r.binding.RunnerID, f.project.ID)
		if !errors.Is(err, corestore.ErrNotFound) {
			return fmt.Errorf("expected no persisted selection cursor, got err=%v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestNativeClaimResumesMissingDisposition(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	f := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	r := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	r.enroll(t)
	r.reportCapacity(t)
	approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
	unfinished := f.create(t, "unfinished attempt")
	ready := f.create(t, "healthy second candidate")
	other := f.create(t, "another queue")
	admin := usagePostgresAdmin(t, f.service)
	if _, err := admin.ExecContext(t.Context(), "UPDATE queue_entries SET rank='', priority_override=NULL WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3", f.project.OrganizationID, f.project.ID, unfinished.WorkItemID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(t.Context(), "UPDATE queue_entries SET scope='other' WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3", f.project.OrganizationID, f.project.ID, other.WorkItemID); err != nil {
		t.Fatal(err)
	}
	if _, err := usagePostgresAdmin(t, f.service).ExecContext(t.Context(), "UPDATE issues SET native_created_at = $1 WHERE native_id = $2", now.Add(time.Second), ready.WorkItemID); err != nil {
		t.Fatal(err)
	}
	attemptID := recordSelectionFixtureAttempt(t, f, r, unfinished, "succeeded", nil)
	if _, err := usagePostgresAdmin(t, f.service).ExecContext(t.Context(), "UPDATE native_attempts SET claim_disposition = NULL WHERE organization_id = $1 AND id = $2", f.project.OrganizationID, attemptID); err != nil {
		t.Fatal(err)
	}
	request := tracker.NativeClaim{PolicyID: hubTestPolicy().ID, MachineID: r.binding.MachineID, SessionID: "resume", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}}
	previewResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims/preview", r.redemption.Credential, tracker.NativeCapacityPreview{NativeClaim: request})
	requireNativeStatus(t, previewResp, http.StatusOK)
	var previewPage tracker.NativeCapacityPage
	decodeHubResponse(t, previewResp, &previewPage)
	if !slices.ContainsFunc(previewPage.Items, func(item tracker.NativeIssue) bool { return item.WorkItemID == unfinished.WorkItemID }) {
		t.Fatal("missing disposition or rank hid unfinished work in preview")
	}
	if slices.ContainsFunc(previewPage.Items, func(item tracker.NativeIssue) bool { return item.WorkItemID == other.WorkItemID }) {
		t.Fatal("preview admitted work outside the queue scope")
	}
	runtimeResp := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/"+string(unfinished.WorkItemID)+"/runtime", f.token, nil)
	requireNativeStatus(t, runtimeResp, http.StatusOK)
	var runtimeEvidence tracker.NativeRuntimeEvidence
	decodeHubResponse(t, runtimeResp, &runtimeEvidence)
	for _, adm := range runtimeEvidence.Admission {
		if adm.AnsweredExclusion != nil || adm.ReasonCode == "missing_claim_disposition" {
			t.Fatalf("missing disposition was reported as an answer: %+v", adm)
		}
	}
	request.WorkItemID = unfinished.WorkItemID
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, request)
	requireNativeStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	decodeHubResponse(t, response, &lease)
	if lease.WorkItemID != unfinished.WorkItemID {
		t.Fatalf("claimed %s, want unfinished item %s", lease.WorkItemID, unfinished.WorkItemID)
	}
	request.SessionID = "second-runner"
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, request), http.StatusConflict)
}

func TestRegisterNativeMachineScopedWakeupDoesNotWakeOtherProjects(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	first := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	second := newNativeFixture(t, first.service, first.project.OrganizationID, "unrelated-project")
	runnerA := prepareRunner(t, first, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	runnerA.enroll(t)
	runnerSameProject := prepareRunner(t, first, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	runnerSameProject.enroll(t)
	runnerB := prepareRunner(t, second, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	runnerB.enroll(t)
	orgKey := claimapi.DispatchNotificationKey(first.project.OrganizationID)
	projectAKey := claimapi.ProjectDispatchNotificationKey(first.project.OrganizationID, first.project.ID)
	projectBKey := claimapi.ProjectDispatchNotificationKey(first.project.OrganizationID, second.project.ID)
	runnerAKey := claimapi.RunnerDispatchNotificationKey(first.project.OrganizationID, runnerA.binding.RunnerID)
	runnerSameKey := claimapi.RunnerDispatchNotificationKey(first.project.OrganizationID, runnerSameProject.binding.RunnerID)
	runnerBKey := claimapi.RunnerDispatchNotificationKey(first.project.OrganizationID, runnerB.binding.RunnerID)

	register := func(capacity int, observedAt time.Time) {
		t.Helper()
		report := capacityReport(observedAt)
		payload := map[string]any{
			"id":                  runnerA.binding.MachineID,
			"hostname":            "host-a",
			"display_name":        "Runner A",
			"capacity":            capacity,
			"version":             "test",
			"backend_isolation":   runnerA.redemption.BackendIsolation,
			"provider_reports":    []providercapacity.Report{report},
			"checkout_repository": "example-org/example-repo",
		}
		requireNativeStatus(t, performHubAPIRequest(t, first.service, http.MethodPost, first.base+"/machines/register", runnerA.redemption.Credential, payload), http.StatusOK)
	}
	register(2, now)
	orgBefore := first.service.notifications.Cursor(orgKey)
	projectABefore := first.service.notifications.Cursor(projectAKey)
	projectBBefore := first.service.notifications.Cursor(projectBKey)
	runnerABefore := first.service.notifications.Cursor(runnerAKey)
	runnerSameBefore := first.service.notifications.Cursor(runnerSameKey)
	runnerBBefore := first.service.notifications.Cursor(runnerBKey)

	register(2, now.Add(time.Second))
	if first.service.notifications.Cursor(orgKey) != orgBefore || first.service.notifications.Cursor(projectAKey) != projectABefore || first.service.notifications.Cursor(runnerAKey) != runnerABefore || first.service.notifications.Cursor(runnerSameKey) != runnerSameBefore {
		t.Fatal("identical registration with updated observation timestamp sent dispatch wakeups")
	}

	register(4, now.Add(2*time.Second))
	if first.service.notifications.Cursor(orgKey) != orgBefore {
		t.Fatal("registration woke entire organization instead of affected runner")
	}
	if first.service.notifications.Cursor(projectAKey) != projectABefore || first.service.notifications.Cursor(runnerSameKey) != runnerSameBefore {
		t.Fatal("runner-local registration woke another runner waiting in the same project")
	}
	if first.service.notifications.Cursor(projectBKey) != projectBBefore || first.service.notifications.Cursor(runnerBKey) != runnerBBefore {
		t.Fatal("registration woke unrelated project or runner")
	}
	if first.service.notifications.Cursor(runnerAKey) == runnerABefore {
		t.Fatal("changed registration did not wake affected runner")
	}
	register(4, now.Add(-(providercapacity.MaxAge - 10*time.Second)))
	now = now.Add(20 * time.Second)
	runnerAStaleBefore := first.service.notifications.Cursor(runnerAKey)
	register(4, now)
	if first.service.notifications.Cursor(runnerAKey) == runnerAStaleBefore {
		t.Fatal("stale-to-fresh provider report transition with fresh heartbeat did not wake affected runner")
	}
}

func TestRankedShortlistResumesPastNinetySixRejectedForeignItems(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	higher := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	third := newNativeFixture(t, higher.service, higher.project.OrganizationID, "third-initially-empty")
	lower := newNativeFixture(t, higher.service, higher.project.OrganizationID, "lower-rank-project")
	r := prepareRunnerForScope(t, higher, "organization", runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	r.enroll(t)
	r.reportCapacity(t)
	admin := usagePostgresAdmin(t, higher.service)
	approveHubTestPolicy(t, higher.service, higher.base+"/policy", hubTestPolicy())
	approveHubTestPolicy(t, higher.service, third.base+"/policy", hubTestPolicy())
	approveHubTestPolicy(t, higher.service, lower.base+"/policy", hubTestPolicy())
	if _, err := admin.ExecContext(t.Context(), "UPDATE projects SET scheduling_rank = CASE WHEN id IN ($1, $2) THEN 1 ELSE 2 END WHERE organization_id = $3", higher.project.ID, third.project.ID, higher.project.OrganizationID); err != nil {
		t.Fatal(err)
	}
	var firstRejected tracker.NativeIssue
	for index := range 96 {
		issue := higher.create(t, fmt.Sprintf("higher rejected %d", index))
		issue = updateSelectionFixtureBody(t, higher, issue, issue.Body+"\n<!-- detent:no-dispatch -->")
		if index == 0 {
			firstRejected = issue
		}
	}
	ready97 := higher.create(t, "97th eligible higher-ranked item")
	if _, err := admin.ExecContext(t.Context(), "UPDATE issues SET native_created_at = $1 WHERE native_id = $2", now.Add(time.Minute), ready97.WorkItemID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(t.Context(), "UPDATE queue_entries SET created_at = $1, updated_at = $1 WHERE work_item_id = $2", now.Add(time.Minute), ready97.WorkItemID); err != nil {
		t.Fatal(err)
	}
	lowerIssue := lower.create(t, "lower ready work")
	claim := tracker.NativeClaim{PolicyID: hubTestPolicy().ID, MachineID: r.binding.MachineID, SessionID: "lower-attempt-1", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}}
	preview := func(want int) {
		t.Helper()
		resp := performHubAPIRequest(t, higher.service, http.MethodPost, lower.base+"/claims/preview", r.redemption.Credential, tracker.NativeCapacityPreview{NativeClaim: claim, CheckCapacity: true})
		requireNativeStatus(t, resp, http.StatusOK)
		var page tracker.NativeCapacityPage
		decodeHubResponse(t, resp, &page)
		if len(page.Items) != want || want == 1 && page.Items[0].WorkItemID != lowerIssue.WorkItemID {
			t.Fatalf("preview returned %d items, want %d matching local work", len(page.Items), want)
		}
	}
	preview(1)
	now = now.Add(6 * time.Second)
	claim.SessionID = "lower-attempt-2"
	requireNativeStatus(t, performHubAPIRequest(t, higher.service, http.MethodPost, lower.base+"/claims", r.redemption.Credential, claim), http.StatusConflict)
	preview(1)
	preview(0)
	requireNativeStatus(t, performHubAPIRequest(t, higher.service, http.MethodPost, lower.base+"/machines/"+string(r.binding.MachineID)+"/heartbeat", r.redemption.Credential, map[string]any{
		"display_name": "Runner", "capacity": 4, "version": "test", "backend_isolation": r.redemption.BackendIsolation,
		"admission": map[string]any{
			"context":         tracker.NativeAdmissionContext{WorkflowStates: []string{"Todo", "In Progress", "Rework"}, PolicyID: hubTestPolicy().ID, ObservedAt: now},
			"runner_revision": 1,
		},
	}), http.StatusOK)
	runtimeResp := performHubAPIRequest(t, higher.service, http.MethodGet, lower.base+"/work-items/"+string(lowerIssue.WorkItemID)+"/runtime", lower.token, nil)
	requireNativeStatus(t, runtimeResp, http.StatusOK)
	var runtimeEvidence tracker.NativeRuntimeEvidence
	decodeHubResponse(t, runtimeResp, &runtimeEvidence)
	if runtimeEvidence.Scheduling.Outcome == "ready" {
		t.Fatalf("explain/runtime reported ready on contested lower-ranked project: %+v", runtimeEvidence.Scheduling)
	}
	foundRunnerCompetition := false
	for _, adm := range runtimeEvidence.Admission {
		if adm.RunnerID == r.binding.RunnerID {
			if adm.Outcome != "unknown" || !slices.Contains(adm.Unavailable, "cross_project_priority_competition") {
				t.Fatalf("runner %s admission = %+v, want unknown with cross_project_priority_competition", r.binding.RunnerID, adm)
			}
			foundRunnerCompetition = true
		}
	}
	if !foundRunnerCompetition {
		t.Fatalf("runner %s missing from runtime admission: %+v", r.binding.RunnerID, runtimeEvidence.Admission)
	}
	setSelectionFixtureState(t, higher, ready97.WorkItemID, "Done")
	preview(1)
	thirdIssue := third.create(t, "newly added eligible work in previously empty higher project")
	if _, err := admin.ExecContext(t.Context(), "UPDATE issues SET native_created_at = $1 WHERE native_id = $2", now.Add(-time.Minute), thirdIssue.WorkItemID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(t.Context(), "UPDATE queue_entries SET created_at = $1, updated_at = $1 WHERE work_item_id = $2", now.Add(-time.Minute), thirdIssue.WorkItemID); err != nil {
		t.Fatal(err)
	}
	claim.SessionID = "lower-attempt-3b-third-project-invalidates"
	requireNativeStatus(t, performHubAPIRequest(t, higher.service, http.MethodPost, lower.base+"/claims", r.redemption.Credential, claim), http.StatusConflict)
	setSelectionFixtureState(t, third, thirdIssue.WorkItemID, "Done")
	preview(1)
	updateSelectionFixtureBody(t, higher, firstRejected, "now eligible after edit")
	claim.SessionID = "lower-attempt-4-invalidated"
	requireNativeStatus(t, performHubAPIRequest(t, higher.service, http.MethodPost, lower.base+"/claims", r.redemption.Credential, claim), http.StatusConflict)
	setSelectionFixtureState(t, higher, firstRejected.WorkItemID, "Done")
	extra := higher.create(t, "last rejected item")
	updateSelectionFixtureBody(t, higher, extra, extra.Body+"\n<!-- detent:no-dispatch -->")
	claim.SessionID = "local-after-rejections"
	requireNativeStatus(t, performHubAPIRequest(t, higher.service, http.MethodPost, lower.base+"/claims", r.redemption.Credential, claim), http.StatusOK)
}

func TestRankedShortlistEqualRankABCWithLateBudgetRefusal(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	local := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	foreign := newNativeFixture(t, local.service, local.project.OrganizationID, "equal-rank-foreign")
	r := prepareRunnerForScope(t, local, "organization", runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	r.enroll(t)
	r.reportCapacity(t)
	admin := usagePostgresAdmin(t, local.service)
	approveHubTestPolicy(t, local.service, local.base+"/policy", hubTestPolicy())
	approveHubTestPolicy(t, local.service, foreign.base+"/policy", hubTestPolicy())
	if _, err := admin.ExecContext(t.Context(), "UPDATE projects SET scheduling_rank = 1 WHERE organization_id = $1", local.project.OrganizationID); err != nil {
		t.Fatal(err)
	}
	localA := local.create(t, "local A rejected by late monthly budget")
	foreignB := foreign.create(t, "foreign B outranks local C")
	localC := local.create(t, "local C already budget admitted")
	if _, err := admin.ExecContext(t.Context(), "UPDATE issues SET native_created_at = $1 WHERE native_id = $2", now, localA.WorkItemID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(t.Context(), "UPDATE queue_entries SET created_at = $1, updated_at = $1 WHERE work_item_id = $2", now, localA.WorkItemID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(t.Context(), "UPDATE issues SET native_created_at = $1 WHERE native_id = $2", now.Add(time.Minute), foreignB.WorkItemID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(t.Context(), "UPDATE queue_entries SET created_at = $1, updated_at = $1 WHERE work_item_id = $2", now.Add(time.Minute), foreignB.WorkItemID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(t.Context(), "UPDATE issues SET native_created_at = $1 WHERE native_id = $2", now.Add(-5*time.Minute), localC.WorkItemID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(t.Context(), "UPDATE queue_entries SET created_at = $1, updated_at = $1 WHERE work_item_id = $2", now.Add(2*time.Minute), localC.WorkItemID); err != nil {
		t.Fatal(err)
	}
	setMonthlyBudgetFixture(t, local, false, budget.MonthlyPolicy{Enabled: true, Mode: budget.HardStop, TotalMicros: new(int64(0))})
	if err := local.service.config.TenantRepository.WriteTenant(t.Context(), local.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		itemC, err := w.WorkItem(t.Context(), local.project.ID, localC.WorkItemID)
		if err != nil {
			return err
		}
		return w.RecordBillingMonthlyAdmission(t.Context(), billingstore.MonthlyAdmission{
			OrganizationID: local.project.OrganizationID,
			IssueID:        tracker.WorkItemID(itemC.ID),
			AdmittedAt:     now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	claim := tracker.NativeClaim{PolicyID: hubTestPolicy().ID, MachineID: r.binding.MachineID, SessionID: "equal-rank-abc", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}}
	resp := performHubAPIRequest(t, local.service, http.MethodPost, local.base+"/claims", r.redemption.Credential, claim)
	requireNativeStatus(t, resp, http.StatusConflict)
	previewResp := performHubAPIRequest(t, local.service, http.MethodPost, local.base+"/claims/preview", r.redemption.Credential, tracker.NativeCapacityPreview{NativeClaim: claim, CheckCapacity: true})
	requireNativeStatus(t, previewResp, http.StatusOK)
	var previewPage tracker.NativeCapacityPage
	decodeHubResponse(t, previewResp, &previewPage)
	for _, item := range previewPage.Items {
		if item.WorkItemID == localC.WorkItemID {
			t.Fatalf("capacity-checked preview included %s ahead of higher-ranked foreign candidate %s", localC.WorkItemID, foreignB.WorkItemID)
		}
	}
	requireNativeStatus(t, performHubAPIRequest(t, local.service, http.MethodPost, local.base+"/machines/"+string(r.binding.MachineID)+"/heartbeat", r.redemption.Credential, map[string]any{
		"display_name": "Runner", "capacity": 4, "version": "test", "backend_isolation": r.redemption.BackendIsolation,
		"admission": map[string]any{
			"context":         tracker.NativeAdmissionContext{WorkflowStates: []string{"Todo"}, PolicyID: hubTestPolicy().ID, ObservedAt: now},
			"runner_revision": 1,
		},
	}), http.StatusOK)
	runtimeResp := performHubAPIRequest(t, local.service, http.MethodGet, local.base+"/work-items/"+string(localA.WorkItemID)+"/runtime", local.token, nil)
	requireNativeStatus(t, runtimeResp, http.StatusOK)
	var runtimeEvidence tracker.NativeRuntimeEvidence
	decodeHubResponse(t, runtimeResp, &runtimeEvidence)
	foundEqualRankCompetition := false
	for _, adm := range runtimeEvidence.Admission {
		if adm.RunnerID == r.binding.RunnerID {
			if adm.Outcome != "unknown" || !slices.Contains(adm.Unavailable, "cross_project_priority_competition") {
				t.Fatalf("equal-rank runtime admission for %s = %+v, want unknown with cross_project_priority_competition", r.binding.RunnerID, adm)
			}
			foundEqualRankCompetition = true
		}
	}
	if !foundEqualRankCompetition {
		t.Fatalf("runner %s missing from equal-rank runtime admission: %+v", r.binding.RunnerID, runtimeEvidence.Admission)
	}
}

func TestDurableVersionSourceInvalidationPersistsAcrossHubInstances(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	details := &memoryRunDetails{}
	svc1 := newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return now }, RunDetails: details})
	f := newNativeFixture(t, svc1, "", "durable-invalidation")
	r := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	r.enroll(t)
	r.reportCapacity(t)
	other := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	other.enroll(t)
	other.reportCapacity(t)
	approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
	issue := f.create(t, "durable source invalidation")
	dirty := &tracker.NativeCheckpoint{Resume: "resume_session", WorktreeState: "dirty", Storage: "local_only", Availability: "available", ExternalEffect: "none", EffectState: "none", HeadSHA: strings.Repeat("b", 40)}
	recordSelectionFixtureAttempt(t, f, r, issue, "failed", dirty)
	path := f.base + "/work-items/" + string(issue.WorkItemID) + "/changes"
	response := performHubAPIRequest(t, f.service, http.MethodPost, path, f.token, tracker.CreateChange{Mutation: tracker.Mutation{IdempotencyKey: "inv-chg"}, Title: "Invalidation change"})
	requireNativeStatus(t, response, http.StatusOK)
	var change tracker.ChangeRequest
	decodeHubResponse(t, response, &change)
	cf := changeFixture{nativeFixture: f, issue: issue, change: change, path: path + "/" + change.ID}
	version := cf.publish(t, "inv-ver", "", true)

	var versionRow eventstore.Version
	var itemRow corestore.WorkItem
	if err := svc1.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
		var err error
		if itemRow, err = reader.WorkItem(t.Context(), f.project.ID, issue.WorkItemID); err != nil {
			return err
		}
		versionRow, err = reader.Version(t.Context(), change.ID, version.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	details.mu.Lock()
	delete(details.data, versionRow.SourceObjectKey)
	details.mu.Unlock()
	downloadResp := performHubAPIRequest(t, svc1, http.MethodGet, cf.path+"/versions/"+version.ID+"/source", f.token, nil)
	if downloadResp.Code == http.StatusOK {
		t.Fatalf("source download succeeded after bundle deletion: %s", downloadResp.Body.String())
	}

	svc2 := cloneServiceWithConfig(t, svc1, nil)
	facts, err := claimsource.Read(t.Context(), claimsource.Deps{
		Repository: svc2.config.TenantRepository,
		Details:    details,
	}, f.project.OrganizationID, f.project.ID, itemRow)
	if err != nil {
		t.Fatalf("second Hub instance claimsource.Read() error = %v", err)
	}
	if facts.VersionStored {
		t.Fatal("second Hub instance treated durably invalidated bundle as VersionStored=true")
	}

	claim := func(target runnerFixture, session string) *httptest.ResponseRecorder {
		return performHubAPIRequest(t, svc2, http.MethodPost, f.base+"/claims", target.redemption.Credential, tracker.NativeClaim{PolicyID: hubTestPolicy().ID, MachineID: target.binding.MachineID, SessionID: session, TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}})
	}
	requireNativeStatus(t, claim(other, "other-on-second-hub"), http.StatusOK)
}

func TestRankedShortlistBeyondSixteenCompetingProjects(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	base := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	r := prepareRunnerForScope(t, base, "organization", runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	r.enroll(t)
	r.reportCapacity(t)
	admin := usagePostgresAdmin(t, base.service)
	approveHubTestPolicy(t, base.service, base.base+"/policy", hubTestPolicy())
	if _, err := admin.ExecContext(t.Context(), "UPDATE projects SET scheduling_rank = 19 WHERE id = $1", base.project.ID); err != nil {
		t.Fatal(err)
	}
	base.create(t, "lowest rank project work")
	for rank := 1; rank <= 17; rank++ {
		empty := newNativeFixture(t, base.service, base.project.OrganizationID, fmt.Sprintf("empty-rank-%d", rank))
		approveHubTestPolicy(t, base.service, empty.base+"/policy", hubTestPolicy())
		if _, err := admin.ExecContext(t.Context(), "UPDATE projects SET scheduling_rank = $1 WHERE id = $2", rank, empty.project.ID); err != nil {
			t.Fatal(err)
		}
	}
	winner := newNativeFixture(t, base.service, base.project.OrganizationID, "rank-18-winner")
	approveHubTestPolicy(t, base.service, winner.base+"/policy", hubTestPolicy())
	if _, err := admin.ExecContext(t.Context(), "UPDATE projects SET scheduling_rank = 18 WHERE id = $1", winner.project.ID); err != nil {
		t.Fatal(err)
	}
	winnerIssue := winner.create(t, "rank 18 ready work")
	claim := tracker.NativeClaim{PolicyID: hubTestPolicy().ID, MachineID: r.binding.MachineID, SessionID: "beyond-16-lower", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}}
	requireNativeStatus(t, performHubAPIRequest(t, base.service, http.MethodPost, base.base+"/claims", r.redemption.Credential, claim), http.StatusConflict)
	claim.SessionID = "beyond-16-winner"
	response := performHubAPIRequest(t, base.service, http.MethodPost, winner.base+"/claims", r.redemption.Credential, claim)
	requireNativeStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	decodeHubResponse(t, response, &lease)
	if lease.WorkItemID != winnerIssue.WorkItemID {
		t.Fatalf("claimed %s, want %s", lease.WorkItemID, winnerIssue.WorkItemID)
	}
}

func recordSelectionFixtureAttempt(t *testing.T, f nativeFixture, r runnerFixture, item tracker.NativeIssue, outcome string, checkpoint *tracker.NativeCheckpoint) string {
	t.Helper()
	now := f.service.config.Clock()
	attemptID, runID := hubapi.NewID("attempt"), hubapi.NewID("run")
	var lease leasestore.Lease
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		stored, err := w.WorkItem(t.Context(), f.project.ID, item.WorkItemID)
		if err != nil {
			return err
		}
		lease, err = w.Claim(t.Context(), leasestore.Claim{IssueID: stored.ID, ExpectedRevision: stored.Revision, MachineID: string(r.binding.MachineID), SessionID: hubapi.NewID("selection-session"), LeaseID: hubapi.NewID("lease"), TTL: time.Hour})
		if err != nil {
			return err
		}
		if err := w.AssignRunnerLease(t.Context(), runnerstore.LeaseAssignment{OrganizationID: f.project.OrganizationID, LeaseID: lease.LeaseID, RunnerID: r.binding.RunnerID, AssignedAt: now}); err != nil {
			return err
		}
		return w.BindLeasePolicy(t.Context(), policystore.LeasePolicy{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, LeaseID: tracker.LeaseID(lease.LeaseID), PolicyID: hubTestPolicy().ID, BoundAt: now})
	}); err != nil {
		t.Fatal(err)
	}
	var checkpointRef attachment.ArchiveReference
	if checkpoint != nil {
		var err error
		checkpointRef, err = f.service.RunDetailStore().StoreDetail(t.Context(), string(f.project.OrganizationID), historyTestJSON(t, checkpoint))
		if err != nil {
			t.Fatal(err)
		}
	}
	for index, kind := range []string{"run.started", "run.finished"} {
		run := tracker.NativeRunData{AttemptID: attemptID, RunID: runID, Sequence: int64(index + 1), LeaseID: tracker.LeaseID(lease.LeaseID), FencingToken: tracker.FencingToken(lease.FencingToken), PolicyID: hubTestPolicy().ID, MachineID: r.binding.MachineID, RunnerID: r.binding.RunnerID, SessionID: lease.SessionID, Identity: &tracker.NativeExecutionIdentity{Role: "code", Backend: "example", Model: "example-model"}}
		status := "running"
		if index == 1 {
			run.Outcome, run.Handoff, status = outcome, checkpoint, outcome
		}
		ref, err := f.service.RunDetailStore().StoreDetail(t.Context(), string(f.project.OrganizationID), historyTestJSON(t, run))
		if err != nil {
			t.Fatal(err)
		}
		event, err := eventstore.NewContent(f.service.RunDetailStore()).PrepareEvent(t.Context(), f.project.OrganizationID, historyTestJSON(t, tracker.CollaborationEvent{ID: hubapi.NewID("event"), OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, AggregateID: item.WorkItemID, Type: kind, SchemaVersion: 1, Actor: tracker.Actor{Kind: "runner", PrincipalID: r.binding.RunnerID}, RecordedAt: now, Data: tracker.CollaborationData{Run: &run}}))
		if err != nil {
			t.Fatal(err)
		}
		record := leasestore.AttemptEvent{ID: attemptID, Fence: leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, RunID: runID, Sequence: run.Sequence, Status: status, PayloadObjectKey: ref.Key, PayloadReference: ref}
		if index == 0 {
			record.StartedAt = now
		}
		if index == 1 && checkpoint != nil {
			record.CheckpointObjectKey, record.CheckpointReference, record.CheckpointPreservesSource = new(checkpointRef.Key), checkpointRef, new(checkpoint.PreservesSource())
		}
		if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			if _, err := w.RecordAttempt(t.Context(), record); err != nil {
				return err
			}
			if _, err := w.AppendEvent(t.Context(), event); err != nil {
				return err
			}
			if index == 1 {
				_, err := w.Release(t.Context(), record.Fence, "completed")
				return err
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	return attemptID
}

func updateSelectionFixtureBody(t *testing.T, f nativeFixture, item tracker.NativeIssue, body string) tracker.NativeIssue {
	t.Helper()
	return writeSelectionFixtureRecord(t, f, item.WorkItemID, func(_ tenantstore.Writer, row *corestore.WorkItem, snapshot *tracker.NativeIssue) error {
		key := "body-" + body
		row.BodyObjectKey = &key
		snapshot.Body = body
		return nil
	})
}

func setSelectionFixtureState(t *testing.T, f nativeFixture, item tracker.NativeWorkItemID, state string) tracker.NativeIssue {
	t.Helper()
	return writeSelectionFixtureRecord(t, f, item, func(w tenantstore.Writer, row *corestore.WorkItem, snapshot *tracker.NativeIssue) error {
		project, err := w.ProjectRecord(t.Context(), f.project.ID)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(project.States, func(candidate tracker.NativeState) bool { return candidate.Name == state }) {
			project.States = append(project.States, tracker.NativeState{Name: state, Dispatchable: state != "Done", Terminal: state == "Done"})
			if _, err := w.UpdateProjectRecord(t.Context(), project); err != nil {
				return err
			}
		}
		row.WorkflowStateName, snapshot.State = &state, state
		queue, err := w.QueueEntry(t.Context(), f.project.ID, item, string(f.project.ID))
		if err != nil {
			return err
		}
		queue.State = state
		return w.PutQueueEntry(t.Context(), queue)
	})
}

func writeSelectionFixtureRecord(t *testing.T, f nativeFixture, item tracker.NativeWorkItemID, change func(tenantstore.Writer, *corestore.WorkItem, *tracker.NativeIssue) error) tracker.NativeIssue {
	t.Helper()
	snapshot := readWorkItem(t, f, item, "")
	var updated corestore.WorkItem
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		row, err := w.WorkItem(t.Context(), f.project.ID, item)
		if err != nil {
			return err
		}
		if err := change(w, &row, &snapshot); err != nil {
			return err
		}
		updated, err = w.UpdateWorkItem(t.Context(), row)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	snapshot.Revision, snapshot.UpdatedAt, snapshot.LastActivityAt = tracker.Revision(updated.Revision), updated.NativeUpdatedAt, updated.LastActivityAt
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	version, err := eventstore.NewContent(f.service.RunDetailStore()).PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: item, RecordID: string(item), Revision: updated.Revision}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		if _, err := w.CreateCollaborationVersion(t.Context(), version); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return snapshot
}
