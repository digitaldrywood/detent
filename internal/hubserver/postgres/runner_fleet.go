package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/hostmetrics"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/runnersession"
	"github.com/digitaldrywood/detent/internal/skills"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

const activeRunnerCredentialSQL = runnerfleet.ActiveRunnerCredentialSQL

func (s *session) heartbeatIdentity(ctx context.Context) *runnerstore.Identity {
	if locked, ok := ctx.Value(runnerHeartbeatIdentityKey{}).(runnerHeartbeatIdentity); ok && locked.session == s {
		return locked.identity
	}
	return nil
}

func (s *session) runnerIdentityRow(ctx context.Context, predicate string, value any) (runnerstore.Identity, error) {
	return runnerfleet.RunnerIdentityRow(ctx, s.transactionHandle(), s.readOnly, s.heartbeatIdentity(ctx), predicate, value)
}

func updateOwned(ctx context.Context, result pgconn.CommandTag, err error) error {
	if err != nil {
		return mapError(ctx, err)
	}
	count := result.RowsAffected()
	if count != 1 {
		return corestore.ErrNotFound
	}
	return nil
}

func (s *session) ProjectSourceRecoveryPage(ctx context.Context, project tracker.ProjectID, after string, limit int, now time.Time) (runnerstore.SourceRecoveryPage, error) {
	return runnerfleet.ProjectSourceRecoveryPage(ctx, s.transactionHandle(), project, after, limit, now)
}

func (s *session) FleetNames(ctx context.Context, limit int) ([]runnerstore.FleetName, error) {
	return runnerfleet.FleetNames(ctx, s.transactionHandle(), limit)
}

func (s *session) FleetLeases(ctx context.Context, now time.Time, limit int) ([]runnerstore.FleetLease, error) {
	return runnerfleet.FleetLeases(ctx, s.transactionHandle(), now, limit)
}

func (s *session) FleetProjectCount(ctx context.Context, limit int) (int, error) {
	return runnerfleet.FleetProjectCount(ctx, s.transactionHandle(), limit)
}

func (s *session) RunnerRoutingRecord(ctx context.Context, runnerID string, now time.Time) (runnerstore.RoutingRecord, error) {
	return runnerfleet.RunnerRoutingRecord(ctx, s.transactionHandle(), runnerID, now)
}

func (s *session) RunnerRoutingRecords(ctx context.Context, limit, offset int, now time.Time) ([]runnerstore.RoutingRecord, error) {
	return runnerfleet.RunnerRoutingRecords(ctx, s.transactionHandle(), limit, offset, now)
}

func (s *session) RunnerProjectRoutingRecords(ctx context.Context, project tracker.ProjectID, limit, offset int, now time.Time) ([]runnerstore.RoutingRecord, error) {
	return runnerfleet.RunnerProjectRoutingRecords(ctx, s.transactionHandle(), project, limit, offset, now)
}

func (s *session) SourceRecoveryDestination(ctx context.Context, project tracker.ProjectID, runner string, now time.Time) (runnerstore.SourceRecoveryCandidate, error) {
	return runnerfleet.SourceRecoveryDestination(ctx, s.transactionHandle(), project, runner, now)
}

func (s *session) RuntimeCapacitySnapshot(ctx context.Context, query runnerstore.RuntimeCapacityQuery) (runnerstore.RuntimeCapacitySnapshot, error) {
	return runnerfleet.RuntimeCapacitySnapshot(ctx, s.transactionHandle(), query)
}

func (s *session) FleetRecords(ctx context.Context, limit int) ([]runnerstore.FleetRecord, error) {
	return runnerfleet.FleetRecords(ctx, s.transactionHandle(), limit)
}

func (s *session) PendingRunnerAdmissionDecisions(ctx context.Context, project tracker.ProjectID, decisions []eventstore.RunnerAdmissionDecision) ([]eventstore.RunnerAdmissionDecision, error) {
	return runnerfleet.PendingRunnerAdmissionDecisions(ctx, s.transactionHandle(), project, decisions)
}

func (s *session) LockRunnerAdmissionItems(ctx context.Context, project tracker.ProjectID, items []tracker.NativeWorkItemID) error {
	return runnerfleet.LockRunnerAdmissionItems(ctx, s.transactionHandle(), s.readOnly, project, items)
}

func (s *session) RunnerAdmissionObservations(ctx context.Context, project tracker.ProjectID, runners []string) (map[string]tracker.NativeAdmissionObservation, error) {
	return runnerfleet.RunnerAdmissionObservations(ctx, s.transactionHandle(), project, runners)
}

