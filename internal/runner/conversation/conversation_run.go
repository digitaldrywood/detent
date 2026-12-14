package conversation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

// conversationSummaryLimit bounds the summary of a tool item; the hub caps
// summaries at 4000 bytes.
const conversationSummaryLimit = 2000

// conversationCloseTimeout bounds the final flush and unbind of a run.
const conversationCloseTimeout = 15 * time.Second

type UpdateType string

const (
	UpdateMessageDelta  UpdateType = "agent_message_delta"
	UpdateTurnStarted   UpdateType = "turn_started"
	UpdateTurnCompleted UpdateType = "turn_completed"
	UpdateToolStarted   UpdateType = "tool_started"
	UpdateToolCompleted UpdateType = "tool_completed"
)

type Update struct {
	Type                UpdateType
	AuxiliaryTurn       bool
	ThreadID            string
	TurnID              string
	ItemID              string
	Delta               string
	Tool                string
	Command             string
	Status              string
	BackendErrorMessage string
}

type TurnRequest[A any] struct {
	Prompt              string
	Model               string
	ReasoningEffort     string
	ReadOnly            bool
	ResumeThreadID      string
	ResumeSessionID     string
	Attachments         []A
	ConversationControl *AgentConversationControl[A]
}

type BindParams[A any] struct {
	Execution         any
	Backend           any
	ResumeThreadID    string
	Issue             connector.Issue
	WorkAttemptID     int64
	Logger            *slog.Logger
	LogWorkerEvent    func(level slog.Level, issue connector.Issue, event string, attrs ...any)
	FormatAttachments func([]A) string
	IsCooperativeStop func(error) bool
}

// Run is a run's binding to its issue conversation. A nil
// receiver is safe everywhere so the turn path needs no session checks.
type Run[A any] struct {
	session           ConversationSession[A]
	logger            *slog.Logger
	issue             connector.Issue
	formatAttachments func([]A) string
	isCooperativeStop func(error) bool

	mu               sync.Mutex
	pendingDelivered bool
	// promptIDs maps, per provider request of the current turn, each prompt
	// id the runner generated to the id the provider asked with.
	promptIDs     map[string]map[string]string
	threadID      string
	turnID        string
	turnCompleted bool
}

type runContextKey[A any] struct{}

func NewRun[A any](session ConversationSession[A], logger *slog.Logger, issue connector.Issue, formatAttachments func([]A) string, isCooperativeStop func(error) bool) *Run[A] {
	return &Run[A]{
		session:           session,
		logger:            logger,
		issue:             issue,
		formatAttachments: formatAttachments,
		isCooperativeStop: isCooperativeStop,
	}
}

func Bind[A any](ctx context.Context, params BindParams[A]) (*Run[A], error) {
	execution, ok := params.Execution.(ConversationExecution[A])
	if !ok {
		return nil, ErrNoConversation
	}
	live, ok := params.Backend.(AgentLiveBackend)
	if !ok || !live.SupportsLiveControl() {
		return nil, ErrNoConversation
	}
	session, err := execution.BindConversation(ctx, ConversationCapabilities{Steer: true, Interrupt: true, Answer: true, Continue: true}, params.ResumeThreadID)
	if err != nil {
		if !errors.Is(err, ErrNoConversation) {
			return nil, fmt.Errorf("bind conversation: %w", err)
		}
		if params.LogWorkerEvent != nil {
			params.LogWorkerEvent(slog.LevelDebug, params.Issue, "worker_conversation_bind_skipped", telemetry.WorkAttemptIDKey, params.WorkAttemptID, "error", errorString(err))
		}
		return nil, ErrNoConversation
	}
	if session == nil {
		return nil, ErrNoConversation
	}
	if params.LogWorkerEvent != nil {
		params.LogWorkerEvent(slog.LevelDebug, params.Issue, "worker_conversation_bound", telemetry.WorkAttemptIDKey, params.WorkAttemptID, "conversation_id", session.ConversationID(), "thread_id", session.ResumeThreadID(), "resume", session.ResumeMode(), "thread_origin", conversationThreadOrigin(session))
	}
	return &Run[A]{
		session:           session,
		logger:            params.Logger,
		issue:             params.Issue,
		formatAttachments: params.FormatAttachments,
		isCooperativeStop: params.IsCooperativeStop,
	}, nil
}

// conversationThreadOrigin reports the kind of turn the bound thread belongs
// to when the session exposes it. The hub decides what a bind resumes;
// the origin is recorded on the run so a thread of
// another kind is visible in the log rather than only in the answer the model
// gives.
func conversationThreadOrigin[A any](session ConversationSession[A]) string {
	origin, ok := session.(interface{ ThreadOrigin() string })
	if !ok {
		return ""
	}
	return origin.ThreadOrigin()
}

func (c *Run[A]) Session() ConversationSession[A] {
	if c == nil {
		return nil
	}
	return c.session
}

// Attach stores the run on the context so turns started under it find it.
func (c *Run[A]) Attach(ctx context.Context) context.Context {
	if c == nil {
		return ctx
	}
	return context.WithValue(ctx, runContextKey[A]{}, c)
}

