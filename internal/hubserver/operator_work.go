package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/explain"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/receiptstore"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type nativeOperatorExecutor struct{ service *Service }

func (e nativeOperatorExecutor) ListTools(ctx context.Context) ([]operatortool.Definition, error) {
	if _, err := e.service.authorizeCatalog(ctx, operatortool.Requirement{Scope: apikey.ScopeRead}); err != nil {
		return nil, err
	}
	definitions := []operatortool.Definition{}
	catalog, err := operatorCatalog(ctx)
	if err != nil {
		return nil, err
	}
	if catalog.credential.HostedRole != "account" {
		names := (operatorWorkReads{}).WorkReadNames(ctx)
		for _, definition := range operatortool.WorkReadCatalog() {
			if slices.Contains(names, definition.Name) {
				definitions = append(definitions, definition)
			}
		}
		definition, _ := operatortool.Lookup(operatortool.ExplainItem)
		definitions = append(definitions, definition)
		for _, name := range []string{operatortool.BoardState, operatortool.Dashboard, operatortool.WorkBoard, operatortool.WaitForChanges} {
			definition, _ := operatortool.Lookup(name)
			definitions = append(definitions, definition)
		}
	}
	for _, definition := range operatortool.CommandCatalog() {
		switch definition.Name {
		case operatortool.StopRun, operatortool.MoveItem, operatortool.BulkMoveItems, operatortool.BulkEditItems, operatortool.FileIssue, operatortool.EditItem, operatortool.AddComment, operatortool.EditComment, operatortool.SetDependency, operatortool.RestoreItem, operatortool.OrderItem, operatortool.SetQueuePriority, operatortool.TransferItem, operatortool.VerifyFix:
			if _, err := e.service.authorizeCatalog(ctx, operatortool.Requirement{Scope: apikey.ScopeWrite, ResourceKind: "work_item", Action: definition.Name}); err == nil {
				definitions = append(definitions, definition)
			}
		case operatortool.CreateTriageSession, operatortool.UpdateTriageSession, operatortool.UpsertTriageItems, operatortool.UpdateTriageItemStage, operatortool.ClearTriageBucket, operatortool.ApplyTriageSession, operatortool.AnalyzeTriageSession, operatortool.GetTriageSession, operatortool.ListTriageSessions:
			if catalog.credential.HostedRole != "reporter" {
				if _, err := e.service.authorizeCatalog(ctx, operatortool.Requirement{Scope: apikey.ScopeWrite, ResourceKind: "work_item", Action: definition.Name}); err == nil {
					definitions = append(definitions, definition)
				}
			}
		case operatortool.ListComments:
			definitions = append(definitions, definition)
		}
	}
	if e.service.hostedShared() {
		for _, definition := range operatortool.AttachmentCatalog() {
			if _, err := e.service.authorizeCatalog(ctx, operatortool.Requirement{Scope: apikey.ScopeWrite, ResourceKind: "work_item", Action: definition.Name}); err == nil || definition.Annotations.ReadOnly {
				definitions = append(definitions, definition)
			}
		}
	}
	return definitions, nil
}

