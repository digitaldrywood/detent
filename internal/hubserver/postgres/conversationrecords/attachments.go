package conversationrecords

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const pgConversationAttachmentColumns = `organization_id,project_id,conversation_id,id,coalesce(message_id,''),principal_id,name,mime,size,artifact_ref,coalesce(content_attachment_id,''),created_at,expires_at,deleted_at`

func scanPGConversationAttachment(row interface{ Scan(...any) error }) (conversationstore.Attachment, error) {
	var a conversationstore.Attachment
	err := row.Scan(&a.OrganizationID, &a.ProjectID, &a.ConversationID, &a.ID, &a.MessageID, &a.PrincipalID, &a.Name, &a.MIME, &a.Size, &a.ArtifactRef, &a.ContentID, &a.CreatedAt, &a.ExpiresAt, &a.DeletedAt)
	return a, err
}

func ConversationAttachment(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, conversationID, id string) (conversationstore.Attachment, error) {
	a, err := scanPGConversationAttachment(tx.DB.QueryRow(ctx, `SELECT `+pgConversationAttachmentColumns+` FROM conversation_attachments WHERE organization_id=$1 AND project_id=$2 AND conversation_id=$3 AND id=$4`, tx.Organization, project, conversationID, id))
	return a, pgcore.MapError(ctx, err)
}

func ConversationAttachmentByRef(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, conversationID, ref string) (conversationstore.Attachment, error) {
	a, err := scanPGConversationAttachment(tx.DB.QueryRow(ctx, `SELECT `+pgConversationAttachmentColumns+` FROM conversation_attachments WHERE organization_id=$1 AND project_id=$2 AND conversation_id=$3 AND artifact_ref=$4`, tx.Organization, project, conversationID, ref))
	return a, pgcore.MapError(ctx, err)
}

func CreateConversationAttachment(ctx context.Context, tx pgcore.Transaction, host AttachmentHost, a conversationstore.Attachment, object conversationstore.ContentObject) error {
	if err := tx.CheckOrganization(a.OrganizationID); err != nil {
		return err
	}
	if a.OrganizationID != object.OrganizationID || a.ContentID != object.ID || object.ID != ContentID(string(tx.Organization), object.Reference) || object.Reference.Validate(string(tx.Organization)) != nil || object.Reference.UncompressedSize != a.Size || a.CreatedAt.IsZero() || object.CreatedAt.IsZero() || a.ProjectID == "" || a.PrincipalID == "" || a.ArtifactRef == "" || a.Name == "" || a.MIME == "" || a.MessageID != "" || a.DeletedAt != nil || a.ExpiresAt == nil || !a.ExpiresAt.After(a.CreatedAt) || conversation.ValidateAttachmentID(a.ID) != nil || conversation.ValidateAttachmentBytes(a.Size) != nil {
		return corestore.ErrInvalidPage
	}
	current, err := AttachmentConversation(ctx, tx, a.ProjectID, a.ConversationID)
	if err != nil {
		return err
	}
	if current.OrganizationID != a.OrganizationID {
		return corestore.ErrTenantMismatch
	}
	if _, err := host.AccessCredential(ctx, a.PrincipalID); err != nil {
		return err
	}
	archive, err := host.RegisterArchiveObject(ctx, artifactstore.ArchiveObject{OrganizationID: tx.Organization, ID: object.ID, Reference: object.Reference, CreatedAt: object.CreatedAt})
	if err != nil {
		return err
	}
	ref := object.Reference
	_, err = tx.DB.Exec(ctx, `INSERT INTO conversation_content_objects (organization_id,id,archive_id,object_key,sha256,compressed_size,uncompressed_size,codec,schema_version,kind,retention,binding_id,customer_owned,created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) ON CONFLICT (organization_id,id) DO NOTHING`, tx.Organization, object.ID, archive.ID, ref.Key, ref.SHA256, ref.CompressedSize, ref.UncompressedSize, ref.Codec, ref.SchemaVersion, ref.Kind, ref.Retention, ref.BindingID, ref.CustomerOwned, object.CreatedAt)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	stored, err := ConversationContent(ctx, tx, object.ID)
	if err != nil {
		return err
	}
	if stored.Reference != ref || stored.ArchiveID != archive.ID {
		return corestore.ErrUniqueViolation
	}
	_, err = tx.DB.Exec(ctx, `INSERT INTO conversation_attachments (organization_id,project_id,conversation_id,id,principal_id,name,mime,size,artifact_ref,content_attachment_id,created_at,expires_at,collaboration_bytes) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$8)`, tx.Organization, a.ProjectID, a.ConversationID, a.ID, a.PrincipalID, a.Name, a.MIME, a.Size, a.ArtifactRef, a.ContentID, a.CreatedAt, a.ExpiresAt)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	return host.AddArchiveOwner(ctx, artifactstore.ArchiveOwner{OrganizationID: tx.Organization, ArchiveID: archive.ID, Kind: "conversation-attachment", ID: a.ID, CreatedAt: a.CreatedAt})
}

