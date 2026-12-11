package executionapi

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type nativeRuntimeTenantSnapshot struct {
	project              projectstore.Record
	item                 corestore.WorkItem
	version              eventstore.CollaborationVersion
	attempt              hubrecords.TenantAttemptSnapshot
	startRefusals        []leasestore.StartRefusalReceipt
	currentLease         *leasestore.Lease
	attemptPolicy        policystore.Revision
	currentPolicy        policystore.Revision
	policyFound          bool
	leasePolicy          policystore.LeasePolicy
	currentPolicyBinding *policystore.LeasePolicy
	transition           eventstore.Event
	decision             eventstore.Event
	changeRecord         eventstore.Change
	changeVersion        *eventstore.Version
	changePolicy         hubrecords.CurrentChangePolicyRows
	boardSequence        int64
	reservation          *claimstore.ProviderReservation
}

func (d RuntimeDeps) ReadNativeRuntimeTenant(ctx context.Context, scope hubscope.NativeScope, item, attemptID string, admission ...tracker.NativeAdmissionContext) (tracker.NativeRuntimeEvidence, error) {
	if len(admission) > 1 {
		return tracker.NativeRuntimeEvidence{}, hubapi.NativeRunEventStorageUnavailable()
	}
	if attemptID == "" {
		row, version, err := d.ReadWorkItem(ctx, scope, item)
		if err != nil {
			return tracker.NativeRuntimeEvidence{}, err
		}
		issue, err := d.HydrateWorkItem(ctx, row, version)
		if err != nil {
			return tracker.NativeRuntimeEvidence{}, err
		}
		if err := d.HydrateRelationships(ctx, scope, &issue); err != nil {
			return tracker.NativeRuntimeEvidence{}, err
		}
		evidence, err := d.ReadOperatorEvidence(ctx, scope, issue, false)
		if err != nil {
			return tracker.NativeRuntimeEvidence{}, err
		}
		if err := d.ReadAdmission(ctx, scope, issue, &evidence, admission); err != nil {
			return tracker.NativeRuntimeEvidence{}, err
		}
		if snapshotRepository, ok := d.Repository.(tenantstore.SnapshotRepository); ok {
			if err := snapshotRepository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
				refusalReader, ok := r.(leasestore.StartRefusalReader)
				if !ok {
					return nil
				}
				rows, err := refusalReader.ListWorkItemStartRefusals(ctx, scope.Project, row.ID, leasestore.MaxStartRefusalsPerRead)
				if err != nil {
					return err
				}
				if len(rows) > 0 {
					evidence.StartRefusals = make([]tracker.NativeStartRefusalReceipt, 0, len(rows))
					for _, receipt := range rows {
						evidence.StartRefusals = append(evidence.StartRefusals, receipt.TrackerReceipt())
					}
				}
				return nil
			}); err != nil {
				return tracker.NativeRuntimeEvidence{}, hubapi.ProjectRecordError(err)
			}
		}
		if evidence.Attempt == nil {
			if err := d.ReadSourceRecovery(ctx, scope, item, &evidence); err != nil {
				return evidence, err
			}
		}
		if !hubscope.CanViewProviderAccountLabels(scope.Credential) {
			redactRuntimeProviderAccountLabels(&evidence)
		}
		return evidence, nil
	}
	evidence, _, _, err := d.ReadSelectedNativeRuntimeTenant(ctx, scope, item, RuntimeAttemptSelector{AttemptID: attemptID})
	return evidence, err
}

type RuntimeAttemptSelector struct {
	FirstEvidencePage bool
	EvidenceAfter     string
	AttemptID         string
	Latest            bool
	Failures          *RuntimeFailureRows
}

type RuntimeFailureRows struct {
	Rows   []leasestore.AttemptFailureRow
	Legacy map[string]hubrecords.TenantAttemptSnapshot
}

const RuntimeFailureHistory = 64

