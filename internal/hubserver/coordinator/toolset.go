package coordinator

import (
	"context"
	"fmt"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	ToolListAttention = coordinatorToolListAttention
	ToolExplainIssue  = coordinatorToolExplainIssue
	ToolProposeIssue  = coordinatorToolProposeIssue
)

type Toolset struct {
	coordinator *Coordinator
	state       *turnState
}

func NewToolset(coordinator *Coordinator, conversationID string, users []conversations.ConversationMessageRecord) *Toolset {
	return &Toolset{
		coordinator: coordinator,
		state: &turnState{
			coordinator:    coordinator,
			conversationID: conversationID,
			users:          users,
		},
	}
}

func (t *Toolset) tools() []runner.AgentTool {
	return Tools()
}

func (t *Toolset) Handle(ctx context.Context, call runner.AgentToolCall) (runner.AgentToolResult, error) {
	return t.toolDeps().Handle(ctx, call)
}

func (t *Toolset) execute(ctx context.Context, call runner.AgentToolCall) (any, error) {
	return t.toolDeps().Execute(ctx, call)
}

func (t *Toolset) ActionContext(ctx context.Context, record conversations.ConversationRecord) (context.Context, error) {
	return t.coordinator.deps.ActionContext.Context(ctx, record, t.state.users)
}

func (t *Toolset) WorkReadContext(ctx context.Context, record conversations.ConversationRecord) (context.Context, hubscope.NativeScope, error) {
	return t.issueContextDeps().WorkReadContext(ctx, record)
}

func (t *Toolset) ScreenRead(ctx context.Context, record conversations.ConversationRecord, call runner.AgentToolCall) (any, error) {
	deps := t.coordinator.deps.ScreenRead
	deps.ActionContext = t.ActionContext
	deps.AuthorizeRecord = t.coordinator.authorizeRecord
	deps.RestrictAudience = t.restrictReadAudience
	return deps.Read(ctx, record, call)
}

func (t *Toolset) workflowTool(ctx context.Context, record conversations.ConversationRecord, call runner.AgentToolCall) (any, error) {
	deps := t.coordinator.deps.WorkflowPreview
	deps.ProposalDeps = t.proposalDeps()
	return PreviewWorkflow(ctx, record, call, deps)
}

func (t *Toolset) issueContext(ctx context.Context, record conversations.ConversationRecord) (operatortool.IssueContext, error) {
	return t.issueContextDeps().IssueContext(ctx, record)
}

func (t *Toolset) readIssueHistory(ctx context.Context, record conversations.ConversationRecord, call runner.AgentToolCall) (any, error) {
	return t.issueContextDeps().ReadIssueHistory(ctx, record, call)
}

func (t *Toolset) proposalDeps() ProposalDeps {
	return ProposalDeps{
		ActionContext: t.ActionContext,
		MessageID: func() string {
			return t.state.users[len(t.state.users)-1].ID
		},
		Submit: t.submitCoordinatorAction,
	}
}

func (t *Toolset) issueContextDeps() IssueContextDeps {
	return IssueContextDeps{
		ActionContext:    t.ActionContext,
		ResolveReference: t.resolveIssueReference,
		WorkReader:       t.coordinator.deps.WorkReader,
	}
}

func (t *Toolset) runnerTool(ctx context.Context, record conversations.ConversationRecord, call runner.AgentToolCall) (any, error) {
	return PreviewRunner(ctx, record, call, RunnerPreviewDeps{
		ProposalDeps:     t.proposalDeps(),
		Runners:          t.coordinator.deps.RunnerDeps(),
		ReadableProjects: t.readableProjects,
	})
}

func (t *Toolset) settingsTool(ctx context.Context, record conversations.ConversationRecord, call runner.AgentToolCall) (any, error) {
	deps := t.coordinator.deps.SettingsPreview
	deps.ProposalDeps = t.proposalDeps()
	return PreviewSettings(ctx, record, call, deps)
}

