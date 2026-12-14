package coordinator

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/genkitbackend"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	Concurrency  = 4
	StopTimeout  = 5 * time.Second
	WriteTimeout = 10 * time.Second
)

type State struct {
	Workers int
	Queued  int
	Passes  int
	Stopped bool
}

type Coordinator struct {
	deps    Deps
	service *conversations.ConversationService
	logger  *slog.Logger
	stop    chan struct{}
	mu      sync.Mutex
	stopped bool
	passes  map[string]*coordinatorPass
	queue   []string
	workers int
	held    map[string]int
	turns   map[string]*coordinatorTurn
	wg      sync.WaitGroup
}

type coordinatorPass struct {
	pending bool
}

type coordinatorTurn struct {
	id            string
	cancel        context.CancelFunc
	cancelled     bool
	budgetStopped bool
	done          chan struct{}
}

func New(deps Deps, service *conversations.ConversationService) *Coordinator {
	logger := slog.Default()
	if service != nil && service.Logger != nil {
		logger = service.Logger.With("component", "conversation.coordinator")
	}
	return &Coordinator{
		deps:    deps,
		service: service,
		logger:  logger,
		stop:    make(chan struct{}),
		passes:  map[string]*coordinatorPass{},
		held:    map[string]int{},
		turns:   map[string]*coordinatorTurn{},
	}
}

func (c *Coordinator) Available() bool {
	return c.service != nil && c.service.Config.Backend != nil
}

func (c *Coordinator) Wake(conversationID string) {
	if !c.Available() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return
	}
	if pass, ok := c.passes[conversationID]; ok {
		pass.pending = true
		return
	}
	c.passes[conversationID] = &coordinatorPass{}
	if c.workers >= Concurrency {
		c.queue = append(c.queue, conversationID)
		return
	}
	c.workers++
	c.wg.Add(1)
	go c.work(conversationID)
}

func (c *Coordinator) Cancel(conversationID string) bool {
	return c.CancelTurn(conversationID, false)
}

func (c *Coordinator) CancelTurn(conversationID string, budgetStop bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	turn, ok := c.turns[conversationID]
	if !ok {
		return false
	}
	turn.cancelled = true
	turn.budgetStopped = budgetStop
	turn.cancel()
	return true
}

func (c *Coordinator) ActiveTurnIDs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := make([]string, 0, len(c.turns))
	for id := range c.turns {
		ids = append(ids, id)
	}
	return ids
}

func (c *Coordinator) TurnDone(conversationID string) (<-chan struct{}, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	turn, ok := c.turns[conversationID]
	if !ok {
		return nil, false
	}
	return turn.done, true
}

func (c *Coordinator) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return State{
		Workers: c.workers,
		Queued:  len(c.queue),
		Passes:  len(c.passes),
		Stopped: c.stopped,
	}
}

func (c *Coordinator) cancelRecordedTurn(conversationID, targetTurnID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	turn, ok := c.turns[conversationID]
	if !ok || targetTurnID == "" || turn.id != targetTurnID {
		return false
	}
	turn.cancelled = true
	turn.cancel()
	return true
}

func (c *Coordinator) Hold(conversationID string) (func(), error) {
	c.mu.Lock()
	c.held[conversationID]++
	turn := c.turns[conversationID]
	if turn != nil {
		turn.cancelled = true
		turn.cancel()
	}
	c.mu.Unlock()
	var once sync.Once
	release := func() {
		once.Do(func() {
			c.mu.Lock()
			c.held[conversationID]--
			if c.held[conversationID] <= 0 {
				delete(c.held, conversationID)
			}
			c.mu.Unlock()
			c.Wake(conversationID)
		})
	}
	if turn == nil {
		return release, nil
	}
	select {
	case <-turn.done:
		return release, nil
	case <-time.After(StopTimeout):
		release()
		return nil, hubapi.FromFeatureError(conversations.ConversationStale("The coordinator is still finishing its answer; try again"))
	}
}

func (c *Coordinator) Stop() {
	c.mu.Lock()
	c.stopped = true
	for _, id := range c.queue {
		delete(c.passes, id)
	}
	c.queue = nil
	c.mu.Unlock()
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(StopTimeout)
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-timer.C:
	}

	c.mu.Lock()
	for _, turn := range c.turns {
		turn.cancel()
	}
	select {
	case <-c.stop:
	default:
		close(c.stop)
	}
	c.mu.Unlock()
	select {
	case <-done:
	case <-time.After(StopTimeout):
		c.logger.Warn("coordinator stop timed out waiting for turns")
	}
}

func (c *Coordinator) work(conversationID string) {
	defer c.wg.Done()
	for {
		c.loop(conversationID)
		c.mu.Lock()
		if c.stopped || len(c.queue) == 0 {
			c.workers--
			c.mu.Unlock()
			return
		}
		conversationID = c.queue[0]
		c.queue = c.queue[1:]
		c.mu.Unlock()
	}
}