func DeleteConversationAttachment(ctx context.Context, tx pgcore.Transaction, host AttachmentHost, project tracker.ProjectID, conversationID, id string, at time.Time) error {
	a, charged, err := conversationAttachmentCharge(ctx, tx, project, conversationID, id)
	if err != nil {
		return err
	}
	if a.DeletedAt != nil || a.MessageID != "" || a.ContentID == "" || at.IsZero() {
		return corestore.ErrNotFound
	}
	object, err := ConversationContent(ctx, tx, a.ContentID)
	if err != nil {
		return err
	}
	if err := host.LockArchiveAccounting(ctx); err != nil {
		return err
	}
	var shared bool
	err = tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_attachments c JOIN archive_object_owners o ON o.organization_id=c.organization_id AND o.archive_id=x.id AND o.owner_kind='conversation-attachment' AND o.owner_id=c.id WHERE c.organization_id=x.organization_id AND c.content_attachment_id=$3 AND c.id<>$4 AND ($5::bigint=0 OR c.collaboration_bytes>0)) FROM archive_objects x WHERE x.organization_id=$1 AND x.id=$2 FOR UPDATE OF x`, tx.Organization, object.ArchiveID, a.ContentID, id, charged).Scan(&shared)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if (charged == 0 || host.ArchiveBillingPresent()) && shared {
		return reclaimConversationAttachmentRow(ctx, tx, host, project, conversationID, id, object.ArchiveID, false)
	}
	result, err := tx.DB.Exec(ctx, `UPDATE conversation_attachments SET deleted_at=$5 WHERE organization_id=$1 AND project_id=$2 AND conversation_id=$3 AND id=$4 AND message_id IS NULL AND deleted_at IS NULL`, tx.Organization, project, conversationID, id, at)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if result.RowsAffected() != 1 {
		return corestore.ErrNotFound
	}
	return nil
}

const conversationAttachmentReclaimOwnerKind = "conversation-attachment-reclaim"

func reclaimConversationAttachmentRow(ctx context.Context, tx pgcore.Transaction, host AttachmentHost, project tracker.ProjectID, conversationID, id, archiveID string, deleted bool) error {
	condition := `deleted_at IS NULL`
	if deleted {
		condition = `deleted_at IS NOT NULL`
	}
	var charged int64
	err := tx.DB.QueryRow(ctx, `DELETE FROM conversation_attachments WHERE organization_id=$1 AND project_id=$2 AND conversation_id=$3 AND id=$4 AND message_id IS NULL AND `+condition+` RETURNING collaboration_bytes`, tx.Organization, project, conversationID, id).Scan(&charged)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if deleted {
		if err := host.RemoveArchiveOwner(ctx, artifactstore.ArchiveOwner{OrganizationID: tx.Organization, ArchiveID: archiveID, Kind: conversationAttachmentReclaimOwnerKind, ID: id}); err != nil {
			return err
		}
	}
	if err := host.RemoveArchiveOwner(ctx, artifactstore.ArchiveOwner{OrganizationID: tx.Organization, ArchiveID: archiveID, Kind: "conversation-attachment", ID: id}); err != nil {
		return err
	}
	if charged <= 0 {
		return nil
	}
	_, err = host.AdjustCollaborationBytes(ctx, -charged, math.MaxInt64)
	return err
}

func conversationAttachmentCharge(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, conversationID, id string) (conversationstore.Attachment, int64, error) {
	var a conversationstore.Attachment
	var charged int64
	err := tx.DB.QueryRow(ctx, `SELECT `+pgConversationAttachmentColumns+`,collaboration_bytes FROM conversation_attachments WHERE organization_id=$1 AND project_id=$2 AND conversation_id=$3 AND id=$4`, tx.Organization, project, conversationID, id).Scan(&a.OrganizationID, &a.ProjectID, &a.ConversationID, &a.ID, &a.MessageID, &a.PrincipalID, &a.Name, &a.MIME, &a.Size, &a.ArtifactRef, &a.ContentID, &a.CreatedAt, &a.ExpiresAt, &a.DeletedAt, &charged)
	return a, charged, pgcore.MapError(ctx, err)
}

func ConversationContentReferenced(ctx context.Context, tx pgcore.Transaction, contentID, excludeAttachmentID string) (bool, error) {
	var referenced bool
	err := tx.DB.QueryRow(ctx, `SELECT
		EXISTS(SELECT 1 FROM conversation_attachments WHERE organization_id=$1 AND content_attachment_id=$2 AND id<>$3) OR
		EXISTS(SELECT 1 FROM conversations WHERE organization_id=$1 AND content_attachment_id=$2 AND content_attachment_id<>'') OR
		EXISTS(SELECT 1 FROM conversation_messages WHERE organization_id=$1 AND content_attachment_id=$2 AND content_attachment_id<>'') OR
		EXISTS(SELECT 1 FROM conversation_questions WHERE organization_id=$1 AND content_attachment_id=$2 AND content_attachment_id<>'') OR
		EXISTS(SELECT 1 FROM conversation_commands WHERE organization_id=$1 AND content_attachment_id=$2 AND content_attachment_id<>'') OR
		EXISTS(SELECT 1 FROM conversation_events WHERE organization_id=$1 AND content_attachment_id=$2 AND content_attachment_id<>'') OR
		EXISTS(SELECT 1 FROM conversation_tool_revisions WHERE organization_id=$1 AND content_attachment_id=$2 AND content_attachment_id<>'') OR
		EXISTS(SELECT 1 FROM issue_archive_message_payloads WHERE organization_id=$1 AND content_id=$2)`,
		tx.Organization, contentID, excludeAttachmentID).Scan(&referenced)
	return referenced, pgcore.MapError(ctx, err)
}

func conversationBlobReferencedOutside(ctx context.Context, tx pgcore.Transaction, host AttachmentHost, archiveID, contentID, attachmentID, objectKey string) (bool, error) {
	var ownedOutside bool
	err := tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2 AND NOT (owner_kind IN ('conversation-attachment','conversation-attachment-reclaim') AND owner_id=$3))`,
		tx.Organization, archiveID, attachmentID).Scan(&ownedOutside)
	if err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	if ownedOutside {
		return true, nil
	}
	referenced, err := ConversationContentReferenced(ctx, tx, contentID, attachmentID)
	if err != nil || referenced {
		return referenced, err
	}
	return host.ExternalAttachmentObjectReferenced(ctx, objectKey)
}

