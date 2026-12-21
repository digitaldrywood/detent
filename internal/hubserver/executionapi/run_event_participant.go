package executionapi

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimapi"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/usagecosts"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type RunEventDeps struct {
	Now               func() time.Time
	ValidateEvent     func(tracker.NativeRunEvent) error
	AuthorizeWorkflow func(context.Context, accessstore.Reader, hubscope.NativeScope) error
	CheckMonthlyLease func(context.Context, tenantstore.Reader, tracker.ProjectID, string, time.Time) error
}

type RunEventCheck struct {
	OrganizationID        tracker.OrganizationID
	ProjectID             tracker.ProjectID
	Scope                 hubscope.NativeScope
	WorkItem              corestore.WorkItem
	Lease                 leasestore.Lease
	Event                 tracker.NativeRunEvent
	Termination           bool
	RequireSelector       bool
	LegacySelectorChecked bool
	ReplayPrefix          bool
	DispatchGeneration    *int64
	UsageCorrection       bool
	UsageFacts            *usagecosts.RunnerFacts
	UsageCosts            []billingstore.CostObservation
	UsageReport           reportstore.AttemptUsage
}

type LeaseMutationCheck struct {
	Scope                 hubscope.NativeScope
	WorkItem              *corestore.WorkItem
	Lease                 leasestore.Lease
	Request               tracker.NativeLeaseMutation
	Operation             string
	LegacySelectorChecked bool
}

type LeaseResponse struct {
	WorkItemID          tracker.NativeWorkItemID
	PolicyID            string
	IsolationPolicy     *isolation.Policy
	ProviderReservation *providercapacity.Reservation
}

func (d RunEventDeps) ValidateRunEventOwner(ctx context.Context, reader tenantstore.Reader, authority *RunEventCheck, human bool) error {
	if authority == nil || authority.OrganizationID == "" || authority.ProjectID == "" || authority.WorkItem.NativeID == "" || authority.Lease.LeaseID == "" {
		return hubapi.NativeRunEventStorageUnavailable()
	}
	event := authority.Event
	if human && (event.Type != "run.finished" || event.Data.Outcome != "cancelled" || event.Data.Sequence <= 1 || authority.UsageCorrection || authority.UsageFacts != nil || len(authority.UsageCosts) != 0) {
		return tracker.ErrInvalidClaimRequest
	}
	if !authority.Termination {
		if err := d.ValidateEvent(event); err != nil {
			return err
		}
	}
	if event.Data.Sequence <= 0 || event.Data.LeaseID != tracker.LeaseID(authority.Lease.LeaseID) || int64(event.Data.FencingToken) != authority.Lease.FencingToken {
		return &leasestore.FenceError{Check: "event_fence"}
	}
	if authority.Scope.Organization != authority.OrganizationID || authority.Scope.Project != authority.ProjectID || authority.Lease.OrganizationID != authority.OrganizationID {
		return corestore.ErrTenantMismatch
	}
	project, err := reader.Project(ctx, authority.ProjectID)
	if err != nil {
		return err
	}
	if project.DeletedAt != nil {
		return corestore.ErrNotFound
	}
	item, err := reader.WorkItem(ctx, authority.ProjectID, authority.WorkItem.NativeID)
	if err != nil {
		return err
	}
	if item.ID != authority.WorkItem.ID || item.ProjectID != authority.ProjectID || item.Archived && !authority.Termination {
		return corestore.ErrRevisionConflict
	}
	lease, err := reader.Lease(ctx, authority.Lease.LeaseID)
	if err != nil {
		return err
	}
	now := d.Now().UTC()
	if lease.IssueID != item.ID || lease.FencingToken != authority.Lease.FencingToken || lease.MachineID != authority.Lease.MachineID || lease.SessionID != authority.Lease.SessionID || !authority.Termination && (lease.ReleasedAt != nil || !lease.ExpiresAt.After(now)) {
		return &leasestore.FenceError{Check: "lease_current"}
	}
	if event.Data.MachineID != tracker.MachineID(lease.MachineID) || event.Data.SessionID != lease.SessionID || !human && event.Data.RunnerID != authority.Scope.Credential.Runner.RunnerID {
		return NativeExecutionConflict("Execution identity must match the authenticated lease owner")
	}
	if human {
		if err := d.AuthorizeWorkflow(ctx, reader, authority.Scope); err != nil {
			return err
		}
	}
	var identity runnerstore.Identity
	if !human {
		identity, err = reader.RunnerForLease(ctx, lease.LeaseID)
		if err != nil {
			return err
		}
		if identity.OrganizationID != authority.OrganizationID || identity.RunnerID == "" || identity.RunnerID != authority.Scope.Credential.Runner.RunnerID {
			return tracker.ErrLeaseNotFound
		}
		if identity.TokenID != authority.Scope.Credential.ID || identity.MachineID != tracker.MachineID(lease.MachineID) || identity.RemovedAt != nil || !runnerStateHoldsLease(identity.State) || !identity.ExpiresAt.After(now) || !slices.Contains(identity.Operations, runnerauth.Claim) {
			return &leasestore.FenceError{Check: "runner_owner"}
		}
		allowed, err := reader.RunnerProjectAuthorized(ctx, identity.RunnerID, authority.ProjectID, now)
		if err != nil {
			return err
		}
		if !allowed {
			return tracker.ErrMachineNotFound
		}
	}
	pinned, err := reader.LeasePolicy(ctx, tracker.LeaseID(lease.LeaseID))
	if err != nil {
		return err
	}
	if pinned.OrganizationID != authority.OrganizationID || pinned.ProjectID != authority.ProjectID || pinned.PolicyID != event.Data.PolicyID {
		return hubapi.PolicyMismatch("Run event policy must match the policy pinned to its lease")
	}
	if !human && authority.RequireSelector && !authority.Termination {
		return runnerfleet.CheckLeaseSelector(pinned, identity, authority.LegacySelectorChecked)
	}
	return nil
}

