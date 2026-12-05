package runprogress

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/activity"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runtimeoutput"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

const recentActivityLimit = 5

const (
	EventProcessStarted  = "process_started"
	EventMessageDelta    = "agent_message_delta"
	EventTokenUsage      = "token_usage"
	EventRateLimits      = "rate_limits"
	EventTurnStarted     = "turn_started"
	EventTurnCompleted   = "turn_completed"
	EventModelUpdated    = "model_updated"
	EventRuntimeIdentity = "runtime_identity"
	EventToolStarted     = "tool_started"
	EventToolOutput      = "tool_output"
	EventToolCompleted   = "tool_completed"
	EventMCPElicitation  = "mcp_elicitation"
	EventResourceUsage   = "resource_usage"
)

type TokenUsage struct {
	InputTokens  int64
	OutputTokens int64
	TotalTokens  int64
}

type Update struct {
	Type                string
	Method              string
	ThreadID            string
	TurnID              string
	AuxiliaryTurn       bool
	ItemID              string
	ProcessIdentity     string
	WorkerProcess       procgroup.Identity
	RSSBytes            uint64
	RSSCeilingBytes     uint64
	Delta               string
	Tool                string
	Command             string
	Status              string
	ExitCode            *int
	BackendErrorMessage string
	BackendErrorBody    string
	Model               string
	Tokens              TokenUsage
	RateLimits          *telemetry.RateLimits
}

type Tracker struct {
	ProviderThreadID      string
	SessionID             string
	ProcessIdentity       string
	WorkerProcess         procgroup.Identity
	RSSBytes              uint64
	RSSCeilingBytes       uint64
	RSSObservedAt         time.Time
	LastEventAt           time.Time
	LastEvent             string
	LastCommand           string
	LastMessage           string
	LastMessageTruncation *runtimeoutput.Truncation

	turnIDs                   map[string]struct{}
	messages                  map[string]*runtimeoutput.Buffer
	messageOrder              []string
	outputPolicy              runtimeoutput.Policy
	output                    *runtimeoutput.Buffer
	recentEvents              []telemetry.ActivityEvent
	toolInvocations           map[string]deliverableToolInvocation
	toolOutputTails           map[string]string
	deliverableFailures       map[string]error
	deliverableSuccesses      map[string]bool
	successfulPushes          int
	deliverableRecoveryBranch string
	turnOffset                int
}

func NewTracker(outputPolicy runtimeoutput.Policy, deliverableRecoveryBranch string, turnOffset int) *Tracker {
	return &Tracker{
		turnIDs:                   map[string]struct{}{},
		messages:                  map[string]*runtimeoutput.Buffer{},
		outputPolicy:              outputPolicy,
		output:                    runtimeoutput.NewBuffer(outputPolicy),
		toolInvocations:           map[string]deliverableToolInvocation{},
		toolOutputTails:           map[string]string{},
		deliverableFailures:       map[string]error{},
		deliverableSuccesses:      map[string]bool{},
		deliverableRecoveryBranch: strings.TrimSpace(deliverableRecoveryBranch),
		turnOffset:                max(turnOffset, 0),
	}
}

func (p *Tracker) ensureMaps() {
	if p.turnIDs == nil {
		p.turnIDs = map[string]struct{}{}
	}
	if p.messages == nil {
		p.messages = map[string]*runtimeoutput.Buffer{}
	}
	if p.toolInvocations == nil {
		p.toolInvocations = map[string]deliverableToolInvocation{}
	}
	if p.toolOutputTails == nil {
		p.toolOutputTails = map[string]string{}
	}
	if p.deliverableFailures == nil {
		p.deliverableFailures = map[string]error{}
	}
	if p.deliverableSuccesses == nil {
		p.deliverableSuccesses = map[string]bool{}
	}
}

