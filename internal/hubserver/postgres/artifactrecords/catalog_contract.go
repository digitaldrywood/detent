package artifactrecords

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type CatalogSession struct {
	tx       pgcore.Transaction
	readOnly bool
}

func NewCatalogSession(tx pgcore.Transaction, readOnly bool) *CatalogSession {
	return &CatalogSession{tx: tx, readOnly: readOnly}
}

func checkPage(limit int) error {
	if limit < 1 || limit > corestore.MaxPageSize {
		return corestore.ErrInvalidPage
	}
	return nil
}

func recordTime(value time.Time) time.Time {
	if value.IsZero() {
		return time.Now().UTC().Truncate(time.Microsecond)
	}
	return value.UTC().Truncate(time.Microsecond)
}

type CatalogManifestIntent = pgquery.ArtifactCatalogManifestIntent
type CatalogManifestIntentInput = pgquery.CatalogManifestIntentParams
type CatalogManifestIntentsInput = pgquery.CatalogManifestIntentsParams

type CatalogUpload = pgquery.ArtifactCatalogUpload
type CatalogObject = pgquery.ArtifactCatalogObject
type CatalogManifest = pgquery.ArtifactCatalogManifest
type CatalogPublication = pgquery.ArtifactCatalogPublication
type CatalogTrafficReceipt = pgquery.ArtifactCatalogTrafficReceipt
type CatalogTrafficBucket = pgquery.ArtifactCatalogTraffic
type CatalogTrafficSettings = pgquery.ArtifactCatalogTrafficSetting
type CatalogUsage = pgquery.ArtifactCatalogUsage
type CatalogUploadInput = pgquery.CatalogUploadParams
type CatalogUploadByKeyInput = pgquery.CatalogUploadByKeyParams
type CatalogObjectInput = pgquery.CatalogObjectParams
type CatalogManifestInput = pgquery.CatalogManifestParams
type CatalogPublicationInput = pgquery.CatalogPublicationParams
type CatalogObjectsInput = pgquery.CatalogObjectsParams
type PendingCatalogPublicationsInput = pgquery.PendingCatalogPublicationsParams
type CatalogRetentionCandidatesInput = pgquery.CatalogRetentionCandidatesParams
type CatalogTrafficSettingsInput = pgquery.CatalogTrafficSettingsParams
type CatalogTrafficInput = pgquery.CatalogTrafficParams

type CatalogReader interface {
	ScopedCatalogPolicies(context.Context, ScopedCatalogPoliciesInput) ([]CatalogBinding, error)
	CatalogServiceUsage(context.Context, CatalogServiceUsageInput) (CatalogUsage, error)
	CatalogPolicy(context.Context, CatalogPolicyInput) (CatalogBinding, error)
	ScopedCatalogPublications(context.Context, ScopedCatalogPublicationsInput) ([]CatalogPublication, error)
	ScopedCatalogTrafficBuckets(context.Context, ScopedCatalogTrafficBucketsInput) ([]CatalogTrafficBucket, error)
	ScopedCatalogTrafficReceipts(context.Context, ScopedCatalogTrafficReceiptsInput) ([]CatalogTrafficReceipt, error)
	ScopedCatalogSettings(context.Context, ScopedCatalogSettingsInput) ([]CatalogTrafficSettings, error)

	CatalogServiceUploads(context.Context, CatalogServiceUploadsInput) ([]CatalogUpload, error)
	CatalogServiceBinding(context.Context, CatalogServiceBindingInput) (CatalogBinding, error)
	CatalogServiceTraffic(context.Context, CatalogServiceTrafficInput) (CatalogTrafficUsage, error)
	ScopedCatalogUploads(context.Context, ScopedCatalogUploadsInput) ([]CatalogUpload, error)
	ScopedPendingCatalogManifests(context.Context, ScopedPendingCatalogManifestsInput) ([]CatalogManifest, error)
	ScopedCatalogRetention(context.Context, ScopedCatalogRetentionInput) ([]CatalogUpload, error)
	ScopedCatalogObjects(context.Context, ScopedCatalogObjectsInput) ([]CatalogObject, error)
	ScopedCatalogManifests(context.Context, ScopedCatalogManifestsInput) ([]CatalogManifest, error)
	ScopedCatalogIntents(context.Context, ScopedCatalogIntentsInput) ([]CatalogManifestIntent, error)

	CatalogManifestIntent(context.Context, CatalogManifestIntentInput) (CatalogManifestIntent, error)
	CatalogManifestIntents(context.Context, CatalogManifestIntentsInput) ([]CatalogManifestIntent, error)
	CatalogUsage(context.Context) (CatalogUsage, error)
	CatalogUpload(context.Context, CatalogUploadInput) (CatalogUpload, error)
	CatalogUploadByKey(context.Context, CatalogUploadByKeyInput) (CatalogUpload, error)
	CatalogObject(context.Context, CatalogObjectInput) (CatalogObject, error)
	CatalogManifest(context.Context, CatalogManifestInput) (CatalogManifest, error)
	CatalogPublication(context.Context, CatalogPublicationInput) (CatalogPublication, error)
	CatalogObjects(context.Context, CatalogObjectsInput) ([]CatalogObject, error)
	PendingCatalogPublications(context.Context, PendingCatalogPublicationsInput) ([]CatalogPublication, error)
	CatalogRetentionCandidates(context.Context, CatalogRetentionCandidatesInput) ([]CatalogUpload, error)
	CatalogTrafficSettings(context.Context, CatalogTrafficSettingsInput) (CatalogTrafficSettings, error)
	CatalogTraffic(context.Context, CatalogTrafficInput) ([]CatalogTrafficBucket, error)
}

