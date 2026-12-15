package conversations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const ConversationLifecycleBatchSize = 200

func (c *ConversationService) LifecycleCursor(kind string) string {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	return c.lifecycleCursors[kind]
}

func (c *ConversationService) advanceLifecycleCursor(kind, next string) {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	if c.lifecycleCursors == nil {
		c.lifecycleCursors = make(map[string]string)
	}
	c.lifecycleCursors[kind] = next
}

func (c *ConversationService) LifecycleOrganization() (tracker.OrganizationID, error) {
	if !c.Server.conversationRecordsSelected() {
		return "", errors.New("conversation tenant repository is required for PostgreSQL lifecycle work")
	}
	organization := strings.TrimSpace(c.Server.appOrganizationID())
	if organization == "" {
		return "", errors.New("conversation service organization is required for PostgreSQL lifecycle work")
	}
	return tracker.OrganizationID(organization), nil
}

func (c *ConversationService) clampLifecycleLimit(limit int) int {
	if limit <= 0 || limit > ConversationLifecycleBatchSize {
		return ConversationLifecycleBatchSize
	}
	return limit
}

func (c *ConversationService) isRestartNormalized() bool {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	return c.restartNormalized
}

func (c *ConversationService) markRestartNormalized() {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	c.restartNormalized = true
}

func (c *ConversationService) MaintainStep(ctx context.Context, limit int) (int, bool, error) {
	organization, err := c.LifecycleOrganization()
	if err != nil {
		return 0, false, err
	}
	remaining := c.clampLifecycleLimit(limit)
	now := c.Server.config().Now()
	totalItems := 0
	var errs []error

	normalized, moreRestart, err := c.NormalizeAfterRestartStepPG(ctx, organization, now, remaining)
	totalItems += normalized
	remaining -= normalized
	if err != nil {
		errs = append(errs, err)
	}
	if remaining <= 0 || ctx.Err() != nil {
		return totalItems, totalItems > 0 || moreRestart, errors.Join(errs...)
	}

	reconciled, err := c.reconcileExecutionsPG(ctx, organization, remaining)
	totalItems += reconciled
	remaining -= reconciled
	if err != nil {
		errs = append(errs, err)
	}
	if remaining <= 0 || ctx.Err() != nil {
		return totalItems, totalItems > 0, errors.Join(errs...)
	}

	woken, err := c.wakePendingPG(ctx, organization, remaining)
	totalItems += woken
	remaining -= woken
	if err != nil {
		errs = append(errs, err)
	}
	if remaining <= 0 || ctx.Err() != nil {
		return totalItems, totalItems > 0, errors.Join(errs...)
	}

	settled, err := c.settleIdleConversationsPG(ctx, organization, now, remaining)
	totalItems += settled
	remaining -= settled
	if err != nil {
		errs = append(errs, err)
	}
	if remaining <= 0 || ctx.Err() != nil {
		return totalItems, totalItems > 0, errors.Join(errs...)
	}

	compactedProcessed, compactedRemoved, moreCompaction, err := c.compactEventsPG(ctx, organization, now, remaining)
	if err != nil {
		errs = append(errs, err)
	}
	compactedItems := max(compactedProcessed, compactedRemoved)
	totalItems += compactedItems
	remaining -= compactedItems
	if remaining <= 0 || ctx.Err() != nil {
		return totalItems, totalItems > 0 || moreCompaction, errors.Join(errs...)
	}

	swept, moreSweep, err := c.sweepAttachmentsPG(ctx, remaining)
	if err != nil {
		errs = append(errs, err)
	}
	totalItems += swept
	return totalItems, totalItems > 0 || moreCompaction || moreSweep, errors.Join(errs...)
}