func (e nativeOperatorExecutor) Execute(ctx context.Context, call operatortool.Call) (result operatortool.Result, resultErr error) {
	ctx = e.service.freshRunDetailContext(ctx)
	defer func() {
		if resultErr != nil {
			resultErr = fmt.Errorf("%s: %w", strings.ReplaceAll(call.Name, "_", " "), resultErr)
		}
	}()
	if call.Name == operatortool.BoardState || call.Name == operatortool.Dashboard {
		return e.service.executeBoardRead(ctx, call)
	}
	if call.Name == operatortool.WorkBoard {
		return e.service.executeWorkBoard(ctx, call)
	}
	if call.Name == operatortool.WaitForChanges {
		return e.service.executeWaitForChanges(ctx, call)
	}
	if operatortool.IsAttachmentTool(call.Name) && call.Name != operatortool.UploadAttachment {
		return e.attachmentOperation(ctx, call)
	}
	if call.Name == operatortool.StopRun {
		return e.stopRun(ctx, call)
	}
	if call.Name == operatortool.MoveItem {
		return e.workflowTransition(ctx, call)
	}
	if call.Name == operatortool.BulkMoveItems {
		return e.bulkWorkflowTransition(ctx, call)
	}
	if call.Name == operatortool.BulkEditItems {
		return e.bulkEditItems(ctx, call)
	}
	if operatortool.IsTriageTool(call.Name) {
		return e.executeTriageTool(ctx, call)
	}
	if operatortool.IsWorkRead(call.Name) || call.Name == operatortool.ExplainItem {
		return operatortool.NewAuthorizedExecutor(operatortool.NewExecutor(operatortool.Dependencies{})).Execute(ctx, call)
	}
	definition, ok := operatortool.Lookup(call.Name)
	if !ok {
		return operatortool.Result{}, operatortool.ErrUnknownTool
	}
	resolver, ok := ctx.Value(hubscope.NativeOperatorScopeKey{}).(func(context.Context) (hubscope.NativeScope, error))
	if !ok {
		return operatortool.Result{}, operatortool.ErrAccessDenied
	}
	scopeRequired := apikey.ScopeWrite
	if definition.Annotations.ReadOnly {
		scopeRequired = apikey.ScopeRead
	}
	var selector struct {
		ProjectID string `json:"project_id"`
		RequestID string `json:"request_id"`
	}
	if len(call.Arguments) > operatortool.MaxArgumentBytes || json.Unmarshal(call.Arguments, &selector) != nil || selector.ProjectID == "" || len(selector.ProjectID) > 256 {
		return operatortool.Result{}, operatortool.ErrInvalidArguments
	}
	identity := operatortool.ConnectionIdentity(ctx)
	metadata := mutation.Metadata{PrincipalID: identity.PrincipalID, OrganizationID: identity.OrganizationID, ProjectID: selector.ProjectID, Action: call.Name, Source: "mcp", Confirmation: "none", CorrelationID: uuid.NewString()}
	outcome := "failed"
	if !definition.Annotations.ReadOnly {
		defer func() {
			metadata.RetryIdentity, metadata.InputHash = "", ""
			audit, _ := json.Marshal(struct { //nolint:errcheck // Audit metadata and outcome contain only strings.
				mutation.Metadata
				Outcome string `json:"outcome"`
			}{metadata, outcome})
			e.service.config.Logger.InfoContext(ctx, "operator mutation", "audit", string(audit))
		}()
	}
	ctx, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: scopeRequired, Action: call.Name, ProjectID: selector.ProjectID})
	if err != nil {
		outcome = "denied"
		return operatortool.Result{}, err
	}
	scope, err := resolver(ctx)
	if err != nil {
		outcome = "denied"
		return operatortool.Result{}, operatortool.ErrAccessDenied
	}
	scope.Project = tracker.ProjectID(selector.ProjectID)
	metadata.ActorKind = scope.Actor().Kind
	metadata.ViaKey = scope.Actor().ViaKey
	scope.Action = call.Name
	if call.Name == operatortool.UploadAttachment {
		if !e.service.hostedShared() {
			return operatortool.Result{}, operatortool.ErrAccessDenied
		}
		if _, _, err := operatortool.DecodeAttachmentArguments(call.Arguments); err != nil {
			return operatortool.Result{}, err
		}
		outcome = "authorized"
		return operatortool.EncodeResult(struct {
			EntryUpload bool              `json:"entry_upload"`
			Mutation    mutation.Metadata `json:"mutation"`
		}{true, metadata})
	}
	var request operatortool.WorkArguments
	arguments := call.Arguments
	var fields map[string]json.RawMessage
	if json.Unmarshal(arguments, &fields) != nil || fields == nil {
		return operatortool.Result{}, operatortool.ErrInvalidArguments
	}
	if !definition.Annotations.ReadOnly {
		if strings.TrimSpace(selector.RequestID) == "" || len(selector.RequestID) > 128 {
			return operatortool.Result{}, operatortool.ErrInvalidArguments
		}
		delete(fields, "request_id")
		arguments, err = json.Marshal(fields)
		if err != nil {
			return operatortool.Result{}, operatortool.ErrInvalidArguments
		}
	}
	if operatortool.IsWorkTool(call.Name) && call.Name != operatortool.FileIssue {
		request, err = operatortool.DecodeWorkArguments(call.Name, arguments)
		if err != nil {
			return operatortool.Result{}, err
		}
		if (call.Name == operatortool.EditItem || call.Name == operatortool.SetDependency) && fields["expected_revision"] != nil {
			fields["expected_revision"], err = json.Marshal(strconv.FormatInt(request.ExpectedRevision, 10))
			if err != nil {
				return operatortool.Result{}, operatortool.ErrInvalidArguments
			}
		}
		if request.Target != "pr" {
			resolve := e.service.resolveOperatorNativeItem
			if definition.Annotations.ReadOnly || call.Name == operatortool.AddComment {
				resolve = e.service.resolveOperatorNativeReadItem
			}
			item, resolveErr := resolve(ctx, nil, scope, request.Identifier)
			if resolveErr != nil {
				if call.Name == operatortool.AddComment {
					if errors.Is(resolveErr, explain.ErrNotFound) {
						return operatortool.Result{}, operatortool.ErrAccessDenied
					}
					return operatortool.Result{}, hubSafeChangeError(resolveErr)
				}
				if definition.Annotations.ReadOnly || scope.Credential.HostedRole == "reporter" {
					return operatortool.Result{}, hubapi.SafeWorkReadError(resolveErr)
				}
				return operatortool.Result{}, hubSafeChangeError(resolveErr)
			}
			request.Identifier = string(item.WorkItemID)
			fields["identifier"], err = json.Marshal(request.Identifier)
			if err != nil {
				return operatortool.Result{}, operatortool.ErrInvalidArguments
			}
			if request.Related != "" && !strings.HasPrefix(request.Related, "wi_") {
				related, resolveErr := e.service.resolveOperatorNativeItem(ctx, nil, scope, request.Related)
				if resolveErr != nil {
					return operatortool.Result{}, hubSafeChangeError(resolveErr)
				}
				request.Related = string(related.WorkItemID)
				fields["related"], err = json.Marshal(request.Related)
				if err != nil {
					return operatortool.Result{}, operatortool.ErrInvalidArguments
				}
			}
		}
	}
	if !definition.Annotations.ReadOnly {
		arguments, err = json.Marshal(fields)
		if err != nil {
			return operatortool.Result{}, operatortool.ErrInvalidArguments
		}
		metadata, err = metadata.Bind(selector.RequestID, arguments)
		if err != nil {
			return operatortool.Result{}, operatortool.ErrInvalidArguments
		}
		// Audit is content-free. The command receipt, not this adapter, owns replay.
		ctx = mutation.WithContext(ctx, metadata)
	}
	var raw json.RawMessage
	if call.Name == operatortool.FileIssue {
		create, decodeErr := operatortool.DecodeFileIssue(arguments)
		if decodeErr != nil {
			return operatortool.Result{}, decodeErr
		}
		var priority *int
		if create.Priority != nil {
			level := *create.Priority - 1
			if level < 0 || level > 3 {
				return operatortool.Result{}, operatortool.ErrInvalidArguments
			}
			priority = &level
		}
		raw, err = e.service.operatorCreateNativeWork(ctx, scope, tracker.CreateIssue{Mutation: tracker.MutationForContext(ctx, ""), GitHubIssueURL: create.GitHubIssueURL, ChallengeToken: create.ChallengeToken, NotDuplicateOf: create.NotDuplicateOf, RelatedTo: create.RelatedTo, Type: create.Type, ReportContext: create.ReportContext, Title: create.Title, Body: create.Description, State: create.State, Labels: create.Labels, Assignees: create.Assignees, Priority: priority})
	} else if operatortool.IsWorkTool(call.Name) {
		metadata.ResourceID = request.Identifier
		if definition.Annotations.ReadOnly {
			if call.Name != operatortool.ListComments {
				return operatortool.Result{}, operatortool.ErrSnapshotUnavailable
			}
			if request.Limit == 0 {
				request.Limit = 50
			}
			page, readErr := e.service.nativeWorkComments(ctx, scope, request.Identifier, request.Limit, request.Cursor)
			if readErr != nil {
				return operatortool.Result{}, hubapi.SafeWorkReadError(readErr)
			}
			raw, err = json.Marshal(page)
		} else {
			raw, err = e.service.operatorNativeWork(ctx, scope, call.Name, request)
		}
	} else {
		return operatortool.Result{}, operatortool.ErrSnapshotUnavailable
	}
	if err != nil {
		if call.Name == operatortool.AddComment {
			return operatortool.Result{}, hubSafeChangeError(err)
		}
		return operatortool.Result{}, safeNativeWorkError(fmt.Errorf("execute work command: %w", err))
	}
	outcome = "succeeded"
	metadata.RetryIdentity, metadata.InputHash = "", ""
	var resource struct {
		WorkItemID json.RawMessage  `json:"work_item_id"`
		Revision   tracker.Revision `json:"revision,string"`
		ID         string           `json:"comment_id"`
	}
	if err := json.Unmarshal(raw, &resource); err != nil {
		return operatortool.Result{}, operatortool.ErrSnapshotUnavailable
	}
	// Compatibility command receipts carry their internal numeric identity;
	// the caller's already-owned native alias remains the portable resource ID.
	var resourceID string
	if err := json.Unmarshal(resource.WorkItemID, &resourceID); err != nil {
		resourceID = request.Identifier
	}
	if resourceID == "" {
		resourceID = request.Identifier
	}
	resourceURL := "/api/v2/organizations/" + url.PathEscape(string(scope.Organization)) + "/projects/" + url.PathEscape(string(scope.Project)) + "/work-items/" + url.PathEscape(resourceID)
	if resource.ID != "" {
		resourceURL += "/comments#" + url.PathEscape(resource.ID)
	}
	content, err := json.Marshal(struct {
		CorrelationID string           `json:"correlation_id,omitempty"`
		ObservedAt    time.Time        `json:"observed_at"`
		ResourceID    string           `json:"resource_id"`
		URL           string           `json:"url"`
		Revision      tracker.Revision `json:"revision,omitempty,string"`
		CommentID     string           `json:"comment_id,omitempty"`
		Data          json.RawMessage  `json:"data"`
	}{metadata.CorrelationID, e.service.config.Clock(), resourceID, resourceURL, resource.Revision, resource.ID, raw})
	if err != nil {
		return operatortool.Result{}, operatortool.ErrSnapshotUnavailable
	}
	if resource.ID == "" && len(resource.WorkItemID) > 0 {
		return operatortool.EncodeWorkItemResult(json.RawMessage(content))
	}
	return operatortool.EncodeResult(json.RawMessage(content))
}

