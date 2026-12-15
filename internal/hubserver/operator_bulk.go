package hubserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/explain"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/receiptstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type BulkOperationResponse struct {
	CorrelationID  string           `json:"correlation_id,omitempty"`
	ObservedAt     time.Time        `json:"observed_at"`
	ProjectID      string           `json:"project_id"`
	SucceededCount int              `json:"succeeded_count"`
	FailedCount    int              `json:"failed_count"`
	Results        []BulkItemResult `json:"results"`
}

type BulkItemResult struct {
	Identifier string           `json:"identifier"`
	ResourceID string           `json:"resource_id,omitempty"`
	Status     string           `json:"status"`
	Revision   tracker.Revision `json:"revision,omitempty,string"`
	State      string           `json:"state,omitempty"`
	Error      *BulkItemError   `json:"error,omitempty"`
}

type BulkItemError struct {
	Code            string `json:"code"`
	Message         string `json:"message"`
	CurrentRevision int64  `json:"current_revision,omitempty"`
}

func bulkItemRequestID(toolName, projectID, batchRequestID string, index int, identifier string) string {
	var buf []byte
	for _, part := range []string{"detent-bulk-v1", toolName, projectID, batchRequestID, strconv.Itoa(index), identifier} {
		buf = strconv.AppendInt(buf, int64(len(part)), 10)
		buf = append(buf, ':')
		buf = append(buf, part...)
		buf = append(buf, 0)
	}
	sum := sha256.Sum256(buf)
	return "bulk_" + hex.EncodeToString(sum[:])
}

func (e nativeOperatorExecutor) bulkWorkflowTransition(ctx context.Context, call operatortool.Call) (operatortool.Result, error) {
	request, err := operatortool.DecodeBulkMoveItems(call.Arguments)
	if err != nil {
		return operatortool.Result{}, err
	}
	ctx, err = operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeWrite, Action: operatortool.BulkMoveItems, ProjectID: request.ProjectID})
	if err != nil {
		return operatortool.Result{}, err
	}
	resolve, ok := ctx.Value(hubscope.NativeOperatorScopeKey{}).(func(context.Context) (hubscope.NativeScope, error))
	if !ok {
		return operatortool.Result{}, operatortool.ErrAccessDenied
	}
	scope, err := resolve(ctx)
	if err != nil {
		return operatortool.Result{}, workflowSafeError(err)
	}
	scope.Project = tracker.ProjectID(request.ProjectID)
	failureOp := nativeOperation(scope, "POST", "/bulk/"+operatortool.BulkMoveItems+"/failure")
	response := BulkOperationResponse{
		CorrelationID: hubapi.NewID("mcp"),
		ObservedAt:    e.service.config.Clock(),
		ProjectID:     request.ProjectID,
		Results:       make([]BulkItemResult, 0, len(request.Items)),
	}
	for i, item := range request.Items {
		if err := ctx.Err(); err != nil {
			return operatortool.Result{}, err
		}
		itemRequestID := bulkItemRequestID(operatortool.BulkMoveItems, request.ProjectID, request.RequestID, i, item.Identifier)
		itemArgs := operatortool.MoveItemArguments{
			ProjectID:        request.ProjectID,
			RequestID:        itemRequestID,
			Identifier:       item.Identifier,
			TargetState:      item.TargetState,
			ReasonDetail:     item.ReasonDetail,
			ExpectedRevision: item.ExpectedRevision,
			WorkflowLabel:    item.WorkflowLabel,
		}
		itemHash, err := hubapi.CommandHash(itemArgs)
		if err != nil {
			response.Results = append(response.Results, BulkItemResult{
				Identifier: item.Identifier,
				Status:     "error",
				Error:      classifyBulkItemError(operatortool.ErrInvalidArguments),
			})
			response.FailedCount++
			continue
		}
		if replayedErr, found, replayErr := e.service.bulkItemFailureReceipt(ctx, scope, failureOp, itemRequestID, itemHash); replayErr != nil {
			response.Results = append(response.Results, BulkItemResult{
				Identifier: item.Identifier,
				Status:     "error",
				Error:      classifyBulkItemError(replayErr),
			})
			response.FailedCount++
			continue
		} else if found && !e.service.hasBulkSuccessReceipt(ctx, scope, operatortool.BulkMoveItems, item.Identifier, itemRequestID) {
			response.Results = append(response.Results, BulkItemResult{
				Identifier: item.Identifier,
				Status:     "error",
				Error:      replayedErr,
			})
			response.FailedCount++
			continue
		}
		rawArgs, err := json.Marshal(itemArgs)
		if err != nil {
			response.Results = append(response.Results, BulkItemResult{
				Identifier: item.Identifier,
				Status:     "error",
				Error:      classifyBulkItemError(operatortool.ErrInvalidArguments),
			})
			response.FailedCount++
			continue
		}
		itemResult, err := e.workflowTransition(ctx, operatortool.Call{Name: operatortool.MoveItem, Arguments: rawArgs})
		if err != nil {
			itemErr := classifyBulkItemError(err)
			if isDefinitiveBulkFailure(itemErr) {
				if storeErr := e.service.storeBulkItemFailureReceipt(ctx, scope, failureOp, itemRequestID, itemHash, itemErr); storeErr != nil {
					return operatortool.Result{}, operatortool.ErrServiceUnavailable
				}
			}
			response.Results = append(response.Results, BulkItemResult{
				Identifier: item.Identifier,
				Status:     "error",
				Error:      itemErr,
			})
			response.FailedCount++
			continue
		}
		var receipt struct {
			Data tracker.NativeIssue `json:"data"`
		}
		if err := json.Unmarshal(itemResult.Content, &receipt); err != nil {
			response.Results = append(response.Results, BulkItemResult{
				Identifier: item.Identifier,
				Status:     "error",
				Error:      classifyBulkItemError(operatortool.ErrServiceUnavailable),
			})
			response.FailedCount++
			continue
		}
		response.Results = append(response.Results, BulkItemResult{
			Identifier: item.Identifier,
			ResourceID: string(receipt.Data.WorkItemID),
			Status:     "ok",
			Revision:   receipt.Data.Revision,
			State:      receipt.Data.State,
		})
		response.SucceededCount++
	}
	return operatortool.EncodeResult(response)
}