func (p *Tracker) Apply(update Update, eventAt time.Time) {
	p.ensureMaps()
	if update.ProcessIdentity != "" {
		p.ProcessIdentity = update.ProcessIdentity
	}
	if update.WorkerProcess.PID > 0 && !update.WorkerProcess.StartedAt.IsZero() {
		p.WorkerProcess = update.WorkerProcess
	}
	if update.Type == EventResourceUsage {
		p.RSSBytes = update.RSSBytes
		p.RSSCeilingBytes = update.RSSCeilingBytes
		p.RSSObservedAt = eventAt.UTC()
		return
	}
	if !update.AuxiliaryTurn && update.ThreadID != "" {
		p.ProviderThreadID = update.ThreadID
	}
	if update.TurnID != "" && !update.AuxiliaryTurn {
		p.turnIDs[update.TurnID] = struct{}{}
		if update.ThreadID != "" {
			p.SessionID = update.ThreadID + "-" + update.TurnID
		}
	}
	if update.Type != "" {
		p.LastEvent = update.Type
	} else {
		p.LastEvent = update.Method
	}
	p.LastEventAt = eventAt.UTC()

	eventMessage := ""
	eventTruncation := (*runtimeoutput.Truncation)(nil)
	switch update.Type {
	case EventMessageDelta:
		key := update.ItemID
		if key == "" {
			key = update.TurnID
		}
		message, ok := p.messages[key]
		if !ok {
			p.messageOrder = append(p.messageOrder, key)
			message = runtimeoutput.NewBuffer(p.outputPolicy)
			p.messages[key] = message
		}
		message.Append(update.Delta)
		if p.output != nil {
			p.output.Append(update.Delta)
		}
		text := message.Text()
		p.LastMessage = strings.TrimSpace(text.Value)
		p.LastMessageTruncation = runtimeoutput.CloneTruncation(text.Truncation)
		eventMessage = p.LastMessage
		eventTruncation = runtimeoutput.CloneTruncation(text.Truncation)
	case EventTurnStarted:
		if !update.AuxiliaryTurn {
			clear(p.toolOutputTails)
		}
		p.LastMessageTruncation = nil
		p.LastMessage = "turn started"
		eventMessage = p.LastMessage
	case EventTurnCompleted:
		if !update.AuxiliaryTurn {
			clear(p.toolOutputTails)
		}
		p.LastMessageTruncation = nil
		status := update.Status
		if status == "" {
			status = "completed"
		}
		p.LastMessage = "turn " + status
		eventMessage = p.LastMessage
	case EventTokenUsage:
		eventMessage = tokenUsageActivityMessage(update.Tokens)
	case EventRateLimits:
		eventMessage = rateLimitsActivityMessage(update.RateLimits)
	case EventProcessStarted:
		if p.ProcessIdentity != "" {
			eventMessage = "process " + p.ProcessIdentity + " started"
		} else {
			eventMessage = "process started"
		}
	case EventModelUpdated:
		eventMessage = modelUpdatedActivityMessage(update.Model)
	case EventRuntimeIdentity:
		eventMessage = "agent route selected"
	case EventToolStarted:
		if command := strings.TrimSpace(update.Command); command != "" {
			p.LastCommand = runtimeoutput.Truncate(command, 2048).Value
		}
		p.recordDeliverableToolStart(update)
	case EventToolOutput:
		p.recordDeliverableToolOutput(update)
		eventMessage, eventTruncation = p.recordValidationToolOutput(update)
	case EventToolCompleted:
		p.recordDeliverableToolCompletion(update)
		delete(p.toolOutputTails, deliverableToolKey(update))
	case EventMCPElicitation:
		p.recordDeliverableApprovalDecline(update)
		eventMessage = update.Delta
	}

	p.addRecentEvent(telemetry.ActivityEvent{
		At:         p.LastEventAt,
		Event:      p.LastEvent,
		Message:    eventMessage,
		Truncation: eventTruncation,
	})
}

func (p *Tracker) recordValidationToolOutput(update Update) (string, *runtimeoutput.Truncation) {
	key := deliverableToolKey(update)
	output := p.toolOutputTails[key] + update.Delta
	tail := output[strings.LastIndex(output, "\n")+1:]
	p.toolOutputTails[key] = strings.Clone(tail[max(0, len(tail)-2048):])
	message := activity.ValidationMessage(output)
	if message == "" {
		return "", nil
	}
	text := runtimeoutput.Truncate(message, 2048)
	p.LastMessage = strings.Clone(text.Value)
	p.LastMessageTruncation = runtimeoutput.CloneTruncation(text.Truncation)
	return p.LastMessage, runtimeoutput.CloneTruncation(text.Truncation)
}

