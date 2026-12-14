package accessrecords

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func RecordAccessAudit(ctx context.Context, tx pgcore.Transaction, row accessstore.Audit) (int64, error) {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return 0, err
	}
	var key, digest, compressed, content, version any
	if row.Mutation != nil {
		if err := row.Mutation.Validate(string(tx.Organization)); err != nil {
			return 0, err
		}
		key, digest, compressed, content, version = row.Mutation.Key, row.Mutation.SHA256, row.Mutation.CompressedSize, row.Mutation.UncompressedSize, row.Mutation.SchemaVersion
	}
	err := tx.DB.QueryRow(ctx, `INSERT INTO hosted_audit(organization_id,id,session_id,actual_actor,effective_user,reason,event,route,project_id,status,started_at,expires_at,recorded_at,recorded_at_ns,mutation_object_key,mutation_sha256,mutation_bytes,mutation_content_bytes,mutation_format_version,account_kind,account_retry,key_id,key_kind,key_owner,resource)
 VALUES($1,COALESCE(NULLIF($2,0),nextval('hosted_audit_id_seq')),$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25) RETURNING id`, tx.Organization, row.ID, row.SessionID, row.ActualActor, row.EffectiveUser, row.Reason, row.Event, row.Route, row.ProjectID, row.Status, row.StartedAt, row.ExpiresAt, row.RecordedAt, row.RecordedAtNS, key, digest, compressed, content, version, row.AccountKind, row.AccountRetry, row.KeyID, row.KeyKind, row.KeyOwner, row.Resource).Scan(&row.ID)
	if err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	_, err = tx.DB.Exec(ctx, `INSERT INTO hosted_audit_times(organization_id,audit_id,recorded_at_ns) VALUES($1,$2,$3)`, tx.Organization, row.ID, row.RecordedAtNS)
	return row.ID, pgcore.MapError(ctx, err)
}

func AccessAudit(ctx context.Context, tx pgcore.Transaction, id int64) (accessstore.Audit, error) {
	var row accessstore.Audit
	var key, digest pgtype.Text
	var compressed, content, version pgtype.Int8
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,id,session_id,actual_actor,effective_user,reason,event,route,project_id,status,started_at,expires_at,recorded_at,recorded_at_ns,mutation_object_key,mutation_sha256,mutation_bytes,mutation_content_bytes,mutation_format_version,account_kind,account_retry,key_id,key_kind,key_owner,resource FROM hosted_audit WHERE organization_id=$1 AND id=$2`, tx.Organization, id).Scan(&row.OrganizationID, &row.ID, &row.SessionID, &row.ActualActor, &row.EffectiveUser, &row.Reason, &row.Event, &row.Route, &row.ProjectID, &row.Status, &row.StartedAt, &row.ExpiresAt, &row.RecordedAt, &row.RecordedAtNS, &key, &digest, &compressed, &content, &version, &row.AccountKind, &row.AccountRetry, &row.KeyID, &row.KeyKind, &row.KeyOwner, &row.Resource)
	if err != nil {
		return row, pgcore.MapError(ctx, err)
	}
	if key.Valid {
		row.Mutation = &attachment.ArchiveReference{Key: key.String, SHA256: digest.String, CompressedSize: compressed.Int64, UncompressedSize: content.Int64, SchemaVersion: int(version.Int64), Codec: "gzip", Kind: "archive", Retention: attachment.ArchiveRetention}
	}
	return row, nil
}

func UpdateAccessKeyAudit(ctx context.Context, tx pgcore.Transaction, id int64, key, operation string, project tracker.ProjectID, resource string, status int) error {
	result, err := tx.DB.Exec(ctx, `UPDATE hosted_audit SET route=$4,project_id=$5,resource=$6,status=$7 WHERE organization_id=$1 AND id=$2 AND key_id=$3`, tx.Organization, id, key, operation, project, resource, status)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	n := result.RowsAffected()
	return pgcore.Affected(ctx, n, err)
}

func PruneAccessAuditReads(ctx context.Context, tx pgcore.Transaction, readOnly bool, limit int) (int, error) {
	if limit < 1 || limit > accessstore.MaxAuditPruneBatch {
		return 0, corestore.ErrInvalidPage
	}
	if readOnly {
		return 0, accessstore.ErrTransactionRequired
	}
	var count int
	err := tx.DB.QueryRow(ctx, `SELECT public.prune_legacy_access_audits($1)`, limit).Scan(&count)
	return count, pgcore.MapError(ctx, err)
}

func PruneAccessAuditsBefore(ctx context.Context, tx pgcore.Transaction, readOnly bool, cutoff time.Time, limit int) (int, error) {
	if cutoff.IsZero() || cutoff.UnixNano() <= 0 || limit < 1 || limit > accessstore.MaxAuditPruneBatch {
		return 0, corestore.ErrInvalidPage
	}
	if readOnly {
		return 0, accessstore.ErrTransactionRequired
	}
	var count int
	err := tx.DB.QueryRow(ctx, `SELECT public.prune_expired_access_audits($1,$2)`, cutoff.UnixNano(), limit).Scan(&count)
	return count, pgcore.MapError(ctx, err)
}
