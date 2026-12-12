package claimapi

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workpad"
)

func ReadNativeClaimChangeFacts(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, plans []hubrecords.NativeClaimPlan) error {
	ids := []string{}
	for _, plan := range plans {
		if (hubapi.StringsEqualFold(plan.Candidate.State, "Merging") || plan.LandingPending) && plan.ChangeRecord.ID != "" {
			ids = append(ids, plan.ChangeRecord.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	reader, ok := r.(tenantstore.ClaimChangeRowsReader)
	if !ok {
		return hubapi.NativeRunEventStorageUnavailable()
	}
	rows, err := reader.ClaimChangeRows(ctx, scope.Project, ids)
	if err != nil {
		return err
	}
	for i := range plans {
		if row, ok := rows[plans[i].ChangeRecord.ID]; ok {
			row.VersionObservations = plans[i].Observations
			plans[i].ChangeFacts = &row
		}
	}

	return nil
}

func (d Deps) PrepareNativeClaimLegacyAuditFacts(ctx context.Context, scope hubscope.NativeScope, plans []hubrecords.NativeClaimPlan) error {
	runs := []int64{}
	seen := map[int64]bool{}
	content := eventstore.NewContent(d.DetailsFor(ctx))
	for i, plan := range plans {
		facts := plan.ChangeFacts
		if facts == nil {
			continue
		}
		if len(facts.Evidence) > corestore.MaxPageSize {
			plans[i].ChangeFacts = nil
			continue
		}
		for _, row := range facts.Evidence {
			if row.Kind != "review" || row.VersionID == nil || *row.VersionID != plan.ChangeVersion.ID || row.ReviewKind != "" && row.ReviewSessionKnown {
				continue
			}
			raw, err := content.Evidence(ctx, row)
			if hubrecords.IsPermanentArtifactCorruption(err) {
				plans[i].ChangeFacts = nil
				break
			}
			if err != nil {
				return err
			}
			var review tracker.ChangeReview
			if err := json.Unmarshal(raw, &review); err != nil {
				plans[i].ChangeFacts = nil
				break
			}
			if review.SecurityAudit == nil {
				continue
			}
			id := review.SecurityAudit.Run.ID
			if _, covered := facts.AuditDispositions[id]; covered || seen[id] {
				continue
			}
			seen[id] = true
			runs = append(runs, id)
		}
	}
	if len(runs) == 0 {
		return nil
	}
	repository, ok := d.Repository.(tenantstore.SnapshotRepository)
	if !ok {
		return hubapi.NativeRunEventStorageUnavailable()
	}
	var rows map[int64][]eventstore.AuditDisposition
	err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := d.AuthorizeAccess(ctx, r, scope, true); err != nil {
			return err
		}
		reader, ok := r.(tenantstore.ClaimAuditDispositionRowsReader)
		if !ok {
			return hubapi.NativeRunEventStorageUnavailable()
		}
		var err error
		rows, err = reader.ClaimAuditDispositionRows(ctx, scope.Project, runs)
		return err
	})
	if err != nil {
		return err
	}
	for _, plan := range plans {
		if plan.ChangeFacts == nil {
			continue
		}
		for id, values := range rows {
			plan.ChangeFacts.AuditDispositions[id] = values
		}
	}
	return nil
}

func (d Deps) planIncompleteNativeLanding(ctx context.Context, scope hubscope.NativeScope, request tracker.NativeClaim, now time.Time, plan hubrecords.NativeClaimPlan) (hubrecords.NativeClaimPlan, error) {
	if plan.Replay != nil || plan.Recovery != nil || plan.Project.Core.Profile != "native" || !slices.Contains(scope.Credential.Runner.Operations, runnerauth.Collaborate) ||
		!strings.EqualFold(plan.Candidate.State, "Merging") || plan.ChangeRecord.LandedAt != nil || plan.ChangeRecord.LandedVersionID != nil ||
		plan.ChangeVersion.FrozenLanding != nil || plan.Observations != nil && plan.Observations.Landing != nil {
		return plan, nil
	}
	if plan.Issue.IssueContract != nil && strings.TrimSpace(plan.Issue.IssueContract.HumanAction) != "" {
		return plan, nil
	}
	from := plan.Issue.State
	target := ""
	for _, name := range []string{"Rework", "In Progress", "Todo"} {
		if hubrecords.DispatchableProjectState(plan.Project, name) && hubrecords.ValidateNativeWorkflowTransition(plan.Project.States, from, name, hubapi.APIScopeWorker) == nil {
			target = name
			break
		}
	}
	if target == "" || !claimIncludesRecoveredState(request, target) {
		return plan, nil
	}
	var lane eventstore.Event
	err := d.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := d.AuthorizeAccess(ctx, r, scope, false); err != nil {
			return err
		}
		reader, ok := r.(eventstore.WorkflowTransitionReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		lane, err = reader.LatestWorkflowTransition(ctx, scope.Project, plan.Candidate.WorkItemID)
		return err
	})
	if err != nil && !errors.Is(err, corestore.ErrNotFound) {
		return plan, err
	}
	if lane.ID != "" {
		transition, err := eventstore.NewContent(d.DetailsFor(ctx)).Event(ctx, lane)
		if err != nil {
			return plan, err
		}
		if transition.Data.Operation == "operator_stop" {
			return plan, nil
		}
		if signal, reported := workpad.SignalFromComment(transition.Data.ReasonDetail, "", ""); reported && signal != nil && signal.Invalid == nil && signal.Status == workpad.StatusBlocked && signal.HumanAction != "" {
			return plan, nil
		}
	}
	plan.Recovery = &leasestore.RecordedRecovery{
		ProjectID: scope.Project, WorkItemID: plan.Item.NativeID, IssueID: plan.Item.ID, ExpectedRevision: plan.Item.Revision,
		EventSequence: plan.Item.EventSequence, Policy: plan.Policy, FromState: from, State: target, Now: now,
		ChangeSnapshot: &plan.ChangeRecord, ChangeVersionID: plan.ChangeVersion.ID, WorkflowEventID: lane.ID,
	}
	plan.Item.WorkflowStateName = &target
	plan.Candidate.State = target
	plan.Issue.State = target
	plan.LandingPending, plan.LandingRequired, plan.LatestAttemptFound = false, false, false
	return plan, nil
}
