package claimapi

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type fakeRankRepo struct {
	tenantstore.Repository
	reader tenantstore.Reader
}

func (f fakeRankRepo) ReadTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(f.reader)
}

type fakeRankReader struct {
	tenantstore.Reader
	leasestore.CheckpointAttemptReader
	hubrecords.AttemptArchiveReader
	attempt     leasestore.Attempt
	hasAtt      bool
	hasRunEvent bool
	archives    map[string]artifactstore.ArchiveObject
	lease       leasestore.Lease
	runner      runnerstore.Identity
	change      eventstore.Change
	hasChange   bool
	version     eventstore.Version
	hasVer      bool
}

func (f *fakeRankReader) IsWorkspaceWorkItem(context.Context, tracker.ProjectID, tracker.NativeWorkItemID) (bool, error) {
	return false, nil
}

func (f *fakeRankReader) LatestChange(context.Context, tracker.ProjectID, tracker.NativeWorkItemID) (eventstore.Change, error) {
	if !f.hasChange {
		return eventstore.Change{}, corestore.ErrNotFound
	}
	return f.change, nil
}

func (f *fakeRankReader) Version(context.Context, string, string) (eventstore.Version, error) {
	if !f.hasVer {
		return eventstore.Version{}, corestore.ErrNotFound
	}
	return f.version, nil
}

func (f *fakeRankReader) Attempt(context.Context, string) (leasestore.Attempt, error) {
	if !f.hasAtt {
		return leasestore.Attempt{}, corestore.ErrNotFound
	}
	return f.attempt, nil
}

func (f *fakeRankReader) SourceCheckpointAttempt(context.Context, int64) (leasestore.Attempt, error) {
	if !f.hasAtt || f.attempt.CheckpointObjectKey == nil {
		return leasestore.Attempt{}, corestore.ErrNotFound
	}
	return f.attempt, nil
}

func (f *fakeRankReader) Lease(context.Context, string) (leasestore.Lease, error) {
	if f.lease.LeaseID == "" {
		return leasestore.Lease{}, corestore.ErrNotFound
	}
	return f.lease, nil
}

func (f *fakeRankReader) RunnerForLease(context.Context, string) (runnerstore.Identity, error) {
	if f.runner.RunnerID == "" {
		return runnerstore.Identity{}, corestore.ErrNotFound
	}
	return f.runner, nil
}

func (f *fakeRankReader) LatestRunEvent(context.Context, tracker.ProjectID, string) (eventstore.Event, error) {
	if !f.hasRunEvent {
		return eventstore.Event{}, corestore.ErrNotFound
	}
	return eventstore.Event{}, nil
}

func (f *fakeRankReader) ArchiveObjectByKey(_ context.Context, key string) (artifactstore.ArchiveObject, error) {
	if obj, ok := f.archives[key]; ok {
		return obj, nil
	}
	return artifactstore.ArchiveObject{}, corestore.ErrNotFound
}

func (f *fakeRankReader) BillingMonthlyAdmission(context.Context, tracker.WorkItemID) (billingstore.MonthlyAdmission, error) {
	return billingstore.MonthlyAdmission{}, corestore.ErrNotFound
}

