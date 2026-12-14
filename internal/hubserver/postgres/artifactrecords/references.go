package artifactrecords

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func Reference(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, item tracker.NativeWorkItemID, artifactID string, revision int64) (artifact.Reference, error) {
	if project == "" || item == "" || artifactID == "" || revision < 1 {
		return artifact.Reference{}, corestore.ErrNotFound
	}
	row, err := tx.Queries.ArtifactReferenceGet(ctx, pgquery.ArtifactReferenceGetParams{OrganizationID: tx.Organization, ProjectID: project, WorkItemID: string(item), ArtifactID: artifactID, Revision: revision})
	if err != nil {
		return artifact.Reference{}, pgcore.MapError(ctx, err)
	}
	return artifactReferenceRecord(row), nil
}

func References(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, item tracker.NativeWorkItemID, limit int) ([]artifact.Reference, error) {
	if project == "" || item == "" || limit < 1 || limit > 64 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := tx.Queries.ArtifactReferenceListLatest(ctx, pgquery.ArtifactReferenceListLatestParams{OrganizationID: tx.Organization, ProjectID: project, WorkItemID: string(item), PageLimit: int32(limit)})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	result := make([]artifact.Reference, 0, len(rows))
	for _, row := range rows {
		result = append(result, artifactReferenceRecord(row))
	}
	return result, nil
}

func ReferencesByAttempt(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, item tracker.NativeWorkItemID, attemptID string, limit int) ([]artifact.Reference, error) {
	if project == "" || item == "" || !artifact.ValidID(attemptID, "attempt") || limit < 1 || limit > 64 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := tx.Queries.ArtifactReferenceListLatestByAttempt(ctx, pgquery.ArtifactReferenceListLatestByAttemptParams{OrganizationID: tx.Organization, ProjectID: project, WorkItemID: string(item), AttemptID: attemptID, PageLimit: int32(limit)})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	result := make([]artifact.Reference, 0, len(rows))
	for _, row := range rows {
		result = append(result, artifactReferenceRecord(row))
	}
	return result, nil
}

func PendingUploadsByAttempt(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, item tracker.NativeWorkItemID, attemptID string, now time.Time, limit int) ([]artifact.PendingUpload, error) {
	if project == "" || item == "" || !artifact.ValidID(attemptID, "attempt") || now.IsZero() || limit < 1 || limit > 64 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := tx.Queries.ArtifactAttemptPendingUploads(ctx, pgquery.ArtifactAttemptPendingUploadsParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
		WorkItemID:     string(item),
		AttemptID:      attemptID,
		Now:            recordTime(now),
		PageLimit:      int32(limit),
	})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	result := make([]artifact.PendingUpload, 0, len(rows))
	for _, row := range rows {
		result = append(result, artifact.PendingUpload{
			Scope: artifact.Scope{
				OrganizationID: string(row.OrganizationID),
				ProjectID:      string(row.ProjectID),
				WorkItemID:     row.WorkItemID,
				RunID:          row.RunID,
				AttemptID:      row.AttemptID,
			},
			ServiceID:  row.ServiceID,
			ArtifactID: row.ArtifactID,
			Kind:       row.Kind,
			State:      row.State,
		})
	}
	return result, nil
}

