package postgres

import (
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/attachmentstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const attachmentRecordColumns = `organization_id,project_id,id,uploader,name,content_type,size,sha256,width,height,created_at,work_item_id,comment_id,evidence_attempt_id,evidence_caption,deleted_at,object_deleted_at,kind,retention_class,object_key,uncompressed_size,codec,schema_version,storage_binding_id,customer_owned,pending_content`

func scanAttachmentRecord(row interface{ Scan(...any) error }) (attachmentstore.Record, error) {
	var r attachmentstore.Record
	var project, item, comment, attempt pgtype.Text
	err := row.Scan(&r.OrganizationID, &project, &r.Metadata.ID, &r.Metadata.Uploader, &r.Metadata.Name, &r.Metadata.ContentType, &r.Metadata.Size, &r.Metadata.SHA256, &r.Metadata.Width, &r.Metadata.Height, &r.Metadata.CreatedAt, &item, &comment, &attempt, &r.EvidenceCaption, &r.Metadata.DeletedAt, &r.ObjectDeletedAt, &r.Kind, &r.Retention, &r.ObjectKey, &r.UncompressedSize, &r.Codec, &r.SchemaVersion, &r.StorageBindingID, &r.CustomerOwned, &r.PendingContent)
	r.Metadata.ProjectID = project.String
	r.Metadata.WorkItemID, r.Metadata.CommentID, r.EvidenceAttemptID = item.String, comment.String, attempt.String
	return r, err
}
func (s *session) Attachment(ctx context.Context, project tracker.ProjectID, id string) (attachmentstore.Record, error) {
	r, err := scanAttachmentRecord(s.db.QueryRow(ctx, `SELECT `+attachmentRecordColumns+` FROM attachments WHERE organization_id=$1 AND project_id IS NOT DISTINCT FROM NULLIF($2,'') AND id=$3`, s.organization, project, id))
	return r, mapError(ctx, err)
}
func (s *session) LockAttachment(ctx context.Context, project tracker.ProjectID, id string) (attachmentstore.Record, error) {
	r, err := scanAttachmentRecord(s.db.QueryRow(ctx, `SELECT `+attachmentRecordColumns+` FROM attachments WHERE organization_id=$1 AND project_id IS NOT DISTINCT FROM NULLIF($2,'') AND id=$3 FOR SHARE`, s.organization, project, id))
	return r, mapError(ctx, err)
}
func (s *session) AttachmentEvidence(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID, attempt string, limit int) ([]attachmentstore.Record, error) {
	return s.AttachmentEvidenceAfter(ctx, project, item, attempt, time.Time{}, "", limit)
}

func (s *session) LatestAttachmentEvidence(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID, attempt string, limit int) ([]attachmentstore.Record, error) {
	if limit < 1 || limit > 201 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := s.db.Query(ctx, `SELECT `+attachmentRecordColumns+` FROM attachments WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3 AND evidence_attempt_id=$4 ORDER BY created_at DESC,id DESC LIMIT $5`, s.organization, project, item, attempt, limit)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	defer rows.Close()
	result := []attachmentstore.Record{}
	for rows.Next() {
		r, err := scanAttachmentRecord(rows)
		if err != nil {
			return nil, mapError(ctx, err)
		}
		result = append(result, r)
	}
	return result, mapError(ctx, rows.Err())
}

func (s *session) AttachmentEvidenceAfter(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID, attempt string, at time.Time, after string, limit int) ([]attachmentstore.Record, error) {
	if limit < 1 || limit > 201 {
		return nil, corestore.ErrInvalidPage
	}
	query := `SELECT ` + attachmentRecordColumns + ` FROM attachments WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3 AND evidence_attempt_id=$4`
	args := []any{s.organization, project, item, attempt, limit}
	if after != "" {
		query += ` AND (created_at,id)>($6,$7)`
		args = append(args, at, after)
	}
	rows, err := s.db.Query(ctx, query+` ORDER BY created_at,id LIMIT $5`, args...)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	defer rows.Close()
	result := []attachmentstore.Record{}
	for rows.Next() {
		r, err := scanAttachmentRecord(rows)
		if err != nil {
			return nil, mapError(ctx, err)
		}
		result = append(result, r)
	}
	return result, mapError(ctx, rows.Err())
}
func (s *session) CreateAttachment(ctx context.Context, r attachmentstore.Record) error {
	if err := s.checkOrganization(r.OrganizationID); err != nil {
		return err
	}
	if r.Metadata.Validate() != nil || r.Metadata.ProjectID == "" && (r.Retention != "organization" || r.Metadata.Name != "organization-logo.png" || r.Metadata.WorkItemID != "") || r.Metadata.Uploader == "" || r.Metadata.CreatedAt.IsZero() || r.Kind != "attachment" || r.PendingContent != nil {
		return attachment.ErrInvalid
	}
	if r.Metadata.WorkItemID != "" {
		item, err := s.WorkItem(ctx, tracker.ProjectID(r.Metadata.ProjectID), tracker.NativeWorkItemID(r.Metadata.WorkItemID))
		if err != nil {
			return err
		}
		if r.Metadata.CommentID != "" {
			if _, err := s.Comment(ctx, item.ProjectID, item.NativeID, r.Metadata.CommentID); err != nil {
				return err
			}
		}
		if r.EvidenceAttemptID != "" {
			attempt, err := s.Attempt(ctx, r.EvidenceAttemptID)
			if err != nil {
				return err
			}
			if attempt.IssueID != item.ID {
				return corestore.ErrTenantMismatch
			}
		}
	} else if r.Metadata.CommentID != "" || r.EvidenceAttemptID != "" {
		return attachment.ErrInvalid
	}
	_, err := s.db.Exec(ctx, `INSERT INTO attachments (`+attachmentRecordColumns+`) VALUES ($1,NULLIF($2,''),$3,$4,$5,$6,$7,$8,$9,$10,$11,NULLIF($12,''),NULLIF($13,''),NULLIF($14,''),$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26)`, s.organization, r.Metadata.ProjectID, r.Metadata.ID, r.Metadata.Uploader, r.Metadata.Name, r.Metadata.ContentType, r.Metadata.Size, r.Metadata.SHA256, r.Metadata.Width, r.Metadata.Height, r.Metadata.CreatedAt, r.Metadata.WorkItemID, r.Metadata.CommentID, r.EvidenceAttemptID, r.EvidenceCaption, r.Metadata.DeletedAt, r.ObjectDeletedAt, r.Kind, r.Retention, r.ObjectKey, r.UncompressedSize, r.Codec, r.SchemaVersion, r.StorageBindingID, r.CustomerOwned, r.PendingContent)
	return mapError(ctx, err)
}
func (s *session) AttachmentReferences(ctx context.Context, project tracker.ProjectID, id string, limit int) ([]attachmentstore.Reference, error) {
	if limit < 1 || limit > 201 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := s.db.Query(ctx, `SELECT project_id,attachment_id,work_item_id,comment_id,retain_with_work_item FROM attachment_item_references WHERE organization_id=$1 AND project_id=$2 AND attachment_id=$3 ORDER BY work_item_id,comment_id LIMIT $4`, s.organization, project, id, limit)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	defer rows.Close()
	result := []attachmentstore.Reference{}
	for rows.Next() {
		var r attachmentstore.Reference
		if err := rows.Scan(&r.ProjectID, &r.AttachmentID, &r.WorkItemID, &r.CommentID, &r.RetainWithWorkItem); err != nil {
			return nil, mapError(ctx, err)
		}
		result = append(result, r)
	}
	return result, mapError(ctx, rows.Err())
}
func (s *session) BindAttachment(ctx context.Context, reference attachmentstore.Reference) error {
	project, id, item, comment := reference.ProjectID, reference.AttachmentID, reference.WorkItemID, reference.CommentID
	record, err := scanAttachmentRecord(s.db.QueryRow(ctx, `SELECT `+attachmentRecordColumns+` FROM attachments WHERE organization_id=$1 AND project_id=$2 AND id=$3 FOR UPDATE`, s.organization, project, id))
	if err != nil {
		return mapError(ctx, err)
	}
	if record.Metadata.DeletedAt != nil || record.ObjectDeletedAt != nil || record.PendingContent != nil {
		return corestore.ErrNotFound
	}
	if _, err := s.WorkItem(ctx, project, item); err != nil {
		return err
	}
	if comment != "" {
		if _, err := s.Comment(ctx, project, item, comment); err != nil {
			return err
		}
	}
	references, err := s.AttachmentReferences(ctx, project, id, 200)
	if err != nil {
		return err
	}
	if len(references) == 200 {
		existing := false
		for _, current := range references {
			if current.WorkItemID == item && current.CommentID == comment {
				existing = true
				break
			}
		}
		if !existing {
			return attachment.ErrInvalid
		}
	}
	result, err := s.db.Exec(ctx, `INSERT INTO attachment_item_references (organization_id,project_id,attachment_id,work_item_id,comment_id,retain_with_work_item) VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (organization_id,attachment_id,work_item_id,comment_id) DO UPDATE SET retain_with_work_item=attachment_item_references.retain_with_work_item OR EXCLUDED.retain_with_work_item WHERE attachment_item_references.project_id=EXCLUDED.project_id`, s.organization, project, id, item, comment, reference.RetainWithWorkItem)
	if err != nil {
		return mapError(ctx, err)
	}
	count := result.RowsAffected()
	if count != 1 {
		return corestore.ErrRevisionConflict
	}
	return s.refreshAttachmentReferenceHeader(ctx, project, id)
}

func (s *session) refreshAttachmentReferenceHeader(ctx context.Context, project tracker.ProjectID, id string) error {
	references, err := s.AttachmentReferences(ctx, project, id, 201)
	if err != nil {
		return err
	}
	if len(references) > 200 {
		return attachment.ErrInvalid
	}
	var item tracker.NativeWorkItemID
	var comment string
	retention := "expiring"
	if len(references) != 0 {
		item, comment, retention = references[0].WorkItemID, references[0].CommentID, "work_item"
	}
	_, err = s.db.Exec(ctx, `UPDATE attachments SET work_item_id=CASE WHEN evidence_attempt_id IS NULL THEN NULLIF($4,'') ELSE work_item_id END,comment_id=CASE WHEN evidence_attempt_id IS NULL THEN NULLIF($5,'') ELSE comment_id END,retention_class=CASE WHEN retention_class IN ('','expiring','work_item') THEN $6 ELSE retention_class END WHERE organization_id=$1 AND project_id=$2 AND id=$3`, s.organization, project, id, item, comment, retention)
	return mapError(ctx, err)
}

func (s *session) ReplaceAttachmentReferences(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID, comment string, previous, current []string) error {
	if len(previous) > 200 || len(current) > 200 {
		return attachment.ErrInvalid
	}
	ids := append(slices.Clone(previous), current...)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	for _, id := range ids {
		if slices.Contains(previous, id) && slices.Contains(current, id) {
			continue
		}
		record, err := scanAttachmentRecord(s.db.QueryRow(ctx, `SELECT `+attachmentRecordColumns+` FROM attachments WHERE organization_id=$1 AND project_id=$2 AND id=$3 FOR UPDATE`, s.organization, project, id))
		if errors.Is(err, pgx.ErrNoRows) && !slices.Contains(current, id) {
			continue
		}
		if err != nil {
			return mapError(ctx, err)
		}
		if slices.Contains(current, id) {
			if record.Metadata.DeletedAt != nil || record.ObjectDeletedAt != nil || record.PendingContent != nil {
				return corestore.ErrNotFound
			}
			if err := s.BindAttachment(ctx, attachmentstore.Reference{ProjectID: project, AttachmentID: id, WorkItemID: item, CommentID: comment}); err != nil {
				return err
			}
		} else {
			if _, err := s.db.Exec(ctx, `DELETE FROM attachment_item_references WHERE organization_id=$1 AND project_id=$2 AND attachment_id=$3 AND work_item_id=$4 AND comment_id=$5 AND NOT retain_with_work_item`, s.organization, project, id, item, comment); err != nil {
				return mapError(ctx, err)
			}
			if err := s.refreshAttachmentReferenceHeader(ctx, project, id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *session) DeleteAttachment(ctx context.Context, project tracker.ProjectID, id string, at time.Time) error {
	result, err := s.db.Exec(ctx, `UPDATE attachments SET deleted_at=COALESCE(deleted_at,$4) WHERE organization_id=$1 AND project_id=$2 AND id=$3 AND kind='attachment' AND retention_class<>'organization' AND NOT customer_owned AND storage_binding_id='' AND pending_content IS NULL AND object_key IN ('','orgs/' || organization_id || '/attachments/' || id)`, s.organization, project, id, at)
	if err != nil {
		return mapError(ctx, err)
	}
	count := result.RowsAffected()
	if count == 0 {
		return corestore.ErrNotFound
	}
	return nil
}

func (s *session) FinishAttachmentDeletion(ctx context.Context, receipt attachment.AttachmentDeletionReceipt, at time.Time) error {
	predicate := managedAttachmentPredicate
	args := []any{s.organization, receipt.ID}
	if target := receipt.Archive; target != nil {
		if !target.Valid(string(s.organization)) {
			return attachment.ErrInvalid
		}
		predicate = rejectedArchivePredicate + ` AND object_key=$3 AND storage_binding_id=$4 AND customer_owned=$5`
		args = append(args, target.Key, target.BindingID, target.CustomerOwned)
	}
	var size int64
	var customerOwned, completed bool
	err := s.db.QueryRow(ctx, `SELECT size,customer_owned,object_deleted_at IS NOT NULL FROM attachments WHERE organization_id=$1 AND id=$2 AND deleted_at IS NOT NULL AND `+predicate+` FOR UPDATE`, args...).Scan(&size, &customerOwned, &completed)
	if err != nil {
		return mapError(ctx, err)
	}
	if completed {
		return nil
	}
	if _, err := s.db.Exec(ctx, `UPDATE attachments SET object_deleted_at=$3 WHERE organization_id=$1 AND id=$2`, s.organization, receipt.ID, at); err != nil {
		return mapError(ctx, err)
	}
	if customerOwned {
		return nil
	}
	_, err = s.AdjustCollaborationBytes(ctx, -size, math.MaxInt64)
	return err
}

const managedAttachmentPredicate = `kind='attachment' AND NOT customer_owned AND storage_binding_id='' AND pending_content IS NULL AND object_key IN ('','orgs/' || organization_id || '/attachments/' || id)`
const rejectedArchivePredicate = `kind='archive' AND pending_content IS NULL`
const orphanAttachmentPredicate = `deleted_at IS NULL AND object_deleted_at IS NULL AND retention_class IN ('','expiring') AND work_item_id IS NULL AND created_at<=$2`
const expiredAttachmentPredicate = `deleted_at IS NULL AND object_deleted_at IS NULL AND retention_class='expiring' AND work_item_id IS NOT NULL AND created_at<=$6`
const attachmentHasReferences = `EXISTS(SELECT 1 FROM attachment_item_references r WHERE r.organization_id=attachments.organization_id AND r.attachment_id=attachments.id)`

func (s *session) AttachmentDeletionCandidates(ctx context.Context, cutoff, archiveAsOf time.Time, limit int) ([]attachmentstore.Record, error) {
	if cutoff.IsZero() || limit < 1 || limit > 100 {
		return nil, corestore.ErrInvalidPage
	}
	retentionCutoff := cutoff.Add(attachment.OrphanTTL - attachment.ExpiringRetentionTTL)
	var reservedBefore, rejectedBefore *time.Time
	if !archiveAsOf.IsZero() {
		reservedBefore = &archiveAsOf
		cutoff := archiveAsOf.Add(-attachment.ArchiveUploadTimeout)
		rejectedBefore = &cutoff
	}
	rows, err := s.db.Query(ctx, `SELECT * FROM (
 (SELECT `+attachmentRecordColumns+` FROM attachments WHERE organization_id=$1 AND `+managedAttachmentPredicate+` AND deleted_at IS NOT NULL AND object_deleted_at IS NULL ORDER BY created_at,id LIMIT $3)
 UNION ALL
 (SELECT `+attachmentRecordColumns+` FROM attachments WHERE organization_id=$1 AND `+managedAttachmentPredicate+` AND `+orphanAttachmentPredicate+` ORDER BY created_at,id LIMIT $3)
 UNION ALL
 (SELECT `+attachmentRecordColumns+` FROM attachments WHERE organization_id=$1 AND `+managedAttachmentPredicate+` AND `+expiredAttachmentPredicate+` ORDER BY created_at,id LIMIT $3)
 UNION ALL
 (SELECT `+attachmentRecordColumns+` FROM attachments WHERE organization_id=$1 AND `+rejectedArchivePredicate+` AND deleted_at IS NOT NULL AND deleted_at<=$5
  AND (archive_upload_expires_at IS NOT NULL OR deleted_at<=$4) AND object_deleted_at IS NULL ORDER BY deleted_at,id LIMIT $3)
 UNION ALL
 (SELECT `+attachmentRecordColumns+` FROM attachments WHERE organization_id=$1 AND `+expiringArchivePredicate+` AND archive_upload_expires_at<=$5 ORDER BY archive_upload_expires_at,id LIMIT $3)
 ) candidates ORDER BY created_at,id LIMIT $3`, s.organization, cutoff, limit, rejectedBefore, reservedBefore, retentionCutoff)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	defer rows.Close()
	records := []attachmentstore.Record{}
	for rows.Next() {
		record, err := scanAttachmentRecord(rows)
		if err != nil {
			return nil, mapError(ctx, err)
		}
		records = append(records, record)
	}
	return records, mapError(ctx, rows.Err())
}

func (s *session) ExpireAttachment(ctx context.Context, project tracker.ProjectID, id string, cutoff, at time.Time) (bool, error) {
	var locked tracker.ProjectID
	if err := s.db.QueryRow(ctx, `SELECT id FROM projects WHERE organization_id=$1 AND id=$2 FOR UPDATE`, s.organization, project).Scan(&locked); err != nil {
		return false, mapError(ctx, err)
	}
	retentionCutoff := at.Add(-attachment.ExpiringRetentionTTL)
	var expired bool
	err := s.db.QueryRow(ctx, `UPDATE attachments SET
 retention_class=CASE WHEN work_item_id IS NULL AND `+attachmentHasReferences+` THEN 'work_item' ELSE retention_class END,
 deleted_at=CASE WHEN work_item_id IS NULL AND `+attachmentHasReferences+` THEN NULL ELSE $5::timestamptz END
 WHERE organization_id=$1 AND project_id=$3 AND id=$4 AND `+managedAttachmentPredicate+` AND ((`+orphanAttachmentPredicate+`) OR (`+expiredAttachmentPredicate+`)) RETURNING deleted_at IS NOT NULL`, s.organization, cutoff, project, id, at, retentionCutoff).Scan(&expired)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return expired, mapError(ctx, err)
}

func (s *session) DeleteIconAttachment(ctx context.Context, project tracker.ProjectID, id string, at time.Time) error {
	_, err := s.db.Exec(ctx, `UPDATE attachments SET deleted_at=COALESCE(deleted_at,$4) WHERE organization_id=$1 AND project_id IS NOT DISTINCT FROM NULLIF($2,'') AND id=$3 AND kind='attachment' AND retention_class='organization' AND name IN ('project-icon.png','organization-logo.png')`, s.organization, project, id, at)
	return mapError(ctx, err)
}