type CatalogWriter interface {
	BeginCatalogObjectWrite(context.Context, CatalogWrite) (CatalogObject, error)
	FinishCatalogObjectWrite(context.Context, CatalogWrite) (CatalogObject, error)
	BeginCatalogManifestWrite(context.Context, CatalogWrite) (CatalogManifestIntent, error)
	FinishCatalogManifestWrite(context.Context, CatalogWrite) (CatalogManifestIntent, error)
	CatalogReader
	SetCatalogPolicy(context.Context, tracker.ProjectID, string, artifact.Policy) (CatalogBinding, error)
	CatalogExecutionAuthority(context.Context, CatalogExecutionAuthorityInput) error
	PruneScopedCatalogTraffic(context.Context, ScopedCatalogTrafficPrune) (CatalogTrafficPruneProgress, error)
	RecordCatalogTrafficNow(context.Context, CatalogTrafficReport, time.Time) error
	PruneCatalogManifestIntent(context.Context, CatalogIntentTransition) error
	PrepareCatalogManifestIntent(context.Context, CatalogManifestIntent, time.Time) (CatalogManifestIntent, error)
	TransitionCatalogManifestIntent(context.Context, CatalogIntentTransition) (CatalogManifestIntent, error)
	ReserveCatalogUpload(context.Context, CatalogReservation) (CatalogUpload, error)
	PutCatalogObject(context.Context, CatalogObject, time.Time) (CatalogObject, error)
	VerifyCatalogObject(context.Context, CatalogObject, time.Time) (CatalogObject, error)
	DiscardCatalogObject(context.Context, CatalogObject, time.Time, string) (CatalogObject, error)
	CommitCatalogManifest(context.Context, CatalogManifest) (CatalogManifest, error)
	RecordCatalogPublication(context.Context, CatalogPublicationResult) (CatalogPublication, error)
	BeginCatalogDeletion(context.Context, CatalogScope) (CatalogUpload, error)
	FinishCatalogDeletion(context.Context, CatalogDeletion) (CatalogUpload, error)
	PruneCatalogUpload(context.Context, CatalogScope, time.Time) error
	RecordCatalogTraffic(context.Context, CatalogTrafficReport) error
	PutCatalogTrafficSettings(context.Context, CatalogTrafficPolicy) (CatalogTrafficSettings, error)
	PruneCatalogTraffic(context.Context, time.Time, int) error
}

func (s *CatalogSession) CatalogUpload(ctx context.Context, arg CatalogUploadInput) (CatalogUpload, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return CatalogUpload{}, err
	}

	row, err := s.tx.Queries.CatalogUpload(ctx, arg)

	return row, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) CatalogUploadByKey(ctx context.Context, arg CatalogUploadByKeyInput) (CatalogUpload, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return CatalogUpload{}, err
	}

	row, err := s.tx.Queries.CatalogUploadByKey(ctx, arg)

	return row, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) CatalogObject(ctx context.Context, arg CatalogObjectInput) (CatalogObject, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return CatalogObject{}, err
	}

	row, err := s.tx.Queries.CatalogObject(ctx, arg)

	return row, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) CatalogManifest(ctx context.Context, arg CatalogManifestInput) (CatalogManifest, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return CatalogManifest{}, err
	}

	row, err := s.tx.Queries.CatalogManifest(ctx, arg)

	return row, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) CatalogPublication(ctx context.Context, arg CatalogPublicationInput) (CatalogPublication, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return CatalogPublication{}, err
	}

	row, err := s.tx.Queries.CatalogPublication(ctx, arg)

	return row, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) CatalogObjects(ctx context.Context, arg CatalogObjectsInput) ([]CatalogObject, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if arg.Limit < 1 || arg.Limit > 1024 {
		return nil, corestore.ErrInvalidPage
	}
	row, err := s.tx.Queries.CatalogObjects(ctx, arg)

	return row, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) PendingCatalogPublications(ctx context.Context, arg PendingCatalogPublicationsInput) ([]CatalogPublication, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if err := checkPage(int(arg.Limit)); err != nil {
		return nil, err
	}
	row, err := s.tx.Queries.PendingCatalogPublications(ctx, arg)

	return row, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) CatalogRetentionCandidates(ctx context.Context, arg CatalogRetentionCandidatesInput) ([]CatalogUpload, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if err := checkPage(int(arg.PageLimit)); err != nil {
		return nil, err
	}
	rows, err := s.tx.Queries.CatalogRetentionCandidates(ctx, arg)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	result := make([]CatalogUpload, len(rows))
	for i := range rows {
		result[i] = CatalogUpload(rows[i])
	}
	return result, nil
}