func (c *Coordinator) loop(conversationID string) {
	for {
		ran, err := c.Pass(conversationID)
		if err != nil {
			c.logger.Error("coordinator pass failed", "conversation_id", conversationID, "error", err)
		}
		c.mu.Lock()
		pass := c.passes[conversationID]
		again := pass != nil && (pass.pending || (ran && err == nil)) && !c.stopped && c.held[conversationID] == 0
		if again {
			pass.pending = false
			c.mu.Unlock()
			continue
		}
		delete(c.passes, conversationID)
		c.mu.Unlock()
		return
	}
}

func (c *Coordinator) Pass(conversationID string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), WriteTimeout)
	defer cancel()
	record, err := c.ReadConversation(ctx, conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !Handles(record) {
		return false, nil
	}
	pending, err := c.recordDeps().PendingMessages(ctx, conversationID)
	if err != nil {
		return false, err
	}
	if len(pending) == 0 {
		return false, nil
	}
	return c.RunTurn(conversationID)
}

func (c *Coordinator) ReadConversation(ctx context.Context, id string) (conversations.ConversationRecord, error) {
	return c.service.ReadPublicationConversation(ctx, id)
}

func (c *Coordinator) Messages(ctx context.Context, filter conversationstore.MessageFilter) ([]conversations.ConversationMessageRecord, error) {
	return c.recordDeps().ReadMessages(ctx, filter)
}

func (c *Coordinator) DeliverCoordinatorCommands(ctx context.Context, id string) error {
	return c.recordDeps().DeliverCommands(ctx, id)
}

func (c *Coordinator) Write(ctx context.Context, conversationID string, fn func(ctx context.Context, tx tenantstore.Writer, record *conversations.ConversationRecord, now time.Time) error, preparations ...func(context.Context, *conversations.ConversationPublicationPlan) error) error {
	return (TurnWriteDeps{Service: c.service, Now: c.deps.Now, WriteTenant: c.deps.WriteTenant}).Write(ctx, conversationID, fn, preparations...)
}

func (c *Coordinator) authorizeRecord(ctx context.Context, scope hubscope.NativeScope, record conversations.ConversationRecord, write bool) error {
	return c.recordDeps().AuthorizeRecord(ctx, scope, record, write)
}

func (c *Coordinator) attachmentContent(ctx context.Context, id string) ([]byte, error) {
	return c.recordDeps().AttachmentContent(ctx, id)
}

func (c *Coordinator) recordDeps() RecordDeps {
	return RecordDeps{
		Service:     c.service,
		ReadTenant:  c.deps.ReadTenant,
		WriteTenant: c.deps.WriteTenant,
		ReadObject:  c.deps.ReadObject,
		Authorize:   c.deps.Authorize,
		Now:         c.deps.Now,
		Cancel:      c.cancelRecordedTurn,
	}
}

func (c *Coordinator) appendPreparedMessage(ctx context.Context, conversationID string, message conversations.ConversationMessageRecord) error {
	return c.Write(ctx, conversationID, func(ctx context.Context, tx tenantstore.Writer, record *conversations.ConversationRecord, now time.Time) error {
		return AppendMessage(ctx, tx, record, &message, now)
	}, func(ctx context.Context, p *conversations.ConversationPublicationPlan) error {
		return p.AppendMessage(ctx, &message)
	})
}

func (c *Coordinator) callBackend(ctx context.Context, backend runner.AgentBackend, request runner.AgentTurnRequest, state *turnState) (runner.AgentTurnResult, error) {
	return CallBackend(ctx, backend, request, c.stop, state.output.HandleUpdate, func() ([]runner.AgentTool, runner.AgentToolHandler) {
		toolset := &Toolset{coordinator: c, state: state}
		return toolset.tools(), toolset.Handle
	})
}

type turnState struct {
	output         TurnOutput
	coordinator    *Coordinator
	conversationID string
	organizationID tracker.OrganizationID
	projectID      tracker.ProjectID
	users          []conversations.ConversationMessageRecord
	preferences    conversation.Preferences
	modelChoice    bool
	budgetStopped  bool
}

func (s *turnState) finish(ctx context.Context, outcome conversation.Delivery, runErr error, usage *conversations.ConversationUsage) error {
	deps := TurnFinishDeps{
		PrepareContents: s.coordinator.service.PrepareConversationContents,
		PrepareUsage:    s.coordinator.deps.PrepareUsage,
		Write:           s.coordinator.Write,
	}
	return s.output.Finish(ctx, deps, s.users, s.budgetStopped, outcome, runErr, usage)
}