func (p *Tracker) recordDeliverableApprovalDecline(update Update) {
	if !strings.EqualFold(strings.TrimSpace(update.Status), "decline") {
		return
	}
	key := deliverableToolKey(update)
	invocation, ok := p.toolInvocations[key]
	if !ok {
		invocation = newDeliverableToolInvocation(update.Tool, update.Delta, p.deliverableRecoveryBranch)
	}
	if invocation.class != "pull_request" {
		return
	}
	invocation.approvalDenied = infrastructureApprovalDecline(update.Delta)
	invocation.output = appendDeliverableDetail(invocation.output, update.Delta)
	p.toolInvocations[key] = invocation
	p.deliverableFailures[invocation.class] = &DeliverableCommandError{
		OperationClass: invocation.class,
		Operation:      deliverableInvocationOperation(invocation),
		Arguments:      deliverableInvocationArguments(invocation),
		ItemID:         strings.TrimSpace(update.ItemID),
		Command:        strings.TrimSpace(invocation.command),
		Status:         strings.TrimSpace(update.Status),
		Message:        TruncateDeliverableDetail(MeaningfulDeliverableDetail(update.Delta)),
		ApprovalDenied: invocation.approvalDenied,
	}
}

func (p *Tracker) recordDeliverableToolOutput(update Update) {
	key := deliverableToolKey(update)
	invocation, ok := p.toolInvocations[key]
	if !ok {
		return
	}
	invocation.output = appendDeliverableDetail(invocation.output, update.Delta)
	p.toolInvocations[key] = invocation
}

func (p *Tracker) recordDeliverableToolStart(update Update) {
	command := strings.TrimSpace(update.Command)
	if command == "" {
		command = update.Delta
	}
	invocation := newDeliverableToolInvocation(update.Tool, command, p.deliverableRecoveryBranch)
	if invocation.class == "" {
		return
	}
	p.toolInvocations[deliverableToolKey(update)] = invocation
}

func (p *Tracker) recordDeliverableToolCompletion(update Update) {
	key := deliverableToolKey(update)
	invocation, ok := p.toolInvocations[key]
	if !ok {
		command := strings.TrimSpace(update.Command)
		if command == "" {
			command = update.Delta
		}
		invocation = newDeliverableToolInvocation(update.Tool, command, p.deliverableRecoveryBranch)
	}
	if invocation.class == "" {
		return
	}
	delete(p.toolInvocations, key)
	if deliverableToolStatusSucceeded(update.Status) {
		switch invocation.class {
		case "push":
			delete(p.deliverableFailures, "push")
			p.deliverableSuccesses["push"] = true
			p.deliverableSuccesses["forge_write"] = true
			if gitPushChanged(update, invocation.command, invocation.output) {
				p.successfulPushes++
			}
		case "pull_request":
			delete(p.deliverableFailures, "pull_request")
			p.deliverableSuccesses["pull_request"] = true
			p.deliverableSuccesses["forge_write"] = true
		case "pull_request_lookup":
			if PullRequestLookupAdopts(update, p.deliverableRecoveryBranch) {
				delete(p.deliverableFailures, "pull_request")
				p.deliverableSuccesses["pull_request"] = true
			}
		}
		return
	}
	if !deliverableToolStatusFailed(update.Status) {
		return
	}
	failureClass := invocation.class
	if invocation.class == "pull_request_lookup" {
		failureClass = "pull_request"
	}
	delete(p.deliverableSuccesses, failureClass)
	message := MeaningfulDeliverableDetail(invocation.output)
	if message == "" {
		message = MeaningfulDeliverableDetail(update.BackendErrorMessage)
	}
	body := MeaningfulDeliverableDetail(update.BackendErrorBody)
	if message == "" && strings.TrimSpace(update.Delta) != strings.TrimSpace(invocation.command) {
		message = MeaningfulDeliverableDetail(update.Delta)
	}
	if body == "" && strings.TrimSpace(update.Delta) != strings.TrimSpace(invocation.command) && strings.HasPrefix(strings.TrimSpace(update.Delta), "{") {
		body = MeaningfulDeliverableDetail(update.Delta)
	}
	p.deliverableFailures[failureClass] = &DeliverableCommandError{
		OperationClass: failureClass,
		Operation:      deliverableInvocationOperation(invocation),
		Arguments:      deliverableInvocationArguments(invocation),
		ItemID:         strings.TrimSpace(update.ItemID),
		Command:        strings.TrimSpace(invocation.command),
		Status:         strings.TrimSpace(update.Status),
		ExitCode:       cloneIntPointer(update.ExitCode),
		Message:        TruncateDeliverableDetail(message),
		Body:           TruncateDeliverableDetail(body),
		ApprovalDenied: invocation.approvalDenied,
	}
}

