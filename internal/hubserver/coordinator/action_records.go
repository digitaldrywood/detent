package coordinator

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type AnswerComment struct {
	comment corestore.Comment
	version eventstore.CollaborationVersion
	event   eventstore.Event
}

type MoveAnswerAttempt struct {
	checked          bool
	attemptID        string
	BlockerAttemptID string
}

func BindConnection(ctx context.Context, key string, attach func(context.Context) error) (context.Context, error) {
	connection := operatortool.CurrentConnection(ctx)
	if !connection.Identity.Valid() || key == "" {
		return ctx, nil
	}
	origin := cmp.Or(connection.Identity.SessionID, connection.Identity.CredentialID)
	if entryOrigin, ok := ctx.Value(hubscope.OperatorEntryOriginKey{}).(string); ok {
		if entryOrigin == "" {
			return ctx, operatortool.ErrAccessDenied
		}
		connection.Origin = entryOrigin
		origin += ":" + entryOrigin
	}
	digest := sha256.Sum256([]byte(origin + ":" + connection.Identity.OrganizationID + ":" + connection.Identity.PrincipalID + ":" + key))
	connection.ID = "luna_" + hex.EncodeToString(digest[:])
	connection.Client = "Luna"
	ctx = operatortool.WithConnection(ctx, connection)
	return ctx, attach(ctx)
}

func (d ActionContextDeps) Context(ctx context.Context, record conversations.ConversationRecord, users []conversations.ConversationMessageRecord) (context.Context, error) {
	if len(users) == 0 {
		return nil, operatortool.ErrAccessDenied
	}
	message := users[len(users)-1]
	var data struct {
		ConnectionID string `json:"operator_connection"`
		PrincipalID  string `json:"operator_principal"`
	}
	if json.Unmarshal(message.Data, &data) != nil || data.ConnectionID == "" {
		return nil, operatortool.ErrAccessDenied
	}
	if age := d.Now().Sub(message.CreatedAt); age >= 0 && age <= d.TurnTimeout {
		ctx = d.AccessTime(ctx, message.CreatedAt)
	}
	ctx = d.Organization(ctx, record.OrganizationID)
	if err := d.RestoreConnection(ctx, data.ConnectionID); err != nil {
		return nil, err
	}
	return d.OriginatingContext(ctx, data.ConnectionID, data.PrincipalID, string(record.OrganizationID))
}

func (s MoveAnswerDeps) Check(ctx context.Context, scope hubscope.NativeScope, issue tracker.NativeIssue, target, answer string) (MoveAnswerAttempt, error) {
	if !strings.EqualFold(issue.State, "Blocked") || strings.EqualFold(target, issue.State) {
		return MoveAnswerAttempt{}, nil
	}
	var attemptID string
	var claimDisposition *string
	var hasDecisionRequest bool
	err := s.ReadTenant(ctx, scope.Organization, func(r tenantstore.Reader) error {
		item, err := r.WorkItem(ctx, scope.Project, issue.WorkItemID)
		if err != nil {
			return err
		}
		if drReader, ok := r.(corestore.DecisionRequestReader); ok {
			dr, drErr := drReader.WorkItemDecisionRequest(ctx, scope.Project, issue.WorkItemID)
			if drErr != nil && !errors.Is(drErr, corestore.ErrNotFound) {
				return drErr
			}
			hasDecisionRequest = dr != nil
		}
		attempt, err := r.LatestAttempt(ctx, item.ID)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		attemptID = attempt.ID
		claimDisposition = attempt.ClaimDisposition
		return err
	})
	if err != nil {
		return MoveAnswerAttempt{}, err
	}
	humanAction := hasDecisionRequest
	if !humanAction && attemptID != "" {
		attempt, err := s.ReadAttempt(ctx, scope, string(issue.WorkItemID), attemptID)
		if err != nil {
			if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, sql.ErrNoRows) || hubapi.IsNativeNotFound(err) {
				humanAction = claimDisposition != nil && *claimDisposition == "human_action"
			} else {
				return MoveAnswerAttempt{}, err
			}
		} else {
			humanAction = attempt.Disposition != nil && attempt.Disposition.Status == "blocked" && attempt.Disposition.HumanAction
		}
	}
	if humanAction && strings.TrimSpace(answer) == "" {
		return MoveAnswerAttempt{}, &operatortool.RequestError{Code: "invalid_request", Message: "Provide the human's answer to the recorded human_action question in reason_detail before moving this item out of Blocked"}
	}
	result := MoveAnswerAttempt{checked: true, attemptID: attemptID}
	if humanAction {
		result.BlockerAttemptID = attemptID
	}
	return result, nil
}

