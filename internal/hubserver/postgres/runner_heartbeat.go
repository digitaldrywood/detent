package postgres

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type runnerHeartbeatIdentityKey struct{}
type runnerHeartbeatIdentity struct {
	session  *session
	identity *runnerstore.Identity
}
type runnerHeartbeatSession struct {
	*session
	preloaded                             bool
	identity                              runnerstore.Identity
	problems                              []runnerauth.Problem
	problemsChanged                       bool
	repositories                          runnerstore.RepositoryList
	hasRepositories, hasUpdate, hasUrgent bool
}

func (r *Repository) WriteRunnerHeartbeat(ctx context.Context, organization tracker.OrganizationID, credentialID, runnerID string, write func(context.Context, tenantstore.Writer) error) error {
	return r.writeRunnerCommand(ctx, organization, credentialID, runnerID, true, write)
}

func (r *Repository) WriteRunnerCommand(ctx context.Context, organization tracker.OrganizationID, credentialID, runnerID string, write func(context.Context, tenantstore.Writer) error) error {
	return r.writeRunnerCommand(ctx, organization, credentialID, runnerID, false, write)
}

func (r *Repository) writeRunnerCommand(ctx context.Context, organization tracker.OrganizationID, credentialID, runnerID string, preload bool, write func(context.Context, tenantstore.Writer) error) (resultErr error) {
	if _, ok := ctx.Value(readRequestKey{}).(*readRequest); ok {
		return corestore.ErrTenantMismatch
	}
	release, err := r.acquire(ctx, corestore.Serving)
	if err != nil {
		return err
	}
	defer release()
	initial := new(pgx.Batch)
	initial.Queue(runnerfleet.IdentitySelect+`token_id=$2 FOR UPDATE`, organization, credentialID)
	if preload {
		initial.Queue(runnerfleet.HeartbeatPreloadSQL, organization, runnerID)
	}
	tx, results, err := r.runtime.pools.BeginBatch(ctx, pgtransport.Scope{Organization: organization}, pgtransport.Options{}, initial)
	if err != nil {
		return mapError(ctx, err)
	}
	defer func() { resultErr = errors.Join(resultErr, mapError(ctx, tx.Rollback(ctx))) }()
	identity, err := runnerfleet.ScanIdentity(ctx, results.QueryRow())
	if err != nil {
		if errors.Is(err, corestore.ErrNotFound) {
			err = accessstore.ErrDenied
		}
		return errors.Join(err, results.Close())
	}
	if identity.RunnerID != runnerID {
		return errors.Join(accessstore.ErrDenied, results.Close())
	}
	db := timedQueries{DBTX: tx}
	h := &runnerHeartbeatSession{session: &session{organization: organization, leaseClock: r.leaseClock, db: db, queries: pgquery.New(db), flushesBoardDeltas: true}, identity: identity, preloaded: preload}
	if preload {
		rows, err := runnerfleet.ReadHeartbeatRows(ctx, organization, identity.RunnerID, results)
		if err != nil {
			return errors.Join(err, results.Close())
		}
		h.hasRepositories, h.hasUpdate, h.hasUrgent = rows.HasRepositories, rows.HasUpdate, rows.HasUrgent
		h.repositories, h.problems = rows.Repositories, rows.Problems
	}
	if err := results.Close(); err != nil {
		return mapError(ctx, err)
	}
	h.credentials = make(map[string]accessstore.Credential)
	if _, err := h.AccessCredential(ctx, credentialID); err != nil {
		if errors.Is(err, corestore.ErrNotFound) {
			err = accessstore.ErrDenied
		}
		return err
	}
	h.identity.ProjectIDs, err = runnerfleet.RoutingProjects(ctx, h.transactionHandle(), &h.identity, runnerstore.MaxRunnerProjectList)
	if err != nil {
		return err
	}
	ctx = context.WithValue(ctx, runnerHeartbeatIdentityKey{}, runnerHeartbeatIdentity{session: h.session, identity: &h.identity})
	if err := write(ctx, h); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	hasDelivery := len(h.boardDeltas) != 0
	if err := h.flushBoardDeltas(ctx); err != nil {
		return err
	}
	runnerWrote, err := h.flushRunnerDeltas(ctx)
	if err != nil {
		return err
	}
	hasDelivery = hasDelivery || runnerWrote
	err = tx.Commit(ctx)
	if err == nil && hasDelivery {
		r.notifyBoardCommit()
	}
	return mapError(ctx, err)
}