func readRuntimeFailureRows(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, row corestore.WorkItem, out *RuntimeFailureRows) error {
	reader, ok := r.(leasestore.AttemptFailureReader)
	if !ok {
		return hubapi.NativeRunEventStorageUnavailable()
	}
	rows, err := reader.AttemptFailures(ctx, row.ID, RuntimeFailureHistory+1)
	if err != nil {
		return err
	}
	out.Rows, out.Legacy = rows, map[string]hubrecords.TenantAttemptSnapshot{}
	for _, failure := range rows[:min(len(rows), RuntimeFailureHistory)] {
		if failure.Recorded {
			continue
		}
		attempt, err := r.Attempt(ctx, failure.AttemptID)
		if err != nil {
			if errors.Is(err, corestore.ErrNotFound) {
				continue
			}
			return err
		}
		if attempt.OrganizationID != scope.Organization || attempt.IssueID != row.ID {
			continue
		}
		lease, err := r.LeaseSnapshot(ctx, attempt.LeaseID)
		if err != nil {
			if errors.Is(err, corestore.ErrNotFound) {
				continue
			}
			return err
		}
		if lease.OrganizationID != scope.Organization || lease.IssueID != row.ID || lease.FencingToken != attempt.FencingToken {
			continue
		}
		event, err := r.LatestRunEvent(ctx, scope.Project, attempt.ID)
		if err != nil {
			if errors.Is(err, corestore.ErrNotFound) {
				continue
			}
			return err
		}
		if event.OrganizationID != scope.Organization || event.ProjectID != scope.Project || event.WorkItemID != row.NativeID || event.AttemptID != attempt.ID {
			continue
		}
		snapshot := hubrecords.TenantAttemptSnapshot{Attempt: attempt, Lease: lease.Lease, LeaseObservation: lease.LeaseObservation, Event: event}
		if err := hubrecords.ReadTenantAttemptPayload(ctx, r, &snapshot); err != nil {
			return err
		}
		out.Legacy[attempt.ID] = snapshot
	}
	return nil
}

