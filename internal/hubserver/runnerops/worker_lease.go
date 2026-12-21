package runnerops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimapi"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/executionapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var errLatestRunEventMismatch = fmt.Errorf("latest run event does not continue the running attempt: %w", artifact.ErrIntegrity)

type PreparedLeaseCancellation struct {
	Expired           bool
	Attempt           leasestore.Attempt
	WorkItem          corestore.WorkItem
	PayloadReference  attachment.ArchiveReference
	pendingCheckpoint attachment.ArchiveReference
	Event             tracker.NativeRunEvent
	History           eventstore.Event
	cleanupRequired   bool
	failure           *leasestore.AttemptFailure
}

type LeaseCommandReader struct {
	tenantstore.Reader
	lease            *leasestore.Lease
	item             *corestore.WorkItem
	runner           *runnerstore.Identity
	runnerLease      string
	reservation      claimstore.ProviderReservation
	reservationLease tracker.LeaseID
	reservationErr   error
	project          tracker.ProjectID
	compact          bool
	policiesLoaded   bool
	policiesErr      error
	policyLease      tracker.LeaseID
	pinnedPolicy     policystore.LeasePolicy
	monthlyPolicies  []billingstore.MonthlyPolicy
}

func NewLeaseCommandReader(r tenantstore.Reader, project tracker.ProjectID, compact bool) *LeaseCommandReader {
	return &LeaseCommandReader{Reader: r, project: project, compact: compact}
}

func (s *Service) leaseReader(r tenantstore.Reader, scope hubscope.NativeScope) *LeaseCommandReader {
	return NewLeaseCommandReader(r, scope.Project, s.deps.CompactLeaseReader)
}

func (r *LeaseCommandReader) Lease(ctx context.Context, id string) (leasestore.Lease, error) {
	if r.lease != nil && r.lease.LeaseID == id {
		return *r.lease, nil
	}
	if facts, ok := r.Reader.(interface {
		LeaseMutationFacts(context.Context, tracker.ProjectID, string) (leasestore.Lease, corestore.WorkItem, error)
	}); ok && r.compact {
		lease, item, err := facts.LeaseMutationFacts(ctx, r.project, id)
		if err == nil {
			r.lease, r.item = &lease, &item
		}
		return lease, err
	}
	row, err := r.Reader.Lease(ctx, id)
	if err == nil {
		r.lease = &row
	}
	return row, err
}

func (r *LeaseCommandReader) WorkItemByID(ctx context.Context, project tracker.ProjectID, id int64) (corestore.WorkItem, error) {
	if r.item != nil && r.item.ProjectID == project && r.item.ID == id {
		return *r.item, nil
	}
	row, err := r.Reader.WorkItemByID(ctx, project, id)
	if err == nil {
		r.item = &row
	}
	return row, err
}

func (r *LeaseCommandReader) LeaseStartRefusal(ctx context.Context, leaseID string) (leasestore.StartRefusalReceipt, error) {
	reader, ok := r.Reader.(leasestore.StartRefusalReader)
	if !ok {
		return leasestore.StartRefusalReceipt{}, corestore.ErrNotFound
	}
	return reader.LeaseStartRefusal(ctx, leaseID)
}

func (r *LeaseCommandReader) ListWorkItemStartRefusals(ctx context.Context, project tracker.ProjectID, issueID int64, limit int) ([]leasestore.StartRefusalReceipt, error) {
	reader, ok := r.Reader.(leasestore.StartRefusalReader)
	if !ok {
		return nil, nil
	}
	return reader.ListWorkItemStartRefusals(ctx, project, issueID, limit)
}

func (r *LeaseCommandReader) HasAttemptForLease(ctx context.Context, leaseID string) (bool, error) {
	reader, ok := r.Reader.(leasestore.StartRefusalReader)
	if !ok {
		return false, hubapi.NativeRunEventStorageUnavailable()
	}
	return reader.HasAttemptForLease(ctx, leaseID)
}

func (r *LeaseCommandReader) RunnerForLease(ctx context.Context, id string) (runnerstore.Identity, error) {
	if r.runner != nil && r.runnerLease == id {
		return *r.runner, nil
	}
	var row runnerstore.Identity
	var err error
	if compact, ok := r.Reader.(interface {
		LeaseMutationIdentity(context.Context, string) (runnerstore.Identity, error)
	}); ok && r.compact {
		row, err = compact.LeaseMutationIdentity(ctx, id)
	} else {
		row, err = r.Reader.RunnerForLease(ctx, id)
	}
	if err == nil {
		r.runner, r.runnerLease = &row, id
	}
	return row, err
}

func (r *LeaseCommandReader) loadPolicies(ctx context.Context) bool {
	if !r.compact || r.lease == nil {
		return false
	}
	owner, ok := r.Reader.(interface {
		LeaseMutationPolicies(context.Context, tracker.ProjectID, tracker.LeaseID) (policystore.LeasePolicy, []billingstore.MonthlyPolicy, error)
	})
	if !ok {
		return false
	}
	if !r.policiesLoaded {
		r.policiesLoaded = true
		r.policyLease = tracker.LeaseID(r.lease.LeaseID)
		r.pinnedPolicy, r.monthlyPolicies, r.policiesErr = owner.LeaseMutationPolicies(ctx, r.project, r.policyLease)
	}
	return true
}