func AppendReference(ctx context.Context, tx pgcore.Transaction, reference artifact.Reference) (artifact.Reference, error) {
	if err := tx.CheckOrganization(tracker.OrganizationID(reference.OrganizationID)); err != nil {
		return artifact.Reference{}, err
	}
	reference.ExpiresAt = recordTime(reference.ExpiresAt)
	reference.ObservedAt = recordTime(reference.ObservedAt)
	if !validArtifactReference(reference) {
		return artifact.Reference{}, corestore.ErrInvalidCursor
	}
	row, err := tx.Queries.ArtifactReferenceInsert(ctx, pgquery.ArtifactReferenceInsertParams{
		OrganizationID: tracker.OrganizationID(reference.OrganizationID), ProjectID: tracker.ProjectID(reference.ProjectID), WorkItemID: reference.WorkItemID,
		ServiceID: reference.ServiceID, ArtifactID: reference.ArtifactID, Revision: reference.Revision, ManifestID: reference.ManifestID,
		SchemaVersion: int16(reference.SchemaVersion), RunID: reference.RunID, AttemptID: reference.AttemptID, VersionID: reference.VersionID,
		Sha256: reference.SHA256, Kind: reference.Kind, State: reference.State, Availability: reference.Availability,
		Bytes: reference.Bytes, Objects: int32(reference.Objects), ExpiresAt: recordTime(reference.ExpiresAt), ObservedAt: recordTime(reference.ObservedAt),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		stored, readErr := tx.Queries.ArtifactReferenceGet(ctx, pgquery.ArtifactReferenceGetParams{OrganizationID: tx.Organization, ProjectID: tracker.ProjectID(reference.ProjectID), WorkItemID: reference.WorkItemID, ArtifactID: reference.ArtifactID, Revision: reference.Revision})
		if readErr == nil {
			current := artifactReferenceRecord(stored)
			if !sameArtifactReference(current, reference) {
				return artifact.Reference{}, corestore.ErrRevisionConflict
			}
			return current, nil
		}
		return artifact.Reference{}, pgcore.MapError(ctx, readErr)
	}
	if err != nil {
		return artifact.Reference{}, pgcore.MapError(ctx, err)
	}
	return artifactReferenceRecord(row), nil
}

func sameArtifactReference(left, right artifact.Reference) bool {
	left.ExpiresAt = left.ExpiresAt.UTC()
	left.ObservedAt = left.ObservedAt.UTC()
	right.ExpiresAt = right.ExpiresAt.UTC()
	right.ObservedAt = right.ObservedAt.UTC()
	return left == right
}

func validArtifactReference(reference artifact.Reference) bool {
	return reference.SchemaVersion == 1 && reference.Validate() == nil && artifact.ValidID(reference.ServiceID, "service") && artifact.ValidID(reference.ArtifactID, "artifact") && artifact.ValidID(reference.ManifestID, "manifest") && reference.Revision >= 1 && artifact.ValidHash(reference.SHA256, 64) && slices.Contains([]string{"log", "diff", "screenshot", "video"}, reference.Kind) && slices.Contains([]string{"partial", "complete", "interrupted"}, reference.State) && reference.Availability == "available" && reference.Bytes >= 0 && reference.Bytes <= artifact.MaxArtifactBytes && reference.Objects >= 0 && reference.Objects <= artifact.MaxObjects && !reference.ExpiresAt.IsZero() && !reference.ObservedAt.IsZero() && reference.ExpiresAt.After(reference.ObservedAt)
}

func artifactReferenceRecord(row pgquery.ArtifactReference) artifact.Reference {
	return artifact.Reference{
		SchemaVersion: int(row.SchemaVersion),
		Scope:         artifact.Scope{OrganizationID: string(row.OrganizationID), ProjectID: string(row.ProjectID), WorkItemID: row.WorkItemID, RunID: row.RunID, AttemptID: row.AttemptID, VersionID: row.VersionID},
		ServiceID:     row.ServiceID, ArtifactID: row.ArtifactID, ManifestID: row.ManifestID, Revision: row.Revision,
		SHA256: row.Sha256, Kind: row.Kind, State: row.State, Availability: row.Availability,
		Bytes: row.Bytes, Objects: int(row.Objects), ExpiresAt: row.ExpiresAt, ObservedAt: row.ObservedAt,
	}
}

func VersionAttemptMatches(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, version, attempt string) (bool, error) {
	matches, err := tx.Queries.ArtifactVersionAttemptMatches(ctx, pgquery.ArtifactVersionAttemptMatchesParams{OrganizationID: tx.Organization, ProjectID: project, VersionID: version, AttemptID: attempt})
	return matches, pgcore.MapError(ctx, err)
}