func (c *ConversationService) NormalizeAfterRestartStepPG(ctx context.Context, organization tracker.OrganizationID, now time.Time, limit int) (int, bool, error) {
	if c.isRestartNormalized() {
		return 0, false, nil
	}
	batchLimit := c.clampLifecycleLimit(limit)
	before := c.Config.RestartBefore
	var page conversationstore.ConversationPage
	if err := c.Server.config().TenantRepository.ReadTenant(ctx, organization, corestore.Background, func(reader tenantstore.Reader) error {
		var err error
		page, err = reader.LifecycleConversations(ctx, conversationstore.LifecycleQuery{Kind: conversationstore.LifecycleRestart, Before: before, Limit: batchLimit})
		return err
	}); err != nil {
		return 0, false, fmt.Errorf("list conversations for PostgreSQL restart normalization: %w", err)
	}
	processed := 0
	moreWork := page.Next != ""
	for _, candidate := range page.Items {
		if processed >= batchLimit {
			moreWork = true
			break
		}
		if err := ctx.Err(); err != nil {
			return processed, true, err
		}
		_, more, err := c.normalizeRestartConversationBatchPG(ctx, organization, candidate, before, now, batchLimit)
		if err != nil {
			return processed, true, fmt.Errorf("normalize PostgreSQL conversation after restart: %w", err)
		}
		processed++
		if more {
			moreWork = true
		}
	}
	if !moreWork {
		c.markRestartNormalized()
	}
	return processed, moreWork, nil
}

func (c *ConversationService) normalizeAfterRestartPG(ctx context.Context, organization tracker.OrganizationID, now time.Time) (conversationNormalizeSummary, error) {
	var summary conversationNormalizeSummary
	after := ""
	for {
		var page conversationstore.ConversationPage
		if err := c.Server.config().TenantRepository.ReadTenant(ctx, organization, corestore.Background, func(reader tenantstore.Reader) error {
			var err error
			page, err = reader.LifecycleConversations(ctx, conversationstore.LifecycleQuery{Kind: conversationstore.LifecycleRestart, AfterID: after, Limit: ConversationLifecycleBatchSize})
			return err
		}); err != nil {
			return summary, fmt.Errorf("list conversations for PostgreSQL restart normalization: %w", err)
		}
		for _, candidate := range page.Items {
			for {
				batch, more, err := c.normalizeRestartConversationBatchPG(ctx, organization, candidate, time.Time{}, now, ConversationLifecycleBatchSize)
				if err != nil {
					return summary, fmt.Errorf("normalize PostgreSQL conversation after restart: %w", err)
				}
				summary.Conversations += batch.Conversations
				summary.Messages += batch.Messages
				summary.Questions += batch.Questions
				summary.Receipts += batch.Receipts
				if !more {
					break
				}
			}
		}
		if page.Next == "" {
			c.markRestartNormalized()
			return summary, nil
		}
		after = page.Next
	}
}