func operatorNativeConflict(err error) error {
	var projected *operatortool.ConflictError
	if errors.As(err, &projected) {
		return projected
	}
	var failure *hubapi.NativeError
	if !errors.As(err, &failure) || failure.Status != http.StatusConflict {
		return nil
	}
	switch failure.Code {
	case "revision_conflict":
		return &operatortool.ConflictError{Code: failure.Code, CurrentRevision: int64(failure.CurrentRevision)}
	case "stale_execution":
		if len(failure.Details) == 0 {
			return &operatortool.ConflictError{Code: failure.Code}
		}
		expected, current, _ := staleExecutionAttempts(err)
		return &operatortool.ConflictError{Code: failure.Code, Details: &operatortool.ConflictDetails{ExpectedAttemptID: conversationOptional(expected), CurrentAttemptID: conversationOptional(current)}}
	}
	return nil
}

func safeNativeWorkError(err error) error {
	if conflict := operatorNativeConflict(err); conflict != nil {
		return conflict
	}
	if errors.Is(err, receiptstore.ErrExpired) {
		err = commandResponseExpired()
	}
	var refusal *hubapi.NativeError
	if errors.As(err, &refusal) && refusal.PublicMessage {
		return &operatortool.RequestError{Code: refusal.Code, Message: refusal.Message}
	}
	if safe := hubSafeChangeError(err); !errors.Is(safe, operatortool.ErrServiceUnavailable) {
		return safe
	}
	return fmt.Errorf("%w: %w", operatortool.ErrSnapshotUnavailable, err)
}