func (e nativeOperatorExecutor) bulkEditItems(ctx context.Context, call operatortool.Call) (operatortool.Result, error) {
	request, err := operatortool.DecodeBulkEditItems(call.Arguments)
	if err != nil {
		return operatortool.Result{}, err
	}
	ctx, err = operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeWrite, Action: operatortool.BulkEditItems, ProjectID: request.ProjectID})
	if err != nil {
		return operatortool.Result{}, err
	}
	resolve, ok := ctx.Value(hubscope.NativeOperatorScopeKey{}).(func(context.Context) (hubscope.NativeScope, error))
	if !ok {
		return operatortool.Result{}, operatortool.ErrAccessDenied
	}
	scope, err := resolve(ctx)
	if err != nil {
		return operatortool.Result{}, operatortool.ErrAccessDenied
	}
	scope.Project = tracker.ProjectID(request.ProjectID)
	failureOp := nativeOperation(scope, "POST", "/bulk/"+operatortool.BulkEditItems+"/failure")
	response := BulkOperationResponse{
		CorrelationID: hubapi.NewID("mcp"),
		ObservedAt:    e.service.config.Clock(),
		ProjectID:     request.ProjectID,
		Results:       make([]BulkItemResult, 0, len(request.Items)),
	}
	for i, item := range request.Items {
		if err := ctx.Err(); err != nil {
			return operatortool.Result{}, err
		}
		itemRequestID := bulkItemRequestID(operatortool.BulkEditItems, request.ProjectID, request.RequestID, i, item.Identifier)
		itemHash, err := hubapi.CommandHash(item)
		if err != nil {
			response.Results = append(response.Results, BulkItemResult{
				Identifier: item.Identifier,
				Status:     "error",
				Error:      classifyBulkItemError(operatortool.ErrInvalidArguments),
			})
			response.FailedCount++
			continue
		}
		if replayedErr, found, replayErr := e.service.bulkItemFailureReceipt(ctx, scope, failureOp, itemRequestID, itemHash); replayErr != nil {
			response.Results = append(response.Results, BulkItemResult{
				Identifier: item.Identifier,
				Status:     "error",
				Error:      classifyBulkItemError(replayErr),
			})
			response.FailedCount++
			continue
		} else if found && !e.service.hasBulkSuccessReceipt(ctx, scope, operatortool.BulkEditItems, item.Identifier, itemRequestID) {
			response.Results = append(response.Results, BulkItemResult{
				Identifier: item.Identifier,
				Status:     "error",
				Error:      replayedErr,
			})
			response.FailedCount++
			continue
		}
		issue, err := e.executeBulkEditItem(ctx, request.ProjectID, itemRequestID, item)
		if err != nil {
			itemErr := classifyBulkItemError(err)
			if isDefinitiveBulkFailure(itemErr) {
				if storeErr := e.service.storeBulkItemFailureReceipt(ctx, scope, failureOp, itemRequestID, itemHash, itemErr); storeErr != nil {
					return operatortool.Result{}, operatortool.ErrServiceUnavailable
				}
			}
			response.Results = append(response.Results, BulkItemResult{
				Identifier: item.Identifier,
				Status:     "error",
				Error:      itemErr,
			})
			response.FailedCount++
			continue
		}
		response.Results = append(response.Results, BulkItemResult{
			Identifier: item.Identifier,
			ResourceID: string(issue.WorkItemID),
			Status:     "ok",
			Revision:   issue.Revision,
			State:      issue.State,
		})
		response.SucceededCount++
	}
	return operatortool.EncodeResult(response)
}