func (s *session) RunnerClaimState(ctx context.Context, runner string, project tracker.ProjectID, after string, limit int, now time.Time) (runnerstore.ClaimStatePage, error) {
	var claimSnapshot *runnerfleet.ClaimStateSnapshot
	if snapshot, ok := ctx.Value(runnerHeartbeatSnapshotKey{}).(*runnerHeartbeatSnapshot); ok && snapshot.session == s && snapshot.identity.RunnerID == runner && snapshot.project == project && snapshot.now.Equal(now) {
		claimSnapshot = &runnerfleet.ClaimStateSnapshot{
			MachineID:    snapshot.machine.ID,
			HostCapacity: int(snapshot.machine.Capacity),
			Slots:        snapshot.slots,
			PolicyID:     snapshot.policyID,
		}
	}
	return runnerfleet.RunnerClaimState(ctx, s.transactionHandle(), runner, project, after, limit, now, claimSnapshot,
		func() (runnerstore.Identity, error) { return s.RunnerIdentity(ctx, runner) },
		func(machineID string) (leasestore.Machine, error) { return s.Machine(ctx, machineID) },
		func() (string, error) {
			policy, err := s.ProjectPolicy(ctx, project)
			return policy.PolicyID, err
		},
	)
}

func (s *session) RunnerAttemptWorkers(ctx context.Context, runner string, machine tracker.MachineID, project tracker.ProjectID, after string, limit int, now time.Time) (runnerauth.AttemptWorkerPage, error) {
	return runnerfleet.RunnerAttemptWorkers(ctx, s.transactionHandle(), runner, machine, project, after, limit, now)
}

func (s *session) RunnerHostMetrics(ctx context.Context, runnerID string, from, to time.Time) ([]hostmetrics.Summary, error) {
	return runnerfleet.RunnerHostMetrics(ctx, s.transactionHandle(), runnerID, from, to)
}

func (s *session) AppendRunnerHostMetricSegments(ctx context.Context, runnerID string, segments []hostmetrics.Summary, now time.Time) ([]hostmetrics.Acknowledgment, error) {
	return runnerfleet.AppendRunnerHostMetricSegments(ctx, s.transactionHandle(), runnerID, segments, now)
}

func (s *session) RunnerAdmissionObservation(ctx context.Context, runnerID string, project tracker.ProjectID) (tracker.NativeAdmissionObservation, error) {
	return runnerfleet.RunnerAdmissionObservation(ctx, s.transactionHandle(), runnerID, project)
}

func (s *session) ReplaceRunnerAdmissionObservation(ctx context.Context, runnerID string, project tracker.ProjectID, row tracker.NativeAdmissionObservation) error {
	return runnerfleet.ReplaceRunnerAdmissionObservation(ctx, s.transactionHandle(), runnerID, project, row)
}

func (s *session) PruneRunnerHostMetrics(ctx context.Context, cutoff time.Time, limit int) (int64, error) {
	return runnerfleet.PruneRunnerHostMetrics(ctx, s.transactionHandle(), cutoff, limit)
}

func (s *session) PruneHostValidationSessions(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	return runnerfleet.PruneHostValidationSessions(ctx, s.transactionHandle(), cutoff, limit)
}

func (s *session) TrimRunnerChangeDeltas(ctx context.Context, limit int) (int, error) {
	return runnerfleet.TrimRunnerChangeDeltas(ctx, s.transactionHandle(), s.readOnly, limit)
}

func (s *session) runnerRecords() *runnerrecords.Store {
	return runnerrecords.New(runnerrecords.Deps{Organization: s.organization, DB: s.db, Identity: s.RunnerIdentity, CheckOrganization: s.checkOrganization, MapError: mapError, UpdateOwned: updateOwned})
}

func (s *session) RunnerUpdateRequest(ctx context.Context, requestID string) (runnerstore.UpdateRequestRecord, error) {
	return s.runnerRecords().RunnerUpdateRequest(ctx, requestID)
}

func (s *session) RunnerUpdateState(ctx context.Context, runnerID string) (runnerstore.UpdateState, error) {
	return s.runnerRecords().RunnerUpdateState(ctx, runnerID)
}

func (s *session) LockRunnerUpdate(ctx context.Context, runnerID string) error {
	return s.runnerRecords().LockRunnerUpdate(ctx, runnerID)
}

func (s *session) RunnerUrgentUpdate(ctx context.Context) (runnerstore.UrgentUpdate, error) {
	return s.runnerRecords().RunnerUrgentUpdate(ctx)
}

func (s *session) CreateRunnerUpdateRequest(ctx context.Context, record runnerstore.UpdateRequestRecord) error {
	return s.runnerRecords().CreateRunnerUpdateRequest(ctx, record)
}

