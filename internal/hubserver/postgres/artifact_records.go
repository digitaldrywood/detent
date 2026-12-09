package postgres

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/artifactrecords"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type CatalogManifestIntent = artifactrecords.CatalogManifestIntent
type CatalogManifestIntentInput = artifactrecords.CatalogManifestIntentInput
type CatalogManifestIntentsInput = artifactrecords.CatalogManifestIntentsInput
type CatalogIntentTransition = artifactrecords.CatalogIntentTransition
type CatalogUpload = artifactrecords.CatalogUpload
type CatalogObject = artifactrecords.CatalogObject
type CatalogManifest = artifactrecords.CatalogManifest
type CatalogPublication = artifactrecords.CatalogPublication
type CatalogTrafficReceipt = artifactrecords.CatalogTrafficReceipt
type CatalogTrafficBucket = artifactrecords.CatalogTrafficBucket
type CatalogTrafficSettings = artifactrecords.CatalogTrafficSettings
type CatalogUsage = artifactrecords.CatalogUsage
type CatalogUploadInput = artifactrecords.CatalogUploadInput
type CatalogUploadByKeyInput = artifactrecords.CatalogUploadByKeyInput
type CatalogObjectInput = artifactrecords.CatalogObjectInput
type CatalogManifestInput = artifactrecords.CatalogManifestInput
type CatalogPublicationInput = artifactrecords.CatalogPublicationInput
type CatalogObjectsInput = artifactrecords.CatalogObjectsInput
type PendingCatalogPublicationsInput = artifactrecords.PendingCatalogPublicationsInput
type CatalogRetentionCandidatesInput = artifactrecords.CatalogRetentionCandidatesInput
type CatalogTrafficSettingsInput = artifactrecords.CatalogTrafficSettingsInput
type CatalogTrafficInput = artifactrecords.CatalogTrafficInput
type CatalogScope = artifactrecords.CatalogScope
type CatalogReservation = artifactrecords.CatalogReservation
type CatalogDeletion = artifactrecords.CatalogDeletion
type CatalogPublicationResult = artifactrecords.CatalogPublicationResult
type CatalogTrafficReport = artifactrecords.CatalogTrafficReport
type CatalogTrafficPolicy = artifactrecords.CatalogTrafficPolicy
type CatalogBinding = artifactrecords.CatalogBinding
type CatalogTrafficUsage = artifactrecords.CatalogTrafficUsage
type CatalogServiceUploadsInput = artifactrecords.CatalogServiceUploadsInput
type CatalogServiceBindingInput = artifactrecords.CatalogServiceBindingInput
type CatalogServiceTrafficInput = artifactrecords.CatalogServiceTrafficInput
type ScopedCatalogUploadsInput = artifactrecords.ScopedCatalogUploadsInput
type ScopedPendingCatalogManifestsInput = artifactrecords.ScopedPendingCatalogManifestsInput
type ScopedCatalogRetentionInput = artifactrecords.ScopedCatalogRetentionInput
type ScopedCatalogObjectsInput = artifactrecords.ScopedCatalogObjectsInput
type ScopedCatalogManifestsInput = artifactrecords.ScopedCatalogManifestsInput
type ScopedCatalogIntentsInput = artifactrecords.ScopedCatalogIntentsInput
type ScopedCatalogTrafficPrune = artifactrecords.ScopedCatalogTrafficPrune
type CatalogTrafficPruneProgress = artifactrecords.CatalogTrafficPruneProgress
type ScopedCatalogPublicationsInput = artifactrecords.ScopedCatalogPublicationsInput
type ScopedCatalogTrafficBucketsInput = artifactrecords.ScopedCatalogTrafficBucketsInput
type ScopedCatalogTrafficReceiptsInput = artifactrecords.ScopedCatalogTrafficReceiptsInput
type ScopedCatalogSettingsInput = artifactrecords.ScopedCatalogSettingsInput
type CatalogExecutionAuthorityInput = artifactrecords.CatalogExecutionAuthorityInput
type ScopedCatalogPoliciesInput = artifactrecords.ScopedCatalogPoliciesInput
type CatalogPolicyInput = artifactrecords.CatalogPolicyInput
type CatalogServiceUsageInput = artifactrecords.CatalogServiceUsageInput
type CatalogWrite = artifactrecords.CatalogWrite
type ArtifactCatalogReader = artifactrecords.CatalogReader
type ArtifactCatalogWriter = artifactrecords.CatalogWriter

type artifactCatalogSession struct {
	*session
	*artifactrecords.CatalogSession
}