func (c *Coordinator) RunTurn(conversationID string) (bool, error) {
	c.mu.Lock()
	if c.stopped || c.held[conversationID] > 0 {
		c.mu.Unlock()
		return false, nil
	}
	turnCtx, cancelTurn := context.WithCancel(context.Background())
	turn := &coordinatorTurn{cancel: cancelTurn, done: make(chan struct{})}
	c.turns[conversationID] = turn
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.turns, conversationID)
		c.mu.Unlock()
		cancelTurn()
		close(turn.done)
	}()

	turnCtx, err := c.service.PrepareConversationContents(turnCtx, conversationID, conversations.ConversationMessageRecord{})
	if err != nil {
		return false, fmt.Errorf("prepare coordinator assistant: %w", err)
	}
	start := TurnStartDeps{Write: c.Write, Records: c.recordDeps(), Admission: c.deps.Admission}
	started, err := start.Start(turnCtx, conversationID, func(id string) {
		c.mu.Lock()
		turn.id = id
		c.mu.Unlock()
	})
	if errors.Is(err, ErrNothingPending) || errors.Is(err, ErrLinked) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("start coordinator turn: %w", err)
	}

	state := &turnState{
		coordinator:    c,
		conversationID: conversationID,
		organizationID: started.OrganizationID,
		projectID:      started.ProjectID,
		users:          started.Users,
		preferences:    started.Preferences,
		modelChoice:    started.ModelChoice,
	}
	refusal := started.Refusal
	if refusal != nil {
		started.Assistant.Text = refusal.Error()
	}
	state.output.Initialize(conversationID, started.ThreadID, started.Assistant, TurnEventDeps{
		Write:           c.Write,
		PrepareContents: c.service.PrepareConversationContents,
		Logger:          c.logger,
	})
	if refusal != nil {
		ctx, cancel := context.WithTimeout(context.Background(), WriteTimeout)
		defer cancel()
		return true, state.finish(ctx, conversation.DeliveryFailed, refusal, nil)
	}

	tools := &Toolset{coordinator: c, state: state}
	promptDeps := TurnPromptDeps{
		Hosted:            c.deps.Hosted != nil && c.deps.Hosted(),
		AttachmentContent: c.attachmentContent,
		ReadConversation:  c.service.ReadPublicationConversation,
		ActionContext:     tools.ActionContext,
		Operator:          c.deps.Operator,
		AuthorizeRecord:   c.authorizeRecord,
		RestrictAudience:  tools.restrictReadAudience,
		WorkflowEvidence:  tools.workflowEvidence,
		IssueContext:      tools.issueContext,
	}
	prompt, runErr := promptDeps.Assemble(turnCtx, conversationID, started.Transcript, state.users)
	hasLuna := c.deps.Admission.HasLuna != nil && c.deps.Admission.HasLuna()
	request, backend, runErr := TurnRequest(c.service.Config, hasLuna, state.modelChoice, state.preferences, started.ThreadID, prompt, runErr)
	_, genkit := backend.(*genkitbackend.Backend)
	state.output.ConfigureModel(request.Model, runner.NewTokenUsageNormalizer(request.Resume.ThreadID != "" && !genkit))
	var result runner.AgentTurnResult
	if runErr == nil {
		stopFlusher := startOutputFlusher(turnCtx, state.output.Flush)
		result, runErr = c.callBackend(turnCtx, backend, request, state)
		stopFlusher()
	}
	writeCtx, cancelWrite := context.WithTimeout(context.Background(), WriteTimeout)
	defer cancelWrite()
	state.output.Flush(writeCtx)
	if result.ThreadID != "" {
		state.output.ObserveThread(writeCtx, result.ThreadID)
	}

	c.mu.Lock()
	cancelled := turn.cancelled
	state.budgetStopped = turn.budgetStopped
	c.mu.Unlock()
	if runErr == nil {
		runErr = turnCtx.Err()
	}
	outcome := Outcome(runErr, cancelled)
	var usage *conversations.ConversationUsage
	assistant, model, tokens := state.output.Summary()
	if tokens.InputTokens > 0 || tokens.OutputTokens > 0 {
		provider := "codex"
		if genkit {
			provider = "openai"
		}
		usage = &conversations.ConversationUsage{OrganizationID: state.organizationID, ProjectID: state.projectID, ConversationID: conversationID, TurnID: assistant.ID, Provider: provider, Model: model, Tokens: tokens, Outcome: outcome, OccurredAt: assistant.CreatedAt}
	}
	var durableUsage *conversations.ConversationUsage
	sink := c.service.Config.UsageSink
	durableSink := sink != nil && c.deps.IsDurableUsageSink != nil && c.deps.IsDurableUsageSink(sink)
	if durableSink {
		durableUsage = usage
	}
	if err := state.finish(writeCtx, outcome, runErr, durableUsage); err != nil {
		return true, fmt.Errorf("finish coordinator turn: %w", err)
	}
	if c.deps.StopMonthlyBudgetTurns != nil {
		c.deps.StopMonthlyBudgetTurns(writeCtx, state.organizationID)
	}
	if sink != nil && !durableSink && usage != nil {
		if err := sink.RecordConversationUsage(writeCtx, *usage); err != nil {
			c.logger.Warn("coordinator usage report failed", "conversation_id", conversationID, "error", err)
		}
	}

	if runErr != nil && outcome == conversation.DeliveryFailed {
		c.logger.Warn("coordinator turn failed", "conversation_id", conversationID, "error", runErr)
	}
	return true, nil
}

func startOutputFlusher(ctx context.Context, flush func(context.Context)) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(DeltaFlushInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				flush(ctx)
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}
