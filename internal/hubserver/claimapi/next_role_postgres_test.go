package claimapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/orgsettings"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/projectsettings"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestMain(m *testing.M) {
	pgstoretest.Main(m)
}

type nextRoleTestFixture struct {
	repo            *postgres.Repository
	details         *memoryClaimDetails
	deps            Deps
	org             tracker.OrganizationID
	now             time.Time
	modelSelections map[tracker.ProjectID]config.ModelSelection
}

func newNextRoleTestFixture(t *testing.T, repo *postgres.Repository, org tracker.OrganizationID, now time.Time) *nextRoleTestFixture {
	t.Helper()
	details := &memoryClaimDetails{objects: map[string][]byte{}}
	if err := repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
		return pgstoretest.SeedCoreOrganization(t.Context(), w, org)
	}); err != nil {
		t.Fatal(err)
	}
	f := &nextRoleTestFixture{
		repo:            repo,
		details:         details,
		org:             org,
		now:             now,
		modelSelections: map[tracker.ProjectID]config.ModelSelection{},
	}
	f.deps = Deps{
		Repository:       repo,
		Now:              func() time.Time { return now },
		Details:          func() attachment.DetailStore { return details },
		DetailsFor:       func(context.Context) attachment.DetailStore { return details },
		Logger:           slog.New(slog.DiscardHandler),
		RunEventsEnabled: func() bool { return true },
		PlansEnabled:     func() bool { return false },
		AuthorizeAccess: func(context.Context, accessstore.Reader, hubscope.NativeScope, bool) error {
			return nil
		},
		EvaluateContract: func(hubrecords.NativeClaimPlan) (ContractEvaluation, error) {
			return ContractEvaluation{Allowed: true}, nil
		},
		PrepareCancellation: func(context.Context, hubscope.NativeScope, int64, bool) (*leasestore.AttemptCancellation, error) {
			return nil, nil
		},
		ErrPlacementSnapshotRequired: errors.New("placement snapshot required"),
		ValidateRunnerVersion:        func(string) error { return nil },
		IssueResponse:                func(issue tracker.NativeIssue) tracker.NativeIssue { return issue },
		ProjectModel: func(_ context.Context, settings projectstore.Settings, _ ...policystore.OrganizationModels) (projectsettings.ModelSelection, error) {
			effective := f.modelSelections[settings.ProjectID]
			return projectsettings.ModelSelection{Effective: effective, Configured: effective.Active()}, nil
		},
		PlacementAllowed: func(context.Context, tenantstore.Reader, hubscope.NativeScope, runnerstore.Identity, leasestore.Machine, hubrecords.NativeClaimPlan, []tracker.NativeCapacityCandidate, bool, time.Time, *hubrecords.PlacementSnapshot) (bool, string, error) {
			return true, "", nil
		},
		SpriteAllocationAllowed: func(context.Context, tenantstore.Reader, hubscope.NativeScope, runnerstore.Identity, leasestore.Machine, bool) (bool, error) {
			return true, nil
		},
		MonthlyCostExposure: func(leasestore.Machine, bool, bool) budget.CostExposure {
			return budget.CostExposure{}
		},
		ReadMonthlyBudget: func(context.Context, billingstore.Reader, hubscope.NativeScope, time.Time) (billingstore.MonthlyBudgetInput, error) {
			return billingstore.MonthlyBudgetInput{}, nil
		},
		MonthlyBudgetRefusal: func(budget.MonthlyDecision) string { return "budget" },
		ReadReleaseDeliveryFacts: func(context.Context, tenantstore.Reader, hubscope.NativeScope, []hubrecords.NativeClaimPlan) error {
			return nil
		},
		ReadReleaseDeliveryContractFacts: func(context.Context, tenantstore.Reader, hubscope.NativeScope, tracker.NativeWorkItemID, []tracker.NativeState) (hubrecords.ReleaseDeliveryContractFacts, error) {
			return hubrecords.ReleaseDeliveryContractFacts{}, nil
		},
	}
	return f
}