func (s *session) EnsureAutomaticRunnerOffer(ctx context.Context, record runnerstore.UpdateRequestRecord, policy runnerstore.AutomaticOfferPolicy) (string, error) {
	return s.runnerRecords().EnsureAutomaticRunnerOffer(ctx, record, policy)
}

func (s *session) InvalidateAutomaticRunnerOffer(ctx context.Context, id, requestID string) error {
	return s.runnerRecords().InvalidateAutomaticRunnerOffer(ctx, id, requestID)
}

func (s *session) SetRunnerUpdateDesired(ctx context.Context, runnerID string, expectedRevision int64, requestID string) error {
	return s.runnerRecords().SetRunnerUpdateDesired(ctx, runnerID, expectedRevision, requestID)
}

func (s *session) ReplaceRunnerUpdateObservation(ctx context.Context, runnerID string, observation *runnerauth.UpdateObservation) error {
	identity, err := s.RunnerIdentity(ctx, runnerID)
	if err != nil {
		return err
	}
	return runnerfleet.ReplaceRunnerUpdateObservationTracked(ctx, s.transactionHandle(), identity, runnerID, observation, s.changeClock(), s.activeRunnerChangeTracker())
}

func (s *session) SetRunnerUrgentUpdate(ctx context.Context, expectedRevision int64, requestID string, now time.Time) error {
	return s.runnerRecords().SetRunnerUrgentUpdate(ctx, expectedRevision, requestID, now)
}

func (s *session) RunnerLifecycle(ctx context.Context, id string) (*runnerauth.Lifecycle, error) {
	return s.runnerRecords().RunnerLifecycle(ctx, id)
}

func (s *session) RunnerLifecycleRecord(ctx context.Context, id string) (*runnerstore.LifecycleRecord, error) {
	return s.runnerRecords().RunnerLifecycleRecord(ctx, id)
}

func (s *session) RunnerLifecycleHistory(ctx context.Context, id string, limit int) ([]runnerstore.LifecycleTransition, error) {
	return s.runnerRecords().RunnerLifecycleHistory(ctx, id, limit)
}

func (s *session) RunnerLifecycleReceipt(ctx context.Context, id string, r runnerauth.LifecycleReport, digest, coalescedDigest string) (runnerstore.LifecycleRefusal, bool, error) {
	return s.runnerRecords().RunnerLifecycleReceipt(ctx, id, r, digest, coalescedDigest)
}

func (s *session) RefuseRunnerLifecycle(ctx context.Context, id string, r runnerauth.LifecycleReport, digest string, refusal runnerstore.LifecycleRefusal, now time.Time) error {
	return s.runnerRecords().RefuseRunnerLifecycle(ctx, id, r, digest, refusal, now)
}

func (s *session) ReportRunnerLifecycle(ctx context.Context, id string, r runnerauth.LifecycleReport, previousGeneration int64, digest, coalescedDigest string, rollout runnerstore.Rollout, now time.Time) error {
	return s.runnerRecords().ReportRunnerLifecycle(ctx, id, r, previousGeneration, digest, coalescedDigest, rollout, now)
}

func (s *session) RunnerStartDeadlines(ctx context.Context, now time.Time, limit int) ([]string, error) {
	return s.runnerRecords().RunnerStartDeadlines(ctx, now, limit)
}

func (s *session) ExpireRunnerStart(ctx context.Context, id string, now time.Time) error {
	return s.runnerRecords().ExpireRunnerStart(ctx, id, now)
}

func (s *session) RunnerUpdateTarget(ctx context.Context, id string) (runnerstore.UpdateTarget, error) {
	return s.runnerRecords().RunnerUpdateTarget(ctx, id)
}

func (s *session) SetRunnerUpdateTarget(ctx context.Context, id string, target runnerstore.UpdateTarget) error {
	return s.runnerRecords().SetRunnerUpdateTarget(ctx, id, target)
}

func (s *session) RunnerVersionFailed(ctx context.Context, version string) (bool, error) {
	return s.runnerRecords().RunnerVersionFailed(ctx, version)
}

func (s *session) LockOrganizationUpdateTarget(ctx context.Context, exclusive bool) error {
	return s.runnerRecords().LockOrganizationUpdateTarget(ctx, exclusive)
}

func (s *session) RunnerProjectSkills(ctx context.Context, project tracker.ProjectID, runnerID string, now time.Time, limit int) ([]runnerstore.ProjectSkill, bool, error) {
	return runnerfleet.RunnerProjectSkills(ctx, s.transactionHandle(), project, runnerID, now, limit)
}

func (s *session) RunnerCheckoutReport(ctx context.Context, runner string, project tracker.ProjectID) (runnerstore.CheckoutReport, error) {
	return runnerfleet.RunnerCheckoutReport(ctx, s.transactionHandle(), runner, project)
}

