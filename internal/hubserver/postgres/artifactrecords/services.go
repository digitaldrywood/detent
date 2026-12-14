package artifactrecords

import (
	"context"
	"slices"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func Service(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, id string) (artifact.Binding, error) {
	row, err := tx.Queries.ArtifactServiceGet(ctx, pgquery.ArtifactServiceGetParams{OrganizationID: tx.Organization, ProjectID: project, ID: id})
	return artifactServiceBinding(row), pgcore.MapError(ctx, err)
}

func Services(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID) ([]artifact.Binding, error) {
	rows, err := tx.Queries.ArtifactServiceList(ctx, pgquery.ArtifactServiceListParams{OrganizationID: tx.Organization, ProjectID: project})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	result := make([]artifact.Binding, 0, len(rows))
	for _, row := range rows {
		result = append(result, artifactServiceBinding(row))
	}
	return result, nil
}

func BindService(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, binding artifact.Binding) error {
	if !artifact.ValidID(binding.ServiceID, "service") || !artifact.ValidOrigin(binding.Origin) || !slices.Contains([]string{"customer", "hosted"}, binding.Mode) || binding.Mode == "hosted" && !binding.HostedOptIn || binding.PublisherTokenID == "" {
		return corestore.ErrInvalidCursor
	}
	if _, err := tx.Queries.LockActiveProject(ctx, pgquery.LockActiveProjectParams{OrganizationID: tx.Organization, ID: project}); err != nil {
		return pgcore.MapError(ctx, err)
	}
	count, err := tx.Queries.ArtifactServiceBind(ctx, pgquery.ArtifactServiceBindParams{OrganizationID: tx.Organization, ProjectID: project, ID: binding.ServiceID, Origin: binding.Origin, BindingMode: binding.Mode, HostedOptIn: binding.HostedOptIn, PublisherTokenID: binding.PublisherTokenID})
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if count != 1 {
		return corestore.ErrNotFound
	}
	return nil
}

func artifactServiceBinding(row pgquery.ArtifactService) artifact.Binding {
	return artifact.Binding{ServiceID: row.ID, Origin: row.Origin, Mode: row.BindingMode, HostedOptIn: row.HostedOptIn, PublisherTokenID: row.PublisherTokenID}
}

func HostedUsage(ctx context.Context, tx pgcore.Transaction) (artifact.Usage, error) {
	var usage artifact.Usage
	err := tx.DB.QueryRow(ctx, `SELECT observed_at,retained_bytes,reserved_bytes FROM hosted_artifact_usage WHERE organization_id=$1`, tx.Organization).Scan(&usage.ObservedAt, &usage.RetainedBytes, &usage.ReservedBytes)
	return usage, pgcore.MapError(ctx, err)
}

func RecordHostedUsage(ctx context.Context, tx pgcore.Transaction, service, publisher string, usage artifact.Usage, now time.Time, windowSeconds int64) error {
	if now.IsZero() || windowSeconds <= 0 || usage.ObservedAt.After(now.Add(time.Minute)) {
		return corestore.ErrInvalidCursor
	}
	for _, amount := range []int64{usage.RetainedBytes, usage.ReservedBytes, usage.RelayBytes, usage.StorageRequests} {
		if amount < 0 || amount > 1<<50 {
			return corestore.ErrInvalidCursor
		}
	}
	bound, err := tx.Queries.HostedArtifactPublisherBound(ctx, pgquery.HostedArtifactPublisherBoundParams{OrganizationID: tx.Organization, ServiceID: service, PublisherID: publisher, Now: recordTime(now)})
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if !bound {
		return corestore.ErrNotFound
	}
	if err := tx.Queries.HostedArtifactUsageEnsure(ctx, pgquery.HostedArtifactUsageEnsureParams{OrganizationID: tx.Organization, ServiceID: service}); err != nil {
		return pgcore.MapError(ctx, err)
	}
	current, err := tx.Queries.HostedArtifactUsageLock(ctx, tx.Organization)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if current.ServiceID != service {
		return artifact.ErrQuota
	}
	if usage.ObservedAt.IsZero() || !usage.ObservedAt.After(current.ObservedAt) {
		return nil
	}
	if err := tx.Queries.HostedArtifactUsageUpdate(ctx, pgquery.HostedArtifactUsageUpdateParams{OrganizationID: tx.Organization, ObservedAt: recordTime(usage.ObservedAt), RetainedBytes: usage.RetainedBytes, ReservedBytes: usage.ReservedBytes}); err != nil {
		return pgcore.MapError(ctx, err)
	}
	window := time.Unix(now.Unix()/windowSeconds*windowSeconds, 0).UTC()
	if usage.WindowStart.Unix() != window.Unix() {
		return nil
	}
	for _, sample := range []struct {
		metric string
		amount int64
	}{{"relay_bytes", usage.RelayBytes}, {"storage_requests", usage.StorageRequests}} {
		if err := tx.Queries.HostedArtifactUsageMetric(ctx, pgquery.HostedArtifactUsageMetricParams{OrganizationID: tx.Organization, WindowStart: window, Metric: sample.metric, Amount: sample.amount}); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	return nil
}
