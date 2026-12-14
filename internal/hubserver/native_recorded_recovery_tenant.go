package hubserver

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/hubserver/claimapi"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/releaseaudits"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) prepareRecordedRecoveryTenant(ctx context.Context, scope hubscope.NativeScope, row corestore.WorkItem, issue tracker.NativeIssue, request tracker.Transition) (*leasestore.RecordedRecovery, error) {
	if request.BlockerAttemptID == "" || request.PolicyID == "" {
		return nil, tracker.ErrStaleFencingToken
	}
	recovery, err := s.planRecordedRecoveryTenant(ctx, scope, row, issue, true, nil)
	if err != nil {
		return nil, err
	}
	if request.BlockerAttemptID != recovery.Attempt.ID || request.LeaseID != tracker.LeaseID(recovery.Attempt.LeaseID) ||
		request.FencingToken != tracker.FencingToken(recovery.Attempt.FencingToken) || request.PolicyID != recovery.Policy.PolicyID {
		return nil, tracker.ErrStaleFencingToken
	}
	if request.State != recovery.State {
		return nil, corestore.ErrRevisionConflict
	}
	return recovery, nil
}

func (s *Service) planRecordedRecoveryTenant(ctx context.Context, scope hubscope.NativeScope, row corestore.WorkItem, issue tracker.NativeIssue, advance bool, audit *releaseaudits.AuditHoldClearance) (*leasestore.RecordedRecovery, error) {
	if issue.Profile != "native" || issue.Archived || !strings.EqualFold(issue.State, "Blocked") || issueContractWorkerHumanAction(row, issue) != nil {
		return nil, corestore.ErrRevisionConflict
	}
	var lane eventstore.Event
	var project projectstore.Record
	var approved policystore.Revision
	var attempt leasestore.Attempt
	err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
			return err
		}
		reader, ok := r.(eventstore.WorkflowTransitionReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		lane, err = reader.LatestWorkflowTransition(ctx, scope.Project, issue.WorkItemID)
		if err != nil {
			return err
		}
		if lane.ActorKind != "runner" || !strings.EqualFold(lane.ToState, issue.State) {
			return corestore.ErrRevisionConflict
		}
		attempt, err = r.LatestAttempt(ctx, row.ID)
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		project, err = r.ProjectRecord(ctx, scope.Project)
		if err != nil {
			return err
		}
		approved, err = r.ProjectPolicy(ctx, scope.Project)
		return err
	})
	if err != nil {
		return nil, err
	}
	content := eventstore.NewContent(s.runDetailStoreFor(ctx))
	transition, err := content.Event(ctx, lane)
	if err != nil {
		return nil, err
	}
	if transition.Data.Operation == "operator_stop" {
		return nil, corestore.ErrRevisionConflict
	}
	var source *tracker.NativeChangeReference
	if workerHumanAction(transition.Data.ReasonDetail) != "" || audit != nil {
		if audit == nil {
			audit, _, err = s.changeAuditEvidence().ClearedAuditHold(ctx, scope, row.NativeID, nil)
			if err != nil {
				return nil, err
			}
		}
		if audit == nil || approved.PolicyID != audit.PolicyID || attempt.ID == "" {
			return nil, corestore.ErrRevisionConflict
		}
		snapshot, err := s.readNativeRecoveryAttemptSnapshot(ctx, scope, string(issue.WorkItemID), row.ID, attempt.ID)
		if err != nil {
			return nil, err
		}
		value, err := s.hydrateNativeAttemptTenant(ctx, snapshot, s.config.Clock())
		if err != nil {
			return nil, err
		}
		if !recordedAuditHold(*audit, transition, value) {
			return nil, corestore.ErrRevisionConflict
		}
		question, err := s.recordedWorkpadQuestion(ctx, scope, row, attempt, advance, auditQuestion(*audit, transition.Actor.PrincipalID))
		if err != nil {
			return nil, err
		}
		if question {
			return nil, corestore.ErrRevisionConflict
		}
		source = &audit.Source
	}
	if audit == nil {
		question, err := s.recordedCurrentWorkpadQuestion(ctx, scope, row, lane, attempt, advance)
		if err != nil {
			return nil, err
		}
		if question {
			return nil, corestore.ErrRevisionConflict
		}
	}
	state := transition.Data.FromState
	if !recordedRecoveryStateAllowed(project, issue.State, state) {
		if audit != nil {
			return nil, corestore.ErrRevisionConflict
		}
		retry, err := recordedRetryLane(ctx, content, approved)
		if err != nil {
			return nil, err
		}
		state = recordedMachineRetryLane(project, issue.State, retry)
		if state == "" {
			return nil, corestore.ErrRevisionConflict
		}
	}
	prepared := &leasestore.RecordedRecovery{
		ProjectID: scope.Project, WorkItemID: issue.WorkItemID, IssueID: row.ID, Attempt: attempt,
		WorkflowEventID: lane.ID, WorkflowSequence: lane.Sequence, WorkflowObjectKey: lane.PayloadObjectKey,
		Policy: approved, FromState: issue.State, State: state, ExpectedRevision: row.Revision, EventSequence: row.EventSequence, Source: source, Now: s.config.Clock().UTC(),
	}
	if audit != nil {
		prepared.AuditReviewEvidenceRevision = audit.ReviewEvidenceRevision
		prepared.AuditEvidenceSequence = audit.EvidenceSequence
	}
	return prepared, nil
}