func (s *session) RunnerCheckoutVerified(ctx context.Context, project tracker.ProjectID, repository string, now time.Time) (bool, error) {
	return runnerfleet.RunnerCheckoutVerified(ctx, s.transactionHandle(), project, repository, now)
}

func (s *session) ReplaceRunnerProjectSkills(ctx context.Context, runnerID string, project tracker.ProjectID, report []skills.ProviderSkill, receivedAt time.Time) error {
	return runnerfleet.ReplaceRunnerProjectSkills(ctx, s.transactionHandle(), runnerID, project, report, receivedAt, func() error {
		_, err := s.RunnerIdentity(ctx, runnerID)
		return err
	})
}

func (s *session) ReplaceRunnerCheckoutReport(ctx context.Context, report runnerstore.CheckoutReport) error {
	return runnerfleet.ReplaceRunnerCheckoutReport(ctx, s.transactionHandle(), report, func() error {
		_, err := s.RunnerIdentity(ctx, report.RunnerID)
		return err
	})
}

func (s *session) RunnerProviderReportsMatch(ctx context.Context, runnerID string, reports []providercapacity.Report) (bool, error) {
	return runnerfleet.RunnerProviderReportsMatch(ctx, s.transactionHandle(), runnerID, reports)
}

func (s *session) RunnerLocalChecks(ctx context.Context, runnerID string, project tracker.ProjectID) (runnerauth.LocalChecks, error) {
	return runnerfleet.RunnerLocalChecks(ctx, s.transactionHandle(), runnerID, project)
}

func (s *session) ReplaceRunnerLocalChecks(ctx context.Context, runnerID string, project tracker.ProjectID, checks runnerauth.LocalChecks) error {
	return runnerfleet.ReplaceRunnerLocalChecks(ctx, s.transactionHandle(), runnerID, project, checks,
		func() error {
			_, err := s.RunnerIdentity(ctx, runnerID)
			return err
		},
		func() error {
			_, err := s.ProjectVersion(ctx, project)
			return err
		},
	)
}

func (s *session) PlacementBackendSignIn(ctx context.Context, project tracker.ProjectID, runners []string) (map[string]runnerauth.LocalChecks, error) {
	return runnerfleet.PlacementBackendSignIn(ctx, s.transactionHandle(), project, runners)
}

func (s *session) RunnerProblems(ctx context.Context, runnerID string) ([]runnerauth.Problem, error) {
	return runnerfleet.RunnerProblems(ctx, s.transactionHandle(), runnerID)
}

func (s *session) ReplaceRunnerProblems(ctx context.Context, runnerID string, problems []runnerauth.Problem) error {
	return runnerfleet.ReplaceRunnerProblems(ctx, s.transactionHandle(), runnerID, problems, func() error {
		_, err := s.RunnerIdentity(ctx, runnerID)
		return err
	})
}

func (s *session) RunnerConnectivitySummary(ctx context.Context, runnerID string) (runnerauth.ConnectivitySummary, bool, error) {
	return runnerfleet.RunnerConnectivitySummary(ctx, s.transactionHandle(), runnerID)
}

func (s *session) UpsertRunnerConnectivitySummary(ctx context.Context, runnerID string, summary runnerauth.ConnectivitySummary, reportedAt time.Time) error {
	return runnerfleet.UpsertRunnerConnectivitySummary(ctx, s.transactionHandle(), runnerID, summary, reportedAt, func() error {
		_, err := s.RunnerIdentity(ctx, runnerID)
		return err
	})
}

func (s *session) RunnerWorkspaceReport(ctx context.Context, runnerID string) (workspacesession.Capabilities, string, error) {
	return runnerfleet.RunnerWorkspaceReport(ctx, s.transactionHandle(), runnerID)
}

func (s *session) ReplaceRunnerWorkspaceReport(ctx context.Context, runnerID string, capabilities workspacesession.Capabilities, isolation string) error {
	return runnerfleet.ReplaceRunnerWorkspaceReport(ctx, s.transactionHandle(), runnerID, capabilities, isolation, func() error {
		_, err := s.RunnerIdentity(ctx, runnerID)
		return err
	})
}

func (s *session) ProjectWorkspaceAvailability(ctx context.Context, projects []tracker.ProjectID, now time.Time) ([]runnerstore.ProjectWorkspaceAvailability, error) {
	return runnerfleet.ProjectWorkspaceAvailability(ctx, s.transactionHandle(), projects, now)
}

func (s *session) ProjectRunnerChecks(ctx context.Context, project tracker.ProjectID, limit int) (map[string]runnerauth.LocalChecks, error) {
	return runnerfleet.ProjectRunnerChecks(ctx, s.transactionHandle(), project, limit)
}

