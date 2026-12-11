package postgres

import (
	"context"
	"io/fs"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/conversationrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/neutralimport"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type ConversationHistoryImportSource = conversationrecords.HistoryImportSource
type ConversationHistoryImportResult = conversationrecords.HistoryImportResult
type ConversationBillingImportSource = conversationrecords.BillingImportSource
type ConversationBillingImportResult = conversationrecords.BillingImportResult
type ConversationImportRow = conversationrecords.ImportRow
type ConversationImportBatch = conversationrecords.ImportBatch
type ConversationImportAttachment = conversationrecords.ImportAttachment
type ConversationImportReceipt = conversationrecords.ImportReceipt

var _ conversationstore.Reader = (*session)(nil)
var _ conversationstore.Writer = (*session)(nil)
var _ conversationstore.CompactionWriter = (*session)(nil)

const conversationContinuationBackfillVersion = conversationrecords.ContinuationBackfillVersion

func ConversationMigrations(source fs.FS) []*goose.Migration {
	return conversationrecords.Migrations(source)
}

func (s *session) ArchiveBillingPresent() bool {
	return s.archiveBillingPresent
}

type conversationImportHost struct{ r *Repository }

func (h conversationImportHost) Transaction(ctx context.Context, organization tracker.OrganizationID, fn func(pgcore.Transaction, conversationrecords.ArchiveHost) error) error {
	return h.r.transaction(ctx, organization, corestore.Background, false, func(s *session) error {
		return fn(s.transactionHandle(), s)
	})
}

func (h conversationImportHost) PinVerifiedNeutralImport(ctx context.Context, source *neutralimport.Bundle, objects attachment.DetailStore) error {
	return h.r.PinVerifiedNeutralImport(ctx, source, objects)
}

func (r *Repository) ImportConversationBatch(ctx context.Context, batch ConversationImportBatch) error {
	return conversationrecords.ImportConversationBatch(ctx, conversationImportHost{r: r}, batch)
}

func (r *Repository) ImportConversationHistory(ctx context.Context, source ConversationHistoryImportSource) (ConversationHistoryImportResult, error) {
	return conversationrecords.ImportHistory(ctx, conversationImportHost{r: r}, source)
}

func (r *Repository) ImportConversationBilling(ctx context.Context, source ConversationBillingImportSource) (ConversationBillingImportResult, error) {
	return conversationrecords.ImportBilling(ctx, conversationImportHost{r: r}, source)
}

func (s *session) Conversation(ctx context.Context, project tracker.ProjectID, id string) (conversationstore.Conversation, error) {
	return conversationrecords.Conversation(ctx, s.transactionHandle(), project, id)
}

func (s *session) LockConversation(ctx context.Context, project tracker.ProjectID, id string) (conversationstore.Conversation, error) {
	return conversationrecords.LockConversation(ctx, s.transactionHandle(), project, id)
}

func (s *session) ConversationByID(ctx context.Context, id string) (conversationstore.Conversation, error) {
	return conversationrecords.ConversationByID(ctx, s.transactionHandle(), id)
}

func (s *session) ConversationByExecutionLease(ctx context.Context, leaseID string) (conversationstore.Conversation, error) {
	return conversationrecords.ConversationByExecutionLease(ctx, s.transactionHandle(), leaseID)
}

func (s *session) ConversationByWorkItem(ctx context.Context, project tracker.ProjectID, item string) (conversationstore.Conversation, error) {
	return conversationrecords.ConversationByWorkItem(ctx, s.transactionHandle(), project, item)
}

func (s *session) ConversationByCreationKey(ctx context.Context, principal, key string) (conversationstore.Conversation, error) {
	return conversationrecords.ConversationByCreationKey(ctx, s.transactionHandle(), principal, key)
}

func (s *session) Conversations(ctx context.Context, filter conversationstore.ConversationQuery) (conversationstore.ConversationPage, error) {
	return conversationrecords.Conversations(ctx, s.transactionHandle(), filter)
}

func (s *session) LifecycleConversations(ctx context.Context, filter conversationstore.LifecycleQuery) (conversationstore.ConversationPage, error) {
	return conversationrecords.LifecycleConversations(ctx, s.transactionHandle(), filter)
}

func (s *session) PendingConversations(ctx context.Context, afterID string, limit int) (conversationstore.PendingConversationPage, error) {
	return conversationrecords.PendingConversations(ctx, s.transactionHandle(), afterID, limit)
}

func (s *session) Messages(ctx context.Context, id string, beforeSequence int64, limit int) (conversationstore.MessagePage, error) {
	return conversationrecords.Messages(ctx, s.transactionHandle(), id, beforeSequence, limit)
}

func (s *session) FilteredMessages(ctx context.Context, filter conversationstore.MessageFilter) (conversationstore.MessagePage, error) {
	return conversationrecords.FilteredMessages(ctx, s.transactionHandle(), filter)
}

func (s *session) Message(ctx context.Context, conversationID, id string) (conversationstore.Message, error) {
	return conversationrecords.Message(ctx, s.transactionHandle(), conversationID, id)
}

func (s *session) MessageByCommandKey(ctx context.Context, conversationID, key string) (conversationstore.Message, bool, error) {
	return conversationrecords.MessageByCommandKey(ctx, s.transactionHandle(), conversationID, key)
}

func (s *session) ConversationEvents(ctx context.Context, conversationID string, after int64, limit int) (conversationstore.EventPage, error) {
	return conversationrecords.ConversationEvents(ctx, s.transactionHandle(), conversationID, after, limit)
}

func (s *session) Question(ctx context.Context, conversationID, id string) (conversationstore.Question, error) {
	return conversationrecords.Question(ctx, s.transactionHandle(), conversationID, id)
}

func (s *session) Questions(ctx context.Context, conversationID, attemptID string, limit int) ([]conversationstore.Question, error) {
	return conversationrecords.Questions(ctx, s.transactionHandle(), conversationID, attemptID, limit)
}

func (s *session) OutstandingQuestions(ctx context.Context, conversationID, attemptID, turnID, afterID string, limit int) (conversationstore.QuestionPage, error) {
	return conversationrecords.OutstandingQuestions(ctx, s.transactionHandle(), conversationID, attemptID, turnID, afterID, limit)
}

func (s *session) RestartQuestions(ctx context.Context, conversationID, afterID string, before time.Time, limit int) (conversationstore.QuestionPage, error) {
	return conversationrecords.RestartQuestions(ctx, s.transactionHandle(), conversationID, afterID, before, limit)
}

func (s *session) Command(ctx context.Context, conversationID, key string) (conversationstore.Command, bool, error) {
	return conversationrecords.Command(ctx, s.transactionHandle(), conversationID, key)
}

func (s *session) PendingCommands(ctx context.Context, conversationID, afterKey string, before time.Time, limit int) (conversationstore.CommandPage, error) {
	return conversationrecords.PendingCommands(ctx, s.transactionHandle(), conversationID, afterKey, before, limit)
}

func (s *session) PendingCoordinatorCommands(ctx context.Context, conversationID, afterKey string, limit int) (conversationstore.CommandPage, error) {
	return conversationrecords.PendingCoordinatorCommands(ctx, s.transactionHandle(), conversationID, afterKey, limit)
}

func (s *session) TurnBatch(ctx context.Context, attemptID, batchKey string) (int64, bool, error) {
	return conversationrecords.TurnBatch(ctx, s.transactionHandle(), attemptID, batchKey)
}

func (s *session) HasConversationStart(ctx context.Context, conversationID string) (bool, error) {
	return conversationrecords.HasConversationStart(ctx, s.transactionHandle(), conversationID)
}

func (s *session) MessageReferences(ctx context.Context, conversationID, messageID string) ([]conversationstore.MessageReference, error) {
	return conversationrecords.MessageReferences(ctx, s.transactionHandle(), conversationID, messageID)
}

func (s *session) ToolRevisions(ctx context.Context, conversationID, messageID string, limit int) ([]conversationstore.ToolRevision, error) {
	return conversationrecords.ToolRevisions(ctx, s.transactionHandle(), conversationID, messageID, limit)
}

func (s *session) PendingUserMessages(ctx context.Context, conversationID string) (int, error) {
	return conversationrecords.PendingUserMessages(ctx, s.transactionHandle(), conversationID)
}

func (s *session) ConversationContent(ctx context.Context, id string) (conversationstore.ContentObject, error) {
	return conversationrecords.ConversationContent(ctx, s.transactionHandle(), id)
}

func (s *session) PutConversationContent(ctx context.Context, object conversationstore.ContentObject) error {
	return conversationrecords.PutConversationContent(ctx, s.transactionHandle(), s, object)
}

func (s *session) CreateConversation(ctx context.Context, c conversationstore.Conversation) (conversationstore.Conversation, error) {
	return conversationrecords.CreateConversation(ctx, s.transactionHandle(), c)
}

func (s *session) UpdateConversation(ctx context.Context, c conversationstore.Conversation, expected int64) (conversationstore.Conversation, error) {
	return conversationrecords.UpdateConversation(ctx, s.transactionHandle(), c, expected)
}

func (s *session) CreateMessage(ctx context.Context, m conversationstore.Message) (conversationstore.Message, error) {
	return conversationrecords.CreateMessage(ctx, s.transactionHandle(), m)
}

func (s *session) UpdateMessage(ctx context.Context, m conversationstore.Message, expected int64) (conversationstore.Message, error) {
	return conversationrecords.UpdateMessage(ctx, s.transactionHandle(), m, expected)
}

func (s *session) UpsertQuestion(ctx context.Context, q conversationstore.Question) error {
	return conversationrecords.UpsertQuestion(ctx, s.transactionHandle(), q)
}

func (s *session) ReserveCommand(ctx context.Context, c conversationstore.Command) (conversationstore.Command, bool, error) {
	return conversationrecords.ReserveCommand(ctx, s.transactionHandle(), c)
}

func (s *session) UpdateCommand(ctx context.Context, c conversationstore.Command) error {
	return conversationrecords.UpdateCommand(ctx, s.transactionHandle(), c)
}

func (s *session) AppendConversationEvent(ctx context.Context, e conversationstore.Event) (conversationstore.Event, error) {
	return conversationrecords.AppendConversationEvent(ctx, s.transactionHandle(), e)
}

func (s *session) RecordStart(ctx context.Context, attemptID, conversationID string, at time.Time) error {
	return conversationrecords.RecordStart(ctx, s.transactionHandle(), attemptID, conversationID, at)
}

func (s *session) RecordAudience(ctx context.Context, conversationID, actor string, from, to conversation.Visibility, at time.Time) error {
	return conversationrecords.RecordAudience(ctx, s.transactionHandle(), conversationID, actor, from, to, at)
}

func (s *session) RecordTurnBatch(ctx context.Context, attemptID, batchKey string, eventSequence int64, at time.Time) error {
	return conversationrecords.RecordTurnBatch(ctx, s.transactionHandle(), attemptID, batchKey, eventSequence, at)
}

func (s *session) PruneTerminalTurnBatches(ctx context.Context, now time.Time, limit int) (int64, error) {
	return conversationrecords.PruneTerminalTurnBatches(ctx, s.transactionHandle(), now, limit)
}

func (s *session) ReplaceMessageReferences(ctx context.Context, conversationID, messageID string, references []conversationstore.MessageReference, at time.Time) error {
	return conversationrecords.ReplaceMessageReferences(ctx, s.transactionHandle(), conversationID, messageID, references, at)
}

func (s *session) PutToolRevision(ctx context.Context, r conversationstore.ToolRevision) error {
	return conversationrecords.PutToolRevision(ctx, s.transactionHandle(), r)
}

func (s *session) ConversationAttachment(ctx context.Context, project tracker.ProjectID, conversationID, id string) (conversationstore.Attachment, error) {
	return conversationrecords.ConversationAttachment(ctx, s.transactionHandle(), project, conversationID, id)
}

func (s *session) ConversationAttachmentByRef(ctx context.Context, project tracker.ProjectID, conversationID, ref string) (conversationstore.Attachment, error) {
	return conversationrecords.ConversationAttachmentByRef(ctx, s.transactionHandle(), project, conversationID, ref)
}

func (s *session) CreateConversationAttachment(ctx context.Context, a conversationstore.Attachment, object conversationstore.ContentObject) error {
	return conversationrecords.CreateConversationAttachment(ctx, s.transactionHandle(), s, a, object)
}

func (s *session) DeleteConversationAttachment(ctx context.Context, project tracker.ProjectID, conversationID, id string, at time.Time) error {
	return conversationrecords.DeleteConversationAttachment(ctx, s.transactionHandle(), s, project, conversationID, id, at)
}

func (s *session) AttachmentConversation(ctx context.Context, project tracker.ProjectID, id string) (conversationstore.Conversation, error) {
	return conversationrecords.AttachmentConversation(ctx, s.transactionHandle(), project, id)
}

func (s *session) LockAttachmentConversation(ctx context.Context, project tracker.ProjectID, id string) (conversationstore.Conversation, error) {
	return conversationrecords.LockAttachmentConversation(ctx, s.transactionHandle(), project, id)
}

func (s *session) LockRetainedAttachmentConversation(ctx context.Context, project tracker.ProjectID, id string) (conversationstore.Conversation, error) {
	return conversationrecords.LockRetainedAttachmentConversation(ctx, s.transactionHandle(), project, id)
}

func (s *session) BindConversationAttachment(ctx context.Context, project tracker.ProjectID, conversationID, id, principal, message string, now time.Time) error {
	return conversationrecords.BindConversationAttachment(ctx, s.transactionHandle(), project, conversationID, id, principal, message, now)
}

func (s *session) MessageAttachments(ctx context.Context, project tracker.ProjectID, conversationID string, messages []string) (map[string][]conversationstore.Attachment, error) {
	return conversationrecords.MessageAttachments(ctx, s.transactionHandle(), project, conversationID, messages)
}

func (s *session) MessageSequences(ctx context.Context, conversationID string, messages []string) (map[string]int64, error) {
	return conversationrecords.MessageSequences(ctx, s.transactionHandle(), conversationID, messages)
}

func (s *session) ExpiredConversationAttachments(ctx context.Context, now time.Time, limit int) ([]conversationstore.Attachment, error) {
	return conversationrecords.ExpiredConversationAttachments(ctx, s.transactionHandle(), now, limit)
}

func (s *session) DeletedConversationAttachments(ctx context.Context, after conversationstore.AttachmentReclaimCursor, limit int) ([]conversationstore.Attachment, error) {
	return conversationrecords.DeletedConversationAttachments(ctx, s.transactionHandle(), after, limit)
}

func (s *session) ExpiredConversationPublicationOwners(ctx context.Context, cutoff time.Time, limit int) ([]artifactstore.ArchiveOwner, error) {
	return conversationrecords.ExpiredConversationPublicationOwners(ctx, s.transactionHandle(), cutoff, limit)
}

func (s *session) HasConversationAttachmentReclaimLease(ctx context.Context, archiveID, id string, leaseStartedAt time.Time) (bool, error) {
	return conversationrecords.HasConversationAttachmentReclaimLease(ctx, s.transactionHandle(), archiveID, id, leaseStartedAt)
}

func (s *session) FindConversationAttachmentArchive(ctx context.Context, ref attachment.ArchiveReference) (attachment.ArchiveReference, bool, error) {
	return conversationrecords.FindConversationAttachmentArchive(ctx, s.transactionHandle(), ref)
}

func (s *session) PlanDeletedConversationAttachmentReclaim(ctx context.Context, project tracker.ProjectID, conversationID, id string, now time.Time) (conversationstore.AttachmentReclaimPlan, error) {
	return conversationrecords.PlanDeletedConversationAttachmentReclaim(ctx, s.transactionHandle(), s, project, conversationID, id, now)
}

func (s *session) RequireConversationStagingOwner(ctx context.Context, owner artifactstore.ArchiveOwner) error {
	return conversationrecords.RequireConversationStagingOwner(ctx, s.transactionHandle(), s, owner)
}

func (s *session) ReleaseConversationPublicationOwner(ctx context.Context, owner artifactstore.ArchiveOwner) error {
	return conversationrecords.ReleaseConversationPublicationOwner(ctx, s.transactionHandle(), owner)
}

func (s *session) FinalizeDeletedConversationAttachmentReclaim(ctx context.Context, project tracker.ProjectID, conversationID, id string, leaseStartedAt time.Time) (bool, error) {
	return conversationrecords.FinalizeDeletedConversationAttachmentReclaim(ctx, s.transactionHandle(), s, project, conversationID, id, leaseStartedAt)
}

func (s *session) ReleaseConversationStagingOwner(ctx context.Context, owner artifactstore.ArchiveOwner, ref attachment.ArchiveReference, now time.Time) error {
	return conversationrecords.ReleaseConversationStagingOwner(ctx, s.transactionHandle(), s, owner, ref, now)
}

func (s *session) PlanExpiredConversationStagingOwnerReclaim(ctx context.Context, owner artifactstore.ArchiveOwner, now time.Time, allowDelete bool) (conversationstore.AttachmentReclaimPlan, error) {
	return conversationrecords.PlanExpiredConversationStagingOwnerReclaim(ctx, s.transactionHandle(), s, owner, now, allowDelete)
}

func (s *session) FinalizeExpiredConversationStagingOwnerReclaim(ctx context.Context, owner artifactstore.ArchiveOwner, leaseStartedAt time.Time) (bool, error) {
	return conversationrecords.FinalizeExpiredConversationStagingOwnerReclaim(ctx, s.transactionHandle(), s, owner, leaseStartedAt)
}

func (s *session) CompactionCandidates(ctx context.Context, cursor string, before, now time.Time, limit int) (conversationstore.CompactionPage, error) {
	return conversationrecords.CompactionCandidates(ctx, s.transactionHandle(), cursor, before, now, limit)
}

func (s *session) ConversationFullCompactionEligible(ctx context.Context, project tracker.ProjectID, id string, before, now time.Time) (bool, error) {
	return conversationrecords.ConversationFullCompactionEligible(ctx, s.transactionHandle(), project, id, before, now)
}

func (s *session) UnprojectedConversationEvents(ctx context.Context, id string, limit int) (conversationstore.EventPage, error) {
	return conversationrecords.UnprojectedConversationEvents(ctx, s.transactionHandle(), id, limit)
}

func (s *session) ProjectConversationEvents(ctx context.Context, id string, events []conversationstore.Event) error {
	return conversationrecords.ProjectConversationEvents(ctx, s.transactionHandle(), id, events)
}

func (s *session) ObsoleteConversationEvents(ctx context.Context, id string, after, through int64, full bool, limit int) (conversationstore.CompactionEventPage, error) {
	return conversationrecords.ObsoleteConversationEvents(ctx, s.transactionHandle(), id, after, through, full, limit)
}

func (s *session) CompactConversationEvents(ctx context.Context, project tracker.ProjectID, request conversationstore.CompactionRequest) (bool, error) {
	return conversationrecords.CompactConversationEvents(ctx, s.transactionHandle(), project, request)
}

func (s *session) CoordinatorAttentionItems(ctx context.Context, projects []tracker.ProjectID, limit int) ([]corestore.WorkItemReference, error) {
	return conversationrecords.CoordinatorAttentionItems(ctx, s.transactionHandle(), projects, limit)
}

func (s *session) WorkItemReferences(ctx context.Context, project tracker.ProjectID, id string, limit int) ([]conversationstore.WorkItemReference, error) {
	return conversationrecords.WorkItemReferences(ctx, s.transactionHandle(), project, id, limit)
}

func (s *session) DeleteConversation(ctx context.Context, project tracker.ProjectID, id string, now time.Time) error {
	return conversationrecords.DeleteConversation(ctx, s.transactionHandle(), project, id, now)
}

func (s *session) ConversationPrice(ctx context.Context, provider, model string, at time.Time) (billingstore.ConversationPrice, error) {
	return conversationrecords.ConversationPrice(ctx, s.transactionHandle(), provider, model, at)
}

func (s *session) CreateConversationPrice(ctx context.Context, price billingstore.ConversationPrice) error {
	return conversationrecords.CreateConversationPrice(ctx, s.transactionHandle(), price)
}

func (s *session) ConversationUsage(ctx context.Context, turn string) (billingstore.ConversationUsage, error) {
	return conversationrecords.ConversationUsage(ctx, s.transactionHandle(), turn)
}

func (s *session) RecordConversationUsage(ctx context.Context, usage billingstore.ConversationUsage) (bool, error) {
	return conversationrecords.RecordConversationUsage(ctx, s.transactionHandle(), usage)
}

func (s *session) ConversationUsageSummary(ctx context.Context, from, to time.Time, projects []string) (billingstore.ConversationUsageSummary, error) {
	return conversationrecords.ConversationUsageSummary(ctx, s.transactionHandle(), from, to, projects)
}

func (s *session) ConversationUsageBuckets(ctx context.Context, from, to time.Time, projects []string, hourly bool) ([]billingstore.ConversationUsageBucket, error) {
	return conversationrecords.ConversationUsageBuckets(ctx, s.transactionHandle(), from, to, projects, hourly)
}