func (d RuntimeDeps) ReadSelectedNativeRuntimeTenant(ctx context.Context, scope hubscope.NativeScope, item string, selector RuntimeAttemptSelector) (tracker.NativeRuntimeEvidence, int64, bool, error) {
	attemptID := selector.AttemptID
	var localAttemptID int64
	if !selector.Latest && !hubapi.ValidID(attemptID, "attempt") {
		local, err := strconv.ParseInt(attemptID, 10, 64)
		if err != nil || local <= 0 {
			return tracker.NativeRuntimeEvidence{}, 0, false, hubapi.NativePublicInvalid("Invalid attempt identity")
		}
		localAttemptID = local
	}
	snapshotRepository, ok := d.Repository.(tenantstore.SnapshotRepository)
	if !ok || d.DetailsFor(ctx) == nil {
		return tracker.NativeRuntimeEvidence{}, 0, false, hubapi.NativeRunEventStorageUnavailable()
	}
	var snapshot nativeRuntimeTenantSnapshot
	var now time.Time
	err := snapshotRepository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := d.AuthorizeAccess(ctx, r, scope, false); err != nil {
			return err
		}
		project, err := r.ProjectRecord(ctx, scope.Project)
		if err != nil {
			return err
		}
		if project.Core.Profile != "native" || project.Core.DeletedAt != nil {
			return corestore.ErrNotFound
		}
		row, err := r.WorkItem(ctx, scope.Project, tracker.NativeWorkItemID(item))
		if err != nil {
			return err
		}
		if !scope.ReporterOwns(tracker.Actor{Kind: hubapi.StringValue(row.ActorKind), PrincipalID: hubapi.StringValue(row.ActorPrincipalID)}) {
			return hubapi.NativeNotFound()
		}
		version, err := r.CollaborationVersion(ctx, item, row.Revision)
		if err != nil {
			return err
		}
		board, err := r.BoardSequence(ctx, scope.Project)
		if err != nil {
			return err
		}
		snapshot.project, snapshot.item, snapshot.version, snapshot.boardSequence = project, row, version, board.Sequence
		if refusalReader, ok := r.(leasestore.StartRefusalReader); ok {
			refusals, err := refusalReader.ListWorkItemStartRefusals(ctx, scope.Project, row.ID, leasestore.MaxStartRefusalsPerRead)
			if err != nil {
				return err
			}
			snapshot.startRefusals = refusals
		}
		var attempt leasestore.Attempt
		if selector.Latest {
			attempt, err = r.LatestAttempt(ctx, row.ID)
			if errors.Is(err, corestore.ErrNotFound) {
				return nil
			}
		} else {
			attempt, err = selectedRuntimeAttempt(ctx, r, scope, row, attemptID, localAttemptID)
		}
		if err != nil {
			return err
		}
		if attempt.OrganizationID != scope.Organization || attempt.IssueID != row.ID {
			if selector.Latest {
				return nil
			}
			return hubapi.NativeNotFound()
		}
		if selector.Failures != nil {
			if err := readRuntimeFailureRows(ctx, r, scope, row, selector.Failures); err != nil {
				return err
			}
		}
		lease, err := r.LeaseSnapshot(ctx, attempt.LeaseID)
		if err != nil {
			if selector.Latest && errors.Is(err, corestore.ErrNotFound) {
				return nil
			}
			return err
		}
		if lease.OrganizationID != scope.Organization || lease.IssueID != row.ID || lease.FencingToken != attempt.FencingToken {
			if selector.Latest {
				return nil
			}
			return hubapi.NativeNotFound()
		}
		event, err := r.LatestRunEvent(ctx, scope.Project, attempt.ID)
		if err != nil {
			if selector.Latest && errors.Is(err, corestore.ErrNotFound) {
				return nil
			}
			return err
		}
		if event.OrganizationID != scope.Organization || event.ProjectID != scope.Project || event.WorkItemID != row.NativeID || event.AttemptID != attempt.ID {
			if selector.Latest {
				return nil
			}
			return corestore.ErrNotFound
		}
		leasePolicy, err := r.LeasePolicy(ctx, tracker.LeaseID(lease.LeaseID))
		if err != nil {
			if selector.Latest && errors.Is(err, corestore.ErrNotFound) {
				return nil
			}
			return err
		}
		if leasePolicy.OrganizationID != scope.Organization || leasePolicy.ProjectID != scope.Project || leasePolicy.LeaseID != tracker.LeaseID(lease.LeaseID) || leasePolicy.PolicyID == "" {
			return hubapi.PolicyMismatch("Lease policy is missing or outside the authorized project")
		}
		snapshot.attempt = hubrecords.TenantAttemptSnapshot{Attempt: attempt, Lease: lease.Lease, LeaseObservation: lease.LeaseObservation, Event: event}
		snapshot.leasePolicy = leasePolicy
		snapshot.attempt.EvidencePage = selector.FirstEvidencePage || selector.EvidenceAfter != ""
		if selector.EvidenceAfter == "" || selector.EvidenceAfter == "start" {
			err = ReadTenantAttemptEvidence(ctx, r, &snapshot.attempt)
		} else {
			anchor, readErr := r.Attachment(ctx, scope.Project, selector.EvidenceAfter)
			if readErr != nil {
				return readErr
			}
			if anchor.Metadata.WorkItemID != string(row.NativeID) || anchor.EvidenceAttemptID != attempt.ID {
				return corestore.ErrNotFound
			}
			snapshot.attempt.Evidence = true
			snapshot.attempt.EvidenceRows, err = r.AttachmentEvidenceAfter(ctx, scope.Project, row.NativeID, attempt.ID, anchor.Metadata.CreatedAt, anchor.Metadata.ID, 201)
		}
		if err != nil {
			return err
		}
		if selector.EvidenceAfter != "" {
			return nil
		}
		if err := hubrecords.ReadTenantAttemptPayload(ctx, r, &snapshot.attempt); err != nil {
			return err
		}
		attemptPolicy, err := r.ProjectPolicyRevision(ctx, scope.Project, leasePolicy.PolicyID)
		if err != nil {
			if selector.Latest && errors.Is(err, corestore.ErrNotFound) {
				snapshot.attempt = hubrecords.TenantAttemptSnapshot{}
				return nil
			}
			return err
		}
		currentPolicy, policyErr := r.ProjectPolicy(ctx, scope.Project)
		policyFound := policyErr == nil
		if policyErr != nil && !errors.Is(policyErr, corestore.ErrNotFound) {
			return policyErr
		}
		change, changeErr := r.LatestChange(ctx, scope.Project, row.NativeID)
		if changeErr != nil && !errors.Is(changeErr, corestore.ErrNotFound) {
			return changeErr
		}
		if changeErr == nil {
			snapshot.changeRecord = change
			if change.CurrentVersionID != nil {
				current, err := r.Version(ctx, change.ID, *change.CurrentVersionID)
				if err != nil && (!selector.Latest || !errors.Is(err, corestore.ErrNotFound)) {
					return err
				}
				if err == nil {
					snapshot.changeVersion = &current
				}
			}
			snapshot.changePolicy, err = hubrecords.ReadChangeSummaryPolicyRows(ctx, r, scope)
			if err != nil {
				return err
			}
		}
		if history, ok := r.(eventstore.WorkflowTransitionReader); ok {
			transition, err := history.LatestWorkflowTransition(ctx, scope.Project, row.NativeID)
			if err != nil && !errors.Is(err, corestore.ErrNotFound) {
				return err
			}
			if err == nil {
				snapshot.transition = transition
			}
			decision, err := history.LatestSchedulerDecision(ctx, scope.Project, row.NativeID)
			if err != nil && !errors.Is(err, corestore.ErrNotFound) {
				return err
			}
			if err == nil {
				snapshot.decision = decision
			}
		}
		snapshot.attemptPolicy, snapshot.currentPolicy, snapshot.policyFound = attemptPolicy, currentPolicy, policyFound
		snapshot.leasePolicy = leasePolicy
		activeLease, activeErr := r.ActiveLeaseForIssueSnapshot(ctx, row.ID)
		now = snapshot.attempt.LeaseObservation.At.UTC()
		if activeErr == nil {
			if activeLease.OrganizationID != scope.Organization || activeLease.IssueID != row.ID {
				return corestore.ErrNotFound
			}
			currentBinding, bindingErr := r.LeasePolicy(ctx, tracker.LeaseID(activeLease.LeaseID))
			if bindingErr != nil {
				if selector.Latest && errors.Is(bindingErr, corestore.ErrNotFound) {
					return nil
				}
				return bindingErr
			}
			if currentBinding.OrganizationID != scope.Organization || currentBinding.ProjectID != scope.Project || currentBinding.LeaseID != tracker.LeaseID(activeLease.LeaseID) || currentBinding.PolicyID == "" {
				return hubapi.PolicyMismatch("Current lease policy is missing or outside the authorized project")
			}
			snapshot.currentLease = &activeLease.Lease
			snapshot.currentPolicyBinding = &currentBinding
			reservation, reservationErr := r.ProviderReservation(ctx, tracker.LeaseID(activeLease.LeaseID))
			if reservationErr == nil {
				snapshot.reservation = &reservation
			} else if !errors.Is(reservationErr, corestore.ErrNotFound) {
				return reservationErr
			}
		} else if !errors.Is(activeErr, corestore.ErrNotFound) {
			return activeErr
		}
		return nil
	})
	if err != nil {
		return tracker.NativeRuntimeEvidence{}, 0, false, hubapi.ProjectRecordError(err)
	}
	if snapshot.attempt.Attempt.ID == "" {
		return tracker.NativeRuntimeEvidence{}, snapshot.boardSequence, false, nil
	}
	if selector.EvidenceAfter != "" {
		selected := snapshot.attempt
		attempt := tracker.NativeAttempt{NativeRunData: tracker.NativeRunData{AttemptID: selected.Attempt.ID, LeaseID: tracker.LeaseID(selected.Lease.LeaseID), FencingToken: tracker.FencingToken(selected.Attempt.FencingToken), PolicyID: snapshot.leasePolicy.PolicyID}, Unavailable: []string{"evidence"}}
		if err := ProjectAttemptEvidence(&attempt, selected); err != nil {
			return tracker.NativeRuntimeEvidence{}, 0, false, err
		}
		return tracker.NativeRuntimeEvidence{Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: scope.Organization, ProjectID: scope.Project, WorkItemID: snapshot.item.NativeID}}, Attempt: &attempt, ObservedAt: d.Now().UTC()}, snapshot.boardSequence, true, nil
	}
	issue, err := d.HydrateWorkItem(ctx, snapshot.item, snapshot.version)
	if err != nil {
		return tracker.NativeRuntimeEvidence{}, 0, false, err
	}
	if err := d.HydrateRelationships(ctx, scope, &issue); err != nil {
		return tracker.NativeRuntimeEvidence{}, 0, false, err
	}
	issue.ChangeSequence = snapshot.boardSequence
	issue = issue.RuntimeReference()
	attempt, err := d.HydrateAttempt(ctx, snapshot.attempt, now)
	if err != nil {
		if selector.Latest && hubcontent.ExplanationRead(ctx) && hubrecords.IsPermanentArtifactCorruption(err) {
			return tracker.NativeRuntimeEvidence{}, snapshot.boardSequence, false, err
		}
		return tracker.NativeRuntimeEvidence{}, 0, false, err
	}
	if attempt.PolicyID == "" || attempt.PolicyID != snapshot.leasePolicy.PolicyID {
		return tracker.NativeRuntimeEvidence{}, 0, false, hubapi.PolicyMismatch("Attempt policy does not match its fenced lease")
	}
	content := eventstore.NewContent(d.DetailsFor(ctx))
	boundPolicy, err := content.ProjectPolicy(ctx, snapshot.attemptPolicy)
	if err != nil {
		return tracker.NativeRuntimeEvidence{}, 0, false, err
	}
	if err := boundPolicy.Validate(); err != nil || boundPolicy.ID != attempt.PolicyID {
		return tracker.NativeRuntimeEvidence{}, 0, false, hubapi.PolicyMismatch("Attempt policy reference is invalid")
	}
	if snapshot.policyFound {
		currentPolicy, err := content.ProjectPolicy(ctx, snapshot.currentPolicy)
		if err != nil {
			return tracker.NativeRuntimeEvidence{}, 0, false, err
		}
		if err := currentPolicy.Validate(); err != nil {
			return tracker.NativeRuntimeEvidence{}, 0, false, err
		}
	}
	attempt.Current = snapshot.currentLease != nil && snapshot.currentLease.LeaseID == snapshot.attempt.Lease.LeaseID && snapshot.currentLease.FencingToken == snapshot.attempt.Lease.FencingToken
	if attempt.Runtime != nil {
		attempt.RuntimeFreshness = "available"
		heartbeat := attempt.Runtime.HeartbeatAt
		if heartbeat.IsZero() || now.Before(heartbeat) || snapshot.attempt.Attempt.Status == "running" && (!attempt.Current || now.Sub(heartbeat) >= snapshot.attempt.Lease.ExpiresAt.Sub(snapshot.attempt.Lease.RenewedAt)) {
			attempt.RuntimeFreshness = "expired"
		}
	}
	attempt.Status = snapshot.attempt.Attempt.Status
	if attempt.Status == "running" && !attempt.Current {
		attempt.Status = "interrupted"
	}
	attempt.Runtime = runtimeLandingTarget(attempt.Runtime, snapshot.attempt.Event, snapshot.transition)
	result := tracker.NativeRuntimeEvidence{
		Issue: issue, Attempt: &attempt, ObservedAt: now, Selection: "selected",
		Unavailable: []string{"efficiency_receipt", "source_recovery_projection", "scheduler_history_projection", "change_gate_projection", "runner_capacity_projection", "native_admission_projection"},
		Capacity:    []tracker.NativeRuntimeCapacity{},
		Scheduling:  tracker.NativeSchedulerDecision{Source: "native_claim_eligibility", Outcome: "unknown", At: now, WorkItemRevision: issue.Revision, Reason: "Runner capacity and admission projection are not available from this typed read"},
	}
	if len(snapshot.startRefusals) > 0 {
		result.StartRefusals = make([]tracker.NativeStartRefusalReceipt, 0, len(snapshot.startRefusals))
		for _, receipt := range snapshot.startRefusals {
			result.StartRefusals = append(result.StartRefusals, receipt.TrackerReceipt())
		}
	}
	if snapshot.transition.ID != "" {
		transition, err := content.Event(ctx, snapshot.transition)
		if err != nil {
			return tracker.NativeRuntimeEvidence{}, 0, false, err
		}
		result.LatestTransition = &transition
	}
	if snapshot.decision.ID != "" {
		decision, err := content.Event(ctx, snapshot.decision)
		if err != nil {
			return tracker.NativeRuntimeEvidence{}, 0, false, err
		}
		result.LatestDecision = &decision
	}
	if snapshot.changeRecord.ID != "" {
		detail, err := d.HydrateChange(ctx, scope, issue.WorkItemID, snapshot.changeRecord, snapshot.changeVersion, snapshot.changePolicy, now)
		if err != nil {
			return tracker.NativeRuntimeEvidence{}, 0, false, err
		}
		d.AttachChange(&result, detail)
	}
	if !snapshot.policyFound {
		result.Unavailable = append(result.Unavailable, "approved_dispatch_policy")
	}
	if snapshot.currentLease != nil {
		lease := snapshot.currentLease
		current := tracker.NativeLease{ID: tracker.LeaseID(lease.LeaseID), WorkItemID: issue.WorkItemID, MachineID: tracker.MachineID(lease.MachineID), SessionID: lease.SessionID, FencingToken: tracker.FencingToken(lease.FencingToken), AcquiredAt: lease.AcquiredAt, RenewedAt: lease.RenewedAt, ExpiresAt: lease.ExpiresAt, PolicyID: snapshot.currentPolicyBinding.PolicyID, ServerTime: now}
		if snapshot.reservation != nil {
			reservation := snapshot.reservation.Reservation
			current.ProviderReservation = &reservation
		}
		result.CurrentLease = &current
		result.Scheduling.Outcome = "claimed"
		result.Scheduling.Reason = "A current fenced lease owns this item"
	}
	if result.CurrentLease == nil {
		for _, state := range snapshot.project.States {
			if state.Name == issue.State && !state.Dispatchable {
				result.Scheduling.Outcome = "skipped"
				result.Scheduling.Reason = issue.State + " is not dispatchable"
			}
		}
	}
	if attempt.Runtime == nil {
		result.Unavailable = append(result.Unavailable, "runtime_phase_heartbeat", "instruction_activity", "rest_accounting", "github_scope_timings", "attempt_landing_receipt", "host_issue_acceptance")
	} else {
		if attempt.Runtime.Activity == nil {
			result.Unavailable = append(result.Unavailable, "instruction_activity")
		}
		if attempt.Runtime.REST == nil {
			result.Unavailable = append(result.Unavailable, "rest_accounting")
		}
		if attempt.Runtime.GitHub == nil {
			result.Unavailable = append(result.Unavailable, "github_scope_timings")
		}
		if attempt.Runtime.Landing == nil {
			result.Unavailable = append(result.Unavailable, "attempt_landing_receipt")
		}
		if attempt.Runtime.Completion == nil {
			result.Unavailable = append(result.Unavailable, "host_issue_acceptance")
		}
	}
	if attempt.Finalization == nil {
		result.Unavailable = append(result.Unavailable, "host_finalization")
	}
	if attempt.TerminalFailure == nil {
		result.Unavailable = append(result.Unavailable, "terminal_failure")
	}
	if err := d.ReadSourceRecovery(ctx, scope, item, &result); err != nil {
		return result, 0, false, err
	}
	if !hubscope.CanViewProviderAccountLabels(scope.Credential) {
		redactRuntimeProviderAccountLabels(&result)
	}
	return result, snapshot.boardSequence, true, nil
}