func (h *runnerHeartbeatSession) RunnerProjects(_ context.Context, id string, limit int) ([]tracker.ProjectID, error) {
	if id != h.identity.RunnerID {
		return nil, corestore.ErrNotFound
	}
	if limit < 1 || limit > runnerstore.MaxRunnerProjectList {
		return nil, corestore.ErrInvalidPage
	}
	if len(h.identity.ProjectIDs) > limit {
		return nil, runnerstore.ErrLimitExceeded
	}
	return append([]tracker.ProjectID{}, h.identity.ProjectIDs...), nil
}
func (h *runnerHeartbeatSession) RunnerProblems(ctx context.Context, id string) ([]runnerauth.Problem, error) {
	if !h.preloaded {
		return h.session.RunnerProblems(ctx, id)
	}
	if id != h.identity.RunnerID {
		return nil, corestore.ErrNotFound
	}
	if h.problemsChanged {
		return h.session.RunnerProblems(ctx, id)
	}
	return append([]runnerauth.Problem{}, h.problems...), nil
}
func (h *runnerHeartbeatSession) RunnerRepositoryList(ctx context.Context, id string) (runnerstore.RepositoryList, error) {
	if !h.preloaded {
		return h.session.RunnerRepositoryList(ctx, id)
	}
	if id != h.identity.RunnerID || !h.hasRepositories {
		return runnerstore.RepositoryList{}, corestore.ErrNotFound
	}
	return h.repositories, nil
}
func (h *runnerHeartbeatSession) RunnerUpdateState(ctx context.Context, id string) (runnerstore.UpdateState, error) {
	if h.preloaded && id == h.identity.RunnerID && !h.hasUpdate {
		return runnerstore.UpdateState{OrganizationID: h.organization, RunnerID: id}, nil
	}
	return h.session.RunnerUpdateState(ctx, id)
}
func (h *runnerHeartbeatSession) RunnerUrgentUpdate(ctx context.Context) (runnerstore.UrgentUpdate, error) {
	if h.preloaded && !h.hasUrgent {
		return runnerstore.UrgentUpdate{OrganizationID: h.organization}, nil
	}
	return h.session.RunnerUrgentUpdate(ctx)
}
func (h *runnerHeartbeatSession) ReplaceRunnerUpdateObservation(ctx context.Context, id string, report *runnerauth.UpdateObservation) error {
	if report == nil && h.preloaded && id == h.identity.RunnerID && !h.hasUpdate {
		return nil
	}
	if err := h.session.ReplaceRunnerUpdateObservation(ctx, id, report); err != nil {
		return err
	}
	if id == h.identity.RunnerID {
		h.hasUpdate = true
	}
	return nil
}

func (h *runnerHeartbeatSession) LockRunnerUpdate(_ context.Context, id string) error {
	if id != h.identity.RunnerID {
		return corestore.ErrNotFound
	}
	return nil
}

func (h *runnerHeartbeatSession) UpdateRunnerIdentity(ctx context.Context, row runnerstore.Identity) error {
	if row.RunnerID == h.identity.RunnerID {
		changedFields := runnerfleet.IdentityChangedFields(h.identity.LastHeartbeatAt, h.identity.State, h.identity.CapacityLimit, row)
		if h.flushesBoardDeltas && !h.readOnly && slices.Contains(changedFields, "connection_status") {
			now := h.changeClock()
			records, err := runnerfleet.RunnerWaitRecords(ctx, h.transactionHandle(), []string{row.RunnerID}, now)
			if err != nil {
				return err
			}
			if len(records) == 1 {
				obs, _ := records[0].Observe(now)
				h.markRunnerPriorState(row.RunnerID, obs)
			}
		}
		if err := runnerfleet.UpdateRunnerIdentity(ctx, h.transactionHandle(), row); err != nil {
			return err
		}
		h.markRunnerChanged(row.RunnerID, changedFields...)
		h.identity.DisplayName = row.DisplayName
		h.identity.CapacityLimit = row.CapacityLimit
		h.identity.ReportedCapacity = row.ReportedCapacity
		h.identity.OS = row.OS
		h.identity.Architecture = row.Architecture
		h.identity.LastHeartbeatAt = pgtransport.Timestamp(row.LastHeartbeatAt)
		h.identity.ExpiresAt = pgtransport.Timestamp(row.ExpiresAt)
		return nil
	}
	return h.session.UpdateRunnerIdentity(ctx, row)
}

func (h *runnerHeartbeatSession) SetRunnerUpdateDesired(ctx context.Context, id string, revision int64, requestID string) error {
	if err := h.session.SetRunnerUpdateDesired(ctx, id, revision, requestID); err != nil {
		return err
	}
	if id == h.identity.RunnerID {
		h.identity.Revision = revision + 1
		h.hasUpdate = true
	}
	return nil
}

func (h *runnerHeartbeatSession) UpdateRunnerCapacityConfig(ctx context.Context, id string, config runnerauth.CapacityConfig) error {
	if err := h.session.UpdateRunnerCapacityConfig(ctx, id, config); err != nil {
		return err
	}
	if id == h.identity.RunnerID {
		config.ObservedAt = pgtransport.Timestamp(config.ObservedAt)
		h.identity.CapacityConfig = &config
	}
	return nil
}

