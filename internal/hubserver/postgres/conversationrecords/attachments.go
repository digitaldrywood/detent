package conversationrecords

import (
	"context"
	"math"
	"time"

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
	a, err := ConversationAttachment(ctx, tx, project, conversationID, id)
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
	err = tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_attachments c JOIN archive_object_owners o ON o.organization_id=c.organization_id AND o.archive_id=x.id AND o.owner_kind='conversation-attachment' AND o.owner_id=c.id WHERE c.organization_id=x.organization_id AND c.content_attachment_id=$3 AND c.collaboration_bytes>0 AND c.id<>$4) FROM archive_objects x WHERE x.organization_id=$1 AND x.id=$2 FOR UPDATE OF x`, tx.Organization, object.ArchiveID, a.ContentID, id).Scan(&shared)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if host.ArchiveBillingPresent() && shared {
		return reclaimSharedConversationAttachment(ctx, tx, host, project, conversationID, id, object.ArchiveID)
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

func reclaimSharedConversationAttachment(ctx context.Context, tx pgcore.Transaction, host AttachmentHost, project tracker.ProjectID, conversationID, id, archiveID string) error {
	var charged int64
	err := tx.DB.QueryRow(ctx, `DELETE FROM conversation_attachments WHERE organization_id=$1 AND project_id=$2 AND conversation_id=$3 AND id=$4 AND message_id IS NULL AND deleted_at IS NULL RETURNING collaboration_bytes`, tx.Organization, project, conversationID, id).Scan(&charged)
	if err != nil {
		return pgcore.MapError(ctx, err)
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