func (r *LeaseCommandReader) BillingMonthlyPolicy(ctx context.Context, project tracker.ProjectID) (billingstore.MonthlyPolicy, error) {
	if project != "" && project != r.project || !r.loadPolicies(ctx) {
		return r.Reader.BillingMonthlyPolicy(ctx, project)
	}
	if r.policiesErr != nil {
		return billingstore.MonthlyPolicy{}, r.policiesErr
	}
	for _, row := range r.monthlyPolicies {
		if row.ProjectID == project {
			return row, nil
		}
	}
	return billingstore.MonthlyPolicy{}, corestore.ErrNotFound
}

func (r *LeaseCommandReader) LeasePolicy(ctx context.Context, lease tracker.LeaseID) (policystore.LeasePolicy, error) {
	if r.lease == nil || lease != tracker.LeaseID(r.lease.LeaseID) || !r.loadPolicies(ctx) || lease != r.policyLease {
		return r.Reader.LeasePolicy(ctx, lease)
	}
	return r.pinnedPolicy, r.policiesErr
}

func (r *LeaseCommandReader) ProviderReservation(ctx context.Context, id tracker.LeaseID) (claimstore.ProviderReservation, error) {
	if r.reservationLease == id && id != "" {
		return r.reservation, r.reservationErr
	}
	var row claimstore.ProviderReservation
	var err error
	if compact, ok := r.Reader.(interface {
		LeaseMutationReservation(context.Context, tracker.LeaseID) (claimstore.ProviderReservation, error)
	}); ok && r.compact {
		row, err = compact.LeaseMutationReservation(ctx, id)
	} else {
		row, err = r.Reader.ProviderReservation(ctx, id)
	}
	if err == nil || errors.Is(err, corestore.ErrNotFound) {
		r.reservationLease, r.reservation, r.reservationErr = id, row, err
	}
	return row, err
}

func (s *Service) nativeLeaseResponseDetails(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, lease leasestore.Lease) (hubrecords.NativeLeaseResponseDetails, error) {
	details, err := s.deps.NativeRunEvents.NativeLeaseResponse(ctx, r, scope, lease)
	if err != nil {
		return hubrecords.NativeLeaseResponseDetails{}, err
	}
	details.ProviderReservation = nil
	reservation, found, err := claimapi.ReadTenantProviderReservation(ctx, r, tracker.LeaseID(lease.LeaseID))
	if err != nil {
		return hubrecords.NativeLeaseResponseDetails{}, err
	}
	if found {
		details.ProviderReservation = &reservation.Reservation
	}
	details.CapacityProbe = nil
	if lease.LeaseID != "" && lease.FencingToken > 0 {
		outages, err := r.ListProviderOutagesByLease(ctx, lease.LeaseID, lease.FencingToken)
		if err != nil {
			return hubrecords.NativeLeaseResponseDetails{}, err
		}
		now := s.deps.Clock().UTC()
		for _, outage := range outages {
			if outage.ProbeClaimActive(now) {
				evaluated := outage.EvaluateProbe(now)
				details.CapacityProbe = &evaluated
				break
			}
		}
	}
	return details, nil
}