func actionConflict(message string) error {
	return &hubapi.NativeError{Code: "action_conflict", Message: message, Status: http.StatusConflict, PublicMessage: true}
}

func DecisionStatusFromStore(message conversationstore.Message) chat.ActionStatus {
	switch message.Delivery {
	case conversation.DeliveryRejected:
		return chat.ActionRejected
	case conversation.DeliveryCompleted:
		return chat.ActionSucceeded
	case conversation.DeliveryFailed:
		return chat.ActionFailed
	default:
		return chat.ActionPending
	}
}

func conflictForCancel(existing chat.ActionStatus) error {
	switch existing {
	case chat.ActionSucceeded:
		return actionConflict("This proposed change already completed")
	case chat.ActionPending:
		return actionConflict("This proposed change is already being applied")
	case chat.ActionFailed:
		return actionConflict("This proposed change already failed; request a fresh proposal")
	default:
		return nil
	}
}

func conflictForApprove(existing chat.ActionStatus) error {
	switch existing {
	case chat.ActionRejected:
		return actionConflict("This proposed change was cancelled; request a fresh proposal")
	case chat.ActionPending:
		return actionConflict("This proposed change is already being applied")
	case chat.ActionFailed:
		return actionConflict("This proposed change already failed; request a fresh proposal")
	default:
		return nil
	}
}

func canonicalActionArguments(raw json.RawMessage) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, true
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, false
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	return canonical, true
}

func DecodeDecisionInputHash(data json.RawMessage) string {
	if len(data) == 0 {
		return ""
	}
	var payload struct {
		InputHash string `json:"operator_action_input_hash"`
	}
	if json.Unmarshal(data, &payload) != nil {
		return ""
	}
	return payload.InputHash
}

func bindStoredProposal(action *chat.Action, proposal chat.Action) error {
	if proposal.Kind != action.Kind || proposal.ProjectID != action.ProjectID {
		return operatortool.ErrInvalidArguments
	}
	wantArgs, ok := canonicalActionArguments(proposal.Arguments)
	if !ok {
		return operatortool.ErrInvalidArguments
	}
	gotArgs, ok := canonicalActionArguments(action.Arguments)
	if !ok {
		return operatortool.ErrInvalidArguments
	}
	if proposal.IssueID != action.IssueID || proposal.Identifier != action.Identifier || !bytes.Equal(wantArgs, gotArgs) {
		return operatortool.ErrAccessDenied
	}
	action.IssueID = proposal.IssueID
	action.Identifier = proposal.Identifier
	action.Arguments = proposal.Arguments
	if action.Title == "" {
		action.Title = proposal.Title
	}
	if proposal.RequiresConfirmation {
		action.RequiresConfirmation = true
	}
	return nil
}

func DecodeProposalAction(data json.RawMessage) (*chat.Action, bool) {
	if len(data) == 0 {
		return nil, false
	}
	var payload struct {
		Proposal struct {
			Action chat.Action `json:"action"`
		} `json:"operator_action"`
	}
	if json.Unmarshal(data, &payload) != nil || payload.Proposal.Action.ID == "" {
		return nil, false
	}
	return &payload.Proposal.Action, true
}