func FromContext[A any](ctx context.Context) *Run[A] {
	if ctx == nil {
		return nil
	}
	run, ok := ctx.Value(runContextKey[A]{}).(*Run[A])
	if !ok {
		return nil
	}
	return run
}

// PrepareTurn wires the conversation into a turn request: the control
// object, the conversation's thread when the run has no resume state, and
// the queued user messages until a turn has delivered them. Instructions come
// first: the conversation's data blocks are appended after the built prompt.
func (c *Run[A]) PrepareTurn(request TurnRequest[A]) TurnRequest[A] {
	if c == nil {
		return request
	}
	c.mu.Lock()
	c.threadID, c.turnID, c.turnCompleted = "", "", false
	c.promptIDs = nil
	pendingDelivered := c.pendingDelivered
	c.mu.Unlock()
	request.ConversationControl = c.session.Control(ConversationTurnHooks{InputRequested: c.inputRequested})
	if request.ConversationControl != nil {
		request.ConversationControl.TranslateAnswers = c.translateAnswers
	}
	request = ApplyPreferences(request, c.session.Preferences())
	if request.ResumeThreadID == "" && request.ResumeSessionID == "" {
		request.ResumeThreadID = c.session.ResumeThreadID()
	}
	if pendingDelivered {
		return request
	}
	if text, _ := c.session.PendingPrompt(); strings.TrimSpace(text) != "" {
		request.Prompt = conversation.AppendData(request.Prompt, text)
	}
	// Files attached to those queued messages ride the same turn: images as
	// provider image input, text files as a data block after the prompt.
	if attachments := c.session.PendingAttachments(); len(attachments) > 0 {
		request.Attachments = append(request.Attachments, attachments...)
		if c.formatAttachments != nil {
			request.Prompt = conversation.AppendData(request.Prompt, c.formatAttachments(attachments))
		}
	}
	return request
}

func (c *Run[A]) Observe(ctx context.Context, update Update) {
	if c == nil || update.AuxiliaryTurn {
		return
	}
	switch update.Type {
	case UpdateTurnStarted:
		c.mu.Lock()
		c.threadID, c.turnID, c.turnCompleted = update.ThreadID, update.TurnID, false
		deliver := !c.pendingDelivered
		c.pendingDelivered = true
		c.mu.Unlock()
		events := []ConversationTurnEvent{{Type: ConversationEventTurnStarted, ThreadID: update.ThreadID, TurnID: update.TurnID}}
		if deliver {
			_, keys := c.session.PendingPrompt()
			for _, key := range keys {
				events = append(events, ConversationTurnEvent{Type: ConversationEventControlResult, Key: key, Status: ConversationControlDelivered})
			}
		}
		c.report(ctx, events...)
	case UpdateMessageDelta:
		if update.ItemID == "" || update.Delta == "" {
			return
		}
		c.report(ctx, ConversationTurnEvent{Type: ConversationEventDelta, ThreadID: update.ThreadID, TurnID: update.TurnID, ProviderItemID: update.ItemID, Text: update.Delta})
	case UpdateToolStarted, UpdateToolCompleted:
		c.report(ctx, ConversationTurnEvent{Type: ConversationEventItem, ThreadID: update.ThreadID, TurnID: update.TurnID, ProviderItemID: update.ItemID, Kind: ConversationItemTool, Summary: ItemSummary(update)})
	case UpdateTurnCompleted:
		c.mu.Lock()
		turnID := c.turnID
		if update.TurnID != "" {
			turnID = update.TurnID
		}
		already := c.turnCompleted || turnID == ""
		c.turnCompleted = true
		c.mu.Unlock()
		if already {
			return
		}
		status := ConversationTurnCompleted
		switch strings.ToLower(update.Status) {
		case "", "completed":
		case "interrupted", "cancelled", "canceled":
			status = ConversationTurnInterrupted
		default:
			status = ConversationTurnFailed
		}
		c.report(ctx, ConversationTurnEvent{Type: ConversationEventTurnCompleted, ThreadID: update.ThreadID, TurnID: turnID, Status: status, Error: strings.TrimSpace(update.BackendErrorMessage)})
	}
}

// inputRequested publishes a provider question to the conversation.
func (c *Run[A]) inputRequested(request AgentInputRequest) error {
	prompts, generated := conversation.ProviderPrompts(request.Questions)
	if len(generated) > 0 {
		c.mu.Lock()
		if c.promptIDs == nil {
			c.promptIDs = make(map[string]map[string]string)
		}
		c.promptIDs[request.ID] = generated
		c.mu.Unlock()
	}
	event := ConversationTurnEvent{Type: ConversationEventQuestionOpened, RequestID: request.ID, ThreadID: request.ThreadID, TurnID: request.TurnID, Prompts: prompts}
	return c.session.Report(context.Background(), []ConversationTurnEvent{event})
}