func (e nativeOperatorExecutor) executeBulkEditItem(ctx context.Context, projectID, itemRequestID string, item operatortool.BulkEditItemTarget) (tracker.NativeIssue, error) {
	resolver, ok := ctx.Value(hubscope.NativeOperatorScopeKey{}).(func(context.Context) (hubscope.NativeScope, error))
	if !ok {
		return tracker.NativeIssue{}, operatortool.ErrAccessDenied
	}
	identity := operatortool.ConnectionIdentity(ctx)
	metadata := mutation.Metadata{
		PrincipalID:    identity.PrincipalID,
		OrganizationID: identity.OrganizationID,
		ProjectID:      projectID,
		Action:         operatortool.EditItem,
		Source:         "mcp",
		Confirmation:   "none",
		CorrelationID:  uuid.NewString(),
	}
	outcome := "failed"
	defer func() {
		if e.service.config.Logger == nil {
			return
		}
		metadata.RetryIdentity, metadata.InputHash = "", ""
		if audit, marshalErr := json.Marshal(struct {
			mutation.Metadata
			Outcome string `json:"outcome"`
		}{metadata, outcome}); marshalErr == nil {
			e.service.config.Logger.InfoContext(ctx, "operator mutation", "audit", string(audit))
		}
	}()
	ctx, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeWrite, Action: operatortool.EditItem, ProjectID: projectID})
	if err != nil {
		outcome = "denied"
		return tracker.NativeIssue{}, err
	}
	scope, err := resolver(ctx)
	if err != nil {
		outcome = "denied"
		return tracker.NativeIssue{}, operatortool.ErrAccessDenied
	}
	scope.Project = tracker.ProjectID(projectID)
	metadata.ActorKind = scope.Actor().Kind
	metadata.ViaKey = scope.Actor().ViaKey
	scope.Action = operatortool.EditItem

	resolved, resolveErr := e.service.resolveOperatorNativeItem(ctx, nil, scope, item.Identifier)
	if resolveErr != nil {
		if scope.Credential.HostedRole == "reporter" {
			return tracker.NativeIssue{}, hubapi.SafeWorkReadError(resolveErr)
		}
		return tracker.NativeIssue{}, hubSafeChangeError(resolveErr)
	}
	workItemID := string(resolved.WorkItemID)
	metadata.ResourceID = workItemID

	canonicalItem := item
	canonicalItem.Identifier = workItemID
	canonicalRaw, err := json.Marshal(canonicalItem)
	if err != nil {
		return tracker.NativeIssue{}, operatortool.ErrInvalidArguments
	}
	metadata, err = metadata.Bind(itemRequestID, canonicalRaw)
	if err != nil {
		return tracker.NativeIssue{}, operatortool.ErrInvalidArguments
	}
	ctx = mutation.WithContext(ctx, metadata)

	current, err := e.service.nativeWorkObservation(ctx, scope, workItemID)
	if err != nil {
		return tracker.NativeIssue{}, safeNativeWorkError(fmt.Errorf("execute work command: %w", err))
	}
	if current.Profile == "github_compatible" {
		return tracker.NativeIssue{}, safeNativeWorkError(hubapi.NativePublicInvalid("application service is unavailable"))
	}
	raw, err := e.service.updateNativeIssueCommand(ctx, scope, workItemID, tracker.UpdateIssue{
		Mutation:         tracker.MutationForContext(ctx, ""),
		ExpectedRevision: tracker.Revision(item.ExpectedRevision),
		Type:             item.Type,
		Title:            item.Title,
		Body:             item.Body,
		Labels:           item.Labels,
		AddLabels:        item.AddLabels,
		RemoveLabels:     item.RemoveLabels,
		Assignees:        item.Assignees,
		Priority:         tracker.SetPriority(item.Priority),
	})
	if err != nil {
		return tracker.NativeIssue{}, safeNativeWorkError(fmt.Errorf("execute work command: %w", err))
	}
	var issue tracker.NativeIssue
	if err := json.Unmarshal(raw, &issue); err != nil {
		return tracker.NativeIssue{}, operatortool.ErrSnapshotUnavailable
	}
	outcome = "succeeded"
	return issue, nil
}