func (s ActionHTTPDeps) Post(c echo.Context) error {
	var action chat.Action
	if err := hubapi.DecodeAPIJSON(c, &action); err != nil {
		return s.InvalidRequest(c, err)
	}
	scope := hubscope.NativeRequestScope(c)
	ctx := c.Request().Context()
	record, err := s.ReadConversation(ctx, scope, c.Param("conversation"))
	if err != nil {
		return s.APIError(c, err)
	}
	if err := s.Authorize(ctx, scope, true); err != nil {
		return s.APIError(c, err)
	}
	if (!SettingsTool(string(action.Kind)) && !WorkflowMutation(string(action.Kind)) && !s.CatalogWrite(string(action.Kind)) && !slices.Contains([]string{operatortool.StopRun, operatortool.FileIssue, operatortool.MoveItem, operatortool.EditItem, operatortool.AddComment, "update_project_integration", "set_runner_tier", "convert_runner_scope", "promote_sprites_token", "set_sprite_pool", "scale_up_sprite_pool", string(chat.ActionIssueSplit), string(chat.ActionArchiveItems)}, string(action.Kind))) || action.ProjectID != string(scope.Project) || action.RequestID == "" || len(action.RequestID) > 128 {
		return s.InvalidRequest(c, operatortool.ErrInvalidArguments)
	}
	cancelling := false
	switch action.Status {
	case chat.ActionApproved:
	case chat.ActionRejected, "cancelled":
		cancelling = true
	default:
		return s.InvalidRequest(c, operatortool.ErrInvalidArguments)
	}
	action.ConversationID, action.OrganizationID = record.ID, string(scope.Organization)
	action.ID = action.RequestID
	var state ActionState
	if s.ReadState != nil {
		state, err = s.ReadState(ctx, action)
		if err != nil {
			return s.APIError(c, err)
		}
		if state.Proposal != nil {
			if err := bindStoredProposal(&action, *state.Proposal); err != nil {
				if errors.Is(err, operatortool.ErrAccessDenied) {
					return s.APIError(c, err)
				}
				return s.InvalidRequest(c, err)
			}
		}
	}
	identity := operatortool.ConnectionIdentity(ctx)
	confirmation := "explicit"
	if cancelling {
		confirmation = "rejected"
	}
	action.Mutation = mutation.Metadata{PrincipalID: identity.PrincipalID, OrganizationID: identity.OrganizationID, ProjectID: action.ProjectID, ResourceID: action.IssueID, Action: string(action.Kind), Source: "chat", Confirmation: confirmation, CorrelationID: hubapi.NewID("luna")}
	action.Mutation, err = action.Mutation.Bind(action.RequestID, action.Arguments)
	if err != nil {
		return s.InvalidRequest(c, err)
	}
	if s.AuthorizeAction != nil {
		ctx, err = s.AuthorizeAction(ctx, action)
		if err != nil {
			return s.APIError(c, err)
		}
	}
	if cancelling {
		if state.Decision == chat.ActionPending && state.CompletedResult != nil {
			return s.APIError(c, conflictForCancel(chat.ActionSucceeded))
		}
		if state.Decision == chat.ActionPending && state.RecoveredDecision == chat.ActionFailed {
			s.healFailedDecision(ctx, action, state.Claim)
			return s.APIError(c, conflictForCancel(chat.ActionFailed))
		}
		if err := conflictForCancel(state.Decision); err != nil {
			return s.APIError(c, err)
		}
		if state.Decision == chat.ActionRejected {
			return c.JSON(http.StatusOK, chat.ActionExecution{Message: "Cancelled by the operator."})
		}
		if action.Title == "" {
			action.Title = strings.ReplaceAll(string(action.Kind), "_", " ")
		}
		action.Status, action.Result = chat.ActionRejected, "Cancelled by the operator."
		if err := s.Publish(ctx, action, ActionClaim{}); err != nil {
			return s.APIError(c, err)
		}
		return c.JSON(http.StatusOK, chat.ActionExecution{Message: action.Result})
	}
	if state.Decision == chat.ActionPending && state.RecoveredDecision == chat.ActionFailed {
		s.healFailedDecision(ctx, action, state.Claim)
		return s.APIError(c, conflictForApprove(chat.ActionFailed))
	}
	if state.Decision == chat.ActionPending && state.CompletedResult != nil {
		if state.InputHash != "" && state.InputHash != action.Mutation.InputHash {
			return s.APIError(c, actionConflict("This proposed change already completed with different arguments"))
		}
		if action.Title == "" {
			action.Title = strings.ReplaceAll(string(action.Kind), "_", " ")
		}
		action.Status, action.Result = chat.ActionSucceeded, state.CompletedResult.Message
		publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err := s.Publish(publishCtx, action, state.Claim)
		cancel()
		if err != nil {
			return s.APIError(c, err)
		}
		return c.JSON(http.StatusOK, *state.CompletedResult)
	}
	if err := conflictForApprove(state.Decision); err != nil {
		return s.APIError(c, err)
	}
	if state.Decision == chat.ActionSucceeded {
		if state.InputHash != "" && state.InputHash != action.Mutation.InputHash {
			return s.APIError(c, actionConflict("This proposed change already completed with different arguments"))
		}
		return c.JSON(http.StatusOK, chat.ActionExecution{Message: "Change completed."})
	}
	var claim ActionClaim
	if s.Claim != nil {
		if action.Title == "" {
			action.Title = strings.ReplaceAll(string(action.Kind), "_", " ")
		}
		claim, err = s.Claim(ctx, action)
		if err != nil {
			return s.APIError(c, err)
		}
		if claim.Decision == chat.ActionSucceeded {
			inputHash := claim.InputHash
			if inputHash == "" && s.ReadState != nil {
				reloaded, err := s.ReadState(ctx, action)
				if err != nil {
					return s.APIError(c, err)
				}
				inputHash = reloaded.InputHash
			}
			if inputHash != "" && inputHash != action.Mutation.InputHash {
				return s.APIError(c, actionConflict("This proposed change already completed with different arguments"))
			}
			return c.JSON(http.StatusOK, chat.ActionExecution{Message: "Change completed."})
		}
	}
	result, err := s.Execute(ctx, action)
	if err != nil {
		if claim.MessageID != "" && !errors.Is(err, mutation.ErrUncertain) {
			failed := action
			failed.Status = chat.ActionFailed
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			publishErr := s.Publish(cleanupCtx, failed, claim)
			cancel()
			if publishErr != nil {
				slog.WarnContext(ctx, "publish failed action decision", "action_id", action.ID, "conversation_id", action.ConversationID, "error", publishErr)
				if s.RecordCompletion != nil {
					recordCtx, recordCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					if recordErr := s.RecordCompletion(recordCtx, failed, chat.ActionExecution{}); recordErr != nil {
						slog.WarnContext(recordCtx, "record failed action decision receipt", "action_id", action.ID, "conversation_id", action.ConversationID, "error", recordErr)
					}
					recordCancel()
				}
			}
		}
		return s.APIError(c, err)
	}
	action.Status, action.Result = chat.ActionSucceeded, result.Message
	publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	publishErr := s.Publish(publishCtx, action, claim)
	cancel()
	if publishErr != nil {
		if s.RecordCompletion != nil {
			recordCtx, recordCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if recordErr := s.RecordCompletion(recordCtx, action, result); recordErr != nil {
				slog.WarnContext(recordCtx, "record action completion receipt", "action_id", action.ID, "conversation_id", action.ConversationID, "error", recordErr)
			}
			recordCancel()
		}
		return s.APIError(c, publishErr)
	}
	return c.JSON(http.StatusOK, result)
}

