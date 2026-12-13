package conversations

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type ConversationPublicationPlan struct {
	Coordinator      bool
	EventCursor      int
	Events           []any
	Prepared         PreparedConversationContents
	Reads            *ConversationArchiveReads
	retryMessage     *ConversationMessageRecord
	Service          *ConversationService
	Record           ConversationRecord
	Original         ConversationRecord
	insertedMessages int64
	messageIDs       []string
	questionIDs      []string
	questionCursor   int
	Now              time.Time
	Workload         corestore.Workload
	revisions        map[string]int64
	Messages         map[string]ConversationMessageRecord
	stageID          string
	staged           []stagedArchiveOwner
	committed        bool
}

type stagedArchiveOwner struct {
	owner artifactstore.ArchiveOwner
	ref   attachment.ArchiveReference
}

func (p *ConversationPublicationPlan) workload() corestore.Workload {
	if p != nil && p.Workload != 0 {
		return p.Workload
	}
	return corestore.Serving
}

func (p *ConversationPublicationPlan) Event(ctx context.Context, body any) error {
	p.Events = append(p.Events, body)
	ctx = p.Context(ctx)
	if question, ok := body.(conversation.Question); ok {
		if err := p.PrepareQuestion(ctx, ConversationQuestionRecord{Question: question}); err != nil {
			return err
		}
	}
	raw, err := hubapi.MarshalString(compactConversationEvent(body))
	if err != nil {
		return err
	}
	_, err = p.Prepare(ctx, []byte(raw))
	if err == nil && p.Coordinator {
		p.Record.EventSeq++
	}
	return err
}

func (p *ConversationPublicationPlan) Prepare(ctx context.Context, content []byte) (attachment.ArchiveReference, error) {
	ctx = p.Context(ctx)
	organization := string(p.Record.OrganizationID)
	key := organization + "/" + artifact.Digest(content)
	if ref, ok := p.Prepared[key]; ok {
		p.Reads.store(organization+"/"+ContentArchiveID(organization, ref), content)
		return ref, nil
	}
	expected, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(content))
	if err != nil {
		return expected, err
	}
	archive, stage, err := p.stagePreparedObject(ctx, expected)
	if err != nil {
		return expected, err
	}
	ref, err := p.Service.Store.PublishPayloadReference(ctx, organization, archive, content)
	if err != nil {
		if stage.ArchiveID != "" {
			p.releaseStagedOwner(ctx, stagedArchiveOwner{owner: stage, ref: archive})
		}
		return ref, err
	}
	if stage.ArchiveID != "" {
		p.staged = append(p.staged, stagedArchiveOwner{owner: stage, ref: archive})
	}
	p.Prepared[key] = ref
	p.Reads.store(organization+"/"+ContentArchiveID(organization, ref), content)
	return ref, nil
}