func (s *Service) RenewNativeLeaseTenant(c echo.Context) error {
	if s.deps.NativeRunEvents == nil {
		return s.deps.NativeAPIError(c, hubapi.NativeRunEventStorageUnavailable())
	}
	var request tracker.NativeLeaseMutation
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.deps.InvalidAPIRequest(c, err)
	}
	if request.LandingCapacity < 0 {
		return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid("Landing capacity must be non-negative"))
	}
	ttl, err := s.deps.APITTL(request.TTLSeconds)
	if err != nil {
		return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid("Lease TTL is invalid"))
	}
	scope := hubscope.NativeRequestScope(c)
	landing, err := s.deps.PrepareLandingRenewal(c.Request().Context(), scope, c.Param("lease"), request.LandingCapacity)
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	var lease leasestore.Lease
	var details hubrecords.NativeLeaseResponseDetails
	err = s.renewNativeLeaseWrite(c.Request().Context(), scope, tracker.LeaseID(c.Param("lease")), func(legacySelectorChecked bool) error {
		return s.deps.Repository.WriteTenant(c.Request().Context(), scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
			reader := s.leaseReader(w, scope)
			current, err := reader.Lease(c.Request().Context(), c.Param("lease"))
			if err != nil {
				return err
			}
			if landing == nil && current.LandingCapacity > 0 {
				landing = &LandingRenewal{Lease: current}
			}
			if landing != nil {
				if current.RunnerID != nil && *current.RunnerID != scope.Credential.Runner.RunnerID {
					return tracker.ErrMachineNotFound
				}
				if err := executionapi.LockRunnerCredential(c.Request().Context(), w, scope); err != nil {
					return err
				}
				if err := w.LockWorkItemProject(c.Request().Context(), scope.Project); err != nil {
					return err
				}
				reader = s.leaseReader(w, scope)
			}
			if _, err := reader.RunnerForLease(c.Request().Context(), c.Param("lease")); err != nil {
				return err
			}
			current, err = reader.Lease(c.Request().Context(), c.Param("lease"))
			if err != nil {
				return err
			}
			authority := hubrecords.NativeLeaseAuthority{Scope: scope, Lease: current, Request: request, Operation: "renew", LegacySelectorChecked: legacySelectorChecked}
			if err := s.deps.NativeRunEvents.ValidateNativeLeaseMutation(c.Request().Context(), reader, &authority); err != nil {
				return err
			}
			landingCapacity := int64(request.LandingCapacity)
			if current.LandingCapacity > 0 && (landingCapacity == 0 || landingCapacity > current.LandingCapacity) {
				landingCapacity = current.LandingCapacity
			}
			landingCapacity, err = s.deps.ReserveLandingRenewal(c.Request().Context(), w, scope, landing, current, landingCapacity)
			if err != nil {
				return err
			}
			lease, err = w.RenewWithLandingCapacity(c.Request().Context(), leasestore.Fence{LeaseID: c.Param("lease"), FencingToken: int64(request.FencingToken)}, ttl, landingCapacity)
			if err != nil {
				return err
			}
			if err := w.ExtendProviderOutageProbe(c.Request().Context(), lease.LeaseID, lease.FencingToken, lease.ExpiresAt, s.deps.Clock().UTC()); err != nil {
				return err
			}
			if request.ProviderPhase != nil {
				if err := s.setLeaseProviderPhase(c.Request().Context(), w, scope, lease, *request.ProviderPhase); err != nil {
					return err
				}
				reader = s.leaseReader(w, scope)
			}
			authority.Lease = lease
			if err := s.deps.NativeRunEvents.ApplyNativeLeaseMutation(c.Request().Context(), w, authority); err != nil {
				return err
			}
			reader.lease = &lease
			details, err = s.nativeLeaseResponseDetails(c.Request().Context(), reader, scope, lease)
			return err
		})
	})
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	return s.writeNativeLeaseResponse(c, lease, details)
}

func (s *Service) setLeaseProviderPhase(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, lease leasestore.Lease, phase tracker.NativeProviderPhaseMutation) error {
	id := tracker.LeaseID(lease.LeaseID)
	attempt, err := w.LatestAttempt(ctx, lease.IssueID)
	if err != nil {
		return err
	}
	if attempt.LeaseID != lease.LeaseID || attempt.FencingToken != lease.FencingToken || attempt.Status != "running" {
		return hubapi.NativeStaleExecution("Provider phases require the existing live item attempt")
	}
	if attempt.Sequence != phase.Sequence {
		return claimapi.ProviderWait("provider_phase_changed", "Provider phase belongs to an earlier attempt event")
	}
	pinned, err := w.LeasePolicy(ctx, id)
	if err != nil {
		return err
	}
	policies, err := w.PolicyCompatibility(ctx, scope.Project, []string{pinned.PolicyID})
	if err != nil {
		return err
	}
	facts, exists := policies[pinned.PolicyID]
	if !exists {
		return hubapi.PolicyMismatch("The pinned policy is unavailable")
	}
	requirement := phase.Requirement
	release := requirement == (providercapacity.Requirement{})
	if !release && (requirement.Validate() != nil || !slices.Contains([]string{"plan", "code", "rework"}, requirement.Role)) {
		return hubapi.NativePublicInvalid("Provider phase requires a valid plan or implementation identity")
	}
	current, found, err := claimapi.ReadTenantProviderReservation(ctx, w, id)
	if err != nil {
		return err
	}
	active := current.Reservation.Requirement
	if !found {
		active = providercapacity.Requirement{}
	}
	postImplementTransfer := !release && slices.Contains([]string{"review", "validator", "security_audit"}, phase.Expected.Role) && slices.Contains([]string{"code", "rework"}, requirement.Role)
	if !facts.Gates.PlanEnabled && !postImplementTransfer {
		return hubapi.PolicyMismatch("The pinned policy does not enable planning")
	}
	if active.Role == requirement.Role && active.Backend == requirement.Backend {
		return nil
	}
	if active.Role != phase.Expected.Role || active.Backend != phase.Expected.Backend {
		return claimapi.ProviderWait("provider_phase_changed", "Current provider permit differs from the phase being retired")
	}
	now := s.deps.Clock().UTC()
	if err := w.DropProviderReservation(ctx, id); err != nil {
		return err
	}
	if release {
		if !found {
			return nil
		}
		return claimapi.RetireTenantProviderOutageProbe(
			ctx,
			w,
			current.Reservation.Report,
			nil,
			"",
			scope.Credential.Runner.RunnerID,
			lease.LeaseID,
			lease.FencingToken,
			now,
		)
	}
	item, err := w.WorkItemByID(ctx, scope.Project, lease.IssueID)
	if err != nil {
		return err
	}
	reservation, err := claimapi.SelectTenantProviderRequirementForLease(
		ctx,
		w,
		scope.Credential.Runner.RunnerID,
		scope.Project,
		requirement,
		lease.LeaseID,
		lease.FencingToken,
		string(item.NativeID),
		now,
	)
	if err != nil {
		return err
	}
	if err := w.CreateProviderReservation(ctx, claimstore.ProviderReservation{OrganizationID: scope.Organization, LeaseID: id, Reservation: reservation}); err != nil {
		return err
	}
	if found {
		if err := claimapi.RetireTenantProviderOutageProbe(
			ctx,
			w,
			current.Reservation.Report,
			&reservation.Report,
			string(item.NativeID),
			scope.Credential.Runner.RunnerID,
			lease.LeaseID,
			lease.FencingToken,
			now,
		); err != nil {
			return err
		}
	}
	return claimapi.ClaimTenantProviderOutageProbe(
		ctx,
		w,
		reservation.Report,
		string(item.NativeID),
		scope.Credential.Runner.RunnerID,
		lease.LeaseID,
		lease.FencingToken,
		now,
		lease.ExpiresAt,
	)
}