func (s ActionHTTPDeps) healFailedDecision(ctx context.Context, action chat.Action, claim ActionClaim) {
	if claim.MessageID == "" {
		return
	}
	failed := action
	if failed.Title == "" {
		failed.Title = strings.ReplaceAll(string(failed.Kind), "_", " ")
	}
	if claim.InputHash != "" {
		failed.Mutation.InputHash = claim.InputHash
	}
	failed.Status = chat.ActionFailed
	publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	if publishErr := s.Publish(publishCtx, failed, claim); publishErr != nil {
		slog.WarnContext(publishCtx, "heal failed action decision", "action_id", action.ID, "conversation_id", action.ConversationID, "error", publishErr)
	}
	cancel()
}

func ActionTools() []runner.AgentTool {
	return []runner.AgentTool{
		Tool("get_project_integration", "Read this project's integration settings and GitHub transport availability. Runner PR landing is selected by the approved repository policy.", `{"type":"object","properties":{},"additionalProperties":false}`),
		Tool("update_project_integration", "Preview Hub integration or Cloud-owned workflow Markdown changes (lanes, transitions and dispatch). Repository-owned definitions require a reviewed source change and policy approval. This does not change the runner's approved PR landing policy. The client controls confirmation and submits the proposed call.", `{"type":"object","properties":{"workflow_markdown":{"type":"string","maxLength":131072},"repository_enabled":{"type":"boolean"},"intake":{"type":"string","enum":["disabled","manual"]},"projection":{"type":"string","enum":["disabled","summary"]}},"additionalProperties":false}`),
		Tool("move_item", "Preview moving a native issue to a workflow state. Retry a blocked issue by moving it to Todo. When leaving Blocked after a human_action question, supply reason_detail quoting the human's chosen answer; it is recorded as an item comment and transition reason. Ask for the answer if missing. Current workflow rules and revision apply; the client controls confirmation and submission.", `{"type":"object","required":["work_item_id","state"],"properties":{"work_item_id":{"type":"string"},"state":{"type":"string"},"reason_detail":{"type":"string"}},"additionalProperties":false}`),
		Tool("edit_item", "Preview editing an issue's title, body, labels or priority (0 urgent through 3 low). The client controls confirmation and submission.", `{"type":"object","required":["work_item_id"],"properties":{"work_item_id":{"type":"string"},"title":{"type":"string"},"body":{"type":"string"},"labels":{"type":"array","items":{"type":"string"}},"priority":{"type":"integer","minimum":0,"maximum":3}},"additionalProperties":false}`),
		Tool(string(chat.ActionArchiveItems), "Preview archiving a set of native issues in this project. The client controls confirmation and submission. Running and Merging issues are refused. Archived issues leave the board and dispatch and can be restored.", `{"type":"object","required":["work_item_ids"],"properties":{"work_item_ids":{"type":"array","minItems":1,"maxItems":50,"uniqueItems":true,"items":{"type":"string"}}},"additionalProperties":false}`),
		Tool("add_comment", "Preview adding an issue comment. The client controls confirmation and submits the exact comment.", `{"type":"object","required":["work_item_id","body"],"properties":{"work_item_id":{"type":"string"},"body":{"type":"string"}},"additionalProperties":false}`),
	}
}