func (d RunEventDeps) ValidateRunEvent(ctx context.Context, reader tenantstore.Reader, authority *RunEventCheck, human bool, validatePublication func(context.Context, tenantstore.Reader) error) error {
	if err := d.ValidateRunEventOwner(ctx, reader, authority, human); err != nil {
		return err
	}
	if authority.ReplayPrefix {
		if authority.Event.Data.Sequence == 1 {
			attempt, err := reader.Attempt(ctx, authority.Event.Data.AttemptID)
			if err != nil {
				return err
			}
			*authority.DispatchGeneration = attempt.DispatchGeneration
		}
		return nil
	}
	event := authority.Event
	item, lease := authority.WorkItem, authority.Lease
	if event.Data.Sequence == 1 {
		dispatch, ok := reader.(tenantstore.DispatchReader)
		if !ok {
			return hubapi.NativeRunEventStorageUnavailable()
		}
		state, err := dispatch.IssueDispatchState(ctx, authority.ProjectID, item.NativeID)
		if err != nil {
			return err
		}
		if state.Revision != lease.WorkItemRevision {
			return &leasestore.FenceError{Check: "dispatch_revision"}
		}
		*authority.DispatchGeneration = state.Generation
		if event.Type == "run.started" && event.Data.Identity != nil {
			if err := claimapi.ValidateTenantProviderAttempt(ctx, reader, authority.Scope.Credential.Runner.RunnerID, event.Data, d.Now().UTC()); err != nil {
				return err
			}
		}
	}
	if event.Data.Sequence > 1 {
		attempt, err := reader.Attempt(ctx, event.Data.AttemptID)
		if err != nil {
			return err
		}
		if attempt.ID != event.Data.AttemptID || attempt.IssueID != item.ID || attempt.LeaseID != lease.LeaseID || attempt.FencingToken != lease.FencingToken || attempt.RunID != event.Data.RunID || attempt.Sequence+1 < event.Data.Sequence {
			return &leasestore.AttemptConflictError{Check: "participant_attempt_identity"}
		}
		if event.Data.Sequence < attempt.Sequence {
			if authority.Termination || authority.UsageCorrection || authority.UsageFacts != nil {
				return &leasestore.AttemptConflictError{Check: "participant_prior_seq_flag"}
			}
			*authority.DispatchGeneration = attempt.DispatchGeneration
			return nil
		}
		if attempt.Status != "running" && attempt.Sequence != event.Data.Sequence {
			reconnecting := attempt.Status == "interrupted" && event.Type == "run.observed" && event.Data.Outcome == "" && event.Data.Runtime != nil && event.Data.Runtime.LocalAttemptID == 0 && event.Data.Runtime.Generation == 0
			terminating := authority.Termination && event.Type == "run.finished" && event.Data.Outcome == "cancelled" && (attempt.Status == "interrupted" || attempt.Status == "cancelled")
			if !terminating && !reconnecting && (!authority.UsageCorrection || event.Type != "run.finished" || attempt.Status != event.Data.Outcome) {
				return &leasestore.AttemptConflictError{Check: "participant_attempt_status"}
			}
		}
		if authority.UsageFacts != nil {
			facts := authority.UsageFacts
			if event.Type != "run.finished" || len(event.Data.Usage) == 0 || len(authority.UsageCosts) != len(event.Data.Usage) || facts.WorkItemID != string(item.NativeID) || facts.RunnerID != authority.Scope.Credential.Runner.RunnerID || facts.MachineID != lease.MachineID || !facts.StartedAt.Equal(attempt.StartedAt) || !facts.StartedAt.Before(facts.EndedAt) {
				return &leasestore.AttemptConflictError{Check: "participant_usage_facts"}
			}
			machine, err := reader.Machine(ctx, lease.MachineID)
			if err != nil {
				return err
			}
			placement := "local"
			if machine.SpriteName != "" {
				placement = "sprite"
			}
			if facts.Placement != placement {
				return &leasestore.AttemptConflictError{Check: "participant_usage_placement"}
			}
			for i, record := range authority.UsageCosts {
				observation := record.Observation
				usage := event.Data.Usage[i]
				expectedPlacement := facts.Placement
				if authority.UsageCorrection {
					for _, prior := range authority.UsageReport.Historical {
						old := prior.Observation
						if prior.OrganizationID == authority.OrganizationID && prior.ProjectID == authority.ProjectID && old.Provider == observation.Provider && old.ProviderAccount == observation.ProviderAccount && old.SourceID == observation.SourceID && old.From.Equal(observation.From) && old.To.Equal(observation.To) && old.AttemptID == attempt.ID && old.WorkItemID == facts.WorkItemID && old.RunnerID == facts.RunnerID && old.MachineID == facts.MachineID {
							expectedPlacement = old.Placement
							break
						}
					}
				}
				if record.OrganizationID != authority.OrganizationID || record.ProjectID != authority.ProjectID || observation.AttemptID != attempt.ID || observation.WorkItemID != facts.WorkItemID || observation.RunnerID != facts.RunnerID || observation.MachineID != facts.MachineID || observation.Placement != expectedPlacement || !observation.From.Equal(usage.From) || !observation.To.Equal(usage.To) {
					return &leasestore.AttemptConflictError{Check: "participant_usage_observation"}
				}
			}
		}
		*authority.DispatchGeneration = attempt.DispatchGeneration
	}
	if !authority.Termination {
		if err := validatePublication(ctx, reader); err != nil {
			return err
		}
	}
	return nil
}