func (s *session) ProjectRunnerChecksForProjects(ctx context.Context, projects []tracker.ProjectID, limit int) (map[tracker.ProjectID]map[string]runnerauth.LocalChecks, error) {
	return runnerfleet.ProjectRunnerChecksForProjects(ctx, s.transactionHandle(), projects, limit)
}

func (s *session) RunnerRepositoryLists(ctx context.Context, limit int) (map[string]runnerauth.RepositoryList, error) {
	return runnerfleet.RunnerRepositoryLists(ctx, s.transactionHandle(), limit)
}

func (s *session) ReadRunnerCapacityFacts(ctx context.Context, query reportstore.RunnerCapacityQuery) (reportstore.RunnerCapacityFacts, error) {
	return runnerfleet.ReadRunnerCapacityFacts(ctx, s.transactionHandle(), query)
}

func (s *session) SetAttemptClaimFacts(ctx context.Context, facts leasestore.AttemptClaimFacts) error {
	return runnerfleet.SetAttemptClaimFacts(ctx, s.transactionHandle(), s.readOnly, facts)
}

var _ leasestore.ClaimFactsWriter = (*session)(nil)

func (s *session) RunnerRecoveryEligibility(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID) (bool, error) {
	now, err := s.leaseTime(ctx)
	if err != nil {
		return false, err
	}
	return runnerfleet.RunnerRecoveryEligibility(ctx, s.transactionHandle(), project, item, now)
}

func (s *session) RunnerReportedDependencies(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID, targets []tracker.NativeWorkItemID) (map[tracker.NativeWorkItemID]bool, error) {
	return runnerfleet.RunnerReportedDependencies(ctx, s.transactionHandle(), project, item, targets)
}

func (s *session) RunnerSessionTime(ctx context.Context) (time.Time, error) {
	return s.leaseTime(ctx)
}

func (s *session) RunnerSession(ctx context.Context, project tracker.ProjectID, id int64) (runnersession.Record, error) {
	return runnerfleet.RunnerSession(ctx, s.transactionHandle(), project, id)
}

func (s *session) FindRunnerSession(ctx context.Context, project tracker.ProjectID, issue, attempt string, lookup store.AgentResumeLookup) (runnersession.Record, error) {
	return runnerfleet.FindRunnerSession(ctx, s.transactionHandle(), project, issue, attempt, lookup)
}

func (s *session) CreateRunnerSession(ctx context.Context, record runnersession.Record, history runnersession.History) (runnersession.Record, error) {
	return runnerfleet.CreateRunnerSession(ctx, s.transactionHandle(), record, history)
}

func (s *session) UpdateRunnerSession(ctx context.Context, record runnersession.Record, history runnersession.History) (int64, error) {
	return runnerfleet.UpdateRunnerSession(ctx, s.transactionHandle(), record, history)
}

func (s *session) RunnerSessionProcesses(ctx context.Context, project tracker.ProjectID, machine, attempt string, sessionIDs []int64, limit int) ([]runnersession.Record, error) {
	return runnerfleet.RunnerSessionProcesses(ctx, s.transactionHandle(), project, machine, attempt, sessionIDs, limit)
}

func (s *session) RunnerSessionHistory(ctx context.Context, project tracker.ProjectID, id, after int64, limit int) ([]runnersession.History, error) {
	return runnerfleet.RunnerSessionHistory(ctx, s.transactionHandle(), project, id, after, limit)
}

func (s *session) recordRunnerTokenUsage(ctx context.Context, attempt leasestore.Attempt, usage []tracker.NativeUsage) error {
	return runnerfleet.RecordRunnerTokenUsage(ctx, s.transactionHandle(), attempt, usage)
}

func (s *session) RunnerTokenSpend(ctx context.Context, project tracker.ProjectID, issue string, day *time.Time, reporter *string) (store.TokenSpend, error) {
	return runnerfleet.RunnerTokenSpend(ctx, s.transactionHandle(), project, issue, day, reporter)
}

func (s *session) AccountRunnerTokenUsage(ctx context.Context, expected leasestore.Attempt, usage []tracker.NativeUsage) error {
	return runnerfleet.AccountRunnerTokenUsage(ctx, s.transactionHandle(), s.lockAttemptScope, expected, usage)
}

func (s *session) RunnerModelTokenQuantiles(ctx context.Context, project tracker.ProjectID, query store.ModelTokenQuantileQuery, reporter *string) (store.ModelTokenQuantiles, error) {
	return runnerfleet.RunnerModelTokenQuantiles(ctx, s.transactionHandle(), project, query, reporter)
}

func (s *session) RunnerEnrollmentByTokenHash(ctx context.Context, hash string) (runnerstore.Enrollment, error) {
	return runnerfleet.RunnerEnrollmentByTokenHash(ctx, s.transactionHandle(), s.readOnly, hash)
}