func (t *Toolset) slashAction(ctx context.Context, record conversations.ConversationRecord, call runner.AgentToolCall) (any, error) {
	deps := t.coordinator.deps.SlashAction
	deps.ProposalDeps = t.proposalDeps()
	deps.ProjectAction = t.projectAction
	return PreviewSlashAction(ctx, record, call, deps)
}

func (t *Toolset) proposeStopRun(ctx context.Context, record conversations.ConversationRecord, call runner.AgentToolCall) (any, error) {
	deps := t.coordinator.deps.StopRunPreview
	deps.ActionContext = t.ActionContext
	deps.Submit = t.submitCoordinatorAction
	return PreviewStopRun(ctx, record, call, deps)
}

func (t *Toolset) findTools(ctx context.Context, record conversations.ConversationRecord, call runner.AgentToolCall) (any, error) {
	return t.catalogToolDeps().FindTools(ctx, record, call)
}

func (t *Toolset) callTool(ctx context.Context, record conversations.ConversationRecord, call runner.AgentToolCall) (any, error) {
	return t.catalogToolDeps().CallTool(ctx, record, call)
}

func (t *Toolset) catalogToolDeps() CatalogToolDeps {
	deps := t.coordinator.deps.CatalogTool
	deps.ProposalDeps = t.proposalDeps()
	return deps
}

func (t *Toolset) proposeIssueArchive(ctx context.Context, record conversations.ConversationRecord, call runner.AgentToolCall) (any, error) {
	return t.issueProposalDeps().PreviewArchive(ctx, record, call)
}

func (t *Toolset) proposeIssueSplit(ctx context.Context, record conversations.ConversationRecord, call runner.AgentToolCall) (any, error) {
	return t.issueProposalDeps().PreviewSplit(ctx, record, call)
}

func (t *Toolset) issueProposalDeps() IssueProposalDeps {
	return IssueProposalDeps{ProposalDeps: t.proposalDeps(), Commands: t.coordinator.deps.IssueCommands()}
}

func (t *Toolset) restrictReadAudience(ctx context.Context, record conversations.ConversationRecord, credential hubapi.APICredential) error {
	return (ReadAudienceDeps{ReadTenant: t.coordinator.deps.ReadTenant, Write: t.coordinator.Write}).Restrict(ctx, record, credential)
}

func (t *Toolset) spriteTool(ctx context.Context, record conversations.ConversationRecord, call runner.AgentToolCall) (any, error) {
	deps := t.coordinator.deps.SpritePreview()
	deps.ProposalDeps = t.proposalDeps()
	return deps.Preview(ctx, record, call)
}

func (t *Toolset) promoteSpritesTokenTool(ctx context.Context, record conversations.ConversationRecord, call runner.AgentToolCall) (any, error) {
	var args struct{}
	if DecodeArguments(call.Arguments, &args) != nil {
		return nil, operatortool.ErrInvalidArguments
	}
	ctx, err := t.ActionContext(ctx, record)
	if err != nil {
		return nil, err
	}
	ctx, err = operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeAdmin, ProjectID: string(record.ProjectID)})
	if err != nil {
		return nil, err
	}
	projectID, raw, err := t.coordinator.deps.PromoteSpritesToken(ctx)
	if err != nil {
		return nil, err
	}
	return t.submitCoordinatorAction(ctx, record, call, chat.Action{Kind: chat.ActionKind(call.Name), Title: "Use existing Sprites token for the organization", Description: fmt.Sprintf("Use the Sprites token from project %s as the organization default. Every project token stays as an override. The token remains write-only. Confirm this organization-wide credential change.", projectID), ProjectID: string(record.ProjectID), Arguments: raw, Material: true})
}

func (t *Toolset) readableProjects(ctx context.Context, record conversations.ConversationRecord) ([]tracker.ProjectID, error) {
	return t.workToolDeps().ReadableProjects(ctx, record)
}

func (t *Toolset) listAttention(ctx context.Context, record conversations.ConversationRecord, readable []tracker.ProjectID, scope string, limit int) (any, error) {
	return t.workToolDeps().ListAttention(ctx, record, readable, scope, limit)
}