func (d RunEventDeps) ValidateLeaseMutation(ctx context.Context, reader tenantstore.Reader, authority *LeaseMutationCheck, human bool) error {
	if authority == nil || authority.Scope.Organization == "" || authority.Scope.Project == "" || authority.Lease.LeaseID == "" {
		return hubapi.NativeRunEventStorageUnavailable()
	}
	if human && (authority.Operation != "release" || authority.Request.Reason != "cancelled" || !authority.Request.CancelAttempt) {
		return tracker.ErrInvalidClaimRequest
	}
	if authority.Lease.OrganizationID != authority.Scope.Organization || !human && (authority.Scope.Credential.Scope != hubapi.APIScopeWorker || authority.Scope.Credential.Runner.RunnerID == "") {
		return tracker.ErrMachineNotFound
	}
	item, err := reader.WorkItemByID(ctx, authority.Scope.Project, authority.Lease.IssueID)
	if err != nil {
		return err
	}
	if item.Archived {
		return corestore.ErrNotFound
	}
	*authority.WorkItem = item
	lease, err := reader.Lease(ctx, authority.Lease.LeaseID)
	if err != nil {
		return err
	}
	now := d.Now().UTC()
	var identity runnerstore.Identity
	if !human {
		identity, err = reader.RunnerForLease(ctx, lease.LeaseID)
		if err != nil {
			return err
		}
		if identity.OrganizationID != authority.Scope.Organization || identity.RunnerID == "" || identity.RunnerID != authority.Scope.Credential.Runner.RunnerID || identity.TokenID != authority.Scope.Credential.ID || identity.MachineID != tracker.MachineID(lease.MachineID) || identity.RemovedAt != nil || !identity.ExpiresAt.After(now) {
			return tracker.ErrMachineNotFound
		}
		if identity.State == "disabled" {
			return runnerfleet.RunnerExcluded([]runnerauth.Exclusion{{Code: "runner_disabled", Message: "Runner is disabled"}})
		}
		if !runnerStateHoldsLease(identity.State) {
			return tracker.ErrMachineNotFound
		}
		allowed, err := reader.RunnerProjectAuthorized(ctx, identity.RunnerID, authority.Scope.Project, now)
		if err != nil {
			return err
		}
		if !allowed {
			return tracker.ErrMachineNotFound
		}
	}
	if lease.IssueID != item.ID || lease.FencingToken != authority.Lease.FencingToken || lease.MachineID != authority.Lease.MachineID || lease.SessionID != authority.Lease.SessionID || int64(authority.Request.FencingToken) != lease.FencingToken {
		return tracker.ErrStaleFencingToken
	}
	if authority.Request.PreStartRefusal != nil {
		if human || authority.Operation != "release" || authority.Request.CancelAttempt || authority.Request.Reason != "released" {
			return tracker.ErrInvalidLeaseRequest
		}
		normalized, err := tracker.NormalizeStartRefusal(*authority.Request.PreStartRefusal)
		if err != nil {
			return tracker.ErrInvalidLeaseRequest
		}
		if lease.ReleasedAt != nil {
			refusalReader, ok := reader.(leasestore.StartRefusalReader)
			if !ok {
				return tracker.ErrStaleFencingToken
			}
			existing, err := refusalReader.LeaseStartRefusal(ctx, lease.LeaseID)
			if err == nil && existing.FencingToken == lease.FencingToken && existing.MatchesNormalized(normalized) {
				return nil
			}
			if err != nil && !errors.Is(err, corestore.ErrNotFound) {
				return err
			}
			return tracker.ErrStaleFencingToken
		}
		if !lease.ExpiresAt.After(now) {
			return tracker.ErrStaleFencingToken
		}
		refusalReader, ok := reader.(leasestore.StartRefusalReader)
		if !ok {
			return hubapi.NativeRunEventStorageUnavailable()
		}
		hasAttempt, err := refusalReader.HasAttemptForLease(ctx, lease.LeaseID)
		if err != nil {
			return err
		}
		if hasAttempt {
			return &leasestore.AttemptConflictError{Check: "participant_lease_has_attempt"}
		}
		return nil
	}
	if lease.ReleasedAt != nil || !lease.ExpiresAt.After(now) && (authority.Operation != "renew" || authority.Request.LandingCapacity <= 0 && lease.LandingCapacity <= 0) {
		return tracker.ErrStaleFencingToken
	}
	if human {
		if err := d.AuthorizeWorkflow(ctx, reader, authority.Scope); err != nil {
			return err
		}
	}
	if authority.Operation != "renew" && authority.Operation != "release" {
		return tracker.ErrInvalidClaimRequest
	}
	if authority.Operation == "renew" {
		if err := d.CheckMonthlyLease(ctx, reader, authority.Scope.Project, lease.LeaseID, now); err != nil {
			return err
		}
		pinned, err := reader.LeasePolicy(ctx, tracker.LeaseID(lease.LeaseID))
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return runnerfleet.CheckLeaseSelector(pinned, identity, authority.LegacySelectorChecked)
	}
	return nil
}