func (s *session) RunnerEnrollment(ctx context.Context, id string) (runnerstore.Enrollment, error) {
	return runnerfleet.RunnerEnrollment(ctx, s.transactionHandle(), s.readOnly, id)
}

func (s *session) RunnerIdentity(ctx context.Context, id string) (runnerstore.Identity, error) {
	return runnerfleet.RunnerIdentity(ctx, s.transactionHandle(), s.readOnly, s.heartbeatIdentity(ctx), id)
}

func (s *session) RunnerIdentityByCredential(ctx context.Context, id string) (runnerstore.Identity, error) {
	return runnerfleet.RunnerIdentityByCredential(ctx, s.transactionHandle(), s.readOnly, s.heartbeatIdentity(ctx), id)
}

func (s *session) RunnerForLease(ctx context.Context, leaseID string) (runnerstore.Identity, error) {
	return runnerfleet.RunnerForLease(ctx, s.transactionHandle(), s.readOnly, s.heartbeatIdentity(ctx), leaseID)
}

func (s *session) RunnerProjects(ctx context.Context, runnerID string, limit int) ([]tracker.ProjectID, error) {
	return runnerfleet.RunnerProjects(ctx, s.transactionHandle(), s.readOnly, s.heartbeatIdentity(ctx), runnerID, limit)
}

func (s *session) RunnerProjectAuthorized(ctx context.Context, runnerID string, project tracker.ProjectID, now time.Time) (bool, error) {
	return runnerfleet.RunnerProjectAuthorized(ctx, s.transactionHandle(), runnerID, project, now)
}

func (s *session) RunnerActiveLeaseIDs(ctx context.Context, runnerID string, now time.Time, limit int) ([]string, error) {
	return runnerfleet.RunnerActiveLeaseIDs(ctx, s.transactionHandle(), runnerID, now, limit)
}

func (s *session) RunnerUnreleasedLeaseProjects(ctx context.Context, runnerID, afterLeaseID string, limit int) (runnerstore.LeaseProjectPage, error) {
	return runnerfleet.RunnerUnreleasedLeaseProjects(ctx, s.transactionHandle(), s.readOnly, s.heartbeatIdentity(ctx), runnerID, afterLeaseID, limit)
}

func (s *session) RunnerHasActiveLease(ctx context.Context, runnerID string, now time.Time) (bool, error) {
	return runnerfleet.RunnerHasActiveLease(ctx, s.transactionHandle(), runnerID, now)
}

func (s *session) RunnerProjectUsage(ctx context.Context, runnerID string, project tracker.ProjectID, now time.Time) (int64, int64, error) {
	return runnerfleet.RunnerProjectUsage(ctx, s.transactionHandle(), runnerID, project, now)
}

func (s *session) RunnerBindingAvailable(ctx context.Context, runnerID string, machineID tracker.MachineID, shared bool) error {
	return runnerfleet.RunnerBindingAvailable(ctx, s.transactionHandle(), runnerID, machineID, shared)
}

func (s *session) RunnerIdentityByMachine(ctx context.Context, machine tracker.MachineID, limit int) ([]runnerstore.Identity, error) {
	return runnerfleet.RunnerIdentityByMachine(ctx, s.transactionHandle(), s.readOnly, s.heartbeatIdentity(ctx), machine, limit)
}

func (s *session) RunnerIdentities(ctx context.Context, limit int) ([]runnerstore.Identity, error) {
	return runnerfleet.RunnerIdentities(ctx, s.transactionHandle(), s.readOnly, s.heartbeatIdentity(ctx), limit)
}

func (s *session) RunnerUpdateProjectionPage(ctx context.Context, cursor runnerstore.UpdateProjectionCursor, limit int) ([]runnerstore.UpdateProjection, error) {
	return runnerfleet.RunnerUpdateProjectionPage(ctx, s.transactionHandle(), cursor, limit)
}

func (s *session) RunnerRepositoryList(ctx context.Context, runnerID string) (runnerstore.RepositoryList, error) {
	return runnerfleet.RunnerRepositoryList(ctx, s.transactionHandle(), runnerID)
}

func (s *session) RunnerRepositories(ctx context.Context, runnerID string, limit int) ([]runnerstore.Repository, error) {
	return runnerfleet.RunnerRepositories(ctx, s.transactionHandle(), runnerID, limit)
}

func (s *session) RunnerProjectObservation(ctx context.Context, runnerID string, project tracker.ProjectID, issueID string) (runnerstore.ProjectObservation, []runnerstore.ProjectDiagnosticAttempt, error) {
	return runnerfleet.RunnerProjectObservation(ctx, s.transactionHandle(), runnerID, project, issueID)
}