func (c *ConversationService) normalizeRestartConversationBatchPG(ctx context.Context, organization tracker.OrganizationID, candidate conversationstore.Conversation, before, now time.Time, batchLimit int) (conversationNormalizeSummary, bool, error) {
	batchLimit = c.clampLifecycleLimit(batchLimit)
	var summary conversationNormalizeSummary
	more := false
	err := c.Server.config().TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(writer tenantstore.Writer) error {
		stored, err := writer.LockConversation(ctx, candidate.ProjectID, candidate.ID)
		if err != nil {
			if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if stored.WorkItemID != "" {
			return nil
		}
		messages, err := writer.FilteredMessages(ctx, conversationstore.MessageFilter{
			ConversationID: stored.ID,
			Deliveries:     []conversation.Delivery{conversation.DeliverySending, conversation.DeliverySent, conversation.DeliveryResponding},
			UpdatedBefore:  before,
			Limit:          batchLimit,
		})
		if err != nil {
			return err
		}
		for _, message := range messages.Items {
			message.Delivery, message.UpdatedAt = conversation.NormalizeDelivery(message.Delivery), now
			if _, err := writer.UpdateMessage(ctx, message, message.Revision); err != nil {
				return err
			}
			summary.Messages++
		}
		more = more || messages.Next != 0

		afterQuestion := ""
		questions, err := writer.RestartQuestions(ctx, stored.ID, afterQuestion, before, batchLimit)
		if err != nil {
			return err
		}
		for _, question := range questions.Items {
			question.Status, question.UpdatedAt = conversation.NormalizeQuestion(question.Status), now
			if err := writer.UpsertQuestion(ctx, question); err != nil {
				return err
			}
			summary.Questions++
		}
		more = more || questions.Next != ""

		commands, err := writer.PendingCommands(ctx, stored.ID, "", before, batchLimit)
		if err != nil {
			return err
		}
		for _, command := range commands.Items {
			command.Receipt.Status, command.Receipt.UpdatedAt = conversation.DeliveryUnknown, now
			if err := writer.UpdateCommand(ctx, command); err != nil {
				return err
			}
			summary.Receipts++
		}
		more = more || commands.Next != ""

		execution := stored.Execution
		executionUpdatedAt := execution.UpdatedAt
		if executionUpdatedAt.IsZero() {
			executionUpdatedAt = stored.UpdatedAt
		}
		if before.IsZero() || executionUpdatedAt.Before(before) {
			normalized := conversation.NormalizeExecutionValue(execution)
			if normalized.Status != execution.Status {
				normalized.UpdatedAt = now
				stored.Execution, stored.UpdatedAt = normalized, now
				if _, err := writer.UpdateConversation(ctx, stored, stored.Revision); err != nil {
					return err
				}
				summary.Conversations++
			}
		}
		return nil
	})
	return summary, more, err
}

func (c *ConversationService) WakePendingPG(ctx context.Context, organization tracker.OrganizationID) error {
	_, err := c.wakePendingPG(ctx, organization, ConversationLifecycleBatchSize)
	return err
}

func (c *ConversationService) wakePendingPG(ctx context.Context, organization tracker.OrganizationID, limit int) (int, error) {
	const cursor = "pending"
	batchLimit := c.clampLifecycleLimit(limit)
	after := c.LifecycleCursor(cursor)
	coordinator, controls := 0, 0
	var page conversationstore.PendingConversationPage
	var errs []error
	if err := c.Server.config().TenantRepository.ReadTenant(ctx, organization, corestore.Background, func(reader tenantstore.Reader) error {
		var err error
		page, err = reader.PendingConversations(ctx, after, batchLimit)
		return err
	}); err != nil {
		return 0, fmt.Errorf("list PostgreSQL conversations with pending messages: %w", err)
	}
	c.advanceLifecycleCursor(cursor, page.Next)
	for _, pending := range page.Items {
		if err := ctx.Err(); err != nil {
			return coordinator + controls, errors.Join(append(errs, err)...)
		}
		if pending.Linked {
			c.Controls.Wake(pending.ID)
			controls++
			continue
		}
		if c.Coordinator.Available() {
			if err := c.wakeCoordinator(ctx, pending.ID); err != nil {
				if ctx.Err() != nil {
					return coordinator + controls, errors.Join(append(errs, ctx.Err())...)
				}
				errs = append(errs, fmt.Errorf("wake PostgreSQL coordinator %s: %w", pending.ID, err))
				continue
			}
			coordinator++
		}
	}
	if err := ctx.Err(); err != nil {
		return coordinator + controls, errors.Join(append(errs, err)...)
	}
	c.Logger.Info("conversation.wake_pending", "coordinator", coordinator, "controls", controls)
	return coordinator + controls, errors.Join(errs...)
}

func (c *ConversationService) ReconcileExecutionsPG(ctx context.Context, organization tracker.OrganizationID) error {
	_, err := c.reconcileExecutionsPG(ctx, organization, ConversationLifecycleBatchSize)
	return err
}