func resolveDetailReferencePublisher(store attachment.DetailStore) attachment.ArchiveContentReferencePublisher {
	if owner, ok := store.(attachment.ArchiveContentReferencePublisher); ok {
		return owner
	}
	if limited, ok := store.(interface {
		ReferencePublisher() attachment.ArchiveContentReferencePublisher
	}); ok {
		return limited.ReferencePublisher()
	}
	return nil
}

func prepareAnswerCommentBody(ctx context.Context, organization tracker.OrganizationID, bodyRaw []byte, details attachment.DetailStore) (string, error) {
	if publisher := resolveDetailReferencePublisher(details); publisher != nil {
		expected, _, err := attachment.PrepareArchive(string(organization), 1, bytes.NewReader(bodyRaw))
		if err != nil {
			return "", err
		}
		scoped, err := attachment.ScopedArchiveReference(string(organization), expected, hubapi.NewID("blob"))
		if err != nil {
			return "", err
		}
		writeErr := publisher.PublishContentReference(ctx, string(organization), scoped, bodyRaw)
		verified, readErr := details.ReadDetail(ctx, string(organization), scoped)
		if readErr != nil {
			if writeErr != nil {
				return "", fmt.Errorf("store answer comment body: %w", errors.Join(writeErr, readErr))
			}
			return "", fmt.Errorf("verify answer comment body: %w", readErr)
		}
		if !bytes.Equal(verified, bodyRaw) {
			return "", artifact.ErrIntegrity
		}
		return scoped.Key, nil
	}
	bodyRef, err := eventstore.NewContent(details).PrepareReceipt(ctx, eventstore.Receipt{OrganizationID: organization}, bodyRaw)
	if err != nil {
		return "", err
	}
	return bodyRef.PayloadObjectKey, nil
}