func (s *session) RunnerProjectObservationRunners(ctx context.Context, project tracker.ProjectID, now time.Time, limit int) ([]string, bool, error) {
	return runnerfleet.RunnerProjectObservationRunners(ctx, s.transactionHandle(), project, now, limit)
}

func (s *session) CreateRunnerEnrollment(ctx context.Context, row runnerstore.Enrollment) error {
	return runnerfleet.CreateRunnerEnrollment(ctx, s.transactionHandle(), row)
}

func (s *session) RevokeRunnerEnrollment(ctx context.Context, id string, at time.Time) error {
	return runnerfleet.RevokeRunnerEnrollment(ctx, s.transactionHandle(), id, at)
}

func (s *session) RedeemRunnerEnrollment(ctx context.Context, id, runnerID string, machineID tracker.MachineID, at time.Time) error {
	return runnerfleet.RedeemRunnerEnrollment(ctx, s.transactionHandle(), id, runnerID, machineID, at)
}

func (s *session) CreateRunnerIdentity(ctx context.Context, row runnerstore.Identity) error {
	return runnerfleet.CreateRunnerIdentity(ctx, s.transactionHandle(), row)
}

func (s *session) ReplaceRunnerProjectObservation(ctx context.Context, row runnerstore.ProjectObservation, attempts []runnerstore.ProjectDiagnosticAttempt) error {
	return runnerfleet.ReplaceRunnerProjectObservation(ctx, s.transactionHandle(), row, attempts)
}

func (s *session) RunnerProviderCatalog(ctx context.Context, projects []tracker.ProjectID, now time.Time) ([]runnerstore.ProviderCatalogModel, error) {
	return runnerfleet.RunnerProviderCatalog(ctx, s.transactionHandle(), projects, now)
}

func (s *session) RunnerProviderReports(ctx context.Context, runnerID string) ([]providercapacity.Report, error) {
	return runnerfleet.RunnerProviderReports(ctx, s.transactionHandle(), runnerID)
}

func (s *session) LockRunnerProviderAccount(ctx context.Context, key runnerstore.ProviderAccountKey, now time.Time) (runnerstore.ProviderAccountCapacity, error) {
	return runnerfleet.LockRunnerProviderAccount(ctx, s.transactionHandle(), key, now)
}

func (s *session) RunnerProviderAccount(ctx context.Context, key runnerstore.ProviderAccountKey, now time.Time) (runnerstore.ProviderAccountCapacity, error) {
	return runnerfleet.RunnerProviderAccount(ctx, s.transactionHandle(), key, now)
}

func (s *session) ReplaceRunnerProviderReports(ctx context.Context, runnerID string, reports []providercapacity.Report) error {
	return runnerfleet.ReplaceRunnerProviderReports(ctx, s.transactionHandle(), s.readOnly, s.heartbeatIdentity(ctx), runnerID, reports)
}

func (s *session) UpdateRunnerCapacityConfig(ctx context.Context, runnerID string, config runnerauth.CapacityConfig) error {
	return runnerfleet.UpdateRunnerCapacityConfig(ctx, s.transactionHandle(), runnerID, config)
}

func (s *session) AssignRunnerLease(ctx context.Context, row runnerstore.LeaseAssignment) error {
	return runnerfleet.AssignRunnerLeaseTracked(ctx, s.transactionHandle(), s.readOnly, s.heartbeatIdentity(ctx), row, s.activeRunnerChangeTracker())
}

func (s *session) UpdateRunnerIdentity(ctx context.Context, row runnerstore.Identity) error {
	return runnerfleet.UpdateRunnerIdentityTracked(ctx, s.transactionHandle(), row, s.changeClock(), s.activeRunnerChangeTracker())
}

func (s *session) UpdateRunnerRouting(ctx context.Context, expectedRevision int64, row runnerstore.Identity) error {
	return runnerfleet.UpdateRunnerRoutingTracked(ctx, s.transactionHandle(), expectedRevision, row, s.changeClock(), s.activeRunnerChangeTracker())
}

func (s *session) RemoveRunnerIdentity(ctx context.Context, id string, at time.Time) error {
	return runnerfleet.RemoveRunnerIdentityTracked(ctx, s.transactionHandle(), id, at, s.activeRunnerChangeTracker())
}

func (s *session) RecordRunnerIdentityEvent(ctx context.Context, row runnerstore.Event) error {
	return runnerfleet.RecordRunnerIdentityEvent(ctx, s.transactionHandle(), row)
}

func (s *session) RequestRunnerRepositories(ctx context.Context, runnerID, requestID string) error {
	return runnerfleet.RequestRunnerRepositories(ctx, s.transactionHandle(), runnerID, requestID)
}

