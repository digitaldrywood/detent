package hubserver

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/issueorigin"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) CreateNativeIssueCommand(ctx context.Context, scope hubscope.NativeScope, request tracker.CreateIssue) (json.RawMessage, error) {
	if request.ScheduledValidation != nil {
		return s.recordScheduledValidation(ctx, scope, request)
	}
	if request.ScheduledFailure != nil {
		return s.attributeScheduledFailure(ctx, scope, request)
	}
	if origin, ok := issueorigin.Parse(request.Body); ok && origin.Kind == "doctor" && origin.Instance == "github-actions" {
		scope.ScheduledRepair = s.observeScheduledRepair(ctx, scope, request)
		if scope.ScheduledRepair == nil {
			return nil, hubapi.NativePublicInvalid("Scheduled report is not authorized by the approved workflow")
		}
	}
	scope.Action = operatortool.FileIssue
	operation := nativeIssueCreationOperation(scope)
	if request.ChallengeToken != "" {
		operation += "/duplicate-confirmation"
	}
	if len(request.Assignees) > 0 {
		request.Assignees = s.normalizeMemberAssignees(ctx, scope.Organization, request.Assignees)
	}
	result, err := s.executeWorkItemRecordMutation(ctx, scope, hubapi.NativeCommandOptions{OperationID: operation, Feature: "collaboration"}, request.Mutation, request, "")
	if err == nil && s.wakeSpriteRunnersAfter != nil {
		s.wakeSpriteRunnersAfter(ctx, scope, result)
	}
	return result, err
}

func nativeIssueCreationOperation(scope hubscope.NativeScope) string {
	return "POST /api/v2/organizations/" + string(scope.Organization) + "/projects/" + string(scope.Project) + "/work-items"
}

func normalizeNativeMachineIntake(scope hubscope.NativeScope, states []tracker.NativeState, request tracker.CreateIssue) (tracker.CreateIssue, error) {
	origin, _ := issueorigin.Parse(request.Body)
	canonical := issueorigin.DefectFingerprint(request.Body)
	if canonical != "" {
		if origin.Kind == "worker" {
			origin.Fingerprint = canonical
			request.Body = issueorigin.Stamp(request.Body, origin)
		}
		if string(scope.Project) == issueorigin.DetentCloudProjectID {
			backlog, todo := false, false
			for _, state := range states {
				backlog = backlog || state.Name == "Backlog" && !state.Dispatchable && !state.Terminal && !state.OperatorOnly
				todo = todo || state.Name == "Todo" && state.Dispatchable && !state.Terminal && !state.OperatorOnly
			}
			if !backlog || !todo {
				return request, hubapi.NativePublicInvalid("Defect reporting requires nondispatchable Backlog and dispatchable Todo")
			}
			request.State = "Todo"
			if request.Priority == nil || *request.Priority > 1 {
				request.Priority = new(1)
			}
		}
	}
	return request, nil
}

func (s *Service) updateNativeIssueCommand(ctx context.Context, scope hubscope.NativeScope, item string, request tracker.UpdateIssue) (json.RawMessage, error) {
	scope.Action, scope.ActionItem = operatortool.EditItem, item
	options := hubapi.NativeCommandOptions{OperationID: "PATCH /api/v2/organizations/" + string(scope.Organization) + "/projects/" + string(scope.Project) + "/work-items" + "/" + item, Item: item, RequireLease: true, Feature: "collaboration"}
	if s.config.TenantRepository == nil {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	if request.Assignees != nil && len(*request.Assignees) > 0 {
		normalized := s.normalizeMemberAssignees(ctx, scope.Organization, *request.Assignees)
		request.Assignees = &normalized
	}
	result, err := s.executeWorkItemRecordMutation(ctx, scope, options, request.Mutation, request, "")
	if err == nil && request.Assignees != nil && len(*request.Assignees) == 0 && s.wakeSpriteRunnersAfter != nil {
		s.wakeSpriteRunnersAfter(ctx, scope, result)
	}
	return result, err
}

func (s *Service) normalizeMemberAssignees(ctx context.Context, organization tracker.OrganizationID, assignees []string) []string {
	if len(assignees) == 0 || s.config.AccessRepository == nil || organization == "" {
		return assignees
	}
	needsLookup := false
	for _, raw := range assignees {
		if trimmed := strings.TrimSpace(raw); trimmed != "" && !strings.Contains(trimmed, "@") {
			needsLookup = true
			break
		}
	}
	if !needsLookup {
		return assignees
	}
	normalized := make([]string, len(assignees))
	copy(normalized, assignees)
	if err := s.AccessRead(ctx, organization, func(r tenantstore.Reader) error {
		for i, raw := range normalized {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" || strings.Contains(trimmed, "@") {
				continue
			}
			member, err := r.AccessMember(ctx, trimmed)
			if err == nil && member.Active && strings.TrimSpace(member.Email) != "" {
				normalized[i] = strings.TrimSpace(member.Email)
			}
		}
		return nil
	}); err != nil {
		slog.WarnContext(ctx, "normalize member assignees lookup failed", "organization_id", organization, "error", err)
	}
	return normalized
}