func (s *Service) renewNativeLeaseWrite(ctx context.Context, scope hubscope.NativeScope, leaseID tracker.LeaseID, write func(legacySelectorChecked bool) error) error {
	err := write(false)
	if !errors.Is(err, runnerfleet.ErrLeaseSelectorUnbound) {
		return err
	}
	if err := s.deps.CheckLegacyLeaseSelector(ctx, scope, leaseID); err != nil {
		return err
	}
	return write(true)
}

func (s *Service) ReleaseNativeLeaseTenant(c echo.Context) error {
	if s.deps.NativeRunEvents == nil {
		return s.deps.NativeAPIError(c, hubapi.NativeRunEventStorageUnavailable())
	}
	var request tracker.NativeLeaseMutation
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.deps.InvalidAPIRequest(c, err)
	}
	if request.CancelAttempt && request.Reason != "cancelled" || !slices.Contains([]string{"completed", "cancelled", "failed", "work_item_hydration_failed", "work_item_identity_missing", "released"}, request.Reason) {
		return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid("Release reason is invalid"))
	}
	if request.PreStartRefusal != nil {
		if request.CancelAttempt || request.Reason != "released" {
			return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid("Pre-start refusal requires an ordinary release"))
		}
		normalized, err := tracker.NormalizeStartRefusal(*request.PreStartRefusal)
		if err != nil {
			return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid(err.Error()))
		}
		request.PreStartRefusal = &normalized
	}
	scope := hubscope.NativeRequestScope(c)
	leaseID := c.Param("lease")
	prepared, err := s.PrepareLeaseCancellationTenant(c.Request().Context(), scope, leaseID, request, false)
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	command := eventstore.RunCommand{Project: scope.Project, LeaseID: leaseID, Operation: "release"}
	if prepared.Attempt.ID != "" {
		command.WorkItem, command.AttemptID = prepared.WorkItem.NativeID, prepared.Attempt.ID
		command.Sequences = []int64{prepared.Attempt.Sequence + 1}
		command.EventIDs = []string{prepared.History.ID}
	}
	err = s.deps.WriteNativeRunCommand(c.Request().Context(), scope, command, func(ctx context.Context, w tenantstore.Writer) error {
		reader := s.leaseReader(w, scope)
		if _, err := reader.RunnerForLease(ctx, leaseID); err != nil {
			return err
		}
		if err := w.LockWorkItemProject(ctx, scope.Project); err != nil {
			return err
		}
		lease, err := reader.Lease(ctx, leaseID)
		if err != nil {
			return err
		}
		item, err := reader.WorkItemByID(ctx, scope.Project, lease.IssueID)
		if err != nil {
			return err
		}
		lockedItem, err := w.LockWorkItem(ctx, scope.Project, item.NativeID)
		if err != nil {
			return err
		}
		reader.item = &lockedItem
		authority := hubrecords.NativeLeaseAuthority{Scope: scope, Lease: lease, Request: request, Operation: "release"}
		if err := s.deps.NativeRunEvents.ValidateNativeLeaseMutation(ctx, reader, &authority); err != nil {
			return err
		}
		if request.PreStartRefusal != nil {
			if lease.ReleasedAt != nil {
				return nil
			}
			if prepared.Attempt.ID != "" {
				return &leasestore.AttemptConflictError{Check: "lease_refusal_prepared_attempt"}
			}
			refusalWriter, ok := w.(leasestore.StartRefusalWriter)
			if !ok {
				return hubapi.NativeRunEventStorageUnavailable()
			}
			hasAttempt, err := refusalWriter.HasAttemptForLease(ctx, lease.LeaseID)
			if err != nil {
				return err
			}
			if hasAttempt {
				return &leasestore.AttemptConflictError{Check: "lease_refusal_has_attempt"}
			}
			refusedAt := request.PreStartRefusal.RefusedAt
			if refusedAt.IsZero() {
				refusedAt = s.deps.Clock().UTC()
			}
			receipt := leasestore.StartRefusalReceipt{
				OrganizationID: scope.Organization,
				ProjectID:      scope.Project,
				LeaseID:        lease.LeaseID,
				FencingToken:   lease.FencingToken,
				IssueID:        lease.IssueID,
				WorkItemID:     lockedItem.NativeID,
				RunnerID:       scope.Credential.Runner.RunnerID,
				Stage:          request.PreStartRefusal.Stage,
				Signature:      request.PreStartRefusal.Signature,
				RefusedAt:      refusedAt,
				EvidenceID:     tracker.StartRefusalEvidenceID(scope.Organization, scope.Project, tracker.LeaseID(lease.LeaseID), tracker.FencingToken(lease.FencingToken)),
			}
			if _, _, err := refusalWriter.RecordLeaseStartRefusal(ctx, receipt); err != nil {
				return err
			}
		}
		if err := s.RecordPreparedLeaseCancellation(ctx, w, scope, lease, prepared); err != nil {
			return err
		}
		if _, err := w.Release(ctx, leasestore.Fence{LeaseID: leaseID, FencingToken: int64(request.FencingToken)}, request.Reason); err != nil {
			return err
		}
		if err := w.RetireProviderOutageProbesByLease(ctx, leaseID, int64(request.FencingToken), s.deps.Clock().UTC()); err != nil {
			return err
		}
		if err := s.deps.NativeRunEvents.ApplyNativeLeaseMutation(ctx, w, authority); err != nil {
			return err
		}
		if s.deps.LeaseReleasedTenant != nil {
			return s.deps.LeaseReleasedTenant(ctx, w, leaseID, authority.Lease.FencingToken, request.Reason)
		}
		return nil
	})
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	s.deps.SignalNativeDispatch(scope)
	return c.NoContent(http.StatusNoContent)
}