func (s *session) ReplaceRunnerRepositories(ctx context.Context, list runnerstore.RepositoryList, repositories []runnerstore.Repository) error {
	return runnerfleet.ReplaceRunnerRepositories(ctx, s.transactionHandle(), list, repositories)
}

func (s *session) RunnerBackendIsolation(ctx context.Context, runnerID string) (isolation.Report, error) {
	return runnerfleet.RunnerBackendIsolation(ctx, s.transactionHandle(), runnerID)
}

func (s *session) ReplaceRunnerBackendIsolation(ctx context.Context, runnerID string, report isolation.Report) error {
	return runnerfleet.ReplaceRunnerBackendIsolation(ctx, s.transactionHandle(), s.readOnly, s.heartbeatIdentity(ctx), runnerID, report)
}

func (s *session) RunnerSpriteMembershipByEnrollment(ctx context.Context, enrollmentID string) (runnerstore.SpriteMembership, error) {
	return runnerfleet.RunnerSpriteMembershipByEnrollment(ctx, s.transactionHandle(), s.readOnly, enrollmentID)
}

func (s *session) CreateRunnerSpriteMembership(ctx context.Context, row runnerstore.SpriteMembership) error {
	return runnerfleet.CreateRunnerSpriteMembership(ctx, s.transactionHandle(), row)
}

func (s *session) UpdateRunnerSpriteMembership(ctx context.Context, row runnerstore.SpriteMembership) error {
	return runnerfleet.UpdateRunnerSpriteMembership(ctx, s.transactionHandle(), row)
}

func (s *session) RunnerHasUnreleasedLease(ctx context.Context, runnerID string) (bool, error) {
	return runnerfleet.RunnerHasUnreleasedLease(ctx, s.transactionHandle(), runnerID)
}

func (s *session) RunnerHasUnreleasedProjectLease(ctx context.Context, runnerID string, project tracker.ProjectID) (bool, error) {
	return runnerfleet.RunnerHasUnreleasedProjectLease(ctx, s.transactionHandle(), runnerID, project)
}

func (s *session) ProviderCapacityDeclarations(ctx context.Context) ([]providercapacity.Declaration, error) {
	return runnerfleet.ProviderCapacityDeclarations(ctx, s.transactionHandle())
}

func (s *session) ReplaceProviderCapacityDeclarations(ctx context.Context, declarations []providercapacity.Declaration, now time.Time) error {
	return runnerfleet.ReplaceProviderCapacityDeclarations(ctx, s.transactionHandle(), declarations, now)
}

func (s *session) ClearProviderCapacityOutages(ctx context.Context, filter runnerstore.ProviderCapacityClearFilter, now time.Time) (runnerstore.ProviderCapacityClearCounts, error) {
	return runnerfleet.ClearProviderCapacityOutages(ctx, s.transactionHandle(), filter, now)
}

func (s *session) changeClock() time.Time {
	if s.leaseClock != nil {
		return s.leaseClock().UTC()
	}
	return time.Now().UTC()
}

func (s *session) activeRunnerChangeTracker() *runnerfleet.ChangeTracker {
	if s.flushesBoardDeltas && !s.readOnly {
		return &s.runnerChanges
	}
	return nil
}

func (s *session) flushRunnerDeltas(ctx context.Context) (bool, error) {
	if !s.flushesBoardDeltas || s.readOnly {
		return false, nil
	}
	return s.runnerChanges.Flush(ctx, s.transactionHandle(), s.changeClock())
}

func (s *session) RunnerChangeDeliveryState(ctx context.Context, subjects []viewstore.BoardDeliverySubject, now time.Time) (runnerstore.RunnerDeliveryState, error) {
	return runnerfleet.RunnerChangeDeliveryState(ctx, s.transactionHandle(), subjects, now)
}

func (s *session) RunnerChangeDeltas(ctx context.Context, after, head int64, runnerIDs []string, limit int) ([]runnerstore.ChangeDelta, error) {
	return runnerfleet.RunnerChangeDeltas(ctx, s.transactionHandle(), after, head, runnerIDs, limit)
}

func (s *session) RunnerWaitRecords(ctx context.Context, runnerIDs []string, now time.Time) ([]runnerstore.WaitRunnerRecord, error) {
	return runnerfleet.RunnerWaitRecords(ctx, s.transactionHandle(), runnerIDs, now)
}

var _ runnerstore.Reader = (*session)(nil)
var _ runnerstore.Writer = (*session)(nil)
var _ runnerstore.ProviderDeclarationReader = (*session)(nil)
var _ runnerstore.ProviderDeclarationWriter = (*session)(nil)
var _ runnerstore.ProviderOutageClearer = (*session)(nil)
