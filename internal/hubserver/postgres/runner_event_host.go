package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/reportrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerevents"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnersession"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type runnerEventHost struct {
	session *session
}

func (h runnerEventHost) Organization() tracker.OrganizationID { return h.session.organization }
func (h runnerEventHost) ReadOnly() bool                       { return h.session.readOnly }
func (h runnerEventHost) LeaseClock() func() time.Time         { return h.session.leaseClock }
func (h runnerEventHost) DB() pgquery.DBTX                     { return h.session.db }
func (h runnerEventHost) AccessLock() string                   { return h.session.accessLock() }
func (h runnerEventHost) ClearCollaborationLocked()            { h.session.collaborationLocked = false }
func (h runnerEventHost) ArchiveAccountingLocked() bool        { return h.session.archiveAccountingLocked }
func (h runnerEventHost) SetArchiveAccountingLocked(v bool)    { h.session.archiveAccountingLocked = v }
func (h runnerEventHost) ArchiveCounterLocked() bool           { return h.session.archiveCounterLocked }
func (h runnerEventHost) SetArchiveCounterLocked(v bool)       { h.session.archiveCounterLocked = v }
func (h runnerEventHost) SetArchiveBillingPresent(v bool)      { h.session.archiveBillingPresent = v }
func (h runnerEventHost) Writer() tenantstore.Writer           { return h.session }
func (h runnerEventHost) Sessions() runnersession.Writer       { return h.session }

func (h runnerEventHost) RememberTokenGrant(grant accessstore.TokenGrant) {
	if h.session.tokenGrants == nil {
		h.session.tokenGrants = map[projectAccessKey]accessstore.TokenGrant{}
	}
	h.session.tokenGrants[projectAccessKey{principal: grant.TokenID, project: grant.ProjectID}] = grant
}

func (h runnerEventHost) QueueBoardDeltas(batch *pgx.Batch) (bool, func(context.Context) error) {
	if len(h.session.boardDeltas) == 0 {
		return false, nil
	}
	return true, h.session.queueBoardDeltas(batch)
}

func (h runnerEventHost) MarkRunnerOccupiedSlots(runnerID string) {
	if tracker := h.session.activeRunnerChangeTracker(); tracker != nil {
		tracker.MarkOccupiedSlots(runnerID, false)
	}
}

func (h runnerEventHost) AttemptReceiptSequences(ctx context.Context, id string, sequences []int64) ([]int64, error) {
	return h.session.AttemptReceiptSequences(ctx, id, sequences)
}

func (h runnerEventHost) BillingPopulation(ctx context.Context, metric string, now time.Time, connected time.Duration) (int64, bool, error) {
	return h.session.BillingPopulation(ctx, metric, now, connected)
}

func (h runnerEventHost) ArchiveObjectByReference(ctx context.Context, reference attachment.ArchiveReference) (artifactstore.ArchiveObject, error) {
	return h.session.ArchiveObjectByReference(ctx, reference)
}

func (h runnerEventHost) ArchiveObjectByKey(ctx context.Context, key string) (artifactstore.ArchiveObject, error) {
	return h.session.ArchiveObjectByKey(ctx, key)
}

func (h runnerEventHost) ChargeArchiveObject(ctx context.Context, id string, limit int64) (billingstore.UsageResult, error) {
	return h.session.ChargeArchiveObject(ctx, id, limit)
}

func (h runnerEventHost) RegisterSessionWorkerProcess(ctx context.Context, receipt pgquery.RunnerProcessReceipt, at time.Time) (pgquery.RunnerProcessReceipt, error) {
	return h.session.RegisterSessionWorkerProcess(ctx, receipt, at)
}

func (h runnerEventHost) QueueCreateComment(ctx context.Context, batch *pgx.Batch, record corestore.Comment) error {
	s := &session{organization: h.session.organization, queries: pgquery.New(runnerevents.AffectedQueue{Queue: runnerevents.Queue{Batch: batch}})}
	_, err := s.CreateComment(ctx, record)
	return err
}

func (h runnerEventHost) QueueCollaborationVersion(ctx context.Context, batch *pgx.Batch, record eventstore.CollaborationVersion) error {
	s := &session{organization: h.session.organization, queries: pgquery.New(runnerevents.Queue{Batch: batch})}
	_, err := s.insertRecordCollaborationVersion(ctx, record)
	return err
}

func (h runnerEventHost) ValidateBillingCost(record billingstore.CostObservation) error {
	return h.session.validateBillingCost(record)
}

