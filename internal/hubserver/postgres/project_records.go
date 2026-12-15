package postgres

import (
	"context"
	"errors"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/projecticon"
	"github.com/digitaldrywood/detent/internal/readableurl"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *session) ProjectRecord(ctx context.Context, id tracker.ProjectID) (projectstore.Record, error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	return s.projectReads.Record(ctx, s.queries, s.organization, id)
}

func (s *session) ProjectVersion(ctx context.Context, id tracker.ProjectID) (projectstore.Version, error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	return s.projectReads.Version(ctx, s.queries, s.organization, id)
}

func (s *session) ProjectMetadata(ctx context.Context, id tracker.ProjectID) (projectstore.Metadata, error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	return s.projectReads.Metadata(ctx, s.queries, s.organization, id)
}

func (s *session) GitHubRepositoryBindings(ctx context.Context, after tracker.ProjectID, limit int) ([]projectstore.GitHubRepositoryBinding, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT p.id,ps.repository,ps.checkout_repository
FROM projects p
JOIN project_settings ps ON ps.organization_id=p.organization_id AND ps.project_id=p.id
WHERE p.organization_id=$1 AND p.id>$2 AND p.deleted_at IS NULL AND p.profile='native'
ORDER BY p.id LIMIT $3`, s.organization, after, limit+1)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	defer rows.Close()
	result := make([]projectstore.GitHubRepositoryBinding, 0, limit+1)
	for rows.Next() {
		var row projectstore.GitHubRepositoryBinding
		if err := rows.Scan(&row.ProjectID, &row.Repository, &row.CheckoutRepository); err != nil {
			return nil, mapError(ctx, err)
		}
		result = append(result, row)
	}
	return result, mapError(ctx, rows.Err())
}

func (s *session) ProjectSlugOwner(ctx context.Context, slug string) (tracker.ProjectID, error) {
	id, err := s.queries.ResolveProjectSlug(ctx, pgquery.ResolveProjectSlugParams{OrganizationID: s.organization, Slug: slug})
	return id, mapError(ctx, err)
}

func (s *session) ProjectRoute(ctx context.Context, id tracker.ProjectID) (projectstore.Route, error) {
	row, err := s.queries.BoundProjectRoute(ctx, pgquery.BoundProjectRouteParams{OrganizationID: s.organization, ID: id})
	return projectstore.Route(row), mapError(ctx, err)
}

func (s *session) ProjectAddressBySlug(ctx context.Context, slug string) (tracker.ProjectID, string, error) {
	row, err := s.queries.ActiveProjectAddressBySlug(ctx, pgquery.ActiveProjectAddressBySlugParams{OrganizationID: s.organization, Slug: slug})
	return row.ID, row.Slug, mapError(ctx, err)
}

func (s *session) ProjectBySlug(ctx context.Context, slug string) (projectstore.Record, error) {
	id, err := s.queries.ResolveProjectSlug(ctx, pgquery.ResolveProjectSlugParams{OrganizationID: s.organization, Slug: slug})
	if err != nil {
		return projectstore.Record{}, mapError(ctx, err)
	}
	return s.ProjectRecord(ctx, id)
}

func (s *session) ProjectIDByName(ctx context.Context, name string) (tracker.ProjectID, error) {
	id, err := s.queries.ResolveProjectName(ctx, pgquery.ResolveProjectNameParams{OrganizationID: s.organization, Name: name})
	return id, mapError(ctx, err)
}

func (s *session) reserveProjectSlug(ctx context.Context, id tracker.ProjectID, slug string) error {
	rows, err := s.queries.ReserveProjectSlug(ctx, pgquery.ReserveProjectSlugParams{OrganizationID: s.organization, Slug: slug, ProjectID: id})
	if err != nil {
		return mapError(ctx, err)
	}
	if rows != 1 {
		return corestore.ErrUniqueViolation
	}
	return nil
}

func (s *session) CreateProjectRecord(ctx context.Context, record projectstore.Record) (projectstore.Record, error) {
	if err := s.checkOrganization(record.Core.OrganizationID); err != nil {
		return projectstore.Record{}, err
	}
	if err := policy.ValidateStates(record.States); err != nil {
		return projectstore.Record{}, err
	}
	if record.Settings.OrganizationID != "" && record.Settings.OrganizationID != s.organization {
		return projectstore.Record{}, corestore.ErrTenantMismatch
	}
	if record.Settings.ProjectID != "" && record.Settings.ProjectID != record.Core.ID {
		return projectstore.Record{}, corestore.ErrTenantMismatch
	}
	if err := s.lockHostedOrganization(ctx); err != nil {
		return projectstore.Record{}, err
	}
	base := record.Core.Slug
	if base == "" {
		base = projectstore.Slug(record.Core.Name)
	} else if err := readableurl.Validate(base); err != nil {
		return projectstore.Record{}, err
	}
	slug := base
	_, err := s.queries.ResolveProjectSlug(ctx, pgquery.ResolveProjectSlugParams{OrganizationID: s.organization, Slug: slug})
	if err == nil {
		if record.Core.Slug != "" {
			return projectstore.Record{}, corestore.ErrUniqueViolation
		}
		slug = projectstore.CollisionSlug(base, record.Core.ID)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return projectstore.Record{}, mapError(ctx, err)
	}
	record.Core.Slug = slug
	core, err := s.CreateProject(ctx, record.Core)
	if err != nil {
		return projectstore.Record{}, err
	}
	if err := s.reserveProjectSlug(ctx, core.ID, slug); err != nil {
		return projectstore.Record{}, err
	}
	if err := s.queries.CreateProjectSettings(ctx, pgquery.CreateProjectSettingsParams{OrganizationID: s.organization, ProjectID: core.ID}); err != nil {
		return projectstore.Record{}, mapError(ctx, err)
	}
	if err := s.replaceProjectStates(ctx, core.ID, record.States); err != nil {
		return projectstore.Record{}, err
	}
	return s.ProjectRecord(ctx, core.ID)
}

func (s *session) replaceProjectStates(ctx context.Context, id tracker.ProjectID, states []tracker.NativeState) error {
	if err := s.queries.DeleteProjectTransitions(ctx, pgquery.DeleteProjectTransitionsParams{OrganizationID: s.organization, ProjectID: id}); err != nil {
		return mapError(ctx, err)
	}
	names := make([]string, len(states))
	for i, state := range states {
		names[i] = state.Name
	}
	used, err := s.queries.ProjectUsedRemovedStates(ctx, pgquery.ProjectUsedRemovedStatesParams{OrganizationID: s.organization, ProjectID: id, Names: names})
	if err != nil {
		return mapError(ctx, err)
	}
	if used {
		return projectstore.ErrStateInUse
	}
	if err := s.queries.DeleteProjectStates(ctx, pgquery.DeleteProjectStatesParams{OrganizationID: s.organization, ProjectID: id, Names: names}); err != nil {
		return mapError(ctx, err)
	}
	for i, state := range states {
		if err := s.queries.CreateProjectState(ctx, pgquery.CreateProjectStateParams{OrganizationID: s.organization, ProjectID: id, Name: state.Name, Terminal: state.Terminal, Dispatchable: state.Dispatchable, OperatorOnly: state.OperatorOnly, BoardRank: int64(i)}); err != nil {
			return mapError(ctx, err)
		}
	}
	for _, state := range states {
		for i, target := range state.Transitions {
			if err := s.queries.CreateProjectTransition(ctx, pgquery.CreateProjectTransitionParams{OrganizationID: s.organization, ProjectID: id, SourceName: state.Name, TargetName: target, TransitionRank: int64(i)}); err != nil {
				return mapError(ctx, err)
			}
		}
	}
	return nil
}

func nullableDays(value *int64) pgtype.Int8 {
	if value == nil {
		return pgtype.Int8{}
	}
	return pgtype.Int8{Int64: *value, Valid: true}
}

func (s *session) UpdateProjectRecord(ctx context.Context, record projectstore.Record) (projectstore.Record, error) {
	if record.Core.OrganizationID != s.organization || record.Settings.OrganizationID != s.organization || record.Core.ID != record.Settings.ProjectID {
		return projectstore.Record{}, corestore.ErrTenantMismatch
	}
	if err := policy.ValidateStates(record.States); err != nil {
		return projectstore.Record{}, err
	}
	if _, err := s.queries.LockActiveProject(ctx, pgquery.LockActiveProjectParams{OrganizationID: s.organization, ID: record.Core.ID}); err != nil {
		return projectstore.Record{}, mapError(ctx, err)
	}
	current, err := s.ProjectRecord(ctx, record.Core.ID)
	if err != nil {
		return projectstore.Record{}, err
	}
	if current.Settings.Revision != record.Settings.Revision || current.Core.ContentSettingsRevision != record.Core.ContentSettingsRevision {
		return projectstore.Record{}, corestore.ErrRevisionConflict
	}
	if err := readableurl.Validate(record.Core.Slug); err != nil {
		return projectstore.Record{}, err
	}
	if err := s.reserveProjectSlug(ctx, record.Core.ID, record.Core.Slug); err != nil {
		return projectstore.Record{}, err
	}
	if current.Core.Name != record.Core.Name {
		if err := s.lockOrganizationCounter(ctx); err != nil {
			return projectstore.Record{}, err
		}
	}
	rows, err := s.queries.UpdateProjectMetadata(ctx, pgquery.UpdateProjectMetadataParams{OrganizationID: s.organization, ID: record.Core.ID, Name: record.Core.Name, Slug: record.Core.Slug, RequireDependencies: record.Core.RequireDependencies, WorkflowSource: record.Core.WorkflowSource, WorkflowSourceRevision: record.Core.WorkflowSourceRevision, ExpectedRevision: record.Core.ContentSettingsRevision})
	if err := affected(ctx, rows, err); err != nil {
		return projectstore.Record{}, err
	}
	v := record.Settings
	if v.WorkflowKey != "" {
		if err := validRecordPayload(s.organization, v.WorkflowKey, v.WorkflowSHA256, v.WorkflowBytes, v.WorkflowContentBytes); err != nil {
			return projectstore.Record{}, err
		}
	}
	_, err = s.queries.UpdateProjectSettings(ctx, pgquery.UpdateProjectSettingsParams{OrganizationID: s.organization, ProjectID: record.Core.ID, ExpectedRevision: v.Revision, Intake: v.Intake, Projection: v.Projection, RepositoryEnabled: v.RepositoryEnabled, Repository: v.Repository, CheckoutRepository: v.CheckoutRepository, AgingEnabled: v.AgingEnabled, DuplicateChallenge: v.DuplicateChallenge, ArchiveCompletedAfterDays: nullableDays(v.ArchiveCompletedAfterDays), ArchiveCancelledAfterDays: nullableDays(v.ArchiveCancelledAfterDays), WorkflowKey: v.WorkflowKey, WorkflowSha256: v.WorkflowSHA256, WorkflowBytes: v.WorkflowBytes, WorkflowContentBytes: v.WorkflowContentBytes})
	if err != nil {
		return projectstore.Record{}, updated(ctx, err)
	}
	if !reflect.DeepEqual(current.States, record.States) {
		if err := s.replaceProjectStates(ctx, record.Core.ID, record.States); err != nil {
			return projectstore.Record{}, err
		}
	}
	updated, err := s.ProjectRecord(ctx, record.Core.ID)
	if err != nil {
		return projectstore.Record{}, err
	}
	if !reflect.DeepEqual(current.States, record.States) || current.Core.RequireDependencies != record.Core.RequireDependencies || current.Settings.Projection != record.Settings.Projection {
		if err := s.recordBoardDelta(record.Core.ID, viewstore.BoardDelta{Topic: "lane", EntityID: string(record.Core.ID), EntityRevision: new(updated.Core.ContentSettingsRevision), Kind: "invalidate"}); err != nil {
			return projectstore.Record{}, err
		}
	}
	return updated, nil
}

func (s *session) RetireProject(ctx context.Context, id tracker.ProjectID, revision int64, now time.Time) error {
	if err := s.lockProjectChildren(ctx, id, true); err != nil {
		return err
	}
	record, err := s.ProjectRecord(ctx, id)
	if err != nil {
		return err
	}
	if record.Settings.Revision != revision {
		return corestore.ErrRevisionConflict
	}
	serverNow, err := s.leaseTime(ctx)
	if err != nil {
		return mapError(ctx, err)
	}
	active, err := s.queries.ProjectHasActiveWork(ctx, pgquery.ProjectHasActiveWorkParams{OrganizationID: s.organization, ProjectID: id, Now: serverNow})
	if err != nil {
		return mapError(ctx, err)
	}
	if active.Bool {
		return projectstore.ErrActiveWork
	}
	if _, err := s.db.Exec(ctx, `DELETE FROM project_secrets WHERE organization_id=$1 AND project_id=$2`, s.organization, id); err != nil {
		return mapError(ctx, err)
	}
	if _, err := s.db.Exec(ctx, `DELETE FROM runner_enrollment_projects WHERE organization_id=$1 AND project_id=$2`, s.organization, id); err != nil {
		return mapError(ctx, err)
	}

	record.Settings.RepositoryEnabled = false
	record.Settings.Intake = "disabled"
	if _, err := s.UpdateProjectRecord(ctx, record); err != nil {
		return err
	}
	rows, err := s.queries.RetireProject(ctx, pgquery.RetireProjectParams{OrganizationID: s.organization, ID: id, DeletedAt: &now})
	return affected(ctx, rows, err)
}

func (s *session) UpdateProjectContent(ctx context.Context, id tracker.ProjectID, revision int64, visual bool) error {
	if _, err := s.queries.LockActiveProject(ctx, pgquery.LockActiveProjectParams{OrganizationID: s.organization, ID: id}); err != nil {
		return mapError(ctx, err)
	}
	rows, err := s.queries.UpdateProjectContent(ctx, pgquery.UpdateProjectContentParams{OrganizationID: s.organization, ID: id, ContentSettingsRevision: revision})
	if err != nil {
		return mapError(ctx, err)
	}
	if rows != 1 {
		return corestore.ErrRevisionConflict
	}
	return mapError(ctx, s.queries.SetProjectVisualAttachments(ctx, pgquery.SetProjectVisualAttachmentsParams{OrganizationID: s.organization, ProjectID: id, RequireVisualAttachments: visual}))
}

func (s *session) UpdateProjectModel(ctx context.Context, v projectstore.Settings) error {
	if v.ModelKey != "" {
		if err := validRecordPayload(s.organization, v.ModelKey, v.ModelSHA256, v.ModelBytes, v.ModelContentBytes); err != nil {
			return err
		}
	}
	if err := s.checkOrganization(v.OrganizationID); err != nil {
		return err
	}
	if _, err := s.queries.LockActiveProject(ctx, pgquery.LockActiveProjectParams{OrganizationID: s.organization, ID: v.ProjectID}); err != nil {
		return mapError(ctx, err)
	}
	rows, err := s.queries.UpdateProjectModel(ctx, pgquery.UpdateProjectModelParams{OrganizationID: s.organization, ProjectID: v.ProjectID, ExpectedRevision: v.ModelRevision, ModelKey: v.ModelKey, ModelSha256: v.ModelSHA256, ModelBytes: v.ModelBytes, ModelContentBytes: v.ModelContentBytes})
	if err != nil {
		return mapError(ctx, err)
	}
	if rows != 1 {
		return corestore.ErrRevisionConflict
	}
	return nil
}

func (s *session) RequireProjectIdle(ctx context.Context, id tracker.ProjectID, _ time.Time) error {
	if err := s.lockProjectChildren(ctx, id, true); err != nil {
		return err
	}
	serverNow, err := s.leaseTime(ctx)
	if err != nil {
		return mapError(ctx, err)
	}
	active, err := s.queries.ProjectHasActiveWork(ctx, pgquery.ProjectHasActiveWorkParams{OrganizationID: s.organization, ProjectID: id, Now: serverNow})
	if err != nil {
		return mapError(ctx, err)
	}
	if active.Bool {
		return projectstore.ErrActiveWork
	}
	return nil
}

func (s *session) UpdateProjectSlug(ctx context.Context, id tracker.ProjectID, expected, slug string) error {
	if err := readableurl.Validate(slug); err != nil {
		return err
	}
	if _, err := s.queries.LockActiveProject(ctx, pgquery.LockActiveProjectParams{OrganizationID: s.organization, ID: id}); err != nil {
		return mapError(ctx, err)
	}
	version, err := s.ProjectVersion(ctx, id)
	if err != nil {
		return err
	}
	if version.Slug != expected {
		return corestore.ErrRevisionConflict
	}
	if err := s.reserveProjectSlug(ctx, id, slug); err != nil {
		return err
	}
	rows, err := s.queries.SetProjectSlug(ctx, pgquery.SetProjectSlugParams{OrganizationID: s.organization, ID: id, Slug: slug})
	return affected(ctx, rows, err)
}

func (s *session) UpdateProjectIcon(ctx context.Context, project tracker.ProjectID, revision int64, icon projecticon.Icon) error {
	result, err := s.db.Exec(ctx, `UPDATE project_settings SET icon_kind=$4,icon_name=$5,icon_color=$6,icon_emoji=$7,icon_image_key=$8,icon_image_sha256=$9,revision=revision+1 WHERE organization_id=$1 AND project_id=$2 AND revision=$3`, s.organization, project, revision, icon.Kind, icon.Name, icon.Color, icon.Emoji, icon.ImageKey, icon.ImageSHA256)
	if err != nil {
		return mapError(ctx, err)
	}
	n := result.RowsAffected()
	if n == 0 {
		return corestore.ErrRevisionConflict
	}
	return err
}

func (s *session) SetProjectPause(ctx context.Context, project tracker.ProjectID, pause projectstore.Pause) error {
	if pause.PausedAt == nil || pause.PausedAt.IsZero() {
		return errors.New("pause timestamp is required")
	}
	params := pgquery.SetProjectPauseParams{
		OrganizationID: s.organization,
		ProjectID:      project,
		PauseReason:    pause.Reason,
		PausedAt:       pause.PausedAt.UTC(),
	}
	if pause.ExitAt != nil && !pause.ExitAt.IsZero() {
		t := pause.ExitAt.UTC()
		params.PauseExitAt = &t
	}
	if pause.ExitIssue != "" {
		id := string(pause.ExitIssue)
		params.PauseExitIssueID = &id
	}
	rows, err := s.queries.SetProjectPause(ctx, params)
	if err != nil {
		return mapError(ctx, err)
	}
	if rows == 0 {
		return corestore.ErrNotFound
	}
	return nil
}

func (s *session) ClearProjectPause(ctx context.Context, project tracker.ProjectID) error {
	rows, err := s.queries.ClearProjectPause(ctx, pgquery.ClearProjectPauseParams{
		OrganizationID: s.organization,
		ProjectID:      project,
	})
	if err != nil {
		return mapError(ctx, err)
	}
	if rows == 0 {
		return corestore.ErrNotFound
	}
	return nil
}

func (s *session) ExpireProjectPauses(ctx context.Context, now time.Time, after tracker.ProjectID, limit int) (projectstore.ExpirePausesResult, error) {
	if err := checkPage(limit); err != nil {
		return projectstore.ExpirePausesResult{}, err
	}
	rows, err := s.queries.ExpireProjectPauses(ctx, pgquery.ExpireProjectPausesParams{
		OrganizationID: s.organization,
		AfterProjectID: after,
		LimitRows:      int32(limit),
		Now:            now.UTC(),
	})
	if err != nil {
		return projectstore.ExpirePausesResult{}, mapError(ctx, err)
	}
	result := projectstore.ExpirePausesResult{Examined: len(rows)}
	for _, row := range rows {
		result.Next = row.ProjectID
		if row.Unpaused {
			result.Unpaused = append(result.Unpaused, row.ProjectID)
		}
	}
	if len(rows) < limit {
		result.Next = ""
	}
	return result, nil
}