func (c *ConversationService) reconcileExecutionsPG(ctx context.Context, organization tracker.OrganizationID, limit int) (int, error) {
	const cursor = "execution"
	batchLimit := c.clampLifecycleLimit(limit)
	after := c.LifecycleCursor(cursor)
	var errs []error
	var page conversationstore.ConversationPage
	if err := c.Server.config().TenantRepository.ReadTenant(ctx, organization, corestore.Background, func(reader tenantstore.Reader) error {
		var err error
		page, err = reader.LifecycleConversations(ctx, conversationstore.LifecycleQuery{Kind: conversationstore.LifecycleExecution, AfterID: after, Limit: batchLimit})
		return err
	}); err != nil {
		return 0, fmt.Errorf("list PostgreSQL conversation executions: %w", err)
	}
	c.advanceLifecycleCursor(cursor, page.Next)
	processed := 0
	for _, candidate := range page.Items {
		changed, err := c.ReconcileExecutionPG(ctx, organization, candidate)
		if err != nil {
			errs = append(errs, fmt.Errorf("conversation %s: %w", candidate.ID, err))
			continue
		}
		if changed {
			processed++
			var record ConversationRecord
			if err := c.Server.config().TenantRepository.ReadTenant(ctx, organization, corestore.Background, func(reader tenantstore.Reader) error {
				var err error
				record, err = ReadConversationRecordFromTenant(ctx, reader, candidate.ProjectID, candidate.ID)
				return err
			}); err != nil {
				errs = append(errs, fmt.Errorf("read reconciled PostgreSQL conversation %s: %w", candidate.ID, err))
				continue
			}
			c.Committed(record)
		}
	}
	return processed, errors.Join(errs...)
}