func (r *Repository) ReadArtifactCatalog(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, run func(ArtifactCatalogReader) error) error {
	return r.transaction(ctx, org, workload, true, func(s *session) error {
		return run(&artifactCatalogSession{
			session:        s,
			CatalogSession: artifactrecords.NewCatalogSession(s.transactionHandle(), true),
		})
	})
}

func (r *Repository) WriteArtifactCatalog(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, run func(ArtifactCatalogWriter) error) error {
	return r.transaction(ctx, org, workload, false, func(s *session) error {
		return run(&artifactCatalogSession{
			session:        s,
			CatalogSession: artifactrecords.NewCatalogSession(s.transactionHandle(), false),
		})
	})
}

func (s *session) ArtifactReadGrant(ctx context.Context, project tracker.ProjectID, hash string) (artifactstore.ReadGrant, error) {
	return artifactrecords.ReadGrant(ctx, s.transactionHandle(), project, hash)
}

func (s *session) CreateArtifactReadGrant(ctx context.Context, grant artifactstore.ReadGrant, now time.Time) error {
	return artifactrecords.CreateReadGrant(ctx, s.transactionHandle(), grant, now)
}

func (s *session) PruneExpiredArtifactReadGrants(ctx context.Context, now time.Time, limit int) (int64, error) {
	return artifactrecords.PruneExpiredReadGrants(ctx, s.transactionHandle(), now, limit)
}

func (s *session) ArtifactReference(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID, artifactID string, revision int64) (artifact.Reference, error) {
	return artifactrecords.Reference(ctx, s.transactionHandle(), project, item, artifactID, revision)
}

func (s *session) ArtifactReferences(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID, limit int) ([]artifact.Reference, error) {
	return artifactrecords.References(ctx, s.transactionHandle(), project, item, limit)
}

func (s *session) ArtifactReferencesByAttempt(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID, attemptID string, limit int) ([]artifact.Reference, error) {
	return artifactrecords.ReferencesByAttempt(ctx, s.transactionHandle(), project, item, attemptID, limit)
}

func (s *session) ArtifactPendingUploadsByAttempt(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID, attemptID string, now time.Time, limit int) ([]artifact.PendingUpload, error) {
	return artifactrecords.PendingUploadsByAttempt(ctx, s.transactionHandle(), project, item, attemptID, now, limit)
}

func (s *session) AppendArtifactReference(ctx context.Context, reference artifact.Reference) (artifact.Reference, error) {
	return artifactrecords.AppendReference(ctx, s.transactionHandle(), reference)
}

func (s *session) ArtifactVersionAttemptMatches(ctx context.Context, project tracker.ProjectID, version, attempt string) (bool, error) {
	return artifactrecords.VersionAttemptMatches(ctx, s.transactionHandle(), project, version, attempt)
}

func (s *session) ArtifactService(ctx context.Context, project tracker.ProjectID, id string) (artifact.Binding, error) {
	return artifactrecords.Service(ctx, s.transactionHandle(), project, id)
}

func (s *session) ArtifactServices(ctx context.Context, project tracker.ProjectID) ([]artifact.Binding, error) {
	return artifactrecords.Services(ctx, s.transactionHandle(), project)
}

func (s *session) BindArtifactService(ctx context.Context, project tracker.ProjectID, binding artifact.Binding) error {
	return artifactrecords.BindService(ctx, s.transactionHandle(), project, binding)
}

func (s *session) HostedArtifactUsage(ctx context.Context) (artifact.Usage, error) {
	return artifactrecords.HostedUsage(ctx, s.transactionHandle())
}

func (s *session) RecordHostedArtifactUsage(ctx context.Context, service, publisher string, usage artifact.Usage, now time.Time, windowSeconds int64) error {
	return artifactrecords.RecordHostedUsage(ctx, s.transactionHandle(), service, publisher, usage, now, windowSeconds)
}

func (s *session) AuthorizeArtifactUpload(ctx context.Context, reservation artifact.Reservation, now time.Time) error {
	return artifactrecords.AuthorizeUpload(ctx, s.transactionHandle(), reservation, now)
}

func (s *session) ConsumeArtifactUpload(ctx context.Context, reference artifact.Reference, now time.Time) error {
	return artifactrecords.ConsumeUpload(ctx, s.transactionHandle(), reference, now)
}

func (s *session) PruneExpiredArtifactUploadAuthorizations(ctx context.Context, limit int) (int64, error) {
	return artifactrecords.PruneExpiredUploadAuthorizations(ctx, s.transactionHandle(), limit)
}