func (s *Service) RecordPreparedLeaseCancellation(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, lease leasestore.Lease, prepared *PreparedLeaseCancellation) error {
	if prepared == nil || prepared.Attempt.ID == "" {
		return nil
	}
	attempt, err := w.LatestAttempt(ctx, lease.IssueID)
	if err != nil {
		return err
	}
	if attempt.ID != prepared.Attempt.ID || attempt.LeaseID != prepared.Attempt.LeaseID || attempt.FencingToken != prepared.Attempt.FencingToken || attempt.Sequence != prepared.Attempt.Sequence || attempt.Status != "running" {
		return &leasestore.AttemptConflictError{Check: "lease_cancel_attempt_mismatch"}
	}
	workItem, err := w.WorkItem(ctx, scope.Project, prepared.WorkItem.NativeID)
	if err != nil {
		return err
	}
	if workItem.ID != lease.IssueID {
		return corestore.ErrNotFound
	}
	attemptEvent := prepared.cancellationEvent()
	runAuthority := hubrecords.NativeRunEventAuthority{Scope: scope, OrganizationID: scope.Organization, ProjectID: scope.Project, WorkItem: workItem, Lease: lease, Event: prepared.Event}
	if err := s.deps.NativeRunEvents.ValidateNativeRunEvent(ctx, w, &runAuthority); err != nil {
		return err
	}
	attemptEvent.DispatchGeneration = runAuthority.DispatchGeneration
	stored, duplicate, err := w.RecordAttemptEvent(ctx, attemptEvent)
	if err != nil {
		return err
	}
	if duplicate || stored.ID != attempt.ID || stored.Sequence != attemptEvent.Sequence || stored.Status != "cancelled" {
		return &leasestore.AttemptConflictError{Check: "lease_cancel_recorded_mismatch"}
	}
	if _, err := w.AppendEvent(ctx, prepared.History); err != nil {
		return err
	}
	return s.deps.NativeRunEvents.ApplyNativeRunEvent(ctx, w, runAuthority)
}