func PlanDeletedConversationAttachmentReclaim(ctx context.Context, tx pgcore.Transaction, host AttachmentHost, project tracker.ProjectID, conversationID, id string, now time.Time) (conversationstore.AttachmentReclaimPlan, error) {
	if now.IsZero() {
		return conversationstore.AttachmentReclaimPlan{}, corestore.ErrInvalidPage
	}
	a, charged, err := conversationAttachmentCharge(ctx, tx, project, conversationID, id)
	if errors.Is(err, corestore.ErrNotFound) {
		return conversationstore.AttachmentReclaimPlan{}, nil
	}
	if err != nil {
		return conversationstore.AttachmentReclaimPlan{}, err
	}
	if a.DeletedAt == nil || a.MessageID != "" || a.ContentID == "" {
		return conversationstore.AttachmentReclaimPlan{}, nil
	}
	object, err := ConversationContent(ctx, tx, a.ContentID)
	if errors.Is(err, corestore.ErrNotFound) {
		return conversationstore.AttachmentReclaimPlan{}, nil
	}
	if err != nil {
		return conversationstore.AttachmentReclaimPlan{}, err
	}
	if err := host.LockArchiveAccounting(ctx); err != nil {
		return conversationstore.AttachmentReclaimPlan{}, err
	}
	var shared bool
	err = tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_attachments c JOIN archive_object_owners o ON o.organization_id=c.organization_id AND o.archive_id=x.id AND o.owner_kind='conversation-attachment' AND o.owner_id=c.id WHERE c.organization_id=x.organization_id AND c.content_attachment_id=$3 AND c.id<>$4 AND ($5::bigint=0 OR c.collaboration_bytes>0)) FROM archive_objects x WHERE x.organization_id=$1 AND x.id=$2 FOR UPDATE OF x`, tx.Organization, object.ArchiveID, a.ContentID, id, charged).Scan(&shared)
	if err != nil {
		if mapped := pgcore.MapError(ctx, err); errors.Is(mapped, corestore.ErrNotFound) {
			return conversationstore.AttachmentReclaimPlan{}, nil
		}
		return conversationstore.AttachmentReclaimPlan{}, pgcore.MapError(ctx, err)
	}
	if (charged == 0 || host.ArchiveBillingPresent()) && shared {
		if err := reclaimConversationAttachmentRow(ctx, tx, host, project, conversationID, id, object.ArchiveID, true); err != nil {
			return conversationstore.AttachmentReclaimPlan{}, err
		}
		return conversationstore.AttachmentReclaimPlan{Reclaimed: true}, nil
	}
	if charged > 0 && !host.ArchiveBillingPresent() {
		return conversationstore.AttachmentReclaimPlan{}, nil
	}
	referenced, err := conversationBlobReferencedOutside(ctx, tx, host, object.ArchiveID, a.ContentID, id, object.Reference.Key)
	if err != nil || referenced {
		return conversationstore.AttachmentReclaimPlan{}, err
	}
	var existingReclaim time.Time
	err = tx.DB.QueryRow(ctx, `SELECT created_at FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2 AND owner_kind=$3 AND owner_id=$4`, tx.Organization, object.ArchiveID, conversationAttachmentReclaimOwnerKind, id).Scan(&existingReclaim)
	if err == nil {
		if now.Before(existingReclaim.Add(conversationstore.AttachmentReclaimLease)) {
			return conversationstore.AttachmentReclaimPlan{}, nil
		}
		if _, err := tx.DB.Exec(ctx, `UPDATE archive_object_owners SET created_at=$5 WHERE organization_id=$1 AND archive_id=$2 AND owner_kind=$3 AND owner_id=$4`, tx.Organization, object.ArchiveID, conversationAttachmentReclaimOwnerKind, id, now); err != nil {
			return conversationstore.AttachmentReclaimPlan{}, pgcore.MapError(ctx, err)
		}
	} else if errors.Is(err, pgx.ErrNoRows) {
		if err := host.AddArchiveOwner(ctx, artifactstore.ArchiveOwner{OrganizationID: tx.Organization, ArchiveID: object.ArchiveID, Kind: conversationAttachmentReclaimOwnerKind, ID: id, CreatedAt: now}); err != nil {
			return conversationstore.AttachmentReclaimPlan{}, err
		}
	} else {
		return conversationstore.AttachmentReclaimPlan{}, pgcore.MapError(ctx, err)
	}
	ref := object.Reference
	return conversationstore.AttachmentReclaimPlan{ArchiveID: object.ArchiveID, LeaseOwnerID: id, LeaseStartedAt: now, LeaseExpiresAt: now.Add(conversationstore.AttachmentReclaimLease), Delete: &ref}, nil
}

func HasConversationAttachmentReclaimLease(ctx context.Context, tx pgcore.Transaction, archiveID, id string, leaseStartedAt time.Time) (bool, error) {
	if archiveID == "" || id == "" || leaseStartedAt.IsZero() {
		return false, nil
	}
	var held bool
	err := tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2 AND owner_kind=$3 AND owner_id=$4 AND created_at=$5)`, tx.Organization, archiveID, conversationAttachmentReclaimOwnerKind, id, leaseStartedAt).Scan(&held)
	return held, pgcore.MapError(ctx, err)
}