func (s *Service) changeNativeDependencyCommand(ctx context.Context, scope hubscope.NativeScope, item string, request tracker.DependencyMutation) (json.RawMessage, error) {
	options := hubapi.NativeCommandOptions{OperationID: "POST /api/v2/organizations/" + string(scope.Organization) + "/projects/" + string(scope.Project) + "/work-items" + "/" + item + "/dependencies", Item: item, RequireLease: true, Feature: "collaboration"}
	scope.Action = operatortool.SetDependency
	if s.config.TenantRepository == nil {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	return s.executeWorkItemRecordMutation(ctx, scope, options, request.Mutation, request, "")
}

func (s *Service) createNativeCommentCommand(ctx context.Context, scope hubscope.NativeScope, item string, request tracker.CreateComment) (json.RawMessage, error) {
	scope.Action, scope.ActionItem = operatortool.AddComment, item
	options := hubapi.NativeCommandOptions{OperationID: "POST /api/v2/organizations/" + string(scope.Organization) + "/projects/" + string(scope.Project) + "/work-items" + "/" + item + "/comments", Item: item, RequireLease: true, Feature: "collaboration"}
	if s.config.TenantRepository == nil {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	return s.executeWorkItemRecordMutation(ctx, scope, options, request.Mutation, request, "")
}

func (s *Service) updateNativeCommentCommand(ctx context.Context, scope hubscope.NativeScope, item string, comment string, request tracker.UpdateComment) (json.RawMessage, error) {
	scope.Action = operatortool.EditComment
	scope.ActionItem, scope.ActionComment = item, comment
	options := hubapi.NativeCommandOptions{OperationID: "PATCH /api/v2/organizations/" + string(scope.Organization) + "/projects/" + string(scope.Project) + "/work-items" + "/" + item + "/comments/" + comment, Item: item, RequireLease: true, Feature: "collaboration"}
	if s.config.TenantRepository == nil {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	return s.executeWorkItemRecordMutation(ctx, scope, options, request.Mutation, request, comment)
}

func (s *Service) setNativeArchiveCommand(ctx context.Context, scope hubscope.NativeScope, item string, request archiveIssueRequest, archived bool) (json.RawMessage, error) {
	operation := "restore"
	if archived {
		operation = "archive"
	}
	options := hubapi.NativeCommandOptions{OperationID: "POST /api/v2/organizations/" + string(scope.Organization) + "/projects/" + string(scope.Project) + "/work-items/" + item + "/" + operation, Item: item, RequireLease: true, Feature: "collaboration", Completion: archived}
	if s.config.TenantRepository == nil {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	return s.executeWorkItemRecordMutation(ctx, scope, options, request.Mutation, workItemArchive{archiveIssueRequest: request, Archived: archived}, "")
}

func (s *Service) nativeWorkObservation(ctx context.Context, scope hubscope.NativeScope, item string) (tracker.NativeIssue, error) {
	return s.readWorkItem(ctx, scope, item)
}

func (s *Service) nativeWorkComments(ctx context.Context, scope hubscope.NativeScope, item string, limit int, cursor string) (tracker.Page[tracker.NativeComment], error) {
	params := url.Values{"limit": {strconv.Itoa(limit)}, "cursor": {cursor}}
	return s.readComments(ctx, scope, item, params)
}

func (s *Service) operatorCreateNativeWork(ctx context.Context, scope hubscope.NativeScope, request tracker.CreateIssue) (json.RawMessage, error) {
	project, err := s.ReadProjectRecord(ctx, scope)
	if err != nil {
		return nil, err
	}
	states := project.States
	if request.State == "" && request.GitHubIssueURL == "" {
		request.State = defaultNativeIssueState(states)
	}
	return s.CreateNativeIssueCommand(ctx, scope, request)
}

func (s *Service) operatorNativeWork(ctx context.Context, scope hubscope.NativeScope, name string, request operatortool.WorkArguments) (json.RawMessage, error) {
	command := tracker.MutationForContext(ctx, "")
	if request.Target == "pr" {
		return nil, hubapi.NativePublicInvalid("application service is unavailable")
	}
	current, err := s.nativeWorkObservation(ctx, scope, request.Identifier)
	if err != nil {
		return nil, err
	}
	if current.Profile == "github_compatible" {
		return s.operatorCompatibilityWork(ctx, scope, name, request, command)
	}
	switch name {
	case operatortool.TransferItem:
		return s.transferNativeSourceCommand(ctx, scope, request.Identifier, sourceTransferRequest{Mutation: command, ExpectedRevision: tracker.Revision(request.ExpectedRevision), VersionID: request.VersionID, DestinationRunnerID: request.DestinationRunnerID})
	case operatortool.EditItem:
		return s.updateNativeIssueCommand(ctx, scope, request.Identifier, tracker.UpdateIssue{Mutation: command, ExpectedRevision: tracker.Revision(request.ExpectedRevision), Type: request.Type, Title: request.Title, Body: request.Body, Labels: request.Labels, Assignees: request.Assignees, Priority: tracker.SetPriority(request.Priority)})
	case operatortool.AddComment:
		return s.createNativeCommentCommand(ctx, scope, request.Identifier, tracker.CreateComment{Mutation: command, Body: *request.Body})
	case operatortool.VerifyFix:
		return s.verifyNativeIssueCommand(ctx, scope, request.Identifier, tracker.VerifyFix{Mutation: command, ExpectedRevision: tracker.Revision(request.ExpectedRevision), Result: request.Result, Comment: request.Comment})
	case operatortool.EditComment:
		if request.ExpectedRevision <= 0 {
			return nil, hubapi.NativePublicInvalid("expected revision is required")
		}
		return s.updateNativeCommentCommand(ctx, scope, request.Identifier, request.CommentID, tracker.UpdateComment{Mutation: command, ExpectedRevision: tracker.Revision(request.ExpectedRevision), Body: *request.Body})
	case operatortool.SetDependency:
		if request.ExpectedRevision <= 0 {
			return nil, hubapi.NativePublicInvalid("expected revision is required")
		}
		return s.changeNativeDependencyCommand(ctx, scope, request.Identifier, tracker.DependencyMutation{Mutation: command, ExpectedRevision: tracker.Revision(request.ExpectedRevision), RelatedWorkItemID: tracker.NativeWorkItemID(request.Related), RelationshipType: request.RelationshipType, Operation: request.Operation})
	case operatortool.RestoreItem:
		return s.setNativeArchiveCommand(ctx, scope, request.Identifier, archiveIssueRequest{Mutation: command, ExpectedRevision: tracker.Revision(request.ExpectedRevision)}, false)
	case operatortool.OrderItem, operatortool.SetQueuePriority:
		return nil, &hubapi.NativeError{Code: "invalid_request", Message: "Queue ordering and priority overrides require a GitHub-compatible project; native projects use issue priority", Status: http.StatusUnprocessableEntity, PublicMessage: true}
	default:
		return nil, hubapi.NativePublicInvalid("application service is unavailable")
	}
}

func (s *Service) operatorCompatibilityWork(ctx context.Context, scope hubscope.NativeScope, name string, request operatortool.WorkArguments, command tracker.Mutation) (json.RawMessage, error) {
	if s.config.TenantRepository == nil {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	record, _, err := s.ReadWorkItemRecord(ctx, scope, request.Identifier)
	if err != nil {
		return nil, err
	}
	switch name {
	case operatortool.OrderItem, operatortool.SetQueuePriority:
		return s.mutateQueueRecord(ctx, scope, name, request, command)
	case operatortool.SetDependency:
		return s.mutateCompatibilityDependency(ctx, scope, record, request, command)
	default:
		return nil, hubapi.NativePublicInvalid("application service is unavailable")
	}
}
