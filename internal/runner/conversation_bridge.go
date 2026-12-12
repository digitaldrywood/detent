package runner

import (
	"context"

	runnerconv "github.com/digitaldrywood/detent/internal/runner/conversation"
)

type (
	AgentControlKind              = runnerconv.AgentControlKind
	AgentLiveBackend              = runnerconv.AgentLiveBackend
	AgentControl                  = runnerconv.AgentControl[AgentAttachment]
	AgentInputRequest             = runnerconv.AgentInputRequest
	AgentConversationControl      = runnerconv.AgentConversationControl[AgentAttachment]
	ConversationPreferences       = runnerconv.ConversationPreferences
	ConversationCapabilities      = runnerconv.ConversationCapabilities
	PreStartConversationExecution = runnerconv.PreStartConversationExecution
	ConversationExecution         = runnerconv.ConversationExecution[AgentAttachment]
	ConversationSession           = runnerconv.ConversationSession[AgentAttachment]
	ConversationTurnHooks         = runnerconv.ConversationTurnHooks
	ConversationTurnEvent         = runnerconv.ConversationTurnEvent
	ConversationTranscriptEntry   = runnerconv.ConversationTranscriptEntry
)

const (
	AgentControlMessage                = runnerconv.AgentControlMessage
	AgentControlInterrupt              = runnerconv.AgentControlInterrupt
	AgentControlAnswer                 = runnerconv.AgentControlAnswer
	DefaultConversationQuestionTimeout = runnerconv.DefaultConversationQuestionTimeout

	ConversationEventTurnStarted     = runnerconv.ConversationEventTurnStarted
	ConversationEventDelta           = runnerconv.ConversationEventDelta
	ConversationEventItem            = runnerconv.ConversationEventItem
	ConversationEventQuestionOpened  = runnerconv.ConversationEventQuestionOpened
	ConversationEventControlResult   = runnerconv.ConversationEventControlResult
	ConversationEventTurnCompleted   = runnerconv.ConversationEventTurnCompleted
	ConversationEventExecutionStatus = runnerconv.ConversationEventExecutionStatus

	ConversationControlDelivered = runnerconv.ConversationControlDelivered
	ConversationControlRejected  = runnerconv.ConversationControlRejected
	ConversationControlUnknown   = runnerconv.ConversationControlUnknown

	ConversationTurnCompleted   = runnerconv.ConversationTurnCompleted
	ConversationTurnInterrupted = runnerconv.ConversationTurnInterrupted
	ConversationTurnFailed      = runnerconv.ConversationTurnFailed

	ConversationItemTool   = runnerconv.ConversationItemTool
	ConversationItemStatus = runnerconv.ConversationItemStatus

	ConversationPreferenceAuto = runnerconv.ConversationPreferenceAuto
	ConversationAccessReadOnly = runnerconv.ConversationAccessReadOnly
	ConversationAccessFull     = runnerconv.ConversationAccessFull

	ConversationResumeThread     = runnerconv.ConversationResumeThread
	ConversationResumeTranscript = runnerconv.ConversationResumeTranscript

	ConversationOutcomeSucceeded   = runnerconv.ConversationOutcomeSucceeded
	ConversationOutcomeFailed      = runnerconv.ConversationOutcomeFailed
	ConversationOutcomeCancelled   = runnerconv.ConversationOutcomeCancelled
	ConversationOutcomeInterrupted = runnerconv.ConversationOutcomeInterrupted
)

var (
	ErrNoConversation                 = runnerconv.ErrNoConversation
	ErrStaleConversationControl       = runnerconv.ErrStaleConversationControl
	ErrConversationQuestionExpired    = runnerconv.ErrConversationQuestionExpired
	ErrUnsupportedConversationControl = runnerconv.ErrUnsupportedConversationControl
	ErrInvalidConversationControl     = runnerconv.ErrInvalidConversationControl

	RenderConversationTranscript = runnerconv.RenderConversationTranscript
	RenderConversationFollowUps  = runnerconv.RenderConversationFollowUps
)