func PrepareAnswerComment(ctx context.Context, scope hubscope.NativeScope, item corestore.WorkItem, conversationID string, request tracker.Transition, now time.Time, details attachment.DetailStore) (*AnswerComment, error) {
	content := eventstore.NewContent(details)
	actor := scope.Actor()
	body := strings.TrimSpace(request.ReasonDetail)
	provider := "chat"
	externalID := conversationID + ":" + request.IdempotencyKey
	if conversationID == "" {
		provider = "decision"
		externalID = "decision:" + request.IdempotencyKey
	}
	provenance := tracker.Provenance{Provider: provider, ExternalID: externalID, AuthorID: actor.PrincipalID}
	comment := tracker.NativeComment{OrganizationID: scope.Organization, ProjectID: scope.Project, WorkItemID: item.NativeID, ID: hubapi.NewID("cmt"), Revision: 1, Sequence: item.EventSequence + 1, Body: body, Actor: actor, Provenance: &provenance, CreatedAt: now, UpdatedAt: now}
	bodyRaw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	bodyKey, err := prepareAnswerCommentBody(ctx, scope.Organization, bodyRaw, details)
	if err != nil {
		return nil, err
	}
	commentRaw, err := json.Marshal(comment)
	if err != nil {
		return nil, err
	}
	version, err := content.PrepareCollaborationVersion(ctx, eventstore.CollaborationVersion{OrganizationID: scope.Organization, ProjectID: scope.Project, WorkItemID: item.NativeID, RecordID: comment.ID, Revision: 1}, commentRaw)
	if err != nil {
		return nil, err
	}
	eventRaw, err := json.Marshal(tracker.CollaborationEvent{ID: hubapi.NewID("evt"), OrganizationID: scope.Organization, ProjectID: scope.Project, AggregateType: "issue", AggregateID: item.NativeID, Type: "comment.created", SchemaVersion: 1, Actor: actor, RecordedAt: now, Data: tracker.CollaborationData{Revision: 1, CommentID: comment.ID}})
	if err != nil {
		return nil, err
	}
	event, err := content.PrepareEvent(ctx, scope.Organization, eventRaw)
	if err != nil {
		return nil, err
	}
	sourceKey := provenance.Provider + ":" + provenance.ExternalID
	row := corestore.Comment{OrganizationID: scope.Organization, ID: comment.ID, ProjectID: scope.Project, WorkItemID: item.NativeID, Revision: 1, Sequence: comment.Sequence, BodyObjectKey: bodyKey, ActorKind: actor.Kind, ActorPrincipalID: actor.PrincipalID, ProvenanceProvider: &provenance.Provider, ProvenanceExternalID: &provenance.ExternalID, SourceKey: &sourceKey, SourceRevision: 1, SourceObservedAt: &now, CreatedAt: now, UpdatedAt: now}
	return &AnswerComment{comment: row, version: version, event: event}, nil
}

func (c *AnswerComment) Write(ctx context.Context, w tenantstore.Writer) error {
	if _, err := w.CreateComment(ctx, c.comment); err != nil {
		return err
	}
	if _, err := w.CreateCollaborationVersion(ctx, c.version); err != nil {
		return err
	}
	_, err := w.AppendEvent(ctx, c.event)
	return err
}

func (a MoveAnswerAttempt) Recheck(ctx context.Context, w tenantstore.Writer, issueID int64) error {
	if !a.checked {
		return nil
	}
	current := ""
	attempt, err := w.LatestAttempt(ctx, issueID)
	if err == nil {
		current = attempt.ID
	} else if !errors.Is(err, corestore.ErrNotFound) {
		return err
	}
	if current != a.attemptID {
		return corestore.ErrSerializationFailure
	}
	return nil
}

func ClaimDecision(ctx context.Context, action chat.Action, write TurnWriter, ownerReceipt ...conversations.ActionReceiptRef) (ActionClaim, error) {
	payload := map[string]any{
		"operator_action_result": action.ID,
		"operator_action_status": string(chat.ActionPending),
	}
	if action.Mutation.InputHash != "" {
		payload["operator_action_input_hash"] = action.Mutation.InputHash
	}
	if len(ownerReceipt) > 0 && ownerReceipt[0].Valid() {
		payload["operator_action_receipt"] = ownerReceipt[0]
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return ActionClaim{}, err
	}
	title := cmp.Or(action.Title, strings.ReplaceAll(string(action.Kind), "_", " "))
	base := conversations.ConversationMessageRecord{
		ID:       conversation.NewMessageID(),
		Role:     conversation.RoleAssistant,
		Kind:     conversation.MessageStatus,
		Text:     fmt.Sprintf("%s: %s.", title, chat.ActionPending),
		Data:     data,
		Delivery: conversation.DeliverySending,
		Actor:    conversation.Actor{Kind: conversation.ActorCoordinator},
	}
	var message conversations.ConversationMessageRecord
	var claim ActionClaim
	err = write(ctx, action.ConversationID, func(ctx context.Context, tx tenantstore.Writer, record *conversations.ConversationRecord, now time.Time) error {
		claim = ActionClaim{}
		if string(record.ProjectID) != action.ProjectID || string(record.OrganizationID) != action.OrganizationID {
			return operatortool.ErrAccessDenied
		}
		page, err := tx.FilteredMessages(ctx, conversationstore.MessageFilter{ConversationID: record.ID, OperatorResult: action.ID, Limit: 1})
		if err != nil {
			return err
		}
		if len(page.Items) > 0 {
			existing := DecisionStatusFromStore(page.Items[0])
			if existing == chat.ActionSucceeded {
				claim = ActionClaim{Decision: chat.ActionSucceeded, InputHash: DecodeDecisionInputHash(page.Items[0].Data)}
				return nil
			}
			return conflictForApprove(existing)
		}
		if err := AppendMessage(ctx, tx, record, &message, now); err != nil {
			return err
		}
		claim = ActionClaim{
			MessageID: message.ID,
			Sequence:  message.Seq,
			CreatedAt: message.CreatedAt,
		}
		return nil
	}, func(ctx context.Context, p *conversations.ConversationPublicationPlan) error {
		if string(p.Record.ProjectID) != action.ProjectID || string(p.Record.OrganizationID) != action.OrganizationID {
			return operatortool.ErrAccessDenied
		}
		message = base
		return p.AppendMessage(ctx, &message)
	})
	return claim, err
}

