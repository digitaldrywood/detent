package runnerfleet

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/attemptworkersql"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type ClaimStateSnapshot struct {
	MachineID    string
	HostCapacity int
	Slots        []runnerauth.ClaimSlot
	PolicyID     string
}

func RunnerClaimState(ctx context.Context, tx pgcore.Transaction, runner string, project tracker.ProjectID, after string, limit int, now time.Time, snapshot *ClaimStateSnapshot, loadIdentity func() (runnerstore.Identity, error), loadMachine func(string) (leasestore.Machine, error), loadPolicyID func() (string, error)) (runnerstore.ClaimStatePage, error) {
	var page runnerstore.ClaimStatePage
	if limit < 1 || limit > 100 || now.IsZero() {
		return page, corestore.ErrInvalidPage
	}
	identity, err := loadIdentity()
	if err != nil {
		return page, err
	}
	var machineID string
	if snapshot != nil {
		machineID = snapshot.MachineID
		page.State.HostCapacity = snapshot.HostCapacity
		page.State.RunnerCapacity = int(min(identity.CapacityLimit, identity.ReportedCapacity))
		page.State.Slots = append([]runnerauth.ClaimSlot(nil), snapshot.Slots...)
		page.State.PolicyIDs = map[tracker.ProjectID]string{project: snapshot.PolicyID}
	} else {
		machine, err := loadMachine(string(identity.MachineID))
		if err != nil {
			return page, err
		}
		page.State.HostCapacity = int(machine.Capacity)
		page.State.RunnerCapacity = int(min(identity.CapacityLimit, identity.ReportedCapacity))
		slots, err := tx.Queries.RunnerClaimSlots(ctx, pgquery.RunnerClaimSlotsParams{OrganizationID: tx.Organization, MachineID: machine.ID, Now: now})
		if err != nil {
			return page, pgcore.MapError(ctx, err)
		}
		if len(slots) > 10000 {
			return page, corestore.ErrInvalidPage
		}
		for _, slot := range slots {
			page.State.Slots = append(page.State.Slots, runnerauth.ClaimSlot{ID: tracker.LeaseID(slot.LeaseID), RunnerID: slot.RunnerID})
		}
		policyID, err := loadPolicyID()
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return page, err
		}
		page.State.PolicyIDs = map[tracker.ProjectID]string{project: policyID}
		machineID = machine.ID
	}
	rows, err := tx.Queries.RunnerReleasedAttemptCandidates(ctx, pgquery.RunnerReleasedAttemptCandidatesParams{OrganizationID: tx.Organization, ProjectID: project, RunnerID: runner, MachineID: machineID, AfterID: after, PageSize: int32(limit)})
	if err != nil {
		return page, pgcore.MapError(ctx, err)
	}
	for _, row := range rows {
		if row.WorkItemID != "" {
			candidate := runnerauth.ReleasedExecution{ProjectID: project, WorkItemID: tracker.NativeWorkItemID(row.WorkItemID), AttemptID: row.ScannedID}
			if row.CleanupKnown {
				page.Candidates = append(page.Candidates, candidate)
			} else {
				page.Unclassified = append(page.Unclassified, candidate)
			}
		}
	}
	if len(rows) == limit {
		page.Next = rows[len(rows)-1].ScannedID
	}
	return page, nil
}

func RunnerAttemptWorkers(ctx context.Context, tx pgcore.Transaction, runner string, machine tracker.MachineID, project tracker.ProjectID, after string, limit int, now time.Time) (runnerauth.AttemptWorkerPage, error) {
	page, err := attemptworkersql.Read(ctx, tx.Queries, tx.Organization, runner, machine, project, after, limit, now)
	return page, pgcore.MapError(ctx, err)
}