func TestNativeClaimRankCompetitorClaimableChecksSourceAvailability(t *testing.T) {
	t.Parallel()
	const (
		orgID     = tracker.OrganizationID("org_example")
		projectID = tracker.ProjectID("prj_higher")
		itemID    = tracker.NativeWorkItemID("wi_competitor")
	)
	now := time.Date(2026, 12, 11, 7, 0, 0, 0, time.UTC)
	details := &memoryClaimDetails{objects: map[string][]byte{}}

	descriptor := policy.Descriptor{Schema: 1, Gates: policy.Gates{Kind: "command"}}.WithID()
	policyRaw, err := json.Marshal(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	policyRef, err := details.StoreDetail(t.Context(), string(orgID), policyRaw)
	if err != nil {
		t.Fatal(err)
	}

	issue := tracker.NativeIssue{
		NativeReference: tracker.NativeReference{
			OrganizationID: orgID,
			ProjectID:      projectID,
			WorkItemID:     itemID,
			Number:         220,
			Revision:       5,
			Profile:        "native",
		},
		Title: "Higher-ranked competitor issue",
		State: "Todo",
		Actor: tracker.Actor{Kind: "human", PrincipalID: "user_example"},
	}
	issueRaw, err := json.Marshal(issue)
	if err != nil {
		t.Fatal(err)
	}
	issueRef, err := details.StoreDetail(t.Context(), string(orgID), issueRaw)
	if err != nil {
		t.Fatal(err)
	}

	versionRaw, err := json.Marshal(tracker.ChangeVersion{ID: "ver_1", ChangeID: "chg_1", ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: "deadbeef"}})
	if err != nil {
		t.Fatal(err)
	}
	versionRef, err := details.StoreDetail(t.Context(), string(orgID), versionRaw)
	if err != nil {
		t.Fatal(err)
	}

	todo := "Todo"
	actorKind, actorPrincipal := "human", "user_example"
	githubPR := false
	checkpointRef, err := details.StoreDetail(t.Context(), string(orgID), []byte(`{"schema":1}`))
	if err != nil {
		t.Fatal(err)
	}
	checkpointKey := checkpointRef.Key
	checkpointArchives := map[string]artifactstore.ArchiveObject{
		checkpointKey: {OrganizationID: orgID, Reference: checkpointRef},
	}
	verID := "ver_1"

	basePlan := hubrecords.NativeClaimPlan{
		SnapshotLoaded: true,
		Project:        projectstore.Record{Core: corestore.Project{ID: projectID, OrganizationID: orgID, Profile: "native"}},
		Policy: policystore.Revision{
			OrganizationID:      orgID,
			ProjectID:           projectID,
			PolicyID:            descriptor.ID,
			GitHubPullRequest:   &githubPR,
			PayloadObjectKey:    policyRef.Key,
			PayloadSHA256:       policyRef.SHA256,
			PayloadBytes:        policyRef.CompressedSize,
			PayloadContentBytes: policyRef.UncompressedSize,
		},
		Item: corestore.WorkItem{
			ID:                42,
			OrganizationID:    orgID,
			ProjectID:         projectID,
			NativeID:          itemID,
			Number:            220,
			Revision:          5,
			Title:             issue.Title,
			WorkflowStateName: &todo,
			ActorKind:         &actorKind,
			ActorPrincipalID:  &actorPrincipal,
		},
		Version: eventstore.CollaborationVersion{
			OrganizationID:      orgID,
			ProjectID:           projectID,
			WorkItemID:          itemID,
			Revision:            5,
			PayloadObjectKey:    issueRef.Key,
			PayloadSHA256:       issueRef.SHA256,
			PayloadBytes:        issueRef.CompressedSize,
			PayloadContentBytes: issueRef.UncompressedSize,
		},
		Candidate: claimstore.Candidate{
			ID:             42,
			OrganizationID: orgID,
			ProjectID:      projectID,
			WorkItemID:     itemID,
			Number:         220,
			Revision:       5,
			State:          "Todo",
		},
	}

	for _, tc := range []struct {
		name           string
		reader         *fakeRankReader
		readCheckpoint func(context.Context, hubrecords.TenantAttemptSnapshot) (*tracker.NativeCheckpoint, error)
		machineID      tracker.MachineID
		runnerID       string
		wantClaimable  bool
		wantErr        error
	}{
		{
			name:          "no pinned source outranks lower project",
			reader:        &fakeRankReader{},
			machineID:     "machine_this",
			runnerID:      "runner_this",
			wantClaimable: true,
		},
		{
			name: "unreadable classified sole-copy checkpoint without change fails closed",
			reader: &fakeRankReader{
				hasAtt:      true,
				hasRunEvent: true,
				archives:    checkpointArchives,
				attempt: leasestore.Attempt{
					ID:                        "attempt_unreadable",
					OrganizationID:            orgID,
					IssueID:                   42,
					LeaseID:                   "lease_old",
					PayloadObjectKey:          checkpointKey,
					CheckpointObjectKey:       &checkpointKey,
					CheckpointPreservesSource: new(true),
				},
				lease:  leasestore.Lease{LeaseID: "lease_old", MachineID: "machine_other"},
				runner: runnerstore.Identity{RunnerID: "runner_other"},
			},
			readCheckpoint: func(context.Context, hubrecords.TenantAttemptSnapshot) (*tracker.NativeCheckpoint, error) {
				return nil, artifact.ErrIntegrity
			},
			machineID:     "machine_this",
			runnerID:      "runner_this",
			wantClaimable: false,
		},
		{
			name: "unreadable checkpoint with unstored change does not outrank lower project",
			reader: &fakeRankReader{
				hasChange: true,
				change:    eventstore.Change{ID: "chg_1", CurrentVersionID: &verID},
				hasVer:    true,
				version: eventstore.Version{
					ID:                  "ver_1",
					OrganizationID:      orgID,
					ChangeID:            "chg_1",
					HeadSHA:             "deadbeef",
					AttemptID:           "attempt_unreadable",
					PayloadObjectKey:    versionRef.Key,
					PayloadSHA256:       versionRef.SHA256,
					PayloadBytes:        versionRef.CompressedSize,
					PayloadContentBytes: versionRef.UncompressedSize,
				},
				hasAtt:      true,
				hasRunEvent: true,
				archives:    checkpointArchives,
				attempt: leasestore.Attempt{
					ID:                        "attempt_unreadable",
					OrganizationID:            orgID,
					IssueID:                   42,
					LeaseID:                   "lease_old",
					PayloadObjectKey:          checkpointKey,
					CheckpointObjectKey:       &checkpointKey,
					CheckpointPreservesSource: new(true),
				},
				lease:  leasestore.Lease{LeaseID: "lease_old", MachineID: "machine_other"},
				runner: runnerstore.Identity{RunnerID: "runner_other"},
			},
			readCheckpoint: func(context.Context, hubrecords.TenantAttemptSnapshot) (*tracker.NativeCheckpoint, error) {
				return nil, artifact.ErrIntegrity
			},
			machineID:     "machine_this",
			runnerID:      "runner_this",
			wantClaimable: false,
		},
		{
			name: "unstored change pinned to another runner does not outrank this runner",
			reader: &fakeRankReader{
				hasChange: true,
				change:    eventstore.Change{ID: "chg_1", CurrentVersionID: &verID},
				hasVer:    true,
				version: eventstore.Version{
					ID:                  "ver_1",
					OrganizationID:      orgID,
					ChangeID:            "chg_1",
					HeadSHA:             "deadbeef",
					AttemptID:           "attempt_pinned",
					PayloadObjectKey:    versionRef.Key,
					PayloadSHA256:       versionRef.SHA256,
					PayloadBytes:        versionRef.CompressedSize,
					PayloadContentBytes: versionRef.UncompressedSize,
				},
				hasAtt: true,
				attempt: leasestore.Attempt{
					ID:             "attempt_pinned",
					OrganizationID: orgID,
					IssueID:        42,
					LeaseID:        "lease_other",
				},
				lease:  leasestore.Lease{LeaseID: "lease_other", MachineID: "machine_other"},
				runner: runnerstore.Identity{RunnerID: "runner_other"},
			},
			machineID:     "machine_this",
			runnerID:      "runner_this",
			wantClaimable: false,
		},
		{
			name: "unstored change pinned to same runner still outranks",
			reader: &fakeRankReader{
				hasChange: true,
				change:    eventstore.Change{ID: "chg_1", CurrentVersionID: &verID},
				hasVer:    true,
				version: eventstore.Version{
					ID:                  "ver_1",
					OrganizationID:      orgID,
					ChangeID:            "chg_1",
					HeadSHA:             "deadbeef",
					AttemptID:           "attempt_pinned",
					PayloadObjectKey:    versionRef.Key,
					PayloadSHA256:       versionRef.SHA256,
					PayloadBytes:        versionRef.CompressedSize,
					PayloadContentBytes: versionRef.UncompressedSize,
				},
				hasAtt: true,
				attempt: leasestore.Attempt{
					ID:             "attempt_pinned",
					OrganizationID: orgID,
					IssueID:        42,
					LeaseID:        "lease_this",
				},
				lease:  leasestore.Lease{LeaseID: "lease_this", MachineID: "machine_this"},
				runner: runnerstore.Identity{RunnerID: "runner_this"},
			},
			machineID:     "machine_this",
			runnerID:      "runner_this",
			wantClaimable: true,
		},
		{
			name: "missing competitor version is skipped as stale",
			reader: &fakeRankReader{
				hasChange: true,
				change:    eventstore.Change{ID: "chg_1", CurrentVersionID: &verID},
			},
			machineID:     "machine_this",
			runnerID:      "runner_this",
			wantClaimable: false,
		},
		{
			name: "storage outage on checkpoint read fails closed",
			reader: &fakeRankReader{
				hasAtt:      true,
				hasRunEvent: true,
				archives:    checkpointArchives,
				attempt: leasestore.Attempt{
					ID:                        "attempt_storage",
					OrganizationID:            orgID,
					IssueID:                   42,
					LeaseID:                   "lease_old",
					PayloadObjectKey:          checkpointKey,
					CheckpointObjectKey:       &checkpointKey,
					CheckpointPreservesSource: new(true),
				},
				lease:  leasestore.Lease{LeaseID: "lease_old", MachineID: "machine_other"},
				runner: runnerstore.Identity{RunnerID: "runner_other"},
			},
			readCheckpoint: func(context.Context, hubrecords.TenantAttemptSnapshot) (*tracker.NativeCheckpoint, error) {
				return nil, artifact.ErrStorage
			},
			machineID: "machine_this",
			runnerID:  "runner_this",
			wantErr:   artifact.ErrStorage,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := Deps{
				Repository: fakeRankRepo{reader: tc.reader},
				DetailsFor: func(context.Context) attachment.DetailStore { return details },
				AnsweredExclusion: func(context.Context, hubscope.NativeScope, hubrecords.NativeClaimPlan, time.Time) (*tracker.NativeAnsweredExclusion, bool, error) {
					return nil, false, nil
				},
				EvaluateContract: func(hubrecords.NativeClaimPlan) (ContractEvaluation, error) {
					return ContractEvaluation{Allowed: true}, nil
				},
				ReadMonthlyBudget: func(context.Context, billingstore.Reader, hubscope.NativeScope, time.Time) (billingstore.MonthlyBudgetInput, error) {
					return billingstore.MonthlyBudgetInput{}, nil
				},
				MonthlyCostExposure: func(leasestore.Machine, bool, bool) budget.CostExposure {
					return budget.CostExposure{}
				},
				ReadCheckpoint: tc.readCheckpoint,
			}
			pctx := &shortlistProjectContext{
				scope:   hubscope.NativeScope{Organization: orgID, Project: projectID},
				request: tracker.NativeClaim{PolicyID: descriptor.ID},
			}
			identity := runnerstore.Identity{RunnerID: tc.runnerID, MachineID: tc.machineID}
			got, err := deps.shortlistCandidateEligible(t.Context(), pctx, basePlan, tracker.NativeClaim{PolicyID: descriptor.ID}, identity, leasestore.Machine{ID: string(tc.machineID)}, nil, map[string]bool{}, now)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("shortlistCandidateEligible() error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("shortlistCandidateEligible() error = %v", err)
			}
			if got != tc.wantClaimable {
				t.Fatalf("shortlistCandidateEligible() = %t, want %t", got, tc.wantClaimable)
			}
		})
	}
}