func (p *ConversationPublicationPlan) stagePreparedObject(ctx context.Context, expected attachment.ArchiveReference) (attachment.ArchiveReference, artifactstore.ArchiveOwner, error) {
	if p.Service == nil || p.Service.Server == nil || p.Record.OrganizationID == "" {
		return expected, artifactstore.ArchiveOwner{}, nil
	}
	repo := p.Service.Server.config().TenantRepository
	if repo == nil {
		return expected, artifactstore.ArchiveOwner{}, nil
	}
	at := p.Now
	if at.IsZero() {
		nowFn := p.Service.Server.config().Now
		if nowFn == nil {
			nowFn = time.Now
		}
		at = nowFn().UTC().Truncate(time.Microsecond)
	}
	if p.stageID == "" {
		p.stageID = hubapi.NewID("pub")
	}
	var supportsScoped bool
	if p.Service.Store != nil {
		_, supportsScoped = p.Service.Store.Contents.(attachment.ArchiveContentReferencePublisher)
	}
	archive := expected
	var stage artifactstore.ArchiveOwner
	if err := repo.WriteTenant(ctx, p.Record.OrganizationID, p.workload(), func(w tenantstore.Writer) error {
		archive = expected
		if err := w.LockArchiveAccounting(ctx); err != nil {
			return err
		}
		if reader, ok := w.(conversationstore.AttachmentReader); ok {
			existingArchive, found, err := reader.FindConversationAttachmentArchive(ctx, expected)
			if err != nil {
				return err
			}
			if found && (supportsScoped || !existingArchive.ExecutionScoped(string(p.Record.OrganizationID))) {
				archive = existingArchive
			} else if supportsScoped {
				archive, err = attachment.ScopedArchiveReference(string(p.Record.OrganizationID), expected, hubapi.NewID("blob"))
				if err != nil {
					return err
				}
			}
		} else if supportsScoped {
			var err error
			archive, err = attachment.ScopedArchiveReference(string(p.Record.OrganizationID), expected, hubapi.NewID("blob"))
			if err != nil {
				return err
			}
		}
		contentID := ContentArchiveID(string(p.Record.OrganizationID), archive)
		stage = artifactstore.ArchiveOwner{
			OrganizationID: p.Record.OrganizationID,
			Kind:           "conversation-publication",
			ID:             p.stageID + "/" + contentID,
			CreatedAt:      at,
		}
		object, err := w.RegisterArchiveObject(ctx, artifactstore.ArchiveObject{
			OrganizationID: p.Record.OrganizationID,
			ID:             contentID,
			Reference:      archive,
			CreatedAt:      at,
		})
		if err != nil {
			return err
		}
		if err := p.Service.Server.chargeConversationArchiveObject(ctx, w, object.ID, p.workload(), at); err != nil {
			return err
		}
		stage.ArchiveID = object.ID
		return w.AddArchiveOwner(ctx, stage)
	}); err != nil {
		return expected, artifactstore.ArchiveOwner{}, err
	}
	return archive, stage, nil
}

func (p *ConversationPublicationPlan) RegisterPrepared(ctx context.Context, writer tenantstore.Writer, organization tracker.OrganizationID, at time.Time) error {
	if organization == "" {
		organization = p.Record.OrganizationID
	}
	if len(p.staged) > 0 {
		stages := slices.Clone(p.staged)
		slices.SortFunc(stages, func(a, b stagedArchiveOwner) int {
			if a.owner.ArchiveID != b.owner.ArchiveID {
				return strings.Compare(a.owner.ArchiveID, b.owner.ArchiveID)
			}
			return strings.Compare(a.owner.ID, b.owner.ID)
		})
		for _, stage := range stages {
			if err := writer.RequireConversationStagingOwner(ctx, stage.owner); err != nil {
				return err
			}
		}
		if err := RegisterPreparedConversationObjects(ctx, writer, organization, p.Prepared, at); err != nil {
			return err
		}
		for _, stage := range stages {
			if err := writer.ReleaseConversationPublicationOwner(ctx, stage.owner); err != nil {
				return err
			}
		}
		return nil
	}
	return RegisterPreparedConversationObjects(ctx, writer, organization, p.Prepared, at)
}

func (p *ConversationPublicationPlan) MarkCommitted() {
	if p == nil {
		return
	}
	p.committed = true
	p.staged = nil
}

func (p *ConversationPublicationPlan) ReleaseStaged(ctx context.Context) {
	if p == nil || p.committed || len(p.staged) == 0 {
		return
	}
	stages := p.staged
	p.staged = nil
	if p.Service == nil || p.Service.Server == nil {
		return
	}
	repo := p.Service.Server.config().TenantRepository
	if repo == nil {
		return
	}
	nowFn := p.Service.Server.config().Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC().Truncate(time.Microsecond)
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hubapi.DefaultCleanupBudget)
	defer cancel()
	if err := repo.WriteTenant(cleanupCtx, stages[0].owner.OrganizationID, p.workload(), func(w tenantstore.Writer) error {
		maintenance, hasMaintenance := w.(conversationstore.AttachmentMaintenanceWriter)
		for _, stage := range stages {
			if hasMaintenance {
				if err := maintenance.ReleaseConversationStagingOwner(cleanupCtx, stage.owner, stage.ref, now); err != nil {
					return err
				}
				continue
			}
			if err := w.RemoveArchiveOwner(cleanupCtx, stage.owner); err != nil {
				return err
			}
		}
		return nil
	}); err != nil && p.Service.Logger != nil {
		p.Service.Logger.Warn("conversation.publication_stage_release_failed", "organization_id", stages[0].owner.OrganizationID, "count", len(stages), "error", err)
	}
}