func (s *Service) PrepareLeaseCancellationTenant(ctx context.Context, scope hubscope.NativeScope, leaseID string, request tracker.NativeLeaseMutation, human bool) (*PreparedLeaseCancellation, error) {
	if s.deps.RunDetailStore() == nil {
		return nil, hubapi.NativeRunEventStorageUnavailable()
	}
	cancellation := &PreparedLeaseCancellation{}
	var lease leasestore.Lease
	var attempt leasestore.Attempt
	var event eventstore.Event
	var workItem corestore.WorkItem
	err := s.deps.ReadNativeRunCommand(ctx, scope, eventstore.RunCommand{Project: scope.Project, LeaseID: leaseID}, func(ctx context.Context, r tenantstore.Reader) error {
		r = s.leaseReader(r, scope)
		var err error
		lease, err = r.Lease(ctx, leaseID)
		if err != nil {
			return err
		}
		authority := hubrecords.NativeLeaseAuthority{Scope: scope, Lease: lease, Request: request, Operation: "release"}
		var validationErr error
		if human {
			validationErr = s.deps.ValidateHumanLease(ctx, r, &authority)
		} else {
			validationErr = s.deps.NativeRunEvents.ValidateNativeLeaseMutation(ctx, r, &authority)
		}
		if validationErr != nil {
			return validationErr
		}
		attempt, err = r.LatestAttempt(ctx, lease.IssueID)
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, corestore.ErrNotFound) || errors.Is(err, leasestore.ErrAttemptConflict) {
			return nil
		}
		if err != nil {
			return err
		}
		if attempt.LeaseID != lease.LeaseID || attempt.FencingToken != lease.FencingToken || attempt.Status != "running" {
			attempt = leasestore.Attempt{}
			return nil
		}
		event, err = r.LatestRunEvent(ctx, scope.Project, attempt.ID)
		if err != nil {
			return err
		}
		if event.WorkItemID == "" {
			return corestore.ErrNotFound
		}
		workItem, err = r.WorkItem(ctx, scope.Project, event.WorkItemID)
		if err != nil || workItem.ID != lease.IssueID {
			if err != nil {
				return err
			}
			return corestore.ErrNotFound
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if attempt.ID == "" {
		return cancellation, nil
	}
	data, err := s.readLeaseCancellationRun(ctx, attempt, event)
	if errors.Is(err, errLatestRunEventMismatch) {
		return nil, executionapi.NativeExecutionConflict("Latest run event does not belong to the lease's running attempt")
	}
	if err != nil {
		return nil, err
	}
	if !human && scope.Credential.Runner.RunnerID != "" {
		data.RunnerID = scope.Credential.Runner.RunnerID
	}
	return s.prepareAttemptCancellationContent(ctx, scope, lease, attempt, workItem, event, data, request.Reason)
}

func (s *Service) PrepareExpiredNativeLeaseCancellation(ctx context.Context, scope hubscope.NativeScope, issueID int64, includeReleased bool) (*PreparedLeaseCancellation, error) {
	var lease leasestore.Lease
	var attempt leasestore.Attempt
	var workItem corestore.WorkItem
	var event eventstore.Event
	err := s.deps.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		current, err := r.LeaseLossCandidate(ctx, issueID, includeReleased)
		if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		lease, err = r.Lease(ctx, current.LeaseID)
		if err != nil {
			return err
		}
		if lease.IssueID != issueID || lease.FencingToken != current.FencingToken {
			return artifact.ErrIntegrity
		}
		workItem, err = r.WorkItemByID(ctx, scope.Project, issueID)
		if err != nil {
			return err
		}
		event, err = r.LatestRunEvent(ctx, scope.Project, current.ID)
		if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
			event, err = eventstore.Event{}, nil
		}
		if err != nil {
			return err
		}
		if event.AttemptID != "" && event.WorkItemID != workItem.NativeID {
			return artifact.ErrIntegrity
		}
		attempt = current
		return nil
	})
	if err != nil || attempt.ID == "" {
		return nil, err
	}
	reason := lease.ReleaseReason
	if reason == "" && lease.ReleasedAt == nil {
		reason = "expired"
	}
	var data *tracker.NativeRunData
	if event.AttemptID != "" {
		data, err = s.readLeaseCancellationRun(ctx, attempt, event)
		if err != nil && (!errors.Is(err, artifact.ErrMissing) || !hubrecords.IsPermanentArtifactCorruption(err)) {
			return nil, err
		}
	}
	prepared, err := s.prepareAttemptCancellationContent(ctx, scope, lease, attempt, workItem, event, data, reason)
	if err != nil {
		return nil, err
	}
	prepared.Expired = true
	if attempt.WorkerOutstanding || attempt.WorkerCleanupRequired != nil && *attempt.WorkerCleanupRequired {
		prepared.cleanupRequired = true
	}
	return prepared, nil
}

func (p *PreparedLeaseCancellation) ExpiresLease(lease leasestore.Lease) bool {
	return p != nil && p.Expired && p.Attempt.LeaseID == lease.LeaseID && p.Attempt.FencingToken == lease.FencingToken
}

func (p *PreparedLeaseCancellation) AttemptCancellation() *leasestore.AttemptCancellation {
	if p == nil || !p.Expired {
		return nil
	}
	return &leasestore.AttemptCancellation{Attempt: p.cancellationEvent(), History: p.History}
}

func (p *PreparedLeaseCancellation) cancellationEvent() leasestore.AttemptEvent {
	attempt := p.Attempt
	event := leasestore.AttemptEvent{
		ID: attempt.ID, RunID: attempt.RunID, Fence: leasestore.Fence{LeaseID: attempt.LeaseID, FencingToken: attempt.FencingToken},
		Sequence: attempt.Sequence + 1, Status: "cancelled", DispatchGeneration: attempt.DispatchGeneration,
		PayloadObjectKey: p.PayloadReference.Key, PayloadReference: p.PayloadReference, WorkerCleanupRequired: new(p.cleanupRequired), Failure: p.failure, Identity: leasestore.NewAttemptIdentity(p.Event.Data),
	}
	if p.pendingCheckpoint.Key != "" {
		event.CheckpointObjectKey = &p.pendingCheckpoint.Key
		event.CheckpointReference = p.pendingCheckpoint
		event.CheckpointPreservesSource = new(true)
	}
	return event
}