func (s *CatalogSession) CatalogTrafficSettings(ctx context.Context, arg CatalogTrafficSettingsInput) (CatalogTrafficSettings, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return CatalogTrafficSettings{}, err
	}

	row, err := s.tx.Queries.CatalogTrafficSettings(ctx, arg)

	return row, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) CatalogTraffic(ctx context.Context, arg CatalogTrafficInput) ([]CatalogTrafficBucket, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if err := checkPage(int(arg.Limit)); err != nil {
		return nil, err
	}
	if !arg.Minute_2.After(arg.Minute) {
		return nil, corestore.ErrInvalidPage
	}
	row, err := s.tx.Queries.CatalogTraffic(ctx, arg)

	return row, pgcore.MapError(ctx, err)
}

type CatalogScope struct {
	OrganizationID tracker.OrganizationID
	ProjectID      tracker.ProjectID
	ServiceID      string
	UploadID       string
}

type CatalogReservation struct {
	Upload               CatalogUpload
	RetainedLimit        int64
	ReservedLimit        int64
	ServiceRetainedLimit int64
	ServiceReservedLimit int64
	EnforceRelay         bool
	RelayLimit           int64
	RelayWindowStart     time.Time
	At                   time.Time
}

type CatalogDeletion struct {
	CatalogScope
	At               time.Time
	ReceiptObjectKey string
}

type CatalogPublicationResult = pgquery.RecordCatalogPublicationParams
type CatalogTrafficReport = pgquery.CreateCatalogTrafficReceiptParams
type CatalogTrafficPolicy = pgquery.PutCatalogTrafficSettingsParams

func (s *CatalogSession) CatalogUsage(ctx context.Context) (CatalogUsage, error) {
	row, err := s.tx.Queries.CatalogUsage(ctx, s.tx.Organization)
	if err != nil {
		return CatalogUsage{}, pgcore.MapError(ctx, err)
	}
	if !row.HasCounter && row.Active {
		return CatalogUsage{}, artifact.ErrIntegrity
	}
	return CatalogUsage{OrganizationID: s.tx.Organization, ReservedBytes: row.ReservedBytes, RetainedBytes: row.RetainedBytes}, nil
}

func (s *CatalogSession) lockCatalogUsage(ctx context.Context) (CatalogUsage, error) {
	if _, err := s.CatalogUsage(ctx); err != nil {
		return CatalogUsage{}, err
	}
	if err := s.tx.Queries.EnsureCatalogUsage(ctx, s.tx.Organization); err != nil {
		return CatalogUsage{}, pgcore.MapError(ctx, err)
	}
	row, err := s.tx.Queries.LockCatalogUsage(ctx, s.tx.Organization)
	return row, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) lockCatalogUpload(ctx context.Context, scope CatalogScope) (CatalogUpload, error) {
	if err := s.tx.CheckOrganization(scope.OrganizationID); err != nil {
		return CatalogUpload{}, err
	}
	if _, err := s.lockCatalogUsage(ctx); err != nil {
		return CatalogUpload{}, err
	}
	row, err := s.tx.Queries.LockCatalogUpload(ctx, pgquery.LockCatalogUploadParams{OrganizationID: s.tx.Organization, ProjectID: scope.ProjectID, ServiceID: scope.ServiceID, ID: scope.UploadID})
	return row, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) adjustCatalogUsage(ctx context.Context, service, mode string, reserved, retained int64) error {
	if err := s.tx.Queries.AdjustCatalogUsage(ctx, pgquery.AdjustCatalogUsageParams{OrganizationID: s.tx.Organization, ReservedBytes: reserved, RetainedBytes: retained}); err != nil {
		return pgcore.MapError(ctx, err)
	}
	services := []string{service}
	if mode == "hosted" {
		services = append(services, "")
	}
	for _, id := range services {
		count, err := s.tx.Queries.AdjustCatalogServiceUsage(ctx, pgquery.AdjustCatalogServiceUsageParams{OrganizationID: s.tx.Organization, ServiceID: id, ReservedBytes: reserved, RetainedBytes: retained})
		if err := pgcore.Affected(ctx, count, err); err != nil {
			return err
		}
	}
	return nil
}