func RequireConversationStagingOwner(ctx context.Context, tx pgcore.Transaction, host AttachmentHost, owner artifactstore.ArchiveOwner) error {
	if err := tx.CheckOrganization(owner.OrganizationID); err != nil {
		return err
	}
	if owner.ArchiveID == "" || (owner.Kind != "conversation-publication" && owner.Kind != "conversation-upload") || owner.ID == "" {
		return corestore.ErrInvalidPage
	}
	if _, err := host.ArchiveBytes(ctx); err != nil {
		return err
	}
	var archiveID string
	err := tx.DB.QueryRow(ctx, `SELECT id FROM archive_objects WHERE organization_id=$1 AND id=$2 FOR UPDATE`, tx.Organization, owner.ArchiveID).Scan(&archiveID)
	if errors.Is(err, pgx.ErrNoRows) {
		return corestore.ErrRevisionConflict
	}
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	var held bool
	err = tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2 AND owner_kind=$3 AND owner_id=$4)`, tx.Organization, owner.ArchiveID, owner.Kind, owner.ID).Scan(&held)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if !held {
		return corestore.ErrRevisionConflict
	}
	return nil
}

func ReleaseConversationPublicationOwner(ctx context.Context, tx pgcore.Transaction, owner artifactstore.ArchiveOwner) error {
	if err := tx.CheckOrganization(owner.OrganizationID); err != nil {
		return err
	}
	if owner.ArchiveID == "" || owner.Kind != "conversation-publication" || owner.ID == "" {
		return corestore.ErrInvalidPage
	}
	_, err := tx.DB.Exec(ctx, `DELETE FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2 AND owner_kind='conversation-publication' AND owner_id=$3`, tx.Organization, owner.ArchiveID, owner.ID)
	return pgcore.MapError(ctx, err)
}

func conversationStagingReclaimLeaseID(owner artifactstore.ArchiveOwner) string {
	return owner.Kind + ":" + owner.ID
}

func isConversationStagingOwnerKind(kind string) bool {
	return kind == "conversation-publication" || kind == "conversation-upload"
}

func lockArchiveObjectReference(ctx context.Context, tx pgcore.Transaction, archiveID string) (attachment.ArchiveReference, error) {
	var ref attachment.ArchiveReference
	err := tx.DB.QueryRow(ctx, `SELECT object_key,sha256,compressed_size,uncompressed_size,codec,schema_version,kind,retention,binding_id,customer_owned FROM archive_objects WHERE organization_id=$1 AND id=$2 FOR UPDATE`, tx.Organization, archiveID).Scan(
		&ref.Key, &ref.SHA256, &ref.CompressedSize, &ref.UncompressedSize, &ref.Codec, &ref.SchemaVersion, &ref.Kind, &ref.Retention, &ref.BindingID, &ref.CustomerOwned)
	return ref, pgcore.MapError(ctx, err)
}

func conversationStagingBlobReferencedOutside(ctx context.Context, tx pgcore.Transaction, host AttachmentHost, owner artifactstore.ArchiveOwner, ref attachment.ArchiveReference) (bool, error) {
	leaseOwnerID := conversationStagingReclaimLeaseID(owner)
	var ownedOutside bool
	err := tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2 AND NOT (owner_kind=$3 AND owner_id=$4) AND NOT (owner_kind=$5 AND owner_id=$6))`,
		tx.Organization, owner.ArchiveID, owner.Kind, owner.ID, conversationAttachmentReclaimOwnerKind, leaseOwnerID).Scan(&ownedOutside)
	if err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	if ownedOutside {
		return true, nil
	}
	contentID := ContentID(string(tx.Organization), ref)
	referenced, err := ConversationContentReferenced(ctx, tx, contentID, "")
	if err != nil || referenced {
		return referenced, err
	}
	return host.ExternalAttachmentObjectReferenced(ctx, ref.Key)
}