func (s *Service) readLeaseCancellationRun(ctx context.Context, attempt leasestore.Attempt, event eventstore.Event) (*tracker.NativeRunData, error) {
	if s.deps.RunDetailStore() == nil {
		return nil, hubapi.NativeRunEventStorageUnavailable()
	}
	store := hubrecords.RunEventDetailStore{DetailStore: s.deps.RunDetailStore()}
	if event.AttemptID != attempt.ID || event.RunID != attempt.RunID {
		return nil, errLatestRunEventMismatch
	}
	stored, err := eventstore.NewContent(store).Event(ctx, event)
	if err != nil {
		return nil, err
	}
	if stored.Data.Run == nil || stored.Data.Run.Sequence != attempt.Sequence {
		return nil, errLatestRunEventMismatch
	}
	return stored.Data.Run, nil
}

func (s *Service) prepareAttemptCancellationContent(ctx context.Context, scope hubscope.NativeScope, lease leasestore.Lease, attempt leasestore.Attempt, workItem corestore.WorkItem, event eventstore.Event, data *tracker.NativeRunData, reason string) (*PreparedLeaseCancellation, error) {
	organization, project := scope.Organization, scope.Project
	if data != nil && (event.Type != "run.checkpointed" || data.Handoff != nil) {
		return s.prepareCancelledRunContent(ctx, organization, project, lease, attempt, workItem, *data, reason, true)
	}
	if s.deps.RunDetailStore() == nil {
		return nil, hubapi.NativeRunEventStorageUnavailable()
	}
	if attempt.LeaseID != lease.LeaseID || attempt.FencingToken != lease.FencingToken || attempt.IssueID != workItem.ID {
		return nil, artifact.ErrIntegrity
	}
	snapshot := hubrecords.TenantAttemptSnapshot{Attempt: attempt, Lease: lease, Event: eventstore.Event{OrganizationID: organization, ProjectID: project, WorkItemID: workItem.NativeID}}
	var policyID string
	if err := s.deps.Repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
		if attachment.ValidArchiveBlobKey(string(organization), attempt.PayloadObjectKey, path.Base(attempt.PayloadObjectKey)) {
			if err := hubrecords.ReadTenantAttemptRunPayload(ctx, r, &snapshot); err != nil {
				return err
			}
		}
		if data != nil {
			return nil
		}
		bound, err := r.LeasePolicy(ctx, tracker.LeaseID(lease.LeaseID))
		if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		policyID = bound.PolicyID
		return err
	}); err != nil {
		return nil, err
	}
	if snapshot.Payload != nil || snapshot.RecoverPayload {
		run, err := s.deps.ReadAttemptRun(ctx, snapshot)
		if err == nil {
			if mismatch := hubrecords.NativeAttemptRunMismatch(snapshot, run); mismatch != nil {
				return nil, mismatch
			}
			if data == nil {
				data = &run
			}
			prepared, err := s.prepareCancelledRunContent(ctx, organization, project, lease, attempt, workItem, *data, reason, true)
			if err != nil || !run.Handoff.UncertainForgeEffect() {
				return prepared, err
			}
			raw, err := json.Marshal(hubrecords.CheckpointPayload{Checkpoint: run.Handoff, ArtifactIDs: run.ArtifactIDs})
			if err != nil {
				return nil, err
			}
			prepared.pendingCheckpoint, err = eventstore.NewContent(s.deps.RunDetailStore()).PreparePayload(ctx, organization, raw)
			if err != nil {
				return nil, fmt.Errorf("preserve pending publication checkpoint: %w", err)
			}
			return prepared, nil
		}
		if !errors.Is(err, artifact.ErrMissing) || !hubrecords.IsPermanentArtifactCorruption(err) {
			return nil, err
		}
	}
	if data != nil {
		return s.prepareCancelledRunContent(ctx, organization, project, lease, attempt, workItem, *data, reason, true)
	}
	fallback := tracker.NativeRunData{LeaseID: tracker.LeaseID(attempt.LeaseID), FencingToken: tracker.FencingToken(attempt.FencingToken), RunID: attempt.RunID, AttemptID: attempt.ID, PolicyID: policyID}
	if lease.RunnerID != nil {
		fallback.RunnerID = *lease.RunnerID
	}
	return s.prepareCancelledRunContent(ctx, organization, project, lease, attempt, workItem, fallback, reason, false)
}