func PublishDecision(ctx context.Context, action chat.Action, claim ActionClaim, write TurnWriter) error {
	status := action.Status
	if status == "" {
		status = chat.ActionSucceeded
	}
	delivery := conversation.DeliveryCompleted
	kind := conversation.MessageText
	title := cmp.Or(action.Title, strings.ReplaceAll(string(action.Kind), "_", " "))
	text := fmt.Sprintf("%s: %s. %s", title, status, action.Result)
	switch status {
	case chat.ActionRejected:
		delivery = conversation.DeliveryRejected
	case chat.ActionFailed:
		delivery = conversation.DeliveryFailed
		kind = conversation.MessageStatus
		text = fmt.Sprintf("%s: %s.", title, status)
	}
	payload := map[string]string{
		"operator_action_result": action.ID,
		"operator_action_status": string(status),
	}
	if action.Mutation.InputHash != "" {
		payload["operator_action_input_hash"] = action.Mutation.InputHash
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	base := conversations.ConversationMessageRecord{
		ID:             claim.MessageID,
		ConversationID: action.ConversationID,
		Seq:            claim.Sequence,
		Role:           conversation.RoleAssistant,
		Kind:           kind,
		Text:           text,
		Data:           data,
		Delivery:       delivery,
		Actor:          conversation.Actor{Kind: conversation.ActorCoordinator},
		CreatedAt:      claim.CreatedAt,
	}
	var message conversations.ConversationMessageRecord
	return write(ctx, action.ConversationID, func(ctx context.Context, tx tenantstore.Writer, record *conversations.ConversationRecord, now time.Time) error {
		if string(record.ProjectID) != action.ProjectID || string(record.OrganizationID) != action.OrganizationID {
			return operatortool.ErrAccessDenied
		}
		if claim.MessageID != "" {
			current, err := tx.Message(ctx, record.ID, claim.MessageID)
			if err != nil {
				return err
			}
			if DecisionStatusFromStore(current) == status {
				return nil
			}
			return UpdateMessage(ctx, tx, message, now)
		}
		page, err := tx.FilteredMessages(ctx, conversationstore.MessageFilter{ConversationID: record.ID, OperatorResult: action.ID, Limit: 1})
		if err != nil {
			return err
		}
		if len(page.Items) > 0 {
			existing := DecisionStatusFromStore(page.Items[0])
			if existing == status {
				return nil
			}
			if status == chat.ActionRejected {
				return conflictForCancel(existing)
			}
			return conflictForApprove(existing)
		}
		return AppendMessage(ctx, tx, record, &message, now)
	}, func(ctx context.Context, p *conversations.ConversationPublicationPlan) error {
		if string(p.Record.ProjectID) != action.ProjectID || string(p.Record.OrganizationID) != action.OrganizationID {
			return operatortool.ErrAccessDenied
		}
		message = base
		if claim.MessageID != "" {
			return p.UpdateMessage(ctx, message)
		}
		return p.AppendMessage(ctx, &message)
	})
}