func recordedRetryLane(ctx context.Context, content *eventstore.Content, approved policystore.Revision) (string, error) {
	descriptor, err := content.ProjectPolicy(ctx, approved)
	if err != nil {
		return "", err
	}
	workflow, err := config.ApplyNativePolicy(config.Workflow{Config: config.Default()}, descriptor)
	if err != nil {
		return "", err
	}
	return workflow.Config.Tracker.BlockedRecovery.TargetState, nil
}

func recordedMachineRetryLane(project projectstore.Record, from, preferred string) string {
	if recordedRecoveryStateAllowed(project, from, preferred) {
		return preferred
	}
	for _, lane := range project.States {
		if recordedRecoveryStateAllowed(project, from, lane.Name) {
			return lane.Name
		}
	}
	return ""
}

func recordedRecoveryStateAllowed(project projectstore.Record, from, to string) bool {
	return hubrecords.ValidateNativeWorkflowTransition(project.States, from, to, hubapi.APIScopeWorker) == nil &&
		slices.ContainsFunc(project.States, func(lane tracker.NativeState) bool {
			return lane.Name == to && lane.Dispatchable && !lane.Terminal && !lane.OperatorOnly
		})
}

func (s *Service) readRecordedRecoveryIntent(ctx context.Context, scope hubscope.NativeScope, row corestore.WorkItem, issue tracker.NativeIssue, advance bool) (*leasestore.RecordedRecovery, bool, error) {
	recovery, err := s.planRecordedRecoveryTenant(ctx, scope, row, issue, advance, nil)
	if err == nil {
		err = s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
			owner, ok := r.(leasestore.RecordedRecoveryWriter)
			if !ok {
				return hubapi.NativeWorkItemStorageUnavailable()
			}
			return owner.AuthorizeRecordedRecovery(ctx, *recovery)
		})
	}
	if recordedRecoveryIneligible(err) {
		return nil, false, nil
	}
	return recovery, err == nil, err
}

func (s *Service) authorizeRecordedRecoveryTenant(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, recovery leasestore.RecordedRecovery) error {
	if err := s.authorizeRecordedRecoveryRunner(ctx, w, scope); err != nil {
		return err
	}
	return s.authorizeRecordedRecoveryState(ctx, w, scope, recovery)
}

func (s *Service) authorizeRecordedRecoveryRunner(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope) error {
	now := s.config.Clock().UTC()
	credential, err := w.AccessCredential(ctx, scope.Credential.ID)
	if err != nil {
		return err
	}
	if credential.OrganizationID != scope.Organization || credential.Scope != string(hubapi.APIScopeWorker) || credential.Kind != "service" || !credential.Valid(scope.Credential.Hash, now) {
		return hubscope.RunnerUnauthorized()
	}
	identity, err := w.RunnerIdentityByCredential(ctx, credential.ID)
	if err != nil {
		return err
	}
	if !runnerIdentityMatchesHeldLease(identity, scope.Organization, scope.Credential.Runner.RunnerID, credential.ID, scope.Credential.Runner.MachineID, now) || identity.State != "active" || !slices.Contains(identity.Operations, runnerauth.Claim) || !slices.Contains(identity.Operations, runnerauth.Collaborate) {
		return tracker.ErrMachineNotFound
	}
	allowed, err := w.RunnerProjectAuthorized(ctx, identity.RunnerID, scope.Project, now)
	if err != nil {
		return err
	}
	if !allowed {
		return tracker.ErrMachineNotFound
	}
	return nil
}