func (p *Tracker) PullRequestUpdated() bool {
	return p.deliverableSuccesses["pull_request"]
}

func (p *Tracker) DeliverableFailure(itemID string, class string) *DeliverableCommandError {
	var deliverableErr *DeliverableCommandError
	if !errors.As(p.deliverableFailures[strings.TrimSpace(class)], &deliverableErr) || deliverableErr == nil || strings.TrimSpace(deliverableErr.ItemID) != strings.TrimSpace(itemID) {
		return nil
	}
	return deliverableErr
}

func (p *Tracker) PullRequestHeadPushed() bool {
	return p.successfulPushes > 0
}

func (p *Tracker) ForgeWriteCompleted() bool {
	return p.deliverableSuccesses["forge_write"]
}

func (p *Tracker) DeliverableError() error {
	errs := make([]error, 0, len(p.deliverableFailures))
	for _, class := range []string{"pull_request", "push"} {
		if err := p.deliverableFailures[class]; err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 && p.deliverableRecoveryBranch != "" && !p.deliverableSuccesses["pull_request"] {
		errs = append(errs, &DeliverableCommandError{
			OperationClass: "pull_request",
			Operation:      "pull request recovery",
			Arguments:      `{"head":` + strconv.Quote(p.deliverableRecoveryBranch) + `}`,
			Status:         "failed",
			Message:        "recovery turn completed without creating or adopting a pull request",
		})
	}
	return errors.Join(errs...)
}

func (p *Tracker) TurnCount() int {
	return p.turnOffset + len(p.turnIDs)
}

func (p *Tracker) addRecentEvent(event telemetry.ActivityEvent) {
	if event.Event == "" && event.Message == "" {
		return
	}
	p.recentEvents = append(p.recentEvents, event)
	if len(p.recentEvents) > recentActivityLimit {
		p.recentEvents = p.recentEvents[len(p.recentEvents)-recentActivityLimit:]
	}
}

func (p *Tracker) RecentActivity() []telemetry.ActivityEvent {
	if len(p.recentEvents) == 0 {
		return nil
	}
	out := make([]telemetry.ActivityEvent, len(p.recentEvents))
	copy(out, p.recentEvents)
	for index := range out {
		out[index].Truncation = runtimeoutput.CloneTruncation(out[index].Truncation)
	}
	return out
}

func (p *Tracker) OutputText() string {
	if p.output != nil {
		return p.output.String()
	}
	var out strings.Builder
	for _, key := range p.messageOrder {
		if message := p.messages[key]; message != nil {
			out.WriteString(message.String())
		}
	}
	return out.String()
}

func (p *Tracker) FinalMessage() string {
	for index := len(p.messageOrder) - 1; index >= 0; index-- {
		if message := p.messages[p.messageOrder[index]]; message != nil {
			return message.String()
		}
	}
	return ""
}

func tokenUsageActivityMessage(tokens TokenUsage) string {
	if tokens.TotalTokens > 0 && (tokens.InputTokens > 0 || tokens.OutputTokens > 0) {
		return fmt.Sprintf("%d total tokens (%d in, %d out)", tokens.TotalTokens, tokens.InputTokens, tokens.OutputTokens)
	}
	if tokens.TotalTokens > 0 {
		return fmt.Sprintf("%d total tokens", tokens.TotalTokens)
	}
	return "tokens updated"
}

func rateLimitsActivityMessage(snapshot *telemetry.RateLimits) string {
	if snapshot == nil {
		return "rate limits updated"
	}
	name := strings.TrimSpace(snapshot.LimitName)
	if name == "" {
		name = strings.TrimSpace(snapshot.LimitID)
	}
	if name == "" {
		return "rate limits updated"
	}
	return name + " rate limits updated"
}

func modelUpdatedActivityMessage(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return "model updated"
	}
	return "model updated to " + model
}