func (c *ConversationService) ReconcileExecutionPG(ctx context.Context, organization tracker.OrganizationID, candidate conversationstore.Conversation) (bool, error) {
	if candidate.WorkItemID == "" || candidate.Execution.Owner.LeaseID == "" || candidate.Execution.Owner.AttemptID == "" {
		return false, nil
	}
	changed := false
	err := c.Server.config().TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(writer tenantstore.Writer) error {
		locker, ok := writer.(leasestore.FencedLeaseLocker)
		if !ok {
			return hubapi.RunEventStorageUnavailable()
		}
		runner, runnerErr := writer.RunnerForLease(ctx, candidate.Execution.Owner.LeaseID)
		if runnerErr != nil && !errors.Is(runnerErr, corestore.ErrNotFound) {
			return runnerErr
		}
		if runnerErr == nil {
			if _, err := writer.AccessCredential(ctx, runner.TokenID); err != nil && !errors.Is(err, corestore.ErrNotFound) {
				return err
			}
		}
		if _, err := writer.LockWorkItem(ctx, candidate.ProjectID, tracker.NativeWorkItemID(candidate.WorkItemID)); err != nil && !errors.Is(err, corestore.ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := locker.LockLease(ctx, candidate.Execution.Owner.LeaseID); err != nil && !errors.Is(err, tracker.ErrLeaseNotFound) && !errors.Is(err, corestore.ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		stored, err := writer.LockConversation(ctx, candidate.ProjectID, candidate.ID)
		if err != nil {
			if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if stored.WorkItemID != candidate.WorkItemID || stored.Execution.Owner != candidate.Execution.Owner {
			return nil
		}
		record := ConversationRecordFromStore(stored)
		if stored.WorkItemID == "" || record.Execution.Owner.LeaseID == "" || record.Execution.Owner.AttemptID == "" || (record.Execution.Status.Terminal() && record.Execution.Settled) {
			return nil
		}
		now := c.Server.config().Now()
		current, err := c.Server.ConversationLeaseCurrentPG(ctx, writer, record, now)
		if err != nil {
			return err
		}
		if current {
			return nil
		}
		status := record.Execution.Status
		if !status.Terminal() {
			status = conversation.ExecutionInterrupted
			record.Execution.Error = ConversationLeaseLostError
		}
		processed, moreMessages, err := settlePGWorkerMessagesBatch(ctx, writer, &record, status, now, ConversationLifecycleBatchSize)
		if err != nil {
			return err
		}
		moreQuestions := false
		remaining := ConversationLifecycleBatchSize - processed
		if remaining > 0 {
			questions, err := writer.OutstandingQuestions(ctx, record.ID, record.Execution.Owner.AttemptID, "", "", remaining)
			if err != nil {
				return err
			}
			for _, question := range questions.Items {
				question.Status, question.UpdatedAt = conversation.QuestionExpired, now
				if err := writer.UpsertQuestion(ctx, question); err != nil {
					return err
				}
				if err := AppendPGConversationEvent(ctx, writer, organization, record.ID, conversation.EventQuestionUpdated, question.Question, now); err != nil {
					return err
				}
			}
			moreQuestions = questions.Next != ""
		}
		record.Execution.Status = status
		record.Execution.Settled = !moreMessages && !moreQuestions
		record.Execution.Capabilities, record.Execution.UpdatedAt = conversation.Capabilities{}, now
		currentRecord, err := writer.Conversation(ctx, record.ProjectID, record.ID)
		if err != nil {
			return err
		}
		currentRecord.Execution, currentRecord.UpdatedAt = record.Execution, now
		updated, err := writer.UpdateConversation(ctx, currentRecord, currentRecord.Revision)
		if err != nil {
			return err
		}
		updatedRecord := ConversationRecordFromStore(updated)
		updatedRecord.WorkItem = record.WorkItem
		if err := AppendPGConversationEvent(ctx, writer, organization, record.ID, conversation.EventConversationUpdated, ProjectConversation(updatedRecord), now); err != nil {
			return err
		}
		if err := AppendPGConversationEvent(ctx, writer, organization, record.ID, conversation.EventExecutionUpdated, ProjectExecution(updated.Execution), now); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed, err
}

func (s *Server) ConversationLeaseCurrentPG(ctx context.Context, reader tenantstore.Reader, record ConversationRecord, now time.Time) (bool, error) {
	lease, err := reader.Lease(ctx, record.Execution.Owner.LeaseID)
	if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	item, err := reader.WorkItem(ctx, record.ProjectID, tracker.NativeWorkItemID(record.WorkItemID))
	if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	owner := record.Execution.Owner
	if lease.OrganizationID != record.OrganizationID || lease.IssueID != item.ID || lease.FencingToken != owner.FencingToken || lease.ReleasedAt != nil || !lease.ExpiresAt.After(now) || lease.RenewedAt.After(now) {
		return false, nil
	}
	runner, err := reader.RunnerForLease(ctx, lease.LeaseID)
	if errors.Is(err, corestore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if runner.RunnerID != owner.RunnerID || string(runner.MachineID) != owner.MachineID || string(runner.MachineID) != lease.MachineID {
		return false, nil
	}
	credential, err := reader.AccessCredential(ctx, runner.TokenID)
	if errors.Is(err, corestore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	identity := runnerauth.Identity{Binding: runnerauth.Binding{RunnerID: runner.RunnerID, MachineID: runner.MachineID}, OrganizationID: runner.OrganizationID, Scope: runner.Scope, Operations: runner.Operations, ExpiresAt: runner.ExpiresAt}
	authority := s.deps.WorkerAuthorityAt(now)
	if err := authority.VerifyConversationWorker(ctx, reader, ConversationWorkerIdentity{Credential: credential, Runner: identity, Organization: record.OrganizationID, Project: record.ProjectID}); err != nil {
		var refusal *hubapi.Error
		if errors.Is(err, accessstore.ErrDenied) || errors.Is(err, corestore.ErrNotFound) || errors.As(err, &refusal) && refusal.Status == http.StatusNotFound {
			return false, nil
		}
		return false, err
	}
	if err := s.deps.CheckMonthlyLease(ctx, reader, record.ProjectID, lease.LeaseID, now); err != nil {
		if errors.Is(err, tracker.ErrLeaseConflict) {
			return false, nil
		}
		return false, err
	}
	attempt, err := reader.Attempt(ctx, owner.AttemptID)
	if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		if record.Execution.Status != conversation.ExecutionStarting || record.Execution.Settled || !hubapi.ValidID(owner.AttemptID, "attempt") || !hubapi.ValidID(owner.RunID, "run") {
			return false, nil
		}
		latest, latestErr := reader.LatestAttempt(ctx, item.ID)
		if errors.Is(latestErr, corestore.ErrNotFound) || errors.Is(latestErr, sql.ErrNoRows) {
			return true, nil
		}
		if latestErr != nil {
			return false, latestErr
		}
		if latest.LeaseID != lease.LeaseID {
			return true, nil
		}
		attempt, err = latest, nil
	}
	if err != nil {
		return false, err
	}
	return attempt.ID == owner.AttemptID && attempt.OrganizationID == record.OrganizationID && attempt.IssueID == item.ID && attempt.LeaseID == lease.LeaseID && attempt.FencingToken == owner.FencingToken && attempt.RunID == owner.RunID && attempt.Status == "running", nil
}

func (c *ConversationService) SettleIdleConversationsPG(ctx context.Context, organization tracker.OrganizationID, now time.Time) (int, error) {
	return c.settleIdleConversationsPG(ctx, organization, now, conversationSettleBatch)
}

func (c *ConversationService) settleIdleConversationsPG(ctx context.Context, organization tracker.OrganizationID, now time.Time, limit int) (int, error) {
	before := now.Add(-c.Config.SettleWindow)
	const cursor = "settle"
	batchLimit := limit
	if batchLimit <= 0 || batchLimit > conversationSettleBatch {
		batchLimit = conversationSettleBatch
	}
	after := c.LifecycleCursor(cursor)
	settled := 0
	var page conversationstore.ConversationPage
	if err := c.Server.config().TenantRepository.ReadTenant(ctx, organization, corestore.Background, func(reader tenantstore.Reader) error {
		var err error
		page, err = reader.LifecycleConversations(ctx, conversationstore.LifecycleQuery{Kind: conversationstore.LifecycleSettle, AfterID: after, Before: before, Limit: batchLimit})
		return err
	}); err != nil {
		return settled, fmt.Errorf("list PostgreSQL conversations to settle: %w", err)
	}
	c.advanceLifecycleCursor(cursor, page.Next)
	var errs []error
	for _, candidate := range page.Items {
		changed, err := c.SettleIdleConversationPG(ctx, organization, candidate, before, now)
		if err != nil {
			errs = append(errs, fmt.Errorf("settle PostgreSQL conversation %s: %w", candidate.ID, err))
			continue
		}
		if changed {
			settled++
		}
	}
	return settled, errors.Join(errs...)
}

func (c *ConversationService) SettleIdleConversationPG(ctx context.Context, organization tracker.OrganizationID, candidate conversationstore.Conversation, before, now time.Time) (bool, error) {
	changed := false
	err := c.Server.config().TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(writer tenantstore.Writer) error {
		stored, err := writer.LockConversation(ctx, candidate.ProjectID, candidate.ID)
		if err != nil {
			if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		activity := stored.UpdatedAt
		if stored.LastMessageAt != nil {
			activity = *stored.LastMessageAt
		}
		finished := stored.Execution.Status == conversation.ExecutionIdle || stored.Execution.Status.Terminal()
		if stored.Status != conversation.StatusActive || !finished || !activity.Before(before) {
			return nil
		}
		stored.Status, stored.UpdatedAt = conversation.StatusSettled, now
		stored.SettledAt = &now
		updated, err := writer.UpdateConversation(ctx, stored, stored.Revision)
		if err != nil {
			return err
		}
		updatedRecord := ConversationRecordFromStore(updated)
		if err := AppendPGConversationEvent(ctx, writer, organization, updated.ID, conversation.EventConversationUpdated, ProjectConversation(updatedRecord), now); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if changed {
		var record ConversationRecord
		if err := c.Server.config().TenantRepository.ReadTenant(ctx, organization, corestore.Background, func(reader tenantstore.Reader) error {
			var err error
			record, err = ReadConversationRecordFromTenant(ctx, reader, candidate.ProjectID, candidate.ID)
			return err
		}); err != nil {
			return false, err
		}
		c.Committed(record)
	}
	return changed, nil
}