type conversationRun = runnerconv.Run[AgentAttachment]

func (r *Runner) bindConversation(ctx context.Context, req RunRequest, backend AgentBackend, resumeThreadID string) (*conversationRun, error) {
	return runnerconv.Bind[AgentAttachment](ctx, runnerconv.BindParams[AgentAttachment]{
		Execution:         req.Execution,
		Backend:           backend,
		ResumeThreadID:    resumeThreadID,
		Issue:             req.Issue,
		WorkAttemptID:     req.WorkAttemptID,
		Logger:            r.logger,
		LogWorkerEvent:    r.logWorkerEventLevel,
		FormatAttachments: attachmentDataBlock,
		IsCooperativeStop: cooperativeStopError,
	})
}

func conversationRunFromContext(ctx context.Context) *conversationRun {
	return runnerconv.FromContext[AgentAttachment](ctx)
}

func prepareConversationTurn(c *conversationRun, request AgentTurnRequest, backend AgentBackend) AgentTurnRequest {
	if c == nil {
		return request
	}
	originalModel := request.Model
	prepared := c.PrepareTurn(runnerconv.TurnRequest[AgentAttachment]{
		Prompt:              request.Prompt,
		Model:               request.Model,
		ReasoningEffort:     request.ReasoningEffort,
		ReadOnly:            request.ReadOnly,
		ResumeThreadID:      request.Resume.ThreadID,
		ResumeSessionID:     request.Resume.SessionID,
		Attachments:         request.Attachments,
		ConversationControl: request.ConversationControl,
	})
	request.Prompt = prepared.Prompt
	if _, hasCatalog := backend.(AgentModelCatalogProvider); hasCatalog {
		request.Model = prepared.Model
	} else {
		request.Model = originalModel
	}
	request.ReasoningEffort = prepared.ReasoningEffort
	request.ReadOnly = prepared.ReadOnly
	request.Resume.ThreadID = prepared.ResumeThreadID
	request.Resume.SessionID = prepared.ResumeSessionID
	request.Attachments = prepared.Attachments
	request.ConversationControl = prepared.ConversationControl
	return request
}

func applyConversationPreferences(request AgentTurnRequest, preferences ConversationPreferences, backend AgentBackend) AgentTurnRequest {
	if _, hasCatalog := backend.(AgentModelCatalogProvider); !hasCatalog {
		preferences.Model = ""
	}
	applied := runnerconv.ApplyPreferences(runnerconv.TurnRequest[AgentAttachment]{
		Model:           request.Model,
		ReasoningEffort: request.ReasoningEffort,
		ReadOnly:        request.ReadOnly,
	}, preferences)
	request.Model = applied.Model
	request.ReasoningEffort = applied.ReasoningEffort
	request.ReadOnly = applied.ReadOnly
	return request
}

func wrapConversationUpdates(c *conversationRun, handler agentContextUpdateHandler) agentContextUpdateHandler {
	if c == nil {
		return handler
	}
	return func(ctx context.Context, update AgentUpdate) error {
		c.Observe(ctx, runnerconv.Update{
			Type:                runnerconv.UpdateType(update.Type),
			AuxiliaryTurn:       update.AuxiliaryTurn,
			ThreadID:            update.ThreadID,
			TurnID:              update.TurnID,
			ItemID:              update.ItemID,
			Delta:               update.Delta,
			Tool:                update.Tool,
			Command:             update.Command,
			Status:              update.Status,
			BackendErrorMessage: update.BackendErrorMessage,
		})
		return handler(ctx, update)
	}
}

func finishConversationTurn(c *conversationRun, ctx context.Context, result AgentTurnResult, turnErr error) {
	c.FinishTurn(ctx, result.ThreadID, result.TurnID, turnErr)
}

func closeConversationRun(c *conversationRun, ctx context.Context, result RunResult, runErr error) {
	c.Close(ctx, result.FinalState == FinalStateCompleted, runErr)
}