func (t *Toolset) resolveIssueReference(ctx context.Context, record conversations.ConversationRecord, reference string) (string, error) {
	return t.workToolDeps().ResolveIssueReference(ctx, record, reference)
}

func (t *Toolset) explainIssue(ctx context.Context, record conversations.ConversationRecord, readable []tracker.ProjectID, workItemID string) (any, error) {
	return t.workToolDeps().ExplainIssue(ctx, record, readable, workItemID)
}

func (t *Toolset) proposeIssue(ctx context.Context, record conversations.ConversationRecord, readable []tracker.ProjectID, title, objective, projectID string) (any, error) {
	return ProposeIssue(ctx, record, readable, title, objective, projectID, t.publishIssueProposal)
}

func (t *Toolset) toolDeps() ToolDeps {
	return ToolDeps{
		ConversationID: t.state.conversationID,
		Logger:         t.coordinator.logger,
		EndSegment:     t.state.output.EndTextSegment,
		ReadConversation: func(ctx context.Context) (conversations.ConversationRecord, error) {
			return t.coordinator.ReadConversation(ctx, t.state.conversationID)
		},
		ActionContext:           t.ActionContext,
		Operator:                t.coordinator.deps.Operator,
		AuthorizeRecord:         t.coordinator.authorizeRecord,
		ReadableProjects:        t.readableProjects,
		PostActionRefusal:       t.postActionRefusal,
		RestrictReadAudience:    t.restrictReadAudience,
		ScreenTool:              ScreenRead,
		IsSpriteTool:            IsSpriteTool,
		SpriteMutation:          SpriteMutation,
		ScreenRead:              t.ScreenRead,
		SettingsTool:            t.settingsTool,
		WorkflowTool:            t.workflowTool,
		RunnerTool:              t.runnerTool,
		PromoteSpritesTokenTool: t.promoteSpritesTokenTool,
		SpriteTool:              t.spriteTool,
		ReadIssueHistory:        t.readIssueHistory,
		ProjectAction:           t.projectAction,
		ProposeStopRun:          t.proposeStopRun,
		SlashAction:             t.slashAction,
		FindTools:               t.findTools,
		CallTool:                t.callTool,
		ProposeIssueArchive:     t.proposeIssueArchive,
		ProposeIssueSplit:       t.proposeIssueSplit,
		ListAttention:           t.listAttention,
		ExplainIssue:            t.explainIssue,
		ProposeIssue:            t.proposeIssue,
		RunDetailContext:        t.coordinator.deps.RunDetailContext,
	}
}

func (t *Toolset) workToolDeps() WorkToolDeps {
	deps := t.coordinator.deps.WorkTool
	deps.ActionContext = t.ActionContext
	deps.WorkReadContext = t.WorkReadContext
	return deps
}

func (t *Toolset) publishIssueProposal(ctx context.Context, id string, message conversations.ConversationMessageRecord) error {
	return t.state.output.AppendThreadMessage(ctx, id, message, t.coordinator.appendPreparedMessage)
}

func (t *Toolset) projectAction(ctx context.Context, record conversations.ConversationRecord, call runner.AgentToolCall, requireConfirmation ...bool) (any, error) {
	deps := t.coordinator.deps.ProjectAction()
	deps.ProposalDeps = t.proposalDeps()
	return deps.Preview(ctx, record, call, requireConfirmation...)
}

func (t *Toolset) submitCoordinatorAction(ctx context.Context, record conversations.ConversationRecord, call runner.AgentToolCall, action chat.Action) (any, error) {
	return SubmitAction(ctx, record, call, action, t.proposalDeps().MessageID, t.state.output.Model(), t.coordinator.appendPreparedMessage)
}

func (t *Toolset) postActionRefusal(ctx context.Context, name string, failure error) error {
	return PostRefusal(ctx, t.state.conversationID, name, failure, t.coordinator.appendPreparedMessage)
}

func (t *Toolset) workflowEvidence(ctx context.Context, record conversations.ConversationRecord) map[string]any {
	return WorkflowEvidence(ctx, record, t.execute)
}