func ApplyRunEventUsage(ctx context.Context, writer tenantstore.Writer, report reportstore.AttemptUsage, costs []billingstore.CostObservation, unpublished ...map[string]struct{}) error {
	if len(report.Totals) > 0 {
		reports, ok := writer.(reportstore.UsageWriter)
		if !ok {
			return hubapi.NativeRunEventStorageUnavailable()
		}
		if err := reports.RecordAttemptUsage(ctx, report); err != nil {
			return err
		}
	}
	if len(costs) > 0 {
		applied, err := writer.RecordBillingCosts(ctx, costs)
		if err != nil {
			return err
		}
		if len(unpublished) > 0 && unpublished[0] != nil {
			for i, record := range costs {
				if i < len(applied) && !applied[i] && record.Reference.Key != "" {
					unpublished[0][record.Reference.Key] = struct{}{}
				}
			}
		}
		reports, ok := writer.(reportstore.UsageWriter)
		if !ok {
			return hubapi.NativeRunEventStorageUnavailable()
		}
		if err := reports.RefreshReportUsage(ctx, costs); err != nil {
			return err
		}
	}
	return nil
}

func ReadLeaseResponse(ctx context.Context, reader tenantstore.Reader, scope hubscope.NativeScope, lease leasestore.Lease) (LeaseResponse, error) {
	item, err := reader.WorkItemByID(ctx, scope.Project, lease.IssueID)
	if err != nil {
		return LeaseResponse{}, err
	}
	if item.ProjectID != scope.Project || item.Archived {
		return LeaseResponse{}, corestore.ErrNotFound
	}
	identity, err := reader.RunnerForLease(ctx, lease.LeaseID)
	if err != nil {
		return LeaseResponse{}, err
	}
	pinned, err := reader.LeasePolicy(ctx, tracker.LeaseID(lease.LeaseID))
	if err != nil {
		return LeaseResponse{}, err
	}
	var reservation *providercapacity.Reservation
	stored, err := reader.ProviderReservation(ctx, tracker.LeaseID(lease.LeaseID))
	if err == nil {
		reservation = &stored.Reservation
	} else if !errors.Is(err, corestore.ErrNotFound) {
		return LeaseResponse{}, err
	}
	tier := identity.IsolationTier
	if lease.IsolationTier != nil {
		tier = *lease.IsolationTier
	}
	return LeaseResponse{
		WorkItemID: item.NativeID, PolicyID: pinned.PolicyID,
		IsolationPolicy:     &isolation.Policy{Tier: tier, HostServices: slices.Clone(identity.HostServices)},
		ProviderReservation: reservation,
	}, nil
}

func runnerStateHoldsLease(state string) bool {
	return state == "active" || state == "draining"
}