func redactRuntimeProviderAccountLabels(evidence *tracker.NativeRuntimeEvidence) {
	if evidence == nil {
		return
	}
	if evidence.CurrentLease != nil && evidence.CurrentLease.ProviderReservation != nil {
		reservation := *evidence.CurrentLease.ProviderReservation
		reservation.Report.AccountLabel = ""
		evidence.CurrentLease.ProviderReservation = &reservation
	}
	if len(evidence.Capacity) > 0 {
		capacity := slices.Clone(evidence.Capacity)
		for i := range capacity {
			if len(capacity[i].ProviderCapacity) == 0 {
				continue
			}
			providers := slices.Clone(capacity[i].ProviderCapacity)
			for j := range providers {
				providers[j].AccountLabel = ""
			}
			capacity[i].ProviderCapacity = providers
		}
		evidence.Capacity = capacity
	}
}

func selectedRuntimeAttempt(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, row corestore.WorkItem, attemptID string, localAttemptID int64) (leasestore.Attempt, error) {
	if localAttemptID > 0 {
		matches, err := r.LocalAttemptMatches(ctx, scope.Project, row.NativeID, localAttemptID)
		if errors.Is(err, leasestore.ErrLocalAttemptCoverageUnknown) {
			return leasestore.Attempt{}, hubapi.NativePublicInvalid("Historical local attempt coverage is incomplete; select native_attempt_id")
		}
		if err != nil {
			return leasestore.Attempt{}, err
		}
		switch len(matches) {
		case 0:
			return leasestore.Attempt{}, hubapi.NativeNotFound()
		case 1:
			attemptID = matches[0]
		default:
			return leasestore.Attempt{}, hubapi.NativePublicInvalid("Local attempt identity is ambiguous; select native_attempt_id")
		}
	}
	return r.Attempt(ctx, attemptID)
}

func runtimeLandingTarget(runtime *tracker.NativeRuntimeObservation, attempt, transition eventstore.Event) *tracker.NativeRuntimeObservation {
	if runtime == nil || runtime.Landing == nil || runtime.Landing.TargetState != "" || transition.ID == "" || transition.Type != "workflow.transitioned" || transition.ToState == "" {
		return runtime
	}
	if transition.ActorKind != "runner" || transition.ActorPrincipalID == "" || transition.ActorPrincipalID != attempt.ActorPrincipalID || transition.WorkItemID != attempt.WorkItemID || transition.Sequence <= attempt.Sequence {
		return runtime
	}
	landing := *runtime.Landing
	landing.TargetState = transition.ToState
	derived := *runtime
	derived.Landing = &landing
	return &derived
}
