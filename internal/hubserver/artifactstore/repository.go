package artifactstore

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type ArchiveObject struct {
	CollaborationBytes int64

	OrganizationID tracker.OrganizationID
	ID             string
	Reference      attachment.ArchiveReference
	CreatedAt      time.Time
}

const MaxArchiveBacklogPage = 1024

type ArchiveRetirement struct {
	Examined int
	Retired  int
	Bytes    int64
	Complete bool
}

type ArchiveOwner struct {
	OrganizationID tracker.OrganizationID
	ArchiveID      string
	Kind           string
	ID             string
	CreatedAt      time.Time
}

const (
	ReadGrantLimit         = 64
	ReadGrantPruneBatch    = 2 * ReadGrantLimit
	MaxReadGrantPruneBatch = 5000

	UploadAuthorizationLimit         = 64
	UploadAuthorizationPruneBatch    = 2 * UploadAuthorizationLimit
	MaxUploadAuthorizationPruneBatch = 5000
	UploadAuthorizationLifetime      = 7 * 24 * time.Hour
)

type ReadGrant struct {
	ProjectID                                                  tracker.ProjectID
	WorkItemID                                                 tracker.NativeWorkItemID
	TokenHash, PrincipalID, ServiceID, ArtifactID, SessionHash string
	Revision                                                   int64
	ExpiresAt                                                  time.Time
}

type Reader interface {
	HostedArtifactUsage(context.Context) (artifact.Usage, error)
	ArtifactVersionAttemptMatches(context.Context, tracker.ProjectID, string, string) (bool, error)
	ArtifactReadGrant(context.Context, tracker.ProjectID, string) (ReadGrant, error)
	ArtifactService(context.Context, tracker.ProjectID, string) (artifact.Binding, error)
	ArtifactServices(context.Context, tracker.ProjectID) ([]artifact.Binding, error)
	ArtifactReference(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, string, int64) (artifact.Reference, error)
	ArtifactReferences(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, int) ([]artifact.Reference, error)
	ArtifactReferencesByAttempt(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, string, int) ([]artifact.Reference, error)
	ArtifactPendingUploadsByAttempt(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, string, time.Time, int) ([]artifact.PendingUpload, error)
	ArchiveObject(context.Context, string) (ArchiveObject, error)
	ArchiveObjectByReference(context.Context, attachment.ArchiveReference) (ArchiveObject, error)
	ArchiveBytes(context.Context) (int64, error)
}

type Writer interface {
	CreateArtifactReadGrant(context.Context, ReadGrant, time.Time) error
	PruneExpiredArtifactReadGrants(context.Context, time.Time, int) (int64, error)
	BindArtifactService(context.Context, tracker.ProjectID, artifact.Binding) error
	RecordHostedArtifactUsage(context.Context, string, string, artifact.Usage, time.Time, int64) error
	Reader
	AppendArtifactReference(context.Context, artifact.Reference) (artifact.Reference, error)
	AuthorizeArtifactUpload(context.Context, artifact.Reservation, time.Time) error
	ConsumeArtifactUpload(context.Context, artifact.Reference, time.Time) error
	PruneExpiredArtifactUploadAuthorizations(context.Context, int) (int64, error)
	RegisterArchiveObject(context.Context, ArchiveObject) (ArchiveObject, error)
	LockArchiveAccounting(context.Context) error
	ChargeArchiveObject(context.Context, string, int64) (billingstore.UsageResult, error)
	AddArchiveOwner(context.Context, ArchiveOwner) error
	RemoveArchiveOwner(context.Context, ArchiveOwner) error
}
