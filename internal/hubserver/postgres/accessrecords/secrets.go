package accessrecords

import (
	"context"
	"errors"
	"fmt"

	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func AccessSecret(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, kind string) (accessstore.Secret, error) {
	row := accessstore.Secret{OrganizationID: tx.Organization, ProjectID: project, Kind: kind}
	query := `SELECT organization_slug,ciphertext,nonce,wrapped_data_key,master_key_version,updated_at FROM organization_secrets WHERE organization_id=$1 AND kind=$2`
	args := []any{tx.Organization, kind}
	if project != "" {
		query = `SELECT organization_slug,ciphertext,nonce,wrapped_data_key,master_key_version,updated_at FROM project_secrets WHERE organization_id=$1 AND kind=$2 AND project_id=$3`
		args = append(args, project)
	}
	err := tx.DB.QueryRow(ctx, query, args...).Scan(&row.OrganizationSlug, &row.Envelope.Ciphertext, &row.Envelope.Nonce, &row.Envelope.WrappedKey, &row.Envelope.Version, &row.UpdatedAt)
	return row, pgcore.MapError(ctx, err)
}

func AccessSecrets(ctx context.Context, tx pgcore.Transaction, afterProject tracker.ProjectID, afterKind string, limit int) ([]accessstore.Secret, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.DB.Query(ctx, `SELECT organization_id,project_id,kind,organization_slug,ciphertext,nonce,wrapped_data_key,master_key_version,updated_at FROM (
 SELECT organization_id,project_id,kind,organization_slug,ciphertext,nonce,wrapped_data_key,master_key_version,updated_at FROM project_secrets WHERE organization_id=$1
 UNION ALL SELECT organization_id,'' AS project_id,kind,organization_slug,ciphertext,nonce,wrapped_data_key,master_key_version,updated_at FROM organization_secrets WHERE organization_id=$1
 ) secrets WHERE (project_id,kind)>($2,$3) ORDER BY project_id,kind LIMIT $4`, tx.Organization, afterProject, afterKind, limit)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	result := []accessstore.Secret{}
	for rows.Next() {
		var row accessstore.Secret
		if err := rows.Scan(&row.OrganizationID, &row.ProjectID, &row.Kind, &row.OrganizationSlug, &row.Envelope.Ciphertext, &row.Envelope.Nonce, &row.Envelope.WrappedKey, &row.Envelope.Version, &row.UpdatedAt); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		result = append(result, row)
	}
	return result, pgcore.MapError(ctx, rows.Err())
}

func AccessSecretsNeedingRewrap(ctx context.Context, tx pgcore.Transaction, activeVersion int, afterProject tracker.ProjectID, afterKind string, limit int) ([]accessstore.Secret, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.DB.Query(ctx, `SELECT organization_id,project_id,kind,organization_slug,ciphertext,nonce,wrapped_data_key,master_key_version,updated_at FROM (
 SELECT organization_id,project_id,kind,organization_slug,ciphertext,nonce,wrapped_data_key,master_key_version,updated_at FROM project_secrets WHERE organization_id=$1 AND master_key_version<>$2
 UNION ALL SELECT organization_id,'' AS project_id,kind,organization_slug,ciphertext,nonce,wrapped_data_key,master_key_version,updated_at FROM organization_secrets WHERE organization_id=$1 AND master_key_version<>$2
 ) secrets WHERE (project_id,kind)>($3,$4) ORDER BY project_id,kind LIMIT $5`, tx.Organization, activeVersion, afterProject, afterKind, limit)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	result := []accessstore.Secret{}
	for rows.Next() {
		var row accessstore.Secret
		if err := rows.Scan(&row.OrganizationID, &row.ProjectID, &row.Kind, &row.OrganizationSlug, &row.Envelope.Ciphertext, &row.Envelope.Nonce, &row.Envelope.WrappedKey, &row.Envelope.Version, &row.UpdatedAt); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		result = append(result, row)
	}
	return result, pgcore.MapError(ctx, rows.Err())
}

func FirstProjectAccessSecret(ctx context.Context, tx pgcore.Transaction, readOnly bool, kind string) (accessstore.Secret, error) {
	if kind == "" {
		return accessstore.Secret{}, corestore.ErrInvalidPage
	}
	row := accessstore.Secret{OrganizationID: tx.Organization, Kind: kind}
	query := `SELECT secret.project_id,secret.organization_slug,secret.ciphertext,secret.nonce,secret.wrapped_data_key,secret.master_key_version,secret.updated_at
 FROM project_secrets secret JOIN projects project ON project.organization_id=secret.organization_id AND project.id=secret.project_id
 WHERE secret.organization_id=$1 AND secret.kind=$2 AND project.deleted_at IS NULL
 ORDER BY project.scheduling_rank,project.id LIMIT 1`
	if !readOnly {
		query += ` FOR SHARE OF secret,project`
	}
	err := tx.DB.QueryRow(ctx, query, tx.Organization, kind).Scan(&row.ProjectID, &row.OrganizationSlug, &row.Envelope.Ciphertext, &row.Envelope.Nonce, &row.Envelope.WrappedKey, &row.Envelope.Version, &row.UpdatedAt)
	return row, pgcore.MapError(ctx, err)
}

func PromoteAccessSecret(ctx context.Context, tx pgcore.Transaction, prior, row accessstore.Secret, audit accessstore.SecretAudit) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if prior.OrganizationID != row.OrganizationID || prior.ProjectID == "" || row.ProjectID != "" || prior.Kind == "" || prior.Kind != row.Kind || row.UpdatedAt.IsZero() || audit.OrganizationID != row.OrganizationID || audit.ProjectID != "" || audit.Kind != row.Kind || audit.KeyVersion != row.Envelope.Version {
		return accessstore.ErrDenied
	}
	result, err := tx.DB.Exec(ctx, `WITH source AS MATERIALIZED (
 SELECT secret.project_id,secret.organization_slug,secret.ciphertext,secret.nonce,secret.wrapped_data_key,secret.master_key_version,secret.updated_at
 FROM project_secrets secret JOIN projects project ON project.organization_id=secret.organization_id AND project.id=secret.project_id
 WHERE secret.organization_id=$1 AND secret.kind=$2 AND project.deleted_at IS NULL
 ORDER BY project.scheduling_rank,project.id LIMIT 1 FOR SHARE OF secret,project
 )
 INSERT INTO organization_secrets(organization_id,kind,organization_slug,ciphertext,nonce,wrapped_data_key,master_key_version,updated_at)
 SELECT $1,$2,$3,$4,$5,$6,$7,$8 FROM source
 WHERE source.project_id=$9 AND source.organization_slug=$10 AND source.ciphertext=$11 AND source.nonce=$12 AND source.wrapped_data_key=$13 AND source.master_key_version=$14 AND source.updated_at=$15
 ON CONFLICT (organization_id,kind) DO NOTHING`, tx.Organization, row.Kind, row.OrganizationSlug, row.Envelope.Ciphertext, row.Envelope.Nonce, row.Envelope.WrappedKey, row.Envelope.Version, row.UpdatedAt,
		prior.ProjectID, prior.OrganizationSlug, prior.Envelope.Ciphertext, prior.Envelope.Nonce, prior.Envelope.WrappedKey, prior.Envelope.Version, prior.UpdatedAt)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if result.RowsAffected() != 1 {
		if _, err := AccessSecret(ctx, tx, "", row.Kind); err == nil {
			return corestore.ErrUniqueViolation
		} else if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		return corestore.ErrRevisionConflict
	}
	return RecordAccessSecretAudit(ctx, tx, audit)
}