func (f *nextRoleTestFixture) seedProject(t *testing.T, id tracker.ProjectID, rank int64, gates policy.Gates, selection config.ModelSelection) policy.Descriptor {
	t.Helper()
	f.modelSelections[id] = selection
	if gates.PlanReview == "" {
		gates.PlanReview = "none"
	}
	if gates.PlanStopDigest == "" {
		gates.PlanStopDigest = policy.Digest([]byte("Plan Review"))
	}
	if gates.MergeMethod == "" {
		gates.MergeMethod = "squash"
	}
	descriptor := policy.Descriptor{
		Schema:         1,
		SourceRevision: strings.Repeat("1", 40),
		SourceDigest:   policy.Digest([]byte("src-" + string(id))),
		ConfigDigest:   policy.Digest([]byte("cfg-" + string(id))),
		Gates:          gates,
	}.WithID()
	policyRaw, err := json.Marshal(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	policyRef, err := f.details.StoreDetail(t.Context(), string(f.org), policyRaw)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.repo.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
		if _, err := w.CreateProjectRecord(t.Context(), projectstore.Record{
			Core: corestore.Project{
				OrganizationID:      f.org,
				ID:                  id,
				Name:                string(id),
				Slug:                strings.ReplaceAll(string(id), "_", "-"),
				Profile:             "native",
				RequireDependencies: true,
				SchedulingRank:      rank,
			},
			Settings: projectstore.Settings{
				OrganizationID: f.org,
				ProjectID:      id,
			},
			States: []tracker.NativeState{
				{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}},
				{Name: "In Progress", Dispatchable: true, Transitions: []string{"Rework", "Merging", "Done"}},
				{Name: "Rework", Dispatchable: true, Transitions: []string{"In Progress", "Merging", "Done"}},
				{Name: "Merging", Dispatchable: true, Transitions: []string{"Rework", "Done"}},
				{Name: "Done", Terminal: true},
			},
		}); err != nil {
			return err
		}
		return w.ApproveProjectPolicy(t.Context(), policystore.Revision{
			OrganizationID:      f.org,
			ProjectID:           id,
			PolicyID:            descriptor.ID,
			GitHubPullRequest:   new(gates.GitHubPullRequest),
			ApprovedBy:          "admin",
			ApprovedAt:          f.now,
			PayloadObjectKey:    policyRef.Key,
			PayloadSHA256:       policyRef.SHA256,
			PayloadBytes:        policyRef.CompressedSize,
			PayloadContentBytes: policyRef.UncompressedSize,
		}, "")
	}); err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func (f *nextRoleTestFixture) seedWorkItem(t *testing.T, project tracker.ProjectID, id tracker.NativeWorkItemID, number int64, state string) corestore.WorkItem {
	t.Helper()
	issue := tracker.NativeIssue{
		NativeReference: tracker.NativeReference{
			OrganizationID: f.org,
			ProjectID:      project,
			WorkItemID:     id,
			Number:         int(number),
			Revision:       1,
			Profile:        "native",
		},
		Title: "Example work item " + string(id),
		Body:  "Example body",
		State: state,
		Actor: tracker.Actor{Kind: "human", PrincipalID: "user_example"},
	}
	issueRaw, err := json.Marshal(issue)
	if err != nil {
		t.Fatal(err)
	}
	issueRef, err := f.details.StoreDetail(t.Context(), string(f.org), issueRaw)
	if err != nil {
		t.Fatal(err)
	}
	var created corestore.WorkItem
	if err := f.repo.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
		var err error
		created, err = w.CreateWorkItemWithClaimFacts(t.Context(), corestore.WorkItem{
			OrganizationID:    f.org,
			NativeID:          id,
			ProjectID:         project,
			Number:            number,
			Title:             issue.Title,
			ActorKind:         new("human"),
			ActorPrincipalID:  new("user_example"),
			WorkflowStateName: new(state),
		}, nil, claimstore.WorkItemFacts{
			OrganizationID: f.org,
			ProjectID:      project,
			WorkItemID:     id,
		}, claimstore.QueueEntry{
			OrganizationID: f.org,
			ProjectID:      project,
			Scope:          string(project),
			WorkItemID:     id,
			State:          state,
			Rank:           fmt.Sprintf("%08d", number),
			CreatedAt:      f.now,
			UpdatedAt:      f.now,
		})
		if err != nil {
			return err
		}
		_, err = w.CreateCollaborationVersion(t.Context(), eventstore.CollaborationVersion{
			OrganizationID:      f.org,
			ProjectID:           project,
			WorkItemID:          id,
			RecordID:            string(id),
			Revision:            created.Revision,
			PayloadObjectKey:    issueRef.Key,
			PayloadSHA256:       issueRef.SHA256,
			PayloadBytes:        issueRef.CompressedSize,
			PayloadContentBytes: issueRef.UncompressedSize,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return created
}

func (f *nextRoleTestFixture) seedRunner(t *testing.T, runnerID, machineID string, reports []providercapacity.Report, checks map[tracker.ProjectID]runnerauth.LocalChecks) hubscope.NativeScope {
	t.Helper()
	pgstoretest.SeedRunnerIdentity(t, f.repo, f.org, runnerID, machineID, f.now, true)
	if err := f.repo.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.UpdateRunnerCapacityConfig(t.Context(), runnerID, runnerauth.CapacityConfig{
			Revision:     strings.Repeat("a", 64),
			LocalLimit:   2,
			ClientLimit:  2,
			RuntimeLimit: 2,
			ObservedAt:   f.now,
		}); err != nil {
			return err
		}
		iso := isolation.Report{}
		for _, r := range reports {
			iso[r.Backend] = []string{isolation.Sandbox, isolation.NativeTrusted}
		}
		if len(iso) > 0 {
			if err := w.ReplaceRunnerBackendIsolation(t.Context(), runnerID, iso); err != nil {
				return err
			}
		}
		if err := w.ReplaceRunnerProviderReports(t.Context(), runnerID, reports); err != nil {
			return err
		}
		for project, local := range checks {
			if err := w.ReplaceRunnerLocalChecks(t.Context(), runnerID, project, local); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	scope := hubscope.NativeScope{Organization: f.org}
	scope.Credential.ID = runnerID
	scope.Credential.Runner.RunnerID = runnerID
	scope.Credential.Runner.MachineID = tracker.MachineID(machineID)
	scope.Credential.Runner.Operations = []string{runnerauth.Read, runnerauth.Claim}
	return scope
}

func (f *nextRoleTestFixture) recordPhaseReceipt(t *testing.T, project tracker.ProjectID, item corestore.WorkItem, lease leasestore.Lease, phase, branch, head, tree, policyID string) {
	t.Helper()
	reviewState := tracker.NativeStepReviewState(tracker.NativeRecovery{
		Issue: tracker.NativeIssue{Title: item.Title, Body: "Example body"},
	})
	digest := tracker.PhaseInputDigest(phase, head, tree, policyID, reviewState, "")
	f.recordPhaseReceiptWithDigest(t, project, item.ID, lease, phase, branch, head, tree, policyID, digest)
}

func (f *nextRoleTestFixture) recordPhaseReceiptWithDigest(t *testing.T, project tracker.ProjectID, issueID int64, lease leasestore.Lease, phase, branch, head, tree, policyID, inputDigest string) {
	t.Helper()
	attemptID := "att_" + lease.LeaseID
	if err := f.repo.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
		if _, err := w.Attempt(t.Context(), attemptID); errors.Is(err, corestore.ErrNotFound) {
			if _, err := w.RecordAttempt(t.Context(), leasestore.AttemptEvent{
				ID:               attemptID,
				Fence:            leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken},
				RunID:            "run_" + lease.LeaseID,
				Sequence:         1,
				Status:           "failed",
				StartedAt:        f.now,
				PayloadObjectKey: "example/" + attemptID,
			}); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		writer, ok := w.(leasestore.PhaseReceiptWriter)
		if !ok {
			return errors.New("phase receipt writer unavailable")
		}
		_, err := writer.RecordPhaseReceipt(t.Context(), project, issueID, tracker.NativePhaseReceipt{
			Mutation: tracker.Mutation{
				IdempotencyKey: fmt.Sprintf("key:%s:%s:%s:%s", lease.LeaseID, phase, head, inputDigest),
				LeaseID:        tracker.LeaseID(lease.LeaseID),
				FencingToken:   tracker.FencingToken(lease.FencingToken),
			},
			Phase:       phase,
			AttemptID:   attemptID,
			Branch:      branch,
			HeadSHA:     head,
			TreeSHA:     tree,
			PolicyID:    policyID,
			InputDigest: inputDigest,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *nextRoleTestFixture) releaseLease(t *testing.T, lease leasestore.Lease) {
	t.Helper()
	if err := f.repo.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.DropProviderReservation(t.Context(), tracker.LeaseID(lease.LeaseID)); err != nil {
			return err
		}
		_, err := w.Release(t.Context(), leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, "released")
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *nextRoleTestFixture) previewItems(t *testing.T, scope hubscope.NativeScope, project tracker.ProjectID, machineID tracker.MachineID, policyID string, states []string) []tracker.NativeIssue {
	t.Helper()
	scope.Project = project
	raw, err := f.deps.PreviewProviderCandidatesTenant(t.Context(), scope, tracker.NativeCapacityPreview{
		NativeClaim: tracker.NativeClaim{
			ProtocolMajor:  tracker.NativeProtocolMajor,
			Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
			MachineID:      machineID,
			PolicyID:       policyID,
			WorkflowStates: states,
		},
		CheckCapacity: true,
		Limit:         20,
	}, f.now)
	if err != nil {
		t.Fatalf("PreviewProviderCandidatesTenant() error = %v", err)
	}
	var page tracker.NativeCapacityPage
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("unmarshal preview page: %v", err)
	}
	return page.Items
}

func (f *nextRoleTestFixture) previewItemIDs(t *testing.T, scope hubscope.NativeScope, project tracker.ProjectID, machineID tracker.MachineID, policyID string, states []string) []tracker.NativeWorkItemID {
	t.Helper()
	items := f.previewItems(t, scope, project, machineID, policyID, states)
	ids := make([]tracker.NativeWorkItemID, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.WorkItemID)
	}
	return ids
}

func (f *nextRoleTestFixture) multiRoleSelection() config.ModelSelection {
	return config.ModelSelection{
		Enabled: new(true),
		Stages: map[string]config.ModelSelectionStage{
			runner.RoleCode:          {Backend: new("codex"), Model: new("codex-model")},
			runner.RoleRework:        {Backend: new("codex"), Model: new("codex-model")},
			runner.RoleSecurityAudit: {Backend: new("claude"), Model: new("claude-model")},
			runner.RoleReview:        {Backend: new("claude"), Model: new("claude-model")},
			runner.RoleValidator:     {Backend: new("claude"), Model: new("claude-model")},
		},
	}
}

func TestNextUnreceiptedRolePostgresClaimAndHandoff(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	codexReport := providercapacity.Report{
		Provider:     "openai",
		Backend:      "codex",
		AccountAlias: "work",
		AccountState: "signed_in",
		Models:       []string{"codex-model"},
		Availability: "available",
		ObservedAt:   now,
	}
	claudeSignedIn := providercapacity.Report{
		Provider:     "anthropic",
		Backend:      "claude",
		AccountAlias: "work",
		AccountState: "signed_in",
		Models:       []string{"claude-model"},
		Availability: "available",
		ObservedAt:   now,
	}
	claudeSignedOut := providercapacity.Report{
		Provider:     "anthropic",
		Backend:      "claude",
		AccountAlias: "work",
		AccountState: "signed_out",
		Models:       []string{"claude-model"},
		Availability: "unknown",
		ObservedAt:   now,
	}

	repo, _ := pgstoretest.RepositoryFor(t, pgstoretest.Template.Database(t), pgstoretest.SmallPool())

	for idx, tc := range []struct {
		name         string
		codexReports []providercapacity.Report
		codexChecks  runnerauth.LocalChecks
		outage       bool
		wantCode     string
	}{
		{
			name:         "explicit signed out report blocks review retry",
			codexReports: []providercapacity.Report{codexReport, claudeSignedOut},
			wantCode:     "provider_incompatible",
		},
		{
			name:         "explicit signed out local check blocks review retry",
			codexReports: []providercapacity.Report{codexReport, claudeSignedIn},
			codexChecks: runnerauth.LocalChecks{
				Checkout:      "passed",
				Doctor:        "passed",
				Provider:      "failed",
				ObservedAt:    now,
				BackendSignIn: []runnerauth.BackendSignIn{{ID: "claude", Kind: "claude_code", Status: runnerauth.BackendSignInFailed}},
			},
			wantCode: "provider_incompatible",
		},
		{
			name:         "missing capability blocks review retry",
			codexReports: []providercapacity.Report{codexReport},
			wantCode:     "provider_incompatible",
		},
		{
			name:         "authoritative service outage blocks review retry",
			codexReports: []providercapacity.Report{codexReport, claudeSignedIn},
			outage:       true,
			wantCode:     "provider_capacity",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNextRoleTestFixture(t, repo, tracker.OrganizationID(fmt.Sprintf("org_handoff_%d", idx)), now)
			selection := f.multiRoleSelection()
			highProject := tracker.ProjectID("prj_high")
			lowProject := tracker.ProjectID("prj_low")
			highPolicy := f.seedProject(t, highProject, 0, policy.Gates{
				Kind:            "command",
				SecurityAudit:   true,
				AutomatedReview: gate.AutomatedReviewRequired,
			}, selection)
			lowPolicy := f.seedProject(t, lowProject, 1, policy.Gates{
				Kind:            "command",
				AutomatedReview: gate.AutomatedReviewOff,
			}, selection)
			highItem := f.seedWorkItem(t, highProject, "wi_high", 1, "In Progress")
			lowItem := f.seedWorkItem(t, lowProject, "wi_low", 1, "In Progress")

			var checkMap map[tracker.ProjectID]runnerauth.LocalChecks
			if len(tc.codexChecks.BackendSignIn) > 0 {
				checkMap = map[tracker.ProjectID]runnerauth.LocalChecks{highProject: tc.codexChecks}
			}
			codexScope := f.seedRunner(t, "runner_codex", "machine_codex", tc.codexReports, checkMap)
			claudeScope := f.seedRunner(t, "runner_claude", "machine_claude", []providercapacity.Report{claudeSignedIn}, nil)

			if tc.outage {
				scope := codexScope
				scope.Project = highProject
				if _, err := f.deps.MutateProviderOutageTenant(t.Context(), scope, tracker.ProviderOutageMutation{
					Action:    "report",
					Scope:     providercapacity.OutageScope{BackendID: "claude", BackendKind: "claude", Provider: "anthropic"},
					Kind:      "http_503",
					ErrorType: "provider_outage",
					Reason:    "anthropic 503",
				}); err != nil {
					t.Fatalf("MutateProviderOutageTenant() error = %v", err)
				}
			}

			gotPreview := f.previewItemIDs(t, codexScope, highProject, "machine_codex", highPolicy.ID, []string{"In Progress"})
			if len(gotPreview) != 1 || gotPreview[0] != highItem.NativeID {
				t.Fatalf("initial preview for runner_codex = %v, want [%s] (later role unavailable must not block implement)", gotPreview, highItem.NativeID)
			}

			highCodexScope := codexScope
			highCodexScope.Project = highProject
			implementLease, err := f.deps.ClaimNativeIssueTenant(t.Context(), highCodexScope, tracker.NativeClaim{
				ProtocolMajor:  tracker.NativeProtocolMajor,
				Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
				MachineID:      "machine_codex",
				PolicyID:       highPolicy.ID,
				SessionID:      "sess_impl",
				WorkItemID:     highItem.NativeID,
				WorkflowStates: []string{"In Progress"},
				ProviderCandidates: []tracker.NativeCapacityCandidate{{
					WorkItemID:  highItem.NativeID,
					Revision:    tracker.Revision(highItem.Revision),
					Requirement: providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "codex-model"},
				}},
			}, time.Minute)
			if err != nil {
				t.Fatalf("initial implement claim failed = %v", err)
			}
			f.recordPhaseReceipt(t, highProject, highItem, implementLease, "implement", "detent/wi_high", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", highPolicy.ID)
			f.releaseLease(t, implementLease)

			gotPreviewAfter := f.previewItemIDs(t, codexScope, highProject, "machine_codex", highPolicy.ID, []string{"In Progress"})
			if len(gotPreviewAfter) != 0 {
				t.Fatalf("preview after implement receipt for ineligible runner_codex = %v, want empty", gotPreviewAfter)
			}

			lowPreview := f.previewItemIDs(t, codexScope, lowProject, "machine_codex", lowPolicy.ID, []string{"In Progress"})
			if len(lowPreview) != 1 || lowPreview[0] != lowItem.NativeID {
				t.Fatalf("shortlist blocked low project for runner_codex: got %v, want [%s]", lowPreview, lowItem.NativeID)
			}

			_, err = f.deps.ClaimNativeIssueTenant(t.Context(), highCodexScope, tracker.NativeClaim{
				ProtocolMajor:  tracker.NativeProtocolMajor,
				Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
				MachineID:      "machine_codex",
				PolicyID:       highPolicy.ID,
				SessionID:      "sess_reclaim",
				WorkItemID:     highItem.NativeID,
				WorkflowStates: []string{"In Progress"},
				ProviderCandidates: []tracker.NativeCapacityCandidate{{
					WorkItemID:  highItem.NativeID,
					Revision:    tracker.Revision(highItem.Revision),
					Requirement: providercapacity.Requirement{Role: runner.RoleSecurityAudit, Backend: "claude", Model: "claude-model"},
				}},
			}, time.Minute)
			var nativeErr *hubapi.NativeError
			if !errors.As(err, &nativeErr) || nativeErr.Code != tc.wantCode {
				t.Fatalf("ineligible reclaim error = %v, want code %q", err, tc.wantCode)
			}

			if tc.outage {
				scope := codexScope
				scope.Project = highProject
				if _, err := f.deps.MutateProviderOutageTenant(t.Context(), scope, tracker.ProviderOutageMutation{
					Action: "clear",
				}); err != nil {
					t.Fatalf("clear outage error = %v", err)
				}
			}

			claudePreview := f.previewItemIDs(t, claudeScope, highProject, "machine_claude", highPolicy.ID, []string{"In Progress"})
			if len(claudePreview) != 1 || claudePreview[0] != highItem.NativeID {
				t.Fatalf("preview for eligible runner_claude = %v, want [%s]", claudePreview, highItem.NativeID)
			}

			highClaudeScope := claudeScope
			highClaudeScope.Project = highProject
			auditLease, err := f.deps.ClaimNativeIssueTenant(t.Context(), highClaudeScope, tracker.NativeClaim{
				ProtocolMajor:  tracker.NativeProtocolMajor,
				Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
				MachineID:      "machine_claude",
				PolicyID:       highPolicy.ID,
				SessionID:      "sess_audit",
				WorkItemID:     highItem.NativeID,
				WorkflowStates: []string{"In Progress"},
				ProviderCandidates: []tracker.NativeCapacityCandidate{{
					WorkItemID:  highItem.NativeID,
					Revision:    tracker.Revision(highItem.Revision),
					Requirement: providercapacity.Requirement{Role: runner.RoleSecurityAudit, Backend: "claude", Model: "claude-model"},
				}},
			}, time.Minute)
			if err != nil {
				t.Fatalf("runner_claude claim for security_audit failed = %v", err)
			}
			var stored claimstore.ProviderReservation
			if err := f.repo.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				stored, err = r.ProviderReservation(t.Context(), tracker.LeaseID(auditLease.LeaseID))
				if err != nil {
					return err
				}
				if err := ValidateTenantProviderAttempt(t.Context(), r, "runner_claude", tracker.NativeRunData{
					LeaseID:  tracker.LeaseID(auditLease.LeaseID),
					Identity: &tracker.NativeExecutionIdentity{Role: runner.RoleSecurityAudit, Backend: "claude", Model: "claude-model"},
				}, now); err != nil {
					return fmt.Errorf("launch check for reserved role failed: %w", err)
				}
				wrongErr := ValidateTenantProviderAttempt(t.Context(), r, "runner_claude", tracker.NativeRunData{
					LeaseID:  tracker.LeaseID(auditLease.LeaseID),
					Identity: &tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "codex-model"},
				}, now)
				if !IsProviderWait(wrongErr) {
					return fmt.Errorf("launch check for mismatched role = %v, want provider wait", wrongErr)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if stored.Reservation.Role != runner.RoleSecurityAudit || stored.Reservation.Backend != "claude" {
				t.Fatalf("stored reservation = %+v, want role=%q backend=%q", stored.Reservation.Requirement, runner.RoleSecurityAudit, "claude")
			}
		})
	}
}

func TestNextUnreceiptedRoleOptionalAndReceiptedReviewsDoNotBlock(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	codexReport := providercapacity.Report{
		Provider:     "openai",
		Backend:      "codex",
		AccountAlias: "work",
		AccountState: "signed_in",
		Models:       []string{"codex-model"},
		Availability: "available",
		ObservedAt:   now,
	}
	geminiReport := providercapacity.Report{
		Provider:     "google",
		Backend:      "gemini",
		AccountAlias: "work",
		AccountState: "signed_in",
		Models:       []string{"gemini-model"},
		Availability: "available",
		ObservedAt:   now,
	}

	repo, _ := pgstoretest.RepositoryFor(t, pgstoretest.Template.Database(t), pgstoretest.SmallPool())

	for idx, tc := range []struct {
		name            string
		gates           policy.Gates
		reviewBackend   string
		runnerReports   []providercapacity.Report
		receiptPhases   []string
		approvedReviews []string
		wantRole        string
		wantBackend     string
	}{
		{
			name:          "optional automated review does not block codex runner",
			gates:         policy.Gates{Kind: "command", SecurityAudit: false, AutomatedReview: gate.AutomatedReviewOptional, Validator: false},
			reviewBackend: "claude",
			runnerReports: []providercapacity.Report{codexReport},
			receiptPhases: []string{"implement"},
			wantRole:      runner.RoleCode,
			wantBackend:   "codex",
		},
		{
			name:          "already receipted security audit and review do not block codex runner",
			gates:         policy.Gates{Kind: "command", SecurityAudit: true, AutomatedReview: gate.AutomatedReviewRequired, Validator: false},
			reviewBackend: "claude",
			runnerReports: []providercapacity.Report{codexReport},
			receiptPhases: []string{"implement", "security_audit", "implementation_review"},
			wantRole:      runner.RoleCode,
			wantBackend:   "codex",
		},
		{
			name:            "already approved change reviews do not block codex runner",
			gates:           policy.Gates{Kind: "command", SecurityAudit: true, AutomatedReview: gate.AutomatedReviewRequired, Validator: false},
			reviewBackend:   "claude",
			runnerReports:   []providercapacity.Report{codexReport},
			receiptPhases:   []string{"implement"},
			approvedReviews: []string{"security_audit", "implementation"},
			wantRole:        runner.RoleCode,
			wantBackend:     "codex",
		},
		{
			name:          "receipted security audit advances to unreceipted review role",
			gates:         policy.Gates{Kind: "command", SecurityAudit: true, AutomatedReview: gate.AutomatedReviewRequired, Validator: false},
			reviewBackend: "gemini",
			runnerReports: []providercapacity.Report{geminiReport},
			receiptPhases: []string{"implement", "security_audit"},
			wantRole:      runner.RoleReview,
			wantBackend:   "gemini",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNextRoleTestFixture(t, repo, tracker.OrganizationID(fmt.Sprintf("org_reviews_%d", idx)), now)
			selection := f.multiRoleSelection()
			selection.Stages[runner.RoleReview] = config.ModelSelectionStage{
				Backend: new(tc.reviewBackend),
				Model:   new(tc.reviewBackend + "-model"),
			}
			project := tracker.ProjectID("prj_reviews")
			pol := f.seedProject(t, project, 0, tc.gates, selection)
			item := f.seedWorkItem(t, project, "wi_review", 1, "In Progress")

			seedScope := f.seedRunner(t, "runner_seed", "machine_seed", []providercapacity.Report{codexReport}, nil)
			seedScope.Project = project
			seedLease, err := f.deps.ClaimNativeIssueTenant(t.Context(), seedScope, tracker.NativeClaim{
				ProtocolMajor:  tracker.NativeProtocolMajor,
				Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
				MachineID:      "machine_seed",
				PolicyID:       pol.ID,
				SessionID:      "sess_seed",
				WorkItemID:     item.NativeID,
				WorkflowStates: []string{"In Progress"},
				ProviderCandidates: []tracker.NativeCapacityCandidate{{
					WorkItemID:  item.NativeID,
					Revision:    tracker.Revision(item.Revision),
					Requirement: providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "codex-model"},
				}},
			}, time.Minute)
			if err != nil {
				t.Fatalf("seed claim failed = %v", err)
			}
			head := "cccccccccccccccccccccccccccccccccccccccc"
			tree := "dddddddddddddddddddddddddddddddddddddddd"
			for _, phase := range tc.receiptPhases {
				f.recordPhaseReceipt(t, project, item, seedLease, phase, "detent/wi_review", head, tree, pol.ID)
			}
			if len(tc.approvedReviews) > 0 {
				changeID := "chg_review"
				versionID := "ver_review"
				changeRef, err := f.details.StoreDetail(t.Context(), string(f.org), []byte(`{}`))
				if err != nil {
					t.Fatal(err)
				}
				if err := f.repo.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
					if _, err := w.CreateChange(t.Context(), eventstore.Change{
						OrganizationID:      f.org,
						ProjectID:           project,
						WorkItemID:          item.NativeID,
						ID:                  changeID,
						Revision:            1,
						Title:               item.Title,
						CurrentVersionID:    new(versionID),
						EvidenceSequence:    int64(len(tc.approvedReviews)),
						CreatedAt:           now,
						UpdatedAt:           now,
						PayloadObjectKey:    changeRef.Key,
						PayloadSHA256:       changeRef.SHA256,
						PayloadBytes:        changeRef.CompressedSize,
						PayloadContentBytes: changeRef.UncompressedSize,
					}); err != nil {
						return err
					}
					if err := w.LinkIssue(t.Context(), eventstore.Link{
						OrganizationID: f.org,
						ChangeID:       changeID,
						ProjectID:      project,
						WorkItemID:     item.NativeID,
						CreatedAt:      now,
					}); err != nil {
						return err
					}
					if _, err := w.CreateVersion(t.Context(), eventstore.Version{
						OrganizationID:      f.org,
						ID:                  versionID,
						ChangeID:            changeID,
						Number:              1,
						HeadSHA:             head,
						BaseSHA:             "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
						MergeBaseSHA:        "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
						Repository:          "example-org/example-project",
						PolicyRevisionID:    pol.ID,
						ActorKind:           "agent",
						ActorPrincipalID:    "runner_seed",
						CreatedAt:           now,
						PayloadObjectKey:    changeRef.Key,
						PayloadSHA256:       changeRef.SHA256,
						PayloadBytes:        changeRef.CompressedSize,
						PayloadContentBytes: changeRef.UncompressedSize,
					}); err != nil {
						return err
					}
					for idx, kind := range tc.approvedReviews {
						if _, err := w.AppendEvidence(t.Context(), eventstore.Evidence{
							OrganizationID:       f.org,
							ChangeID:             changeID,
							Sequence:             int64(idx + 1),
							VersionID:            new(versionID),
							Kind:                 "review",
							ActorKind:            "agent",
							ActorPrincipalID:     "runner_seed",
							Decision:             "approved",
							ReviewKind:           kind,
							ReviewSessionKnown:   true,
							CreatedAt:            now,
							PayloadObjectKey:     changeRef.Key,
							PayloadSHA256:        changeRef.SHA256,
							PayloadBytes:         changeRef.CompressedSize,
							PayloadContentBytes:  changeRef.UncompressedSize,
							PayloadFormatVersion: 1,
						}); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			f.releaseLease(t, seedLease)

			workerScope := f.seedRunner(t, "runner_worker", "machine_worker", tc.runnerReports, nil)
			gotPreview := f.previewItemIDs(t, workerScope, project, "machine_worker", pol.ID, []string{"In Progress"})
			if len(gotPreview) != 1 || gotPreview[0] != item.NativeID {
				t.Fatalf("preview for worker = %v, want [%s]", gotPreview, item.NativeID)
			}

			workerScope.Project = project
			lease, err := f.deps.ClaimNativeIssueTenant(t.Context(), workerScope, tracker.NativeClaim{
				ProtocolMajor:  tracker.NativeProtocolMajor,
				Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
				MachineID:      "machine_worker",
				PolicyID:       pol.ID,
				SessionID:      "sess_worker",
				WorkItemID:     item.NativeID,
				WorkflowStates: []string{"In Progress"},
				ProviderCandidates: []tracker.NativeCapacityCandidate{{
					WorkItemID:  item.NativeID,
					Revision:    tracker.Revision(item.Revision),
					Requirement: providercapacity.Requirement{Role: tc.wantRole, Backend: tc.wantBackend, Model: tc.wantBackend + "-model"},
				}},
			}, time.Minute)
			if err != nil {
				t.Fatalf("worker claim failed = %v", err)
			}
			var stored claimstore.ProviderReservation
			if err := f.repo.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				stored, err = r.ProviderReservation(t.Context(), tracker.LeaseID(lease.LeaseID))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if stored.Reservation.Role != tc.wantRole || stored.Reservation.Backend != tc.wantBackend {
				t.Fatalf("reservation = %+v, want role=%q backend=%q", stored.Reservation.Requirement, tc.wantRole, tc.wantBackend)
			}
		})
	}
}

func TestNextUnreceiptedRoleSubscriptionTelemetryDoesNotBlock(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	repo, _ := pgstoretest.RepositoryFor(t, pgstoretest.Template.Database(t), pgstoretest.SmallPool())
	f := newNextRoleTestFixture(t, repo, "org_subscription", now)
	selection := f.multiRoleSelection()
	highProject := tracker.ProjectID("prj_high")
	lowProject := tracker.ProjectID("prj_low")
	highPolicy := f.seedProject(t, highProject, 0, policy.Gates{
		Kind:            "command",
		SecurityAudit:   true,
		AutomatedReview: gate.AutomatedReviewRequired,
	}, selection)
	lowPolicy := f.seedProject(t, lowProject, 1, policy.Gates{
		Kind:            "command",
		AutomatedReview: gate.AutomatedReviewOff,
	}, selection)
	highItem := f.seedWorkItem(t, highProject, "wi_sub_high", 1, "In Progress")
	_ = f.seedWorkItem(t, lowProject, "wi_sub_low", 1, "In Progress")

	fullUsed := 100.0
	codexReport := providercapacity.Report{
		Provider:     "openai",
		Backend:      "codex",
		AccountAlias: "work",
		AccountState: "signed_in",
		Billing:      "subscription",
		Models:       []string{"codex-model"},
		Availability: "available",
		ObservedAt:   now,
	}
	claudeExhaustedSubscription := providercapacity.Report{
		Provider:     "anthropic",
		Backend:      "claude",
		AccountAlias: "work",
		AccountState: "signed_in",
		Billing:      "subscription",
		Models:       []string{"claude-model"},
		Availability: "exhausted",
		ObservedAt:   now,
		ResetAt:      now.Add(2 * time.Hour),
		UsageWindows: []providercapacity.UsageWindow{{
			Kind:        "five_hour",
			PercentUsed: &fullUsed,
			ObservedAt:  now,
			ResetAt:     now.Add(2 * time.Hour),
		}},
	}
	subScope := f.seedRunner(t, "runner_sub", "machine_sub", []providercapacity.Report{codexReport, claudeExhaustedSubscription}, nil)

	highScope := subScope
	highScope.Project = highProject
	implLease, err := f.deps.ClaimNativeIssueTenant(t.Context(), highScope, tracker.NativeClaim{
		ProtocolMajor:  tracker.NativeProtocolMajor,
		Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
		MachineID:      "machine_sub",
		PolicyID:       highPolicy.ID,
		SessionID:      "sess_sub_impl",
		WorkItemID:     highItem.NativeID,
		WorkflowStates: []string{"In Progress"},
		ProviderCandidates: []tracker.NativeCapacityCandidate{{
			WorkItemID:  highItem.NativeID,
			Revision:    tracker.Revision(highItem.Revision),
			Requirement: providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "codex-model"},
		}},
	}, time.Minute)
	if err != nil {
		t.Fatalf("implement claim failed = %v", err)
	}
	f.recordPhaseReceipt(t, highProject, highItem, implLease, "implement", "detent/wi_sub_high", "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222", highPolicy.ID)
	f.releaseLease(t, implLease)

	if _, err := f.deps.MutateProviderOutageTenant(t.Context(), highScope, tracker.ProviderOutageMutation{
		Action:    "report",
		Scope:     providercapacity.OutageScope{BackendID: "claude", BackendKind: "claude", Provider: "anthropic"},
		Kind:      "subscription_window_exhausted",
		ErrorType: "usage_limit",
		Billing:   "subscription",
		Reason:    "five hour subscription window exhausted",
	}); err != nil {
		t.Fatalf("subscription outage report error = %v", err)
	}

	gotPreview := f.previewItemIDs(t, subScope, highProject, "machine_sub", highPolicy.ID, []string{"In Progress"})
	if len(gotPreview) != 1 || gotPreview[0] != highItem.NativeID {
		t.Fatalf("preview blocked by subscription telemetry: got %v, want [%s]", gotPreview, highItem.NativeID)
	}

	lowPreview := f.previewItemIDs(t, subScope, lowProject, "machine_sub", lowPolicy.ID, []string{"In Progress"})
	if len(lowPreview) != 0 {
		t.Fatalf("low project preview should be outranked by eligible high project item, got %v", lowPreview)
	}

	auditLease, err := f.deps.ClaimNativeIssueTenant(t.Context(), highScope, tracker.NativeClaim{
		ProtocolMajor:  tracker.NativeProtocolMajor,
		Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
		MachineID:      "machine_sub",
		PolicyID:       highPolicy.ID,
		SessionID:      "sess_sub_audit",
		WorkItemID:     highItem.NativeID,
		WorkflowStates: []string{"In Progress"},
		ProviderCandidates: []tracker.NativeCapacityCandidate{{
			WorkItemID:  highItem.NativeID,
			Revision:    tracker.Revision(highItem.Revision),
			Requirement: providercapacity.Requirement{Role: runner.RoleSecurityAudit, Backend: "claude", Model: "claude-model"},
		}},
	}, time.Minute)
	if err != nil {
		t.Fatalf("security_audit claim blocked by subscription telemetry: %v", err)
	}
	var stored claimstore.ProviderReservation
	if err := f.repo.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		stored, err = r.ProviderReservation(t.Context(), tracker.LeaseID(auditLease.LeaseID))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if stored.Reservation.Role != runner.RoleSecurityAudit || stored.Reservation.Backend != "claude" {
		t.Fatalf("stored reservation = %+v, want role=%q backend=%q", stored.Reservation.Requirement, runner.RoleSecurityAudit, "claude")
	}
}

func TestNextUnreceiptedRoleDefaultBackendRetainsRankAcrossReceipt(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	repo, _ := pgstoretest.RepositoryFor(t, pgstoretest.Template.Database(t), pgstoretest.SmallPool())
	f := newNextRoleTestFixture(t, repo, "org_default_rank", now)
	defaults := orgsettings.ModelDefaults()
	f.deps.ProjectModel = func(_ context.Context, _ projectstore.Settings, _ ...policystore.OrganizationModels) (projectsettings.ModelSelection, error) {
		return projectsettings.ModelSelection{Effective: defaults, Configured: false}, nil
	}
	highProject := tracker.ProjectID("prj_def_high")
	lowProject := tracker.ProjectID("prj_def_low")
	highPolicy := f.seedProject(t, highProject, 0, policy.Gates{
		Kind:            "command",
		SecurityAudit:   true,
		AutomatedReview: gate.AutomatedReviewRequired,
	}, defaults)
	lowPolicy := f.seedProject(t, lowProject, 1, policy.Gates{
		Kind:            "command",
		AutomatedReview: gate.AutomatedReviewOff,
	}, defaults)
	highItem := f.seedWorkItem(t, highProject, "wi_def_high", 1, "In Progress")
	_ = f.seedWorkItem(t, lowProject, "wi_def_low", 1, "In Progress")

	codexReport := providercapacity.Report{
		Provider:     "openai",
		Backend:      "codex",
		AccountAlias: "work",
		AccountState: "signed_in",
		Models:       []string{"gpt-6.1-sol"},
		Availability: "available",
		ObservedAt:   now,
	}
	runnerScope := f.seedRunner(t, "runner_def", "machine_def", []providercapacity.Report{codexReport}, nil)

	if lowBefore := f.previewItemIDs(t, runnerScope, lowProject, "machine_def", lowPolicy.ID, []string{"In Progress"}); len(lowBefore) != 0 {
		t.Fatalf("low project preview before implement = %v, want empty", lowBefore)
	}

	highScope := runnerScope
	highScope.Project = highProject
	implLease, err := f.deps.ClaimNativeIssueTenant(t.Context(), highScope, tracker.NativeClaim{
		ProtocolMajor:  tracker.NativeProtocolMajor,
		Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
		MachineID:      "machine_def",
		PolicyID:       highPolicy.ID,
		SessionID:      "sess_def_impl",
		WorkItemID:     highItem.NativeID,
		WorkflowStates: []string{"In Progress"},
		ProviderCandidates: []tracker.NativeCapacityCandidate{{
			WorkItemID:  highItem.NativeID,
			Revision:    tracker.Revision(highItem.Revision),
			Requirement: providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "gpt-6.1-sol"},
		}},
	}, time.Minute)
	if err != nil {
		t.Fatalf("implement claim failed = %v", err)
	}
	f.recordPhaseReceipt(t, highProject, highItem, implLease, "implement", "detent/wi_def_high", "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222", highPolicy.ID)
	f.releaseLease(t, implLease)

	if highAfter := f.previewItemIDs(t, runnerScope, highProject, "machine_def", highPolicy.ID, []string{"In Progress"}); len(highAfter) != 1 || highAfter[0] != highItem.NativeID {
		t.Fatalf("high project preview after implement = %v, want [%s]", highAfter, highItem.NativeID)
	}
	if lowAfter := f.previewItemIDs(t, runnerScope, lowProject, "machine_def", lowPolicy.ID, []string{"In Progress"}); len(lowAfter) != 0 {
		t.Fatalf("low project preview after implement = %v, want empty (outranked by default-backend high project)", lowAfter)
	}
}