func ReleaseConversationStagingOwner(ctx context.Context, tx pgcore.Transaction, host AttachmentHost, owner artifactstore.ArchiveOwner, ref attachment.ArchiveReference, now time.Time) error {
	if err := tx.CheckOrganization(owner.OrganizationID); err != nil {
		return err
	}
	if owner.ArchiveID == "" || !isConversationStagingOwnerKind(owner.Kind) || owner.ID == "" || now.IsZero() {
		return corestore.ErrInvalidPage
	}
	if ref != (attachment.ArchiveReference{}) && (ref.Validate(string(tx.Organization)) != nil || ContentID(string(tx.Organization), ref) != owner.ArchiveID) {
		return corestore.ErrInvalidPage
	}
	if err := host.LockArchiveAccounting(ctx); err != nil {
		return err
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	expiredAt := nowUTC.Add(-conversationstore.AttachmentReclaimLease)
	storedRef, err := lockArchiveObjectReference(ctx, tx, owner.ArchiveID)
	if errors.Is(err, corestore.ErrNotFound) {
		if ref == (attachment.ArchiveReference{}) {
			return nil
		}
		referenced, err := conversationStagingBlobReferencedOutside(ctx, tx, host, owner, ref)
		if err != nil || referenced {
			return err
		}
		object, err := host.RegisterArchiveObject(ctx, artifactstore.ArchiveObject{
			OrganizationID: tx.Organization,
			ID:             owner.ArchiveID,
			Reference:      ref,
			CreatedAt:      nowUTC,
		})
		if err != nil {
			return err
		}
		expiredOwner := owner
		expiredOwner.ArchiveID = object.ID
		expiredOwner.CreatedAt = expiredAt
		return host.AddArchiveOwner(ctx, expiredOwner)
	}
	if err != nil {
		return err
	}
	var exists bool
	if err := tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2 AND owner_kind=$3 AND owner_id=$4)`, tx.Organization, owner.ArchiveID, owner.Kind, owner.ID).Scan(&exists); err != nil {
		return pgcore.MapError(ctx, err)
	}
	referenced, err := conversationStagingBlobReferencedOutside(ctx, tx, host, owner, storedRef)
	if err != nil {
		return err
	}
	if !exists {
		if referenced || ref == (attachment.ArchiveReference{}) {
			return nil
		}
		expiredOwner := owner
		expiredOwner.CreatedAt = expiredAt
		return host.AddArchiveOwner(ctx, expiredOwner)
	}
	if referenced {
		return host.RemoveArchiveOwner(ctx, owner)
	}
	_, err = tx.DB.Exec(ctx, `UPDATE archive_object_owners SET created_at=LEAST(created_at,$5) WHERE organization_id=$1 AND archive_id=$2 AND owner_kind=$3 AND owner_id=$4`, tx.Organization, owner.ArchiveID, owner.Kind, owner.ID, expiredAt)
	return pgcore.MapError(ctx, err)
}

func PlanExpiredConversationStagingOwnerReclaim(ctx context.Context, tx pgcore.Transaction, host AttachmentHost, owner artifactstore.ArchiveOwner, now time.Time, allowDelete bool) (conversationstore.AttachmentReclaimPlan, error) {
	if err := tx.CheckOrganization(owner.OrganizationID); err != nil {
		return conversationstore.AttachmentReclaimPlan{}, err
	}
	if owner.ArchiveID == "" || !isConversationStagingOwnerKind(owner.Kind) || owner.ID == "" || now.IsZero() {
		return conversationstore.AttachmentReclaimPlan{}, corestore.ErrInvalidPage
	}
	if err := host.LockArchiveAccounting(ctx); err != nil {
		return conversationstore.AttachmentReclaimPlan{}, err
	}
	ref, err := lockArchiveObjectReference(ctx, tx, owner.ArchiveID)
	if errors.Is(err, corestore.ErrNotFound) {
		return conversationstore.AttachmentReclaimPlan{}, nil
	}
	if err != nil {
		return conversationstore.AttachmentReclaimPlan{}, err
	}
	var stageCreatedAt time.Time
	err = tx.DB.QueryRow(ctx, `SELECT created_at FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2 AND owner_kind=$3 AND owner_id=$4`, tx.Organization, owner.ArchiveID, owner.Kind, owner.ID).Scan(&stageCreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return conversationstore.AttachmentReclaimPlan{}, nil
	}
	if err != nil {
		return conversationstore.AttachmentReclaimPlan{}, pgcore.MapError(ctx, err)
	}
	if stageCreatedAt.After(now.Add(-conversationstore.AttachmentReclaimLease)) {
		return conversationstore.AttachmentReclaimPlan{}, nil
	}
	leaseOwnerID := conversationStagingReclaimLeaseID(owner)
	referenced, err := conversationStagingBlobReferencedOutside(ctx, tx, host, owner, ref)
	if err != nil {
		return conversationstore.AttachmentReclaimPlan{}, err
	}
	if referenced {
		if err := host.RemoveArchiveOwner(ctx, artifactstore.ArchiveOwner{OrganizationID: tx.Organization, ArchiveID: owner.ArchiveID, Kind: conversationAttachmentReclaimOwnerKind, ID: leaseOwnerID}); err != nil {
			return conversationstore.AttachmentReclaimPlan{}, err
		}
		if err := host.RemoveArchiveOwner(ctx, owner); err != nil {
			return conversationstore.AttachmentReclaimPlan{}, err
		}
		return conversationstore.AttachmentReclaimPlan{Reclaimed: true}, nil
	}
	if !allowDelete {
		return conversationstore.AttachmentReclaimPlan{}, nil
	}
	var existingReclaim time.Time
	err = tx.DB.QueryRow(ctx, `SELECT created_at FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2 AND owner_kind=$3 AND owner_id=$4`, tx.Organization, owner.ArchiveID, conversationAttachmentReclaimOwnerKind, leaseOwnerID).Scan(&existingReclaim)
	if err == nil {
		if now.Before(existingReclaim.Add(conversationstore.AttachmentReclaimLease)) {
			return conversationstore.AttachmentReclaimPlan{}, nil
		}
		if _, err := tx.DB.Exec(ctx, `UPDATE archive_object_owners SET created_at=$5 WHERE organization_id=$1 AND archive_id=$2 AND owner_kind=$3 AND owner_id=$4`, tx.Organization, owner.ArchiveID, conversationAttachmentReclaimOwnerKind, leaseOwnerID, now); err != nil {
			return conversationstore.AttachmentReclaimPlan{}, pgcore.MapError(ctx, err)
		}
	} else if errors.Is(err, pgx.ErrNoRows) {
		if err := host.AddArchiveOwner(ctx, artifactstore.ArchiveOwner{OrganizationID: tx.Organization, ArchiveID: owner.ArchiveID, Kind: conversationAttachmentReclaimOwnerKind, ID: leaseOwnerID, CreatedAt: now}); err != nil {
			return conversationstore.AttachmentReclaimPlan{}, err
		}
	} else {
		return conversationstore.AttachmentReclaimPlan{}, pgcore.MapError(ctx, err)
	}
	return conversationstore.AttachmentReclaimPlan{
		ArchiveID:      owner.ArchiveID,
		LeaseOwnerID:   leaseOwnerID,
		LeaseStartedAt: now,
		LeaseExpiresAt: now.Add(conversationstore.AttachmentReclaimLease),
		Delete:         &ref,
	}, nil
}

func FinalizeExpiredConversationStagingOwnerReclaim(ctx context.Context, tx pgcore.Transaction, host AttachmentHost, owner artifactstore.ArchiveOwner, leaseStartedAt time.Time) (bool, error) {
	if err := tx.CheckOrganization(owner.OrganizationID); err != nil {
		return false, err
	}
	if owner.ArchiveID == "" || !isConversationStagingOwnerKind(owner.Kind) || owner.ID == "" || leaseStartedAt.IsZero() {
		return false, nil
	}
	if err := host.LockArchiveAccounting(ctx); err != nil {
		return false, err
	}
	ref, err := lockArchiveObjectReference(ctx, tx, owner.ArchiveID)
	if errors.Is(err, corestore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	leaseOwnerID := conversationStagingReclaimLeaseID(owner)
	held, err := HasConversationAttachmentReclaimLease(ctx, tx, owner.ArchiveID, leaseOwnerID, leaseStartedAt)
	if err != nil || !held {
		return false, err
	}
	var exists bool
	if err := tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM archive_object_owners WHERE organization_id=$1 AND archive_id=$2 AND owner_kind=$3 AND owner_id=$4)`, tx.Organization, owner.ArchiveID, owner.Kind, owner.ID).Scan(&exists); err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	if !exists {
		return false, nil
	}
	referenced, err := conversationStagingBlobReferencedOutside(ctx, tx, host, owner, ref)
	if err != nil || referenced {
		return false, err
	}
	if err := host.RemoveArchiveOwner(ctx, artifactstore.ArchiveOwner{OrganizationID: tx.Organization, ArchiveID: owner.ArchiveID, Kind: conversationAttachmentReclaimOwnerKind, ID: leaseOwnerID}); err != nil {
		return false, err
	}
	if err := host.RemoveArchiveOwner(ctx, owner); err != nil {
		return false, err
	}
	return true, nil
}