func (s *Service) prepareCancelledRunContent(ctx context.Context, organization tracker.OrganizationID, project tracker.ProjectID, lease leasestore.Lease, attempt leasestore.Attempt, workItem corestore.WorkItem, data tracker.NativeRunData, reason string, validate bool) (*PreparedLeaseCancellation, error) {
	store := hubrecords.RunEventDetailStore{DetailStore: s.deps.RunDetailStore()}
	data.Sequence = attempt.Sequence + 1
	data.Outcome = "cancelled"
	data.Handoff, data.ArtifactIDs = nil, nil
	data.MachineID, data.SessionID = tracker.MachineID(lease.MachineID), lease.SessionID
	now := s.deps.Clock().UTC()
	failure := executionapi.NativeLeaseReleaseFailure(reason, now)
	data.TerminalFailure = &failure
	prepared := tracker.NativeRunEvent{Type: "run.finished", SchemaVersion: 1, OccurredAt: now, Data: data}
	if validate {
		if err := s.deps.ValidateNativeRunEvent(prepared); err != nil {
			return nil, err
		}
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	ref, err := store.StoreDetail(ctx, string(organization), encoded)
	if err != nil {
		return nil, err
	}
	if err := s.deps.ValidateDetailReference(ctx, store, organization, ref, encoded); err != nil {
		return nil, err
	}
	eventValue := tracker.CollaborationEvent{ID: hubapi.NewID("evt"), OrganizationID: organization, ProjectID: project, AggregateType: "issue", AggregateID: workItem.NativeID, Type: "run.finished", SchemaVersion: 1, RecordedAt: now,
		Actor: tracker.Actor{Kind: "integration", PrincipalID: "lease_release"}, Data: tracker.CollaborationData{Run: &data}}
	raw, err := json.Marshal(eventValue)
	if err != nil {
		return nil, err
	}
	history, err := eventstore.NewContent(store).PrepareEvent(ctx, organization, raw)
	if err != nil {
		return nil, err
	}
	return &PreparedLeaseCancellation{
		Attempt:          attempt,
		WorkItem:         workItem,
		PayloadReference: ref,
		Event:            prepared,
		History:          history,
		cleanupRequired:  s.deps.NativeRunCleanupRequired(prepared.Data),
		failure:          s.deps.AttemptFailureSummary(prepared.Data, "cancelled"),
	}, nil
}

func (s *Service) RespondNativeLeaseTenant(c echo.Context, scope hubscope.NativeScope, leaseID string) error {
	if s.deps.NativeRunEvents == nil {
		return s.deps.NativeAPIError(c, hubapi.NativeRunEventStorageUnavailable())
	}
	var lease leasestore.Lease
	var details hubrecords.NativeLeaseResponseDetails
	ctx := c.Request().Context()
	err := s.deps.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		reader := s.leaseReader(r, scope)
		var err error
		lease, err = reader.Lease(ctx, leaseID)
		if err != nil {
			return err
		}
		details, err = s.nativeLeaseResponseDetails(ctx, reader, scope, lease)
		if err != nil {
			return err
		}
		if details.WorkItemID == "" {
			return corestore.ErrNotFound
		}
		counts, err := r.ClaimOpenBlockerCounts(ctx, tenantstore.ClaimBlockerQuery{Project: scope.Project, WorkItems: []tracker.NativeWorkItemID{details.WorkItemID}, CredentialID: scope.Credential.ID, Now: s.deps.Clock(), SampleLimit: hubrecords.NativeClaimBlockerLimit + 1})
		if err != nil {
			return err
		}
		summary := hubrecords.SummarizeNativeClaimBlockers(counts[details.WorkItemID])
		details.DependencyFacts = &summary
		return nil
	})
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	return s.writeNativeLeaseResponse(c, lease, details)
}

func (s *Service) writeNativeLeaseResponse(c echo.Context, lease leasestore.Lease, details hubrecords.NativeLeaseResponseDetails) error {
	if details.WorkItemID == "" {
		return s.deps.NativeAPIError(c, corestore.ErrNotFound)
	}
	serverTime := s.deps.Clock().UTC()
	capacityProbe := details.CapacityProbe
	if capacityProbe != nil {
		evaluated := capacityProbe.EvaluateProbe(serverTime)
		capacityProbe = &evaluated
	}
	response := tracker.NativeLease{RunDetailBatching: s.deps.RunDetailStore() != nil, IsolationPolicy: details.IsolationPolicy,
		ProviderReservation: details.ProviderReservation, CapacityProbe: capacityProbe, ServerTime: serverTime, PolicyID: details.PolicyID,
		ID: tracker.LeaseID(lease.LeaseID), WorkItemID: details.WorkItemID, MachineID: tracker.MachineID(lease.MachineID), SessionID: lease.SessionID,
		FencingToken: tracker.FencingToken(lease.FencingToken), AcquiredAt: lease.AcquiredAt, RenewedAt: lease.RenewedAt, ExpiresAt: lease.ExpiresAt}
	return c.JSON(http.StatusOK, struct {
		tracker.NativeLease
		*hubrecords.NativeClaimBlockerSummary
	}{response, details.DependencyFacts})
}