func classifyBulkItemError(err error) *BulkItemError {
	var conflict *operatortool.ConflictError
	if errors.As(err, &conflict) {
		code := conflict.Code
		if code == "" {
			code = "conflict"
		}
		return &BulkItemError{
			Code:            code,
			Message:         conflict.Error(),
			CurrentRevision: conflict.CurrentRevision,
		}
	}
	var reqErr *operatortool.RequestError
	if errors.As(err, &reqErr) {
		code := reqErr.Code
		if code == "" {
			code = "invalid_request"
		}
		return &BulkItemError{Code: code, Message: reqErr.Message}
	}
	if errors.Is(err, operatortool.ErrAccessDenied) {
		return &BulkItemError{Code: "access_denied", Message: operatortool.ErrAccessDenied.Error()}
	}
	if errors.Is(err, explain.ErrNotFound) {
		return &BulkItemError{Code: "not_found", Message: "Work item not found"}
	}
	if errors.Is(err, mutation.ErrConflict) {
		return &BulkItemError{Code: "conflict", Message: "Resource has changed"}
	}
	if errors.Is(err, operatortool.ErrInvalidArguments) {
		return &BulkItemError{Code: "invalid_request", Message: operatortool.ErrInvalidArguments.Error()}
	}
	return &BulkItemError{Code: "service_unavailable", Message: operatortool.ErrServiceUnavailable.Error()}
}

func isDefinitiveBulkFailure(itemErr *BulkItemError) bool {
	if itemErr == nil {
		return false
	}
	switch itemErr.Code {
	case "revision_conflict":
		return itemErr.CurrentRevision > 0
	case "transition_not_allowed", "invalid_request", "access_denied", "not_found":
		return true
	default:
		return false
	}
}

func (s *Service) bulkItemFailureReceipt(ctx context.Context, scope hubscope.NativeScope, operation, key, hash string) (*BulkItemError, bool, error) {
	if s.config.TenantRepository == nil {
		return nil, false, nil
	}
	var receipt eventstore.Receipt
	err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		receipt, err = r.ReplayReceipt(ctx, scope.Credential.ID, operation, key)
		return err
	})
	if errors.Is(err, corestore.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if receipt.RequestHash != hash {
		return nil, false, mutation.ErrConflict
	}
	raw, err := eventstore.NewContent(s.RunDetailStore()).Receipt(ctx, receipt)
	if err != nil {
		return nil, false, err
	}
	var itemErr BulkItemError
	if err := json.Unmarshal(raw, &itemErr); err != nil {
		return nil, false, operatortool.ErrServiceUnavailable
	}
	return &itemErr, true, nil
}

func (s *Service) storeBulkItemFailureReceipt(ctx context.Context, scope hubscope.NativeScope, operation, key, hash string, itemErr *BulkItemError) error {
	if s.config.TenantRepository == nil || itemErr == nil {
		return nil
	}
	raw, err := json.Marshal(itemErr)
	if err != nil {
		return err
	}
	now := s.config.Clock().UTC()
	prepared, err := eventstore.NewContent(s.RunDetailStore()).PrepareReceipt(ctx, eventstore.Receipt{
		OrganizationID:        scope.Organization,
		ActorID:               scope.Credential.ID,
		Operation:             operation,
		CommandKey:            key,
		RequestHash:           hash,
		CreatedAt:             now,
		ResponseReplayUntilNs: now.Add(receiptstore.ReplayRetention).UnixNano(),
	}, raw)
	if err != nil {
		return err
	}
	return s.config.TenantRepository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.PutReceipt(ctx, prepared)
		return err
	})
}

func (s *Service) hasBulkSuccessReceipt(ctx context.Context, scope hubscope.NativeScope, toolName, identifier, key string) bool {
	if s.config.TenantRepository == nil {
		return false
	}
	var workItemID string
	switch toolName {
	case operatortool.BulkMoveItems:
		issue, err := s.resolveWorkflowItem(ctx, scope, identifier)
		if err != nil {
			return false
		}
		workItemID = string(issue.WorkItemID)
	case operatortool.BulkEditItems:
		item, err := s.resolveOperatorNativeItem(ctx, nil, scope, identifier)
		if err != nil {
			return false
		}
		workItemID = string(item.WorkItemID)
	default:
		return false
	}
	var successOp string
	if toolName == operatortool.BulkMoveItems {
		successOp = nativeOperation(scope, http.MethodPost, "/work-items/"+workItemID+"/workflow")
	} else {
		successOp = "PATCH /api/v2/organizations/" + string(scope.Organization) + "/projects/" + string(scope.Project) + "/work-items/" + workItemID
	}
	err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		_, err := r.ReplayReceipt(ctx, scope.Credential.ID, successOp, key)
		return err
	})
	return err == nil
}