func FindConversationAttachmentArchive(ctx context.Context, tx pgcore.Transaction, ref attachment.ArchiveReference) (attachment.ArchiveReference, bool, error) {
	var found attachment.ArchiveReference
	err := tx.DB.QueryRow(ctx, `SELECT object_key,sha256,compressed_size,uncompressed_size,codec,schema_version,kind,retention,binding_id,customer_owned FROM archive_objects WHERE organization_id=$1 AND sha256=$2 AND compressed_size=$3 AND uncompressed_size=$4 AND codec=$5 AND schema_version=$6 AND kind=$7 AND retention=$8 AND binding_id=$9 AND customer_owned=$10 ORDER BY created_at,id LIMIT 1`,
		tx.Organization, ref.SHA256, ref.CompressedSize, ref.UncompressedSize, ref.Codec, ref.SchemaVersion, ref.Kind, ref.Retention, ref.BindingID, ref.CustomerOwned).Scan(
		&found.Key, &found.SHA256, &found.CompressedSize, &found.UncompressedSize, &found.Codec, &found.SchemaVersion, &found.Kind, &found.Retention, &found.BindingID, &found.CustomerOwned)
	if errors.Is(err, pgx.ErrNoRows) {
		return attachment.ArchiveReference{}, false, nil
	}
	if err != nil {
		return attachment.ArchiveReference{}, false, pgcore.MapError(ctx, err)
	}
	return found, true, nil
}

