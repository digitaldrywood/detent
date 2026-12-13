package conversationstore

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const AttachmentReclaimLease = 5 * time.Minute

type AttachmentReclaimPlan struct {
	Reclaimed      bool
	ArchiveID      string
	LeaseOwnerID   string
	LeaseStartedAt time.Time
	LeaseExpiresAt time.Time
	Delete         *attachment.ArchiveReference
}

type AttachmentReclaimCursor struct {
	DeletedAt time.Time
	ID        string
}

type AttachmentReader interface {
	ExpiredConversationAttachments(context.Context, time.Time, int) ([]Attachment, error)
	DeletedConversationAttachments(context.Context, AttachmentReclaimCursor, int) ([]Attachment, error)
	ExpiredConversationPublicationOwners(context.Context, time.Time, int) ([]artifactstore.ArchiveOwner, error)
	HasConversationAttachmentReclaimLease(context.Context, string, string, time.Time) (bool, error)
	ExternalAttachmentObjectReferenced(context.Context, string) (bool, error)
	FindConversationAttachmentArchive(context.Context, attachment.ArchiveReference) (attachment.ArchiveReference, bool, error)
	MessageAttachments(context.Context, tracker.ProjectID, string, []string) (map[string][]Attachment, error)
	MessageSequences(context.Context, string, []string) (map[string]int64, error)
	AttachmentConversation(context.Context, tracker.ProjectID, string) (Conversation, error)
	ConversationAttachment(context.Context, tracker.ProjectID, string, string) (Attachment, error)
	ConversationAttachmentByRef(context.Context, tracker.ProjectID, string, string) (Attachment, error)
}

type AttachmentWriter interface {
	BindConversationAttachment(context.Context, tracker.ProjectID, string, string, string, string, time.Time) error
	LockAttachmentConversation(context.Context, tracker.ProjectID, string) (Conversation, error)
	AttachmentReader
	CreateConversationAttachment(context.Context, Attachment, ContentObject) error
	DeleteConversationAttachment(context.Context, tracker.ProjectID, string, string, time.Time) error
}

type AttachmentMaintenanceWriter interface {
	LockRetainedAttachmentConversation(context.Context, tracker.ProjectID, string) (Conversation, error)
	PlanDeletedConversationAttachmentReclaim(context.Context, tracker.ProjectID, string, string, time.Time) (AttachmentReclaimPlan, error)
	FinalizeDeletedConversationAttachmentReclaim(context.Context, tracker.ProjectID, string, string, time.Time) (bool, error)
	ReleaseConversationStagingOwner(context.Context, artifactstore.ArchiveOwner, attachment.ArchiveReference, time.Time) error
	PlanExpiredConversationStagingOwnerReclaim(context.Context, artifactstore.ArchiveOwner, time.Time, bool) (AttachmentReclaimPlan, error)
	FinalizeExpiredConversationStagingOwnerReclaim(context.Context, artifactstore.ArchiveOwner, time.Time) (bool, error)
}