func TestNextUnreceiptedRolePostgresChangedDirectionInvalidatesImplementReceipt(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	codexReport := providercapacity.Report{
		Provider:     "openai",
		Backend:      "codex",
		AccountAlias: "work",
		AccountState: "signed_in",
		Models:       []string{"codex-model"},
		Availability: "available",
		ObservedAt:   now,
	}
	claudeReport := providercapacity.Report{
		Provider:     "anthropic",
		Backend:      "claude",
		AccountAlias: "work",
		AccountState: "signed_in",
		Models:       []string{"claude-model"},
		Availability: "available",
		ObservedAt:   now,
	}

	cases := []struct {
		name             string
		mutateAfterBuild func(t *testing.T, f *nextRoleTestFixture, project tracker.ProjectID, item corestore.WorkItem)
		seedDigest       func(item corestore.WorkItem, head, tree, policyID string) string
	}{
		{
			name: "obsolete_issue_body_digest",
			seedDigest: func(item corestore.WorkItem, head, tree, policyID string) string {
				oldState := tracker.NativeStepReviewState(tracker.NativeRecovery{
					Issue: tracker.NativeIssue{Title: item.Title, Body: "Prior criteria before direction edit"},
				})
				return tracker.PhaseInputDigest("implement", head, tree, policyID, oldState, "")
			},
		},
		{
			name: "human_comment_added_after_implement",
			seedDigest: func(item corestore.WorkItem, head, tree, policyID string) string {
				oldState := tracker.NativeStepReviewState(tracker.NativeRecovery{
					Issue: tracker.NativeIssue{Title: item.Title, Body: "Example body"},
				})
				return tracker.PhaseInputDigest("implement", head, tree, policyID, oldState, "")
			},
			mutateAfterBuild: func(t *testing.T, f *nextRoleTestFixture, project tracker.ProjectID, item corestore.WorkItem) {
				t.Helper()
				commentID := "cmt_direction_1"
				comment := tracker.NativeComment{
					OrganizationID: f.org,
					ProjectID:      project,
					WorkItemID:     item.NativeID,
					ID:             commentID,
					Revision:       1,
					Sequence:       1,
					Body:           "Please also enforce the new invariant",
					Actor:          tracker.Actor{Kind: "human", PrincipalID: "user_example"},
					CreatedAt:      now.Add(time.Minute),
					UpdatedAt:      now.Add(time.Minute),
				}
				raw, err := json.Marshal(comment)
				if err != nil {
					t.Fatal(err)
				}
				ref, err := f.details.StoreDetail(t.Context(), string(f.org), raw)
				if err != nil {
					t.Fatal(err)
				}
				if err := f.repo.WriteTenant(t.Context(), f.org, corestore.Serving, func(w tenantstore.Writer) error {
					created, err := w.CreateComment(t.Context(), corestore.Comment{
						OrganizationID:   f.org,
						ID:               commentID,
						ProjectID:        project,
						WorkItemID:       item.NativeID,
						Revision:         1,
						Sequence:         1,
						BodyObjectKey:    ref.Key,
						ActorKind:        "human",
						ActorPrincipalID: "user_example",
						CreatedAt:        comment.CreatedAt,
						UpdatedAt:        comment.UpdatedAt,
					})
					if err != nil {
						return err
					}
					_, err = w.CreateCollaborationVersion(t.Context(), eventstore.CollaborationVersion{
						OrganizationID:      f.org,
						ProjectID:           project,
						WorkItemID:          item.NativeID,
						RecordID:            created.ID,
						Revision:            created.Revision,
						PayloadObjectKey:    ref.Key,
						PayloadSHA256:       ref.SHA256,
						PayloadBytes:        ref.CompressedSize,
						PayloadContentBytes: ref.UncompressedSize,
					})
					return err
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	repo, _ := pgstoretest.RepositoryFor(t, pgstoretest.Template.Database(t), pgstoretest.SmallPool())
	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newNextRoleTestFixture(t, repo, tracker.OrganizationID(fmt.Sprintf("org_digest_%d", idx)), now)
			project := tracker.ProjectID("prj_digest")
			pol := f.seedProject(t, project, 1, policy.Gates{Kind: "command", SecurityAudit: true, AutomatedReview: gate.AutomatedReviewOff}, f.multiRoleSelection())
			item := f.seedWorkItem(t, project, "wi_digest", 1, "In Progress")

			codeScope := f.seedRunner(t, "runner_code", "machine_code", []providercapacity.Report{codexReport}, nil)
			auditScope := f.seedRunner(t, "runner_audit", "machine_audit", []providercapacity.Report{claudeReport}, nil)

			seedScope := codeScope
			seedScope.Project = project
			implLease, err := f.deps.ClaimNativeIssueTenant(t.Context(), seedScope, tracker.NativeClaim{
				ProtocolMajor:  tracker.NativeProtocolMajor,
				Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
				MachineID:      "machine_code",
				PolicyID:       pol.ID,
				SessionID:      "sess_digest_impl",
				WorkItemID:     item.NativeID,
				WorkflowStates: []string{"In Progress"},
				ProviderCandidates: []tracker.NativeCapacityCandidate{{
					WorkItemID:  item.NativeID,
					Revision:    tracker.Revision(item.Revision),
					Requirement: providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "codex-model"},
				}},
			}, time.Minute)
			if err != nil {
				t.Fatalf("implement claim failed = %v", err)
			}
			head := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			tree := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			f.recordPhaseReceiptWithDigest(t, project, item.ID, implLease, "implement", "detent/wi_digest", head, tree, pol.ID, tc.seedDigest(item, head, tree, pol.ID))
			f.releaseLease(t, implLease)
			if tc.mutateAfterBuild != nil {
				tc.mutateAfterBuild(t, f, project, item)
			}

			auditPreview := f.previewItems(t, auditScope, project, "machine_audit", pol.ID, []string{"In Progress"})
			if len(auditPreview) != 0 {
				t.Fatalf("audit-only preview = %v, want empty when implement receipt digest is obsolete", auditPreview)
			}

			codePreview := f.previewItems(t, codeScope, project, "machine_code", pol.ID, []string{"In Progress"})
			if len(codePreview) != 1 || codePreview[0].WorkItemID != item.NativeID {
				t.Fatalf("code runner preview = %v, want [%s]", codePreview, item.NativeID)
			}
			if codePreview[0].NextProviderRequirement != nil {
				t.Fatalf("NextProviderRequirement = %+v, want nil when implement is due", codePreview[0].NextProviderRequirement)
			}

			reclaimLease, err := f.deps.ClaimNativeIssueTenant(t.Context(), seedScope, tracker.NativeClaim{
				ProtocolMajor:  tracker.NativeProtocolMajor,
				Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
				MachineID:      "machine_code",
				PolicyID:       pol.ID,
				SessionID:      "sess_digest_reclaim",
				WorkItemID:     item.NativeID,
				WorkflowStates: []string{"In Progress"},
				ProviderCandidates: []tracker.NativeCapacityCandidate{{
					WorkItemID:  item.NativeID,
					Revision:    tracker.Revision(item.Revision),
					Requirement: providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "codex-model"},
				}},
			}, time.Minute)
			if err != nil {
				t.Fatalf("code reclaim failed = %v", err)
			}
			var stored claimstore.ProviderReservation
			if err := f.repo.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				stored, err = r.ProviderReservation(t.Context(), tracker.LeaseID(reclaimLease.LeaseID))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if stored.Reservation.Role != runner.RoleCode || stored.Reservation.Backend != "codex" {
				t.Fatalf("stored reservation = %+v, want role=%q backend=%q", stored.Reservation.Requirement, runner.RoleCode, "codex")
			}
		})
	}
}