// translateAnswers rewrites the prompt ids of an answer the runner generated
// back to the ids the provider asked with, so the provider can match them.
func (c *Run[A]) translateAnswers(requestID string, answers map[string][]string) map[string][]string {
	c.mu.Lock()
	generated := c.promptIDs[requestID]
	c.mu.Unlock()
	if len(generated) == 0 {
		return answers
	}
	translated := make(map[string][]string, len(answers))
	for id, values := range answers {
		if original, ok := generated[id]; ok {
			id = original
		}
		translated[id] = values
	}
	return translated
}

// FinishTurn reports the turn's end when the provider did not, and releases
// controls still queued for it.
func (c *Run[A]) FinishTurn(ctx context.Context, threadID, turnID string, turnErr error) {
	if c == nil {
		return
	}
	c.mu.Lock()
	activeTurnID := c.turnID
	if activeTurnID == "" {
		activeTurnID = turnID
	}
	completed := c.turnCompleted
	c.turnCompleted = true
	c.mu.Unlock()
	if !completed && activeTurnID != "" {
		c.report(ctx, ConversationTurnEvent{Type: ConversationEventTurnCompleted, ThreadID: threadID, TurnID: activeTurnID, Status: TurnStatus(ctx, turnErr, c.isCooperativeStop), Error: errorString(turnErr)})
	}
	c.session.FinishTurn()
}

// Close unbinds the run with its outcome.
func (c *Run[A]) Close(ctx context.Context, completed bool, runErr error) {
	if c == nil {
		return
	}
	outcome := Outcome(ctx, completed, runErr, c.session.LastTurnStatus(), c.isCooperativeStop)
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), conversationCloseTimeout)
	defer cancel()
	if err := c.session.Close(closeCtx, outcome, runErr); err != nil && c.logger != nil {
		c.logger.Warn("conversation unbind failed", "issue_id", c.issue.ID, "conversation_id", c.session.ConversationID(), "outcome", outcome, "error", err)
	}
}

func (c *Run[A]) report(ctx context.Context, events ...ConversationTurnEvent) {
	if err := c.session.Report(ctx, events); err != nil && c.logger != nil {
		c.logger.Warn("conversation turn events not queued", "issue_id", c.issue.ID, "conversation_id", c.session.ConversationID(), "error", err)
	}
}

// Outcome maps the run result onto the unbind outcome. A turn the
// provider reported as interrupted or failed keeps that outcome even when the
// backend then returned without an error.
func Outcome(ctx context.Context, completed bool, runErr error, lastTurnStatus string, isCooperativeStop func(error) bool) string {
	cooperativeStop := isCooperativeStop != nil && isCooperativeStop(runErr)
	switch {
	case ctx != nil && ctx.Err() != nil:
		return ConversationOutcomeInterrupted
	case errors.Is(runErr, context.Canceled) || cooperativeStop:
		return ConversationOutcomeCancelled
	case runErr != nil || !completed:
		return ConversationOutcomeFailed
	}
	switch strings.ToLower(strings.TrimSpace(lastTurnStatus)) {
	case ConversationTurnInterrupted:
		return ConversationOutcomeInterrupted
	case ConversationTurnFailed:
		return ConversationOutcomeFailed
	default:
		return ConversationOutcomeSucceeded
	}
}

// TurnStatus maps a turn error onto the turn_completed status.
func TurnStatus(ctx context.Context, turnErr error, isCooperativeStop func(error) bool) string {
	cooperativeStop := isCooperativeStop != nil && isCooperativeStop(turnErr)
	switch {
	case turnErr == nil:
		return ConversationTurnCompleted
	case ctx != nil && ctx.Err() != nil, errors.Is(turnErr, context.Canceled), cooperativeStop:
		return ConversationTurnInterrupted
	default:
		return ConversationTurnFailed
	}
}

// ItemSummary renders a bounded, single-line summary of a tool
// update for the conversation timeline.
func ItemSummary(update Update) string {
	tool := strings.TrimSpace(update.Tool)
	if tool == "" {
		tool = "tool"
	}
	detail := strings.TrimSpace(update.Command)
	if detail == "" {
		detail = strings.TrimSpace(update.Delta)
	}
	summary := tool
	if update.Type == UpdateToolCompleted {
		status := strings.TrimSpace(update.Status)
		if status == "" {
			status = "completed"
		}
		summary += " " + status
	}
	if detail != "" {
		if line, _, found := strings.Cut(detail, "\n"); found {
			detail = line + " …"
		}
		summary += ": " + detail
	}
	return conversation.TruncateBytes(summary, conversationSummaryLimit)
}

// ApplyPreferences applies the conversation's turn preferences
// to the request the run built. An explicit model or effort replaces the
// run's own selection; "auto" leaves it alone. Access only ever tightens:
// read_only forbids writes, and full never re-enables what the run already
// forbade, because a routine run is read-only by its mode.
func ApplyPreferences[A any](request TurnRequest[A], preferences ConversationPreferences) TurnRequest[A] {
	if model := preferences.ModelValue(); model != "" {
		request.Model = model
	}
	if effort := preferences.EffortValue(); effort != "" {
		request.ReasoningEffort = effort
	}
	if preferences.ReadOnly() {
		request.ReadOnly = true
	}
	return request
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return strings.TrimSpace(err.Error())
}