func EnsureOrganizationSecret(ctx context.Context, tx pgcore.Transaction, row accessstore.Secret, audit accessstore.SecretAudit) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if row.ProjectID != "" || audit.OrganizationID != row.OrganizationID || audit.ProjectID != "" || audit.Kind != row.Kind || audit.KeyVersion != row.Envelope.Version {
		return accessstore.ErrDenied
	}
	result, err := tx.DB.Exec(ctx, `INSERT INTO organization_secrets(organization_id,kind,organization_slug,ciphertext,nonce,wrapped_data_key,master_key_version,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)
 ON CONFLICT(organization_id,kind) DO NOTHING`, row.OrganizationID, row.Kind, row.OrganizationSlug, row.Envelope.Ciphertext, row.Envelope.Nonce, row.Envelope.WrappedKey, row.Envelope.Version, row.UpdatedAt)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if result.RowsAffected() == 0 {
		return nil
	}
	return RecordAccessSecretAudit(ctx, tx, audit)
}

func StoreAccessSecret(ctx context.Context, tx pgcore.Transaction, row accessstore.Secret, audit accessstore.SecretAudit) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if audit.OrganizationID != row.OrganizationID || audit.ProjectID != row.ProjectID || audit.Kind != row.Kind || audit.KeyVersion != row.Envelope.Version {
		return accessstore.ErrDenied
	}
	var err error
	if row.ProjectID == "" {
		_, err = tx.DB.Exec(ctx, `INSERT INTO organization_secrets(organization_id,kind,organization_slug,ciphertext,nonce,wrapped_data_key,master_key_version,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)
 ON CONFLICT(organization_id,kind) DO UPDATE SET organization_slug=excluded.organization_slug,ciphertext=excluded.ciphertext,nonce=excluded.nonce,wrapped_data_key=excluded.wrapped_data_key,master_key_version=excluded.master_key_version,updated_at=excluded.updated_at`, row.OrganizationID, row.Kind, row.OrganizationSlug, row.Envelope.Ciphertext, row.Envelope.Nonce, row.Envelope.WrappedKey, row.Envelope.Version, row.UpdatedAt)
	} else {
		if _, err := tx.Queries.ShareActiveProject(ctx, pgquery.ShareActiveProjectParams{OrganizationID: tx.Organization, ID: row.ProjectID}); err != nil {
			return pgcore.MapError(ctx, err)
		}

		_, err = tx.DB.Exec(ctx, `INSERT INTO project_secrets(organization_id,project_id,kind,organization_slug,ciphertext,nonce,wrapped_data_key,master_key_version,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)
 ON CONFLICT(organization_id,project_id,kind) DO UPDATE SET organization_slug=excluded.organization_slug,ciphertext=excluded.ciphertext,nonce=excluded.nonce,wrapped_data_key=excluded.wrapped_data_key,master_key_version=excluded.master_key_version,updated_at=excluded.updated_at`, row.OrganizationID, row.ProjectID, row.Kind, row.OrganizationSlug, row.Envelope.Ciphertext, row.Envelope.Nonce, row.Envelope.WrappedKey, row.Envelope.Version, row.UpdatedAt)
	}
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	return RecordAccessSecretAudit(ctx, tx, audit)
}