func TestNextUnreceiptedRolePostgresSubstitutedReservationReplay(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	codexReport := providercapacity.Report{
		Provider:     "openai",
		Backend:      "codex",
		AccountAlias: "work",
		AccountState: "signed_in",
		Models:       []string{"codex-model"},
		Availability: "available",
		ObservedAt:   now,
	}
	claudeReport := providercapacity.Report{
		Provider:     "anthropic",
		Backend:      "claude",
		AccountAlias: "work",
		AccountState: "signed_in",
		Models:       []string{"claude-model"},
		Availability: "available",
		ObservedAt:   now,
	}

	repo, _ := pgstoretest.RepositoryFor(t, pgstoretest.Template.Database(t), pgstoretest.SmallPool())
	f := newNextRoleTestFixture(t, repo, "org_replay_sub", now)
	project := tracker.ProjectID("prj_replay")
	pol := f.seedProject(t, project, 1, policy.Gates{Kind: "command", SecurityAudit: true, AutomatedReview: gate.AutomatedReviewOff}, f.multiRoleSelection())
	item := f.seedWorkItem(t, project, "wi_replay", 1, "In Progress")

	runnerScope := f.seedRunner(t, "runner_both", "machine_both", []providercapacity.Report{codexReport, claudeReport}, nil)
	runnerScope.Project = project

	implLease, err := f.deps.ClaimNativeIssueTenant(t.Context(), runnerScope, tracker.NativeClaim{
		ProtocolMajor:  tracker.NativeProtocolMajor,
		Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
		MachineID:      "machine_both",
		PolicyID:       pol.ID,
		SessionID:      "sess_replay_impl",
		WorkItemID:     item.NativeID,
		WorkflowStates: []string{"In Progress"},
		ProviderCandidates: []tracker.NativeCapacityCandidate{{
			WorkItemID:  item.NativeID,
			Revision:    tracker.Revision(item.Revision),
			Requirement: providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "codex-model"},
		}},
	}, time.Minute)
	if err != nil {
		t.Fatalf("implement claim failed = %v", err)
	}
	f.recordPhaseReceipt(t, project, item, implLease, "implement", "detent/wi_replay", "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222", pol.ID)
	f.releaseLease(t, implLease)

	preview := f.previewItems(t, runnerScope, project, "machine_both", pol.ID, []string{"In Progress"})
	if len(preview) != 1 || preview[0].NextProviderRequirement == nil || preview[0].NextProviderRequirement.Role != runner.RoleSecurityAudit || preview[0].NextProviderRequirement.Backend != "claude" {
		t.Fatalf("preview = %+v, want NextProviderRequirement role=%q backend=%q", preview, runner.RoleSecurityAudit, "claude")
	}

	staleInitialCases := []struct {
		name string
		req  providercapacity.Requirement
	}{
		{
			name: "stale_role_code_when_security_audit_due",
			req:  providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "codex-model"},
		},
		{
			name: "stale_backend_on_matching_security_audit_role",
			req:  providercapacity.Requirement{Role: runner.RoleSecurityAudit, Backend: "codex", Model: "codex-model"},
		},
	}
	for _, tc := range staleInitialCases {
		t.Run(tc.name, func(t *testing.T) {
			staleReq := tracker.NativeClaim{
				ProtocolMajor:  tracker.NativeProtocolMajor,
				Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
				MachineID:      "machine_both",
				PolicyID:       pol.ID,
				SessionID:      "sess_replay_stale_" + tc.name,
				WorkItemID:     item.NativeID,
				WorkflowStates: []string{"In Progress"},
				ProviderCandidates: []tracker.NativeCapacityCandidate{{
					WorkItemID:  item.NativeID,
					Revision:    tracker.Revision(item.Revision),
					Requirement: tc.req,
				}},
			}
			if _, err := f.deps.ClaimNativeIssueTenant(t.Context(), runnerScope, staleReq, time.Minute); err == nil {
				t.Fatalf("%s succeeded when security_audit/claude was due, want provider_candidate_changed", tc.name)
			} else if nativeErr, ok := errors.AsType[*hubapi.NativeError](err); !ok || nativeErr.Code != "provider_candidate_changed" {
				t.Fatalf("%s error = %v, want provider_candidate_changed", tc.name, err)
			}
		})
	}

	claimReq := tracker.NativeClaim{
		ProtocolMajor:  tracker.NativeProtocolMajor,
		Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
		MachineID:      "machine_both",
		PolicyID:       pol.ID,
		SessionID:      "sess_replay_audit",
		WorkItemID:     item.NativeID,
		WorkflowStates: []string{"In Progress"},
		ProviderCandidates: []tracker.NativeCapacityCandidate{{
			WorkItemID:  item.NativeID,
			Revision:    tracker.Revision(item.Revision),
			Requirement: *preview[0].NextProviderRequirement,
		}},
	}
	firstLease, err := f.deps.ClaimNativeIssueTenant(t.Context(), runnerScope, claimReq, time.Minute)
	if err != nil {
		t.Fatalf("initial next-role claim failed = %v", err)
	}
	var stored claimstore.ProviderReservation
	if err := f.repo.ReadTenant(t.Context(), f.org, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		stored, err = r.ProviderReservation(t.Context(), tracker.LeaseID(firstLease.LeaseID))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if stored.Reservation.Role != runner.RoleSecurityAudit || stored.Reservation.Backend != "claude" {
		t.Fatalf("stored reservation = %+v, want role=%q backend=%q", stored.Reservation.Requirement, runner.RoleSecurityAudit, "claude")
	}

	replayedLease, err := f.deps.ClaimNativeIssueTenant(t.Context(), runnerScope, claimReq, time.Minute)
	if err != nil {
		t.Fatalf("identical replay failed = %v", err)
	}
	if replayedLease.LeaseID != firstLease.LeaseID || replayedLease.FencingToken != firstLease.FencingToken {
		t.Fatalf("replayed lease = (%s,%d), want (%s,%d)", replayedLease.LeaseID, replayedLease.FencingToken, firstLease.LeaseID, firstLease.FencingToken)
	}

	f.recordPhaseReceipt(t, project, item, firstLease, "security_audit", "detent/wi_replay", "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222", pol.ID)
	replayedAfterReceipt, err := f.deps.ClaimNativeIssueTenant(t.Context(), runnerScope, claimReq, time.Minute)
	if err != nil {
		t.Fatalf("identical replay after security_audit receipt failed = %v", err)
	}
	if replayedAfterReceipt.LeaseID != firstLease.LeaseID || replayedAfterReceipt.FencingToken != firstLease.FencingToken {
		t.Fatalf("replayed lease after receipt = (%s,%d), want (%s,%d)", replayedAfterReceipt.LeaseID, replayedAfterReceipt.FencingToken, firstLease.LeaseID, firstLease.FencingToken)
	}

	changedCases := []struct {
		name       string
		candidates []tracker.NativeCapacityCandidate
		wantErr    error
	}{
		{
			name: "replay with RoleCode rejected against pinned security_audit reservation",
			candidates: []tracker.NativeCapacityCandidate{{
				WorkItemID:  item.NativeID,
				Revision:    tracker.Revision(item.Revision),
				Requirement: providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "codex-model"},
			}},
			wantErr: tracker.ErrLeaseConflict,
		},
		{
			name: "replay with RoleRework rejected against pinned security_audit reservation",
			candidates: []tracker.NativeCapacityCandidate{{
				WorkItemID:  item.NativeID,
				Revision:    tracker.Revision(item.Revision),
				Requirement: providercapacity.Requirement{Role: runner.RoleRework, Backend: "codex", Model: "codex-model"},
			}},
			wantErr: tracker.ErrLeaseConflict,
		},
		{
			name: "replay with changed backend on RoleCode rejected",
			candidates: []tracker.NativeCapacityCandidate{{
				WorkItemID:  item.NativeID,
				Revision:    tracker.Revision(item.Revision),
				Requirement: providercapacity.Requirement{Role: runner.RoleCode, Backend: "claude", Model: "claude-model"},
			}},
			wantErr: tracker.ErrLeaseConflict,
		},
		{
			name: "changed_role",
			candidates: []tracker.NativeCapacityCandidate{{
				WorkItemID:  item.NativeID,
				Revision:    tracker.Revision(item.Revision),
				Requirement: providercapacity.Requirement{Role: runner.RoleReview, Backend: "claude", Model: "claude-model"},
			}},
			wantErr: tracker.ErrLeaseConflict,
		},
		{
			name: "changed_backend_on_resolved_role",
			candidates: []tracker.NativeCapacityCandidate{{
				WorkItemID:  item.NativeID,
				Revision:    tracker.Revision(item.Revision),
				Requirement: providercapacity.Requirement{Role: runner.RoleSecurityAudit, Backend: "codex", Model: "codex-model"},
			}},
			wantErr: tracker.ErrLeaseConflict,
		},
		{
			name:       "missing_candidates",
			candidates: nil,
			wantErr:    ErrNoClaimableWork,
		},
	}
	for _, tc := range changedCases {
		t.Run(tc.name, func(t *testing.T) {
			changed := claimReq
			changed.ProviderCandidates = tc.candidates
			_, err := f.deps.ClaimNativeIssueTenant(t.Context(), runnerScope, changed, time.Minute)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("changed replay error = %v, want %v", err, tc.wantErr)
			}
		})
	}

	f.releaseLease(t, firstLease)
	staleReviewAfterImplDue := []struct {
		name string
		req  providercapacity.Requirement
	}{
		{
			name: "stale_security_audit_when_implement_due",
			req:  providercapacity.Requirement{Role: runner.RoleSecurityAudit, Backend: "claude", Model: "claude-model"},
		},
		{
			name: "stale_review_when_implement_due",
			req:  providercapacity.Requirement{Role: runner.RoleReview, Backend: "claude", Model: "claude-model"},
		},
	}
	for _, tc := range staleReviewAfterImplDue {
		t.Run(tc.name, func(t *testing.T) {
			staleReq := tracker.NativeClaim{
				ProtocolMajor:  tracker.NativeProtocolMajor,
				Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
				MachineID:      "machine_both",
				PolicyID:       pol.ID,
				SessionID:      "sess_stale_review_" + tc.name,
				WorkItemID:     item.NativeID,
				WorkflowStates: []string{"In Progress"},
				ProviderCandidates: []tracker.NativeCapacityCandidate{{
					WorkItemID:  item.NativeID,
					Revision:    tracker.Revision(item.Revision),
					Requirement: tc.req,
				}},
			}
			if _, err := f.deps.ClaimNativeIssueTenant(t.Context(), runnerScope, staleReq, time.Minute); err == nil {
				t.Fatalf("%s succeeded when implement was due, want provider_candidate_changed", tc.name)
			} else if nativeErr, ok := errors.AsType[*hubapi.NativeError](err); !ok || nativeErr.Code != "provider_candidate_changed" {
				t.Fatalf("%s error = %v, want provider_candidate_changed", tc.name, err)
			}
		})
	}
	refreshedImplLease, err := f.deps.ClaimNativeIssueTenant(t.Context(), runnerScope, tracker.NativeClaim{
		ProtocolMajor:  tracker.NativeProtocolMajor,
		Capabilities:   []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
		MachineID:      "machine_both",
		PolicyID:       pol.ID,
		SessionID:      "sess_refreshed_impl",
		WorkItemID:     item.NativeID,
		WorkflowStates: []string{"In Progress"},
		ProviderCandidates: []tracker.NativeCapacityCandidate{{
			WorkItemID:  item.NativeID,
			Revision:    tracker.Revision(item.Revision),
			Requirement: providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "codex-model"},
		}},
	}, time.Minute)
	if err != nil {
		t.Fatalf("refreshed RoleCode claim failed after stale review rejection = %v", err)
	}
	if refreshedImplLease.LeaseID == "" {
		t.Fatal("refreshed RoleCode claim returned empty lease ID")
	}
}