func (h *runnerHeartbeatSession) ReplaceRunnerProblems(ctx context.Context, id string, problems []runnerauth.Problem) error {
	if err := h.session.ReplaceRunnerProblems(ctx, id, problems); err != nil {
		return err
	}
	if id == h.identity.RunnerID {
		h.problemsChanged = true
	}
	return nil
}

func (h *runnerHeartbeatSession) UpdateRunnerRouting(ctx context.Context, revision int64, row runnerstore.Identity) error {
	if err := h.session.UpdateRunnerRouting(ctx, revision, row); err != nil {
		return err
	}
	if row.RunnerID != h.identity.RunnerID {
		return nil
	}
	current, err := runnerfleet.ScanIdentity(ctx, h.db.QueryRow(ctx, runnerfleet.IdentitySelect+`runner_id=$2`, h.organization, row.RunnerID))
	if err != nil {
		return err
	}
	current.ProjectIDs, err = runnerfleet.RoutingProjects(ctx, h.transactionHandle(), &current, runnerstore.MaxRunnerProjectList)
	if err != nil {
		return err
	}
	h.identity = current
	return nil
}

func (h *runnerHeartbeatSession) RemoveRunnerIdentity(ctx context.Context, id string, at time.Time) error {
	if err := h.session.RemoveRunnerIdentity(ctx, id, at); err != nil {
		return err
	}
	if id == h.identity.RunnerID {
		at = pgtransport.Timestamp(at)
		h.identity.RemovedAt = &at
		h.identity.Revision++
	}
	return nil
}

type runnerHeartbeatSnapshotKey struct{}

type runnerHeartbeatSnapshot struct {
	*runnerHeartbeatSession
	machine  leasestore.Machine
	project  tracker.ProjectID
	allowed  bool
	now      time.Time
	policyID string
	slots    []runnerauth.ClaimSlot
}

func (r *Repository) ReadRunnerHeartbeatSnapshot(ctx context.Context, organization tracker.OrganizationID, credentialID, runnerID string, project tracker.ProjectID, clock func() time.Time, read func(context.Context, tenantstore.Reader, time.Time) error) error {
	if clock == nil || project == "" || credentialID == "" || runnerID == "" {
		return corestore.ErrInvalidPage
	}
	if _, nested := ctx.Value(readRequestKey{}).(*readRequest); nested {
		return corestore.ErrTenantMismatch
	}
	return r.transactionIsolation(ctx, organization, corestore.Serving, true, pgx.RepeatableRead, func(s *session) error {
		now := clock().UTC()
		if now.IsZero() {
			return corestore.ErrInvalidPage
		}
		identity, credential, err := runnerfleet.ReadHeartbeatSnapshotIdentity(ctx, s.transactionHandle(), credentialID, runnerID)
		if err != nil {
			return err
		}
		s.credentials = map[string]accessstore.Credential{credentialID: credential}
		h := &runnerHeartbeatSnapshot{runnerHeartbeatSession: &runnerHeartbeatSession{session: s, identity: identity, preloaded: true}, project: project, now: now}
		if err := h.readSnapshotRows(ctx); err != nil {
			return err
		}
		snapshotCtx := context.WithValue(ctx, runnerHeartbeatIdentityKey{}, runnerHeartbeatIdentity{session: s, identity: &h.identity})
		snapshotCtx = context.WithValue(snapshotCtx, runnerHeartbeatSnapshotKey{}, h)
		return read(snapshotCtx, h, now)
	})
}

func (h *runnerHeartbeatSnapshot) Machine(ctx context.Context, id string) (leasestore.Machine, error) {
	if id == h.machine.ID {
		return h.machine, nil
	}
	return h.session.Machine(ctx, id)
}

func (h *runnerHeartbeatSnapshot) RunnerProjectAuthorized(ctx context.Context, runner string, project tracker.ProjectID, now time.Time) (bool, error) {
	if runner == h.identity.RunnerID && project == h.project && now.Equal(h.now) {
		return h.allowed, nil
	}
	return h.session.RunnerProjectAuthorized(ctx, runner, project, now)
}

func (h *runnerHeartbeatSnapshot) readSnapshotRows(ctx context.Context) error {
	rows, err := runnerfleet.ReadHeartbeatSnapshotRows(ctx, h.transactionHandle(), &h.identity, h.project, h.now)
	if err != nil {
		return err
	}
	h.machine = rows.Machine
	h.policyID = rows.PolicyID
	h.allowed = rows.Allowed
	h.hasRepositories = rows.HasRepositories
	h.hasUpdate = rows.HasUpdate
	h.hasUrgent = rows.HasUrgent
	h.repositories = rows.Repositories
	h.slots = rows.Slots
	return nil
}