func DeleteAccessSecret(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, kind string, audit accessstore.SecretAudit) error {
	if err := tx.CheckOrganization(audit.OrganizationID); err != nil {
		return err
	}
	if audit.ProjectID != project || audit.Kind != kind {
		return accessstore.ErrDenied
	}
	var err error
	if project == "" {
		_, err = tx.DB.Exec(ctx, `DELETE FROM organization_secrets WHERE organization_id=$1 AND kind=$2`, tx.Organization, kind)
	} else {
		_, err = tx.DB.Exec(ctx, `DELETE FROM project_secrets WHERE organization_id=$1 AND project_id=$2 AND kind=$3`, tx.Organization, project, kind)
	}
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	return RecordAccessSecretAudit(ctx, tx, audit)
}

func RecordAccessSecretAudit(ctx context.Context, tx pgcore.Transaction, audit accessstore.SecretAudit) error {
	if err := tx.CheckOrganization(audit.OrganizationID); err != nil {
		return err
	}
	var err error
	if audit.ProjectID == "" {
		_, err = tx.DB.Exec(ctx, `INSERT INTO organization_secret_audit(organization_id,actor,kind,key_version,event,recorded_at) VALUES($1,$2,$3,$4,$5,$6)`, tx.Organization, audit.Actor, audit.Kind, audit.KeyVersion, audit.Event, audit.RecordedAt)
	} else {
		_, err = tx.DB.Exec(ctx, `INSERT INTO project_secret_audit(organization_id,project_id,actor,kind,key_version,event,recorded_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, tx.Organization, audit.ProjectID, audit.Actor, audit.Kind, audit.KeyVersion, audit.Event, audit.RecordedAt)
	}
	if err != nil {
		return fmt.Errorf("record secret audit: %w", pgcore.MapError(ctx, err))
	}
	return nil
}

func RewrapAccessSecret(ctx context.Context, tx pgcore.Transaction, prior accessstore.Secret, envelope hubsecrets.Envelope, audit accessstore.SecretAudit) error {
	if err := tx.CheckOrganization(prior.OrganizationID); err != nil {
		return err
	}
	if audit.OrganizationID != prior.OrganizationID || audit.ProjectID != prior.ProjectID || audit.Kind != prior.Kind || audit.KeyVersion != envelope.Version {
		return accessstore.ErrDenied
	}
	query := `UPDATE organization_secrets SET wrapped_data_key=$3,master_key_version=$4 WHERE organization_id=$1 AND kind=$2 AND wrapped_data_key=$5 AND master_key_version=$6 AND ciphertext=$7 AND nonce=$8 AND updated_at=$9`
	args := []any{tx.Organization, prior.Kind, envelope.WrappedKey, envelope.Version, prior.Envelope.WrappedKey, prior.Envelope.Version, prior.Envelope.Ciphertext, prior.Envelope.Nonce, prior.UpdatedAt}
	if prior.ProjectID != "" {
		query = `UPDATE project_secrets SET wrapped_data_key=$3,master_key_version=$4 WHERE organization_id=$1 AND kind=$2 AND wrapped_data_key=$5 AND master_key_version=$6 AND ciphertext=$7 AND nonce=$8 AND updated_at=$9 AND project_id=$10`
		args = append(args, prior.ProjectID)
	}
	result, err := tx.DB.Exec(ctx, query, args...)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	n := result.RowsAffected()
	if n == 0 {
		return corestore.ErrRevisionConflict
	}
	return RecordAccessSecretAudit(ctx, tx, audit)
}
