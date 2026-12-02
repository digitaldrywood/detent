package postgres

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/hostmetrics"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/skills"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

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

func (s *session) PruneRunnerHostMetrics(ctx context.Context, cutoff time.Time, limit int) error {
	return runnerfleet.PruneRunnerHostMetrics(ctx, s.transactionHandle(), cutoff, limit)
}

func (s *session) RunnerUpdateRequest(ctx context.Context, requestID string) (runnerstore.UpdateRequestRecord, error) {
	return runnerfleet.RunnerUpdateRequest(ctx, s.transactionHandle(), requestID)
}

func (s *session) RunnerUpdateState(ctx context.Context, runnerID string) (runnerstore.UpdateState, error) {
	return runnerfleet.RunnerUpdateState(ctx, s.transactionHandle(), runnerID)
}

func (s *session) LockRunnerUpdate(ctx context.Context, runnerID string) error {
	return runnerfleet.LockRunnerUpdate(ctx, s.transactionHandle(), runnerID)
}

func (s *session) RunnerUrgentUpdate(ctx context.Context) (runnerstore.UrgentUpdate, error) {
	return runnerfleet.RunnerUrgentUpdate(ctx, s.transactionHandle())
}

func (s *session) CreateRunnerUpdateRequest(ctx context.Context, record runnerstore.UpdateRequestRecord) error {
	return runnerfleet.CreateRunnerUpdateRequest(ctx, s.transactionHandle(), record)
}

func (s *session) SetRunnerUpdateDesired(ctx context.Context, runnerID string, expectedRevision int64, requestID string) error {
	identity, err := s.RunnerIdentity(ctx, runnerID)
	if err != nil {
		return err
	}
	return runnerfleet.SetRunnerUpdateDesired(ctx, s.transactionHandle(), identity, runnerID, expectedRevision, requestID)
}

func (s *session) ReplaceRunnerUpdateObservation(ctx context.Context, runnerID string, observation *runnerauth.UpdateObservation) error {
	identity, err := s.RunnerIdentity(ctx, runnerID)
	if err != nil {
		return err
	}
	return runnerfleet.ReplaceRunnerUpdateObservation(ctx, s.transactionHandle(), identity, runnerID, observation)
}

func (s *session) SetRunnerUrgentUpdate(ctx context.Context, expectedRevision int64, requestID string, now time.Time) error {
	return runnerfleet.SetRunnerUrgentUpdate(ctx, s.transactionHandle(), expectedRevision, requestID, now)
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