func ExpiredConversationPublicationOwners(ctx context.Context, tx pgcore.Transaction, cutoff time.Time, limit int) ([]artifactstore.ArchiveOwner, error) {
	if cutoff.IsZero() || limit < 1 || limit > corestore.MaxPageSize {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := tx.DB.Query(ctx, `SELECT organization_id,archive_id,owner_kind,owner_id,created_at FROM archive_object_owners WHERE organization_id=$1 AND owner_kind IN ('conversation-publication','conversation-upload') AND created_at<=$2 ORDER BY created_at,archive_id,owner_id LIMIT $3`, tx.Organization, cutoff, limit)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	var items []artifactstore.ArchiveOwner
	for rows.Next() {
		var owner artifactstore.ArchiveOwner
		if err := rows.Scan(&owner.OrganizationID, &owner.ArchiveID, &owner.Kind, &owner.ID, &owner.CreatedAt); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		items = append(items, owner)
	}
	return items, pgcore.MapError(ctx, rows.Err())
}

func FinalizeDeletedConversationAttachmentReclaim(ctx context.Context, tx pgcore.Transaction, host AttachmentHost, project tracker.ProjectID, conversationID, id string, leaseStartedAt time.Time) (bool, error) {
	if leaseStartedAt.IsZero() {
		return false, nil
	}
	a, charged, err := conversationAttachmentCharge(ctx, tx, project, conversationID, id)
	if errors.Is(err, corestore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if a.DeletedAt == nil || a.MessageID != "" || a.ContentID == "" {
		return false, nil
	}
	object, err := ConversationContent(ctx, tx, a.ContentID)
	if errors.Is(err, corestore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := host.LockArchiveAccounting(ctx); err != nil {
		return false, err
	}
	var archiveID string
	err = tx.DB.QueryRow(ctx, `SELECT id FROM archive_objects WHERE organization_id=$1 AND id=$2 FOR UPDATE`, tx.Organization, object.ArchiveID).Scan(&archiveID)
	if err != nil {
		if mapped := pgcore.MapError(ctx, err); errors.Is(mapped, corestore.ErrNotFound) {
			return false, nil
		}
		return false, pgcore.MapError(ctx, err)
	}
	held, err := HasConversationAttachmentReclaimLease(ctx, tx, object.ArchiveID, id, leaseStartedAt)
	if err != nil || !held {
		return false, err
	}
	if charged > 0 && !host.ArchiveBillingPresent() {
		return false, nil
	}
	referenced, err := conversationBlobReferencedOutside(ctx, tx, host, object.ArchiveID, a.ContentID, id, object.Reference.Key)
	if err != nil || referenced {
		return false, err
	}
	if err := reclaimConversationAttachmentRow(ctx, tx, host, project, conversationID, id, object.ArchiveID, true); err != nil {
		return false, err
	}
	return true, nil
}

func AttachmentConversation(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, id string) (conversationstore.Conversation, error) {
	return attachmentConversation(ctx, tx, project, id, "", false)
}

func LockAttachmentConversation(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, id string) (conversationstore.Conversation, error) {
	return attachmentConversation(ctx, tx, project, id, " FOR UPDATE", false)
}

func LockRetainedAttachmentConversation(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, id string) (conversationstore.Conversation, error) {
	return attachmentConversation(ctx, tx, project, id, " FOR UPDATE", true)
}

func attachmentConversation(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, id, lock string, includeDeleted bool) (conversationstore.Conversation, error) {
	var c conversationstore.Conversation
	visibility := " AND deleted_at IS NULL"
	if includeDeleted {
		visibility = ""
	}
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,project_id,id,owner_principal_id,visibility,read_audience,coalesce(work_item_id,''),archived,revision FROM conversations WHERE organization_id=$1 AND project_id=$2 AND id=$3`+visibility+lock, tx.Organization, project, id).Scan(&c.OrganizationID, &c.ProjectID, &c.ID, &c.OwnerPrincipalID, &c.Visibility, &c.ReadAudience, &c.WorkItemID, &c.Archived, &c.Revision)
	return c, pgcore.MapError(ctx, err)
}

func BindConversationAttachment(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, conversationID, id, principal, message string, now time.Time) error {
	result, err := tx.DB.Exec(ctx, `UPDATE conversation_attachments SET message_id=$6,expires_at=NULL WHERE organization_id=$1 AND project_id=$2 AND conversation_id=$3 AND id=$4 AND principal_id=$5 AND message_id IS NULL AND deleted_at IS NULL AND expires_at>$7 AND content_attachment_id IS NOT NULL`, tx.Organization, project, conversationID, id, principal, message, now)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	n := result.RowsAffected()
	if n != 1 {
		return corestore.ErrNotFound
	}
	return nil
}

func MessageAttachments(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, conversationID string, messages []string) (map[string][]conversationstore.Attachment, error) {
	if len(messages) > corestore.MaxPageSize {
		return nil, corestore.ErrInvalidPage
	}
	items := make(map[string][]conversationstore.Attachment, len(messages))
	if len(messages) == 0 {
		return items, nil
	}
	rows, err := tx.DB.Query(ctx, `SELECT a.* FROM unnest($4::text[]) AS selected(message) CROSS JOIN LATERAL (SELECT `+pgConversationAttachmentColumns+` FROM conversation_attachments WHERE organization_id=$1 AND project_id=$2 AND conversation_id=$3 AND message_id=selected.message AND deleted_at IS NULL ORDER BY created_at,id LIMIT $5) a`, tx.Organization, project, conversationID, messages, conversation.MaxMessageAttachments+1)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		a, err := scanPGConversationAttachment(rows)
		if err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		items[a.MessageID] = append(items[a.MessageID], a)
		if len(items[a.MessageID]) > conversation.MaxMessageAttachments {
			return nil, corestore.ErrInvalidPage
		}
	}
	return items, pgcore.MapError(ctx, rows.Err())
}

func MessageSequences(ctx context.Context, tx pgcore.Transaction, conversationID string, messages []string) (map[string]int64, error) {
	if len(messages) > corestore.MaxPageSize {
		return nil, corestore.ErrInvalidPage
	}
	items := make(map[string]int64, len(messages))
	if len(messages) == 0 {
		return items, nil
	}
	rows, err := tx.DB.Query(ctx, `SELECT id,seq FROM conversation_messages WHERE organization_id=$1 AND conversation_id=$2 AND id=ANY($3::text[]) LIMIT $4`, tx.Organization, conversationID, messages, len(messages))
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var sequence int64
		if err := rows.Scan(&id, &sequence); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		items[id] = sequence
	}
	return items, pgcore.MapError(ctx, rows.Err())
}

func ExpiredConversationAttachments(ctx context.Context, tx pgcore.Transaction, now time.Time, limit int) ([]conversationstore.Attachment, error) {
	if now.IsZero() || limit < 1 || limit > corestore.MaxPageSize {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := tx.DB.Query(ctx, `SELECT `+pgConversationAttachmentColumns+` FROM conversation_attachments WHERE organization_id=$1 AND message_id IS NULL AND deleted_at IS NULL AND expires_at<=$2 ORDER BY expires_at,id LIMIT $3`, tx.Organization, now, limit)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	var items []conversationstore.Attachment
	for rows.Next() {
		a, err := scanPGConversationAttachment(rows)
		if err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		items = append(items, a)
	}
	return items, pgcore.MapError(ctx, rows.Err())
}

func DeletedConversationAttachments(ctx context.Context, tx pgcore.Transaction, after conversationstore.AttachmentReclaimCursor, limit int) ([]conversationstore.Attachment, error) {
	if limit < 1 || limit > corestore.MaxPageSize || after.DeletedAt.IsZero() != (after.ID == "") {
		return nil, corestore.ErrInvalidPage
	}
	var query string
	var args []any
	if after.DeletedAt.IsZero() {
		query = `SELECT ` + pgConversationAttachmentColumns + ` FROM conversation_attachments WHERE organization_id=$1 AND message_id IS NULL AND deleted_at IS NOT NULL AND content_attachment_id IS NOT NULL ORDER BY deleted_at,id LIMIT $2`
		args = []any{tx.Organization, limit}
	} else {
		query = `SELECT ` + pgConversationAttachmentColumns + ` FROM conversation_attachments WHERE organization_id=$1 AND message_id IS NULL AND deleted_at IS NOT NULL AND content_attachment_id IS NOT NULL AND (deleted_at,id)>($2,$3) ORDER BY deleted_at,id LIMIT $4`
		args = []any{tx.Organization, after.DeletedAt, after.ID, limit}
	}
	rows, err := tx.DB.Query(ctx, query, args...)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	var items []conversationstore.Attachment
	for rows.Next() {
		a, err := scanPGConversationAttachment(rows)
		if err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		items = append(items, a)
	}
	return items, pgcore.MapError(ctx, rows.Err())
}
