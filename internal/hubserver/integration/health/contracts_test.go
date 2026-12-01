package health_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/healthsignals"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/issueorigin"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type releaseVerifierFixture struct {
	input tracker.ReleasePickInput
}

func (v *releaseVerifierFixture) Reconcile(context.Context, hubserver.ReconcileRequest) (hubserver.ReconcileSnapshot, error) {
	return hubserver.ReconcileSnapshot{}, nil
}

func (v *releaseVerifierFixture) VerifyReleasePick(_ context.Context, input tracker.ReleasePickInput) error {
	if input != v.input {
		return hubserver.ErrReleasePickMismatch
	}
	return nil
}

func (v *releaseVerifierFixture) VerifyReleasePickRefresh(ctx context.Context, _, input tracker.ReleasePickInput) error {
	return v.VerifyReleasePick(ctx, input)
}

func TestHealthContractsLiveInputs(t *testing.T) {
	t.Parallel()
	t.Run("release delegation", func(t *testing.T) {
		clock := hubtest.NewClock(time.Now().UTC().Truncate(time.Microsecond))
		verifier := &releaseVerifierFixture{}
		h := hubfixture.NewHostedSecurity(t, func(cfg *hubfixture.Config) {
			cfg.ReconcileBackend = verifier
			cfg.Clock = clock.Now
		})
		owner := h.User(t, "owner", "owner", "owner@example.test", "write", "")
		organization := h.Primary
		now := h.Now().UTC()
		if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
			project, err := w.ProjectRecord(t.Context(), h.Project)
			if err != nil {
				return err
			}
			project.Core.RequireDependencies = true
			project.Settings.CheckoutRepository = "example-org/example-project"
			_, err = w.UpdateProjectRecord(t.Context(), project)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		create := func(key string) tracker.NativeIssue {
			t.Helper()
			response := h.Request(t, owner, http.MethodPost, h.Base+"/work-items", tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: key}, Title: "Example " + key, Body: hubfixture.IssueBody(), State: "Todo"})
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var issue tracker.NativeIssue
			hubfixture.Decode(t, response, &issue)
			return issue
		}
		source, delivery := create("source"), create("delivery")
		hubfixture.RequireStatus(t, h.Request(t, owner, http.MethodPut, h.Base+"/change-review-policy", tracker.ApproveChangeReviewPolicy{Mutation: tracker.Mutation{IdempotencyKey: "release-review-policy"}, Policy: tracker.ChangeReviewPolicy{PolicyID: hubfixture.Policy().ID, RequireReview: true}}), http.StatusOK)

		response := h.Request(t, owner, http.MethodPost, h.Base+"/work-items/"+string(source.WorkItemID)+"/changes", tracker.CreateChange{Mutation: tracker.Mutation{IdempotencyKey: "source-change"}, Title: "Example source change"})
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var change tracker.ChangeRequest
		hubfixture.Decode(t, response, &change)
		content := eventstore.NewContent(h.Config.RunDetails)
		if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
			hash := apikey.HashToken("example-release-runner")
			if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: "release-runner-token", Name: "Runner", Hash: hash, Fingerprint: hubapi.TokenFingerprint(hash), Scope: "worker", NativeOnly: true, CreatedAt: now, UpdatedAt: now, ProjectAccess: "all", Kind: "service"}); err != nil {
				return err
			}
			if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{OrganizationID: organization, ID: "release-enrollment", RunnerID: "release-runner", MachineID: "release-machine", TokenHash: apikey.HashToken("example-enrollment"), Scope: "organization", Operations: []string{"read"}, CreatedAt: now, ExpiresAt: now.Add(time.Hour), CreatedBy: "example-admin"}); err != nil {
				return err
			}
			if err := w.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: organization, ID: "release-machine", Hostname: "example", Capacity: 1, Version: "example"}); err != nil {
				return err
			}
			if err := w.CreateRunnerIdentity(t.Context(), runnerstore.Identity{OrganizationID: organization, RunnerID: "release-runner", MachineID: "release-machine", TokenID: "release-runner-token", EnrollmentID: "release-enrollment", Scope: "organization", Operations: []string{"read"}, DisplayName: "Example runner", CapacityLimit: 1, ReportedCapacity: 1, OS: "linux", Architecture: "amd64", CreatedAt: now, ExpiresAt: now.Add(time.Hour), LastHeartbeatAt: now}); err != nil {
				return err
			}
			return w.ReplaceRunnerCheckoutReport(t.Context(), runnerstore.CheckoutReport{OrganizationID: organization, RunnerID: "release-runner", ProjectID: h.Project, Repository: "example-org/example-project", ReportedAt: now})
		}); err != nil {
			t.Fatal(err)
		}

		version := tracker.ChangeVersion{ID: hubapi.NewID("version"), ChangeID: change.ID, Number: 1, ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), Repository: "https://github.com/example-org/example-project", PolicyID: hubfixture.Policy().ID}, Actor: tracker.Actor{Kind: "human", PrincipalID: "source-author"}, CreatedAt: now}
		raw, err := json.Marshal(version)
		if err != nil {
			t.Fatal(err)
		}
		preparedVersion, err := content.PrepareVersion(t.Context(), organization, raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
			src, err := w.WorkItem(t.Context(), h.Project, source.WorkItemID)
			if err != nil {
				return err
			}
			src.WorkflowStateName = new("Done")
			if _, err = w.UpdateWorkItem(t.Context(), src); err != nil {
				return err
			}
			if _, err = w.CreateVersion(t.Context(), preparedVersion); err != nil {
				return err
			}
			ch, err := w.Change(t.Context(), change.ID)
			if err != nil {
				return err
			}
			ch.CurrentVersionID = &preparedVersion.ID
			ch.LandedVersionID = &preparedVersion.ID
			ch.LandedAt = &now
			ch.LandedHeadSHA = &preparedVersion.HeadSHA
			ch.LandedMergeSHA = new(strings.Repeat("c", 40))
			ch.LandedBaseRef = new("develop")
			if _, err = w.UpdateChange(t.Context(), ch); err != nil {
				return err
			}
			return w.SetRelationship(t.Context(), corestore.Relationship{OrganizationID: organization, ProjectID: h.Project, WorkItemID: delivery.WorkItemID, RelatedProjectID: h.Project, RelatedWorkItemID: source.WorkItemID, Type: "dependency"}, "add", now)
		}); err != nil {
			t.Fatal(err)
		}

		prompt := "## Release delivery contract\nVerified release picks of reviewed develop fixes may receive the approved delivery contract.\n### Acceptance criteria\nDeliver only the verified source.\n### Must not break\nPreserve gates.\n### How we know it worked\nThe associated pick passes review."
		workflowCfg := config.Default()
		workflowCfg.Tracker.Kind = config.TrackerHubNative
		descriptor, err := config.ResolvePolicy(config.Workflow{Config: workflowCfg, SharedPrompt: prompt, Authored: &policy.Authored{Version: 1, Digest: policy.Digest([]byte(prompt))}})
		if err != nil {
			t.Fatal(err)
		}
		prepared, err := content.PrepareProjectPolicy(t.Context(), organization, descriptor)
		if err != nil {
			t.Fatal(err)
		}
		prepared.ProjectID, prepared.ApprovedBy, prepared.ApprovedAt = h.Project, "example-owner", h.Now()
		if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(writer tenantstore.Writer) error {
			current, err := writer.ProjectPolicy(t.Context(), h.Project)
			if err != nil {
				return err
			}
			return writer.ApproveProjectPolicy(t.Context(), prepared, current.PolicyID)
		}); err != nil {
			t.Fatal(err)
		}
		contract, err := config.ResolvePolicyIssueContract(descriptor)
		if err != nil || contract.ReleaseDeliveryBody() == "" {
			t.Fatalf("release contract unavailable: %v", err)
		}

		itemPath := h.Base + "/work-items/" + string(delivery.WorkItemID)
		deliveryBody := issueorigin.Stamp(contract.ReleaseDeliveryBody(), issueorigin.Origin{Kind: "worker", Fingerprint: "release-delivery"})
		hubfixture.RequireStatus(t, h.Request(t, owner, http.MethodPatch, itemPath, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "delivery-body"}, ExpectedRevision: delivery.Revision, Body: &deliveryBody}), http.StatusOK)
		hubfixture.Decode(t, h.Request(t, owner, http.MethodGet, itemPath, nil), &delivery)
		delivery.IssueContract = nil
		delivery.Revision++
		deliveryRaw, err := json.Marshal(delivery)
		if err != nil {
			t.Fatal(err)
		}
		deliveryVersion, err := content.PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{OrganizationID: organization, ProjectID: h.Project, WorkItemID: delivery.WorkItemID, RecordID: string(delivery.WorkItemID), Revision: int64(delivery.Revision)}, deliveryRaw)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
			row, err := w.WorkItem(t.Context(), h.Project, delivery.WorkItemID)
			if err != nil {
				return err
			}
			row.IssueContractObjectKey = nil
			updated, err := w.UpdateWorkItem(t.Context(), row)
			if err != nil {
				return err
			}
			if updated.Revision != int64(delivery.Revision) {
				return corestore.ErrRevisionConflict
			}
			_, err = w.CreateCollaborationVersion(t.Context(), deliveryVersion)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		hubfixture.RequireStatus(t, h.Request(t, owner, http.MethodGet, itemPath, nil), http.StatusOK)
		hubfixture.Decode(t, h.Request(t, owner, http.MethodGet, itemPath, nil), &delivery)

		var currentRules tracker.ChangeReviewPolicy
		hubfixture.Decode(t, h.Request(t, owner, http.MethodGet, h.Base+"/change-review-policy", nil), &currentRules)
		hubfixture.RequireStatus(t, h.Request(t, owner, http.MethodPut, h.Base+"/change-review-policy", tracker.ApproveChangeReviewPolicy{Mutation: tracker.Mutation{IdempotencyKey: "live-release-review"}, ExpectedID: currentRules.ID, Policy: tracker.ChangeReviewPolicy{PolicyID: descriptor.ID, RequireReview: true}}), http.StatusOK)

		associateRequest := tracker.AssociateReleasePick{Mutation: tracker.Mutation{IdempotencyKey: "associate-release"}, ExpectedRevision: delivery.Revision, ReleasePickInput: tracker.ReleasePickInput{SourceIssueID: source.WorkItemID, SourceChangeID: change.ID, SourceMergeSHA: strings.Repeat("c", 40), Repository: version.Repository, PRNumber: 7, HeadRef: "pick/example", HeadSHA: strings.Repeat("d", 40), BaseRef: "release/v1.2", BaseSHA: strings.Repeat("e", 40), FrozenSHA: strings.Repeat("f", 40)}}
		verifier.input = associateRequest.ReleasePickInput
		hubfixture.RequireStatus(t, h.Request(t, owner, http.MethodPost, itemPath+"/release-pick", associateRequest), http.StatusOK)
		hubfixture.Decode(t, h.Request(t, owner, http.MethodGet, itemPath, nil), &delivery)
		if delivery.IssueContract == nil || delivery.IssueContract.ReleaseDelivery == nil || delivery.IssueContract.ReleaseDelivery.PolicyID != descriptor.ID || !strings.Contains(delivery.Body, "Acceptance criteria") {
			t.Fatalf("verified release delegation missing: %+v", delivery.IssueContract)
		}

		binding := runnerauth.NewBinding()
		runnerToken, err := apikey.GenerateToken()
		if err != nil {
			t.Fatal(err)
		}
		enrollResp := h.Request(t, owner, http.MethodPost, "/api/v2/organizations/org_security/runner-enrollments", runnerauth.EnrollmentRequest{Scope: "projects", Binding: binding, ProjectIDs: []tracker.ProjectID{h.Project}, Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat}, TTLSeconds: 60})
		hubfixture.RequireStatus(t, enrollResp, http.StatusCreated)
		var enrollment runnerauth.Enrollment
		hubfixture.Decode(t, enrollResp, &enrollment)
		hubfixture.RequireStatus(t, h.Hub.Request(t, http.MethodPost, "/api/v2/organizations/org_security/runner-enrollments/redeem", enrollment.Token, runnerauth.Redemption{BackendIsolation: isolation.Report{"test": {isolation.Sandbox, isolation.NativeTrusted}}, Binding: binding, Credential: runnerToken, Hostname: "example-host", DisplayName: "Example runner", Capacity: 2, Version: "test"}), http.StatusCreated)
		hubfixture.RequireStatus(t, h.Hub.Request(t, http.MethodPost, h.Base+"/machines/"+string(binding.MachineID)+"/heartbeat", runnerToken, map[string]any{"display_name": "Example runner", "capacity": 2, "version": "test", "backend_isolation": isolation.Report{"test": {isolation.Sandbox, isolation.NativeTrusted}}, "capacity_configuration": runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 2, ClientLimit: 2, RuntimeLimit: 2, Manageable: true, ObservedAt: now}, "admission": map[string]any{"context": tracker.NativeAdmissionContext{PolicyID: descriptor.ID, ObservedAt: now, WorkflowStates: []string{"Todo"}}, "runner_revision": 1}}), http.StatusOK)

		feature := h.Service.HealthPageMaintenanceFeature()
		tenant := hubmaintenance.Tenant{Organization: string(organization), Generation: 1}
		budget := hubmaintenance.Budget{Items: hubmaintenance.ItemLimit, Bytes: hubmaintenance.ByteLimit}
		for step, wantAllowed := range []bool{false, true, true} {
			if step < 2 {
				operation := "remove"
				if step == 1 {
					operation = "add"
				}
				if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(writer tenantstore.Writer) error {
					if err := writer.LockRelationshipGraph(t.Context()); err != nil {
						return err
					}
					if err := writer.LockWorkItemProject(t.Context(), h.Project); err != nil {
						return err
					}
					return writer.SetRelationship(t.Context(), corestore.Relationship{OrganizationID: organization, ProjectID: h.Project, WorkItemID: delivery.WorkItemID, RelatedProjectID: h.Project, RelatedWorkItemID: source.WorkItemID, Type: "dependency"}, operation, h.Now())
				}); err != nil {
					t.Fatal(err)
				}
			}
			clock.Advance(healthsignals.Interval)
			for range 12 {
				if _, err := feature.Step(budget.Context(t.Context(), tenant), tenant, budget); err != nil {
					t.Fatal(err)
				}
			}
			findingsResp := h.Request(t, owner, http.MethodGet, h.Base+"/health/findings?state=open&limit=100", nil)
			hubfixture.RequireStatus(t, findingsResp, http.StatusOK)
			var page healthsignals.FindingsPage
			hubfixture.Decode(t, findingsResp, &page)
			waiting := false
			for _, finding := range page.Items {
				if finding.Signal == "unanswered_human_wait" && finding.Subject.ID == string(delivery.WorkItemID) {
					waiting = true
				}
			}
			if waiting == wantAllowed {
				t.Fatalf("health release contract reused stale association: step=%d waiting=%t allowed=%t", step, waiting, wantAllowed)
			}
		}
	})
}