func (p *ConversationPublicationPlan) releaseStagedOwner(ctx context.Context, stage stagedArchiveOwner) {
	if p.Service == nil || p.Service.Server == nil {
		return
	}
	repo := p.Service.Server.config().TenantRepository
	if repo == nil {
		return
	}
	nowFn := p.Service.Server.config().Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC().Truncate(time.Microsecond)
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hubapi.DefaultCleanupBudget)
	defer cancel()
	if err := repo.WriteTenant(cleanupCtx, stage.owner.OrganizationID, p.workload(), func(w tenantstore.Writer) error {
		if maintenance, ok := w.(conversationstore.AttachmentMaintenanceWriter); ok {
			return maintenance.ReleaseConversationStagingOwner(cleanupCtx, stage.owner, stage.ref, now)
		}
		return w.RemoveArchiveOwner(cleanupCtx, stage.owner)
	}); err != nil && p.Service.Logger != nil {
		p.Service.Logger.Warn("conversation.publication_stage_release_failed", "organization_id", stage.owner.OrganizationID, "archive_id", stage.owner.ArchiveID, "error", err)
	}
}

func (p *ConversationPublicationPlan) Message(ctx context.Context, message ConversationMessageRecord) (ConversationMessageRecord, error) {
	ctx = p.Context(ctx)
	raw, err := MessageContent(message)
	if err != nil {
		return message, err
	}
	ref, err := p.Prepare(ctx, raw)
	if err != nil {
		return message, err
	}
	message.ContentID = ContentArchiveID(string(p.Record.OrganizationID), ref)
	message.contentHash = artifact.Digest(raw)
	return message, nil
}

func (p *ConversationPublicationPlan) AppendMessage(ctx context.Context, message *ConversationMessageRecord) error {
	ctx = p.Context(ctx)
	if message.ID == "" {
		message.ID = conversation.NewMessageID()
	}
	p.messageIDs = append(p.messageIDs, message.ID)
	message.ConversationID = p.Record.ID
	if message.CreatedAt.IsZero() {
		message.CreatedAt = p.Now
	}
	if message.UpdatedAt.IsZero() {
		message.UpdatedAt = message.CreatedAt
	}
	prepared, err := p.Message(ctx, *message)
	if err != nil {
		return err
	}
	prepared.Revision = 1
	if p.revisions == nil {
		p.revisions = map[string]int64{}
	}
	p.revisions[message.ID] = 1
	p.RememberMessage(prepared)
	if p.Coordinator {
		p.Record.MessageCount++
	}
	if p.Record.LastMessageAt == nil || p.Record.LastMessageAt.Before(message.CreatedAt) {
		at := message.CreatedAt
		p.Record.LastMessageAt = &at
	}
	if p.Record.Status == conversation.StatusSettled {
		p.Record.Status = conversation.StatusActive
		p.Record.SettledAt = nil
		if err := p.SaveConversation(ctx); err != nil {
			return err
		}
	}
	return p.Event(ctx, ProjectMessage(prepared))
}

func (p *ConversationPublicationPlan) nextMessageRevision(ctx context.Context, messageID string) (int64, error) {
	ctx = p.Context(ctx)
	if p.revisions == nil {
		p.revisions = map[string]int64{}
	}
	revision, ok := p.revisions[messageID]
	if !ok {
		err := p.Service.Server.config().TenantRepository.ReadTenant(ctx, p.Record.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			message, err := r.Message(ctx, p.Record.ID, messageID)
			revision = message.Revision
			return err
		})
		if err != nil {
			return 0, err
		}
	}
	revision++
	p.revisions[messageID] = revision
	return revision, nil
}

