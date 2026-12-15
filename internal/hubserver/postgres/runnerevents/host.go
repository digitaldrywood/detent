package runnerevents

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnersession"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type AttemptFailureColumns struct {
	Recorded          bool
	Example           *string
	Class             *string
	LandingObservedAt *time.Time
}

type CostState struct {
	Revision          int64
	Hash, Attribution string
	Amount            pgtype.Int8
	Voided, Found     bool
	Overlap           bool
}

type Host interface {
	Organization() tracker.OrganizationID
	ReadOnly() bool
	LeaseClock() func() time.Time
	DB() pgquery.DBTX
	AccessLock() string
	RememberTokenGrant(grant accessstore.TokenGrant)
	ClearCollaborationLocked()
	ArchiveAccountingLocked() bool
	SetArchiveAccountingLocked(locked bool)
	ArchiveCounterLocked() bool
	SetArchiveCounterLocked(locked bool)
	SetArchiveBillingPresent(present bool)
	QueueBoardDeltas(batch *pgx.Batch) (bool, func(context.Context) error)
	MarkRunnerOccupiedSlots(runnerID string)

	Writer() tenantstore.Writer
	Sessions() runnersession.Writer
	AttemptReceiptSequences(ctx context.Context, id string, sequences []int64) ([]int64, error)
	BillingPopulation(ctx context.Context, metric string, now time.Time, connected time.Duration) (int64, bool, error)
	ArchiveObjectByReference(ctx context.Context, reference attachment.ArchiveReference) (artifactstore.ArchiveObject, error)
	ArchiveObjectByKey(ctx context.Context, key string) (artifactstore.ArchiveObject, error)
	ChargeArchiveObject(ctx context.Context, id string, limit int64) (billingstore.UsageResult, error)
	RegisterSessionWorkerProcess(ctx context.Context, receipt pgquery.RunnerProcessReceipt, at time.Time) (pgquery.RunnerProcessReceipt, error)

	QueueCreateComment(ctx context.Context, batch *pgx.Batch, record corestore.Comment) error
	QueueCollaborationVersion(ctx context.Context, batch *pgx.Batch, record eventstore.CollaborationVersion) error
	ValidateBillingCost(record billingstore.CostObservation) error
	QueueRecordBillingCosts(ctx context.Context, batch *pgx.Batch, records []billingstore.CostObservation, states map[string]*CostState) ([]bool, error)
	QueueRefreshReportUsage(ctx context.Context, batch *pgx.Batch, records []billingstore.CostObservation) error
	QueueRecordAttemptUsage(ctx context.Context, batch *pgx.Batch, report reportstore.AttemptUsage) error
	QueueExecutionCheckChanges(ctx context.Context, batch *pgx.Batch, project tracker.ProjectID, attempt, revision, round string, checkedAt time.Time, changes []tracker.ExecutionCheckUpdate) error
	RecordActivityNotice(record eventstore.Event) error
	CheckReceipt(record eventstore.Receipt) error
	RecordAttemptHumanAction(project tracker.ProjectID, item tracker.NativeWorkItemID, event leasestore.AttemptEvent) error

	AttemptIdentityColumns() (plain, aliased string)
	AttemptFromPG(row pgquery.NativeAttempt) leasestore.Attempt
	PopulateInsertAttemptIdentity(identity leasestore.AttemptIdentity, params *pgquery.InsertLeaseAttemptParams)
	PopulateAdvanceAttemptIdentity(identity leasestore.AttemptIdentity, params *pgquery.AdvanceLeaseAttemptParams)
	MergeAttemptIdentityRow(row *pgquery.NativeAttempt, sequence int64, update leasestore.AttemptIdentity)
	AttemptFailureParams(failure *leasestore.AttemptFailure) (AttemptFailureColumns, error)
	EventRecord(row pgquery.CollaborationEvent) eventstore.Event
	CollaborationVersionRecord(row pgquery.CollaborationVersion) eventstore.CollaborationVersion
	ProjectPolicyCurrentRecord(row pgquery.PolicyGetProjectCurrentRow) policystore.Revision
	ReportEventProjectionSQL() (insertSQL, selectSQL string)
	ReportEventProjectionArgs(p *reportstore.EventProjection) []any
	ScanReportEventProjection(row interface{ Scan(...any) error }) (reportstore.EventProjection, error)
	RunnerSessionColumns() string
	ScanRunnerSession(row interface{ Scan(...any) error }) (runnersession.Record, error)
}