func (h runnerEventHost) QueueRecordBillingCosts(ctx context.Context, batch *pgx.Batch, records []billingstore.CostObservation, states map[string]*runnerevents.CostState) ([]bool, error) {
	s := &session{organization: h.session.organization, db: runnerevents.Queue{Batch: batch}}
	return s.recordBillingCosts(ctx, records, states)
}

func (h runnerEventHost) QueueRefreshReportUsage(ctx context.Context, batch *pgx.Batch, records []billingstore.CostObservation) error {
	s := &session{organization: h.session.organization, db: runnerevents.Queue{Batch: batch}}
	return s.RefreshReportUsage(ctx, records)
}

func (h runnerEventHost) QueueRecordAttemptUsage(ctx context.Context, batch *pgx.Batch, report reportstore.AttemptUsage) error {
	s := &session{organization: h.session.organization, db: runnerevents.Queue{Batch: batch}, leaseClock: h.session.leaseClock, readOnly: h.session.readOnly}
	return s.RecordAttemptUsage(ctx, report)
}

func (h runnerEventHost) QueueExecutionCheckChanges(ctx context.Context, batch *pgx.Batch, project tracker.ProjectID, attempt, revision, round string, checkedAt time.Time, changes []tracker.ExecutionCheckUpdate) error {
	s := &session{organization: h.session.organization, db: runnerevents.Queue{Batch: batch}}
	return s.RecordExecutionCheckChanges(ctx, project, attempt, revision, round, checkedAt, changes)
}

func (h runnerEventHost) RecordActivityNotice(record eventstore.Event) error {
	return h.session.recordActivityNotice(record)
}

func (h runnerEventHost) CheckReceipt(record eventstore.Receipt) error {
	return h.session.checkReceipt(record)
}

func (h runnerEventHost) RecordAttemptHumanAction(project tracker.ProjectID, item tracker.NativeWorkItemID, event leasestore.AttemptEvent) error {
	return h.session.recordAttemptHumanAction(project, item, event)
}

func (runnerEventHost) AttemptIdentityColumns() (string, string) {
	return attemptIdentitySelect, attemptIdentitySelectAliased
}

func (runnerEventHost) AttemptFromPG(row pgquery.NativeAttempt) leasestore.Attempt {
	return attemptFromPG(row)
}

func (runnerEventHost) PopulateInsertAttemptIdentity(identity leasestore.AttemptIdentity, params *pgquery.InsertLeaseAttemptParams) {
	newAttemptIdentityColumns(identity).insert(params)
}

func (runnerEventHost) PopulateAdvanceAttemptIdentity(identity leasestore.AttemptIdentity, params *pgquery.AdvanceLeaseAttemptParams) {
	newAttemptIdentityColumns(identity).advance(params)
}

func (runnerEventHost) MergeAttemptIdentityRow(row *pgquery.NativeAttempt, sequence int64, update leasestore.AttemptIdentity) {
	mergeAttemptIdentityRow(row, sequence, update)
}

func (runnerEventHost) AttemptFailureParams(failure *leasestore.AttemptFailure) (runnerevents.AttemptFailureColumns, error) {
	columns, err := attemptFailureParams(failure)
	return runnerevents.AttemptFailureColumns{Recorded: columns.recorded, Example: columns.example, Class: columns.class, LandingObservedAt: columns.landingObservedAt}, err
}

func (runnerEventHost) EventRecord(row pgquery.CollaborationEvent) eventstore.Event {
	return eventRecord(row)
}

func (runnerEventHost) CollaborationVersionRecord(row pgquery.CollaborationVersion) eventstore.CollaborationVersion {
	return collaborationVersionRecord(row)
}

func (runnerEventHost) ProjectPolicyCurrentRecord(row pgquery.PolicyGetProjectCurrentRow) policystore.Revision {
	return projectPolicyCurrentRecord(row)
}

func (runnerEventHost) ReportEventProjectionSQL() (string, string) {
	return reportrecords.EventProjectionSQL()
}

func (runnerEventHost) ReportEventProjectionArgs(p *reportstore.EventProjection) []any {
	return reportrecords.EventProjectionArgs(p)
}

func (runnerEventHost) ScanReportEventProjection(row interface{ Scan(...any) error }) (reportstore.EventProjection, error) {
	return reportrecords.ScanEventProjection(row)
}

func (runnerEventHost) RunnerSessionColumns() string {
	return runnerfleet.SessionColumns
}

func (runnerEventHost) ScanRunnerSession(row interface{ Scan(...any) error }) (runnersession.Record, error) {
	return runnerfleet.ScanSession(row)
}