func (s *Service) authorizeRecordedRecoveryState(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, recovery leasestore.RecordedRecovery) error {
	if recovery.Policy.PolicyID != "" {
		current, err := w.ProjectPolicy(ctx, scope.Project)
		if err != nil {
			return err
		}
		if !sameProjectPolicySnapshot(current, recovery.Policy) {
			return corestore.ErrRevisionConflict
		}
	}
	if recovery.ChangeSnapshot != nil {
		expected := *recovery.ChangeSnapshot
		change, err := w.LatestChange(ctx, scope.Project, recovery.WorkItemID)
		if errors.Is(err, corestore.ErrNotFound) && expected.ID == "" {
			change = eventstore.Change{}
		} else if err != nil {
			return err
		} else if change.ID != expected.ID {
			return corestore.ErrRevisionConflict
		} else {
			change, err = w.LockChange(ctx, change.ID)
			if err != nil {
				return err
			}
		}
		if !claimapi.SameNativeClaimChangeRecord(change, expected) || change.ReviewEvidenceRevision != expected.ReviewEvidenceRevision || change.LandedAt != nil || change.LandedVersionID != nil {
			return corestore.ErrRevisionConflict
		}
		if change.CurrentVersionID != nil {
			version, err := w.Version(ctx, change.ID, *change.CurrentVersionID)
			if err != nil && !errors.Is(err, corestore.ErrNotFound) {
				return err
			}
			if version.FrozenLanding != nil || version.ID != recovery.ChangeVersionID {
				return corestore.ErrRevisionConflict
			}
		}
	}
	if recovery.Source != nil {
		change, err := w.LatestChange(ctx, scope.Project, recovery.WorkItemID)
		if err != nil {
			return err
		}
		if change.ID != recovery.Source.ChangeID || hubapi.StringValue(change.CurrentVersionID) != recovery.Source.VersionID {
			return corestore.ErrRevisionConflict
		}
		if recovery.AuditEvidenceSequence != 0 && (change.ReviewEvidenceRevision != recovery.AuditReviewEvidenceRevision || change.EvidenceSequence != recovery.AuditEvidenceSequence) {
			return corestore.ErrRevisionConflict
		}
		version, err := w.Version(ctx, change.ID, recovery.Source.VersionID)
		if err != nil {
			return err
		}
		if version.HeadSHA != recovery.Source.HeadSHA {
			return corestore.ErrRevisionConflict
		}
	}
	writer, ok := w.(leasestore.RecordedRecoveryWriter)
	if !ok {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	recovery.Now = s.config.Clock().UTC()
	return writer.AuthorizeRecordedRecovery(ctx, recovery)
}

func (s *Service) readClaimRecoveryIntent(ctx context.Context, scope hubscope.NativeScope, row corestore.WorkItem, version eventstore.CollaborationVersion) (*leasestore.RecordedRecovery, error) {
	issue, err := s.HydrateWorkItemRecord(ctx, row, version)
	if err != nil {
		return nil, err
	}
	recovery, _, err := s.readRecordedRecoveryIntent(ctx, scope, row, issue, true)
	return recovery, err
}

func (s *Service) prepareNativeClaimRecoveryWrite(ctx context.Context, scope hubscope.NativeScope, recovery *leasestore.RecordedRecovery) (func(context.Context, tenantstore.Writer) error, error) {
	return s.prepareNativeRecordedRecoveryWrite(ctx, scope, recovery, nil)
}

func (s *Service) prepareNativeRecordedRecoveryWrite(ctx context.Context, scope hubscope.NativeScope, recovery *leasestore.RecordedRecovery, audit *releaseaudits.AuditHoldClearance) (func(context.Context, tenantstore.Writer) error, error) {
	command := nativeRecordedRecoveryWrite{recovery: recovery, audit: audit}
	key := "recorded-recovery/" + recovery.WorkflowEventID
	if recovery.ChangeSnapshot != nil {
		key = "landing-recovery/" + string(recovery.WorkItemID) + "/" + strconv.FormatInt(recovery.ExpectedRevision, 10)
	}
	request := tracker.Transition{
		Mutation:         tracker.Mutation{IdempotencyKey: key, LeaseID: tracker.LeaseID(recovery.Attempt.LeaseID), FencingToken: tracker.FencingToken(recovery.Attempt.FencingToken)},
		ExpectedRevision: tracker.Revision(recovery.ExpectedRevision), State: recovery.State, Reason: "dependency_ready", BlockerAttemptID: recovery.Attempt.ID, PolicyID: recovery.Policy.PolicyID,
	}
	if audit != nil {
		request.ReasonDetail = "Security audit findings cleared."
	} else if recovery.ChangeSnapshot != nil {
		request.ReasonDetail = "Resume implementation or review for the current change."
	}
	_, err := s.prepareOrTransitionNativeIssue(ctx, scope, string(recovery.WorkItemID), request, nil, "", &command)
	var conflict *hubapi.NativeError
	if errors.As(err, &conflict) && conflict.Code == "revision_conflict" {
		err = ErrNoClaimableWork
	}
	return command.write, err
}