func (p *ConversationPublicationPlan) UpdateMessage(ctx context.Context, message ConversationMessageRecord) error {
	ctx = p.Context(ctx)
	prepared, err := p.Message(ctx, message)
	if err != nil {
		return err
	}
	prepared.UpdatedAt = p.Now
	prepared.Revision, err = p.nextMessageRevision(ctx, message.ID)
	if err != nil {
		return err
	}
	p.RememberMessage(prepared)
	return p.Event(ctx, ProjectMessage(prepared))
}

func (p *ConversationPublicationPlan) AppendDelta(ctx context.Context, message ConversationMessageRecord, text string) error {
	ctx = p.Context(ctx)
	return p.appendDeltaAt(ctx, message, int64(len(message.Text)), text)
}

func (p *ConversationPublicationPlan) appendDeltaAt(ctx context.Context, message ConversationMessageRecord, offset int64, text string) error {
	ctx = p.Context(ctx)
	revision, err := p.nextMessageRevision(ctx, message.ID)
	if err != nil {
		return err
	}
	if err := p.Event(ctx, ConversationDeltaFact{Text: text, Revision: revision, MessageID: message.ID, Offset: offset, Bytes: len(text)}); err != nil {
		return err
	}
	message.Text += text
	message.TextBytes = offset + int64(len(text))
	message.Revision, message.UpdatedAt = revision, p.Now
	p.RememberMessage(message)
	return nil
}

func (p *ConversationPublicationPlan) RememberMessage(message ConversationMessageRecord) {
	if p.Messages == nil {
		p.Messages = map[string]ConversationMessageRecord{}
	}
	p.Messages[message.ID] = message
}

func (p *ConversationPublicationPlan) SaveConversation(ctx context.Context) error {
	ctx = p.Context(ctx)
	p.Record.Revision++
	p.Record.UpdatedAt = p.Now
	if err := p.prepareRecord(ctx, p.Record); err != nil {
		return err
	}
	return p.Event(ctx, ProjectConversation(p.Record))
}

func (p *ConversationPublicationPlan) UpdateExecution(ctx context.Context, execution conversation.Execution) error {
	ctx = p.Context(ctx)
	execution.UpdatedAt = p.Now
	p.Record.Execution = execution
	if err := p.SaveConversation(ctx); err != nil {
		return err
	}
	return p.Event(ctx, ProjectExecution(execution))
}

func (p *ConversationPublicationPlan) RecordReceipt(ctx context.Context, receipt conversation.Receipt) error {
	ctx = p.Context(ctx)
	receipt.UpdatedAt = p.Now
	raw, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	if err := p.PrepareValue(ctx, raw); err != nil {
		return err
	}
	return p.Event(ctx, receipt)
}

func (p *ConversationPublicationPlan) SetControlDelivery(ctx context.Context, message ConversationMessageRecord, delivery conversation.Delivery, failure *conversation.ReceiptError) error {
	ctx = p.Context(ctx)
	message.Delivery = delivery
	if err := p.UpdateMessage(ctx, message); err != nil {
		return err
	}
	if message.CommandKey == "" {
		return nil
	}
	var receipt conversation.Receipt
	var found bool
	err := p.Service.Server.config().TenantRepository.ReadTenant(ctx, p.Record.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		command, exists, err := r.Command(ctx, message.ConversationID, message.CommandKey)
		receipt, found = command.Receipt, exists
		return err
	})
	if err != nil || !found {
		return err
	}
	receipt.Status = delivery
	receipt.Error = failure
	if receipt.MessageID == "" {
		receipt.MessageID = message.ID
	}
	return p.RecordReceipt(ctx, receipt)
}
