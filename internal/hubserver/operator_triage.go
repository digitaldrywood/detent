package hubserver

import (
	"context"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (e nativeOperatorExecutor) executeTriageTool(ctx context.Context, call operatortool.Call) (operatortool.Result, error) {
	switch call.Name {
	case operatortool.CreateTriageSession:
		req, err := operatortool.DecodeCreateTriageSession(call.Arguments)
		if err != nil {
			return operatortool.Result{}, err
		}
		scope, err := e.resolveTriageMCPScope(ctx, req.ProjectID, call.Name)
		if err != nil {
			return operatortool.Result{}, err
		}
		resp, err := e.service.createTriageSessionCommand(ctx, scope, TriageCreateRequest{
			RequestID:  req.RequestID,
			Title:      req.Title,
			SourceKind: req.SourceKind,
		})
		if err != nil {
			return operatortool.Result{}, safeNativeWorkError(err)
		}
		if len(resp.Items) > 0 {
			resp, err = e.service.getTriageSessionPageCommand(ctx, scope, resp.Session.ID, TriageSessionReadOptions{
				Limit:            operatortool.MaxTriageItemsPageLimit,
				CompactIssues:    true,
				MaxResponseBytes: operatortool.MaxResultBytes - 4096,
			})
			if err != nil {
				return operatortool.Result{}, safeNativeWorkError(err)
			}
		}
		return operatortool.EncodeResult(resp)

	case operatortool.UpsertTriageItems:
		req, err := operatortool.DecodeUpsertTriageItems(call.Arguments)
		if err != nil {
			return operatortool.Result{}, err
		}
		scope, err := e.resolveTriageMCPScope(ctx, req.ProjectID, call.Name)
		if err != nil {
			return operatortool.Result{}, err
		}
		items := make([]TriageUpsertItemInput, 0, len(req.Items))
		for _, item := range req.Items {
			items = append(items, TriageUpsertItemInput{
				WorkItemID:        item.WorkItemID,
				BucketKey:         item.BucketKey,
				BucketLabel:       item.BucketLabel,
				BucketOrder:       item.BucketOrder,
				ItemOrder:         item.ItemOrder,
				AISummary:         item.AISummary,
				AIRecommendation:  item.AIRecommendation,
				AIRationale:       item.AIRationale,
				AITargetProjectID: item.AITargetProjectID,
				StagedPriority:    item.StagedPriority,
				StagedNote:        item.StagedNote,
			})
		}
		resp, err := e.service.upsertTriageItemsCommand(ctx, scope, req.SessionID, TriageUpsertItemsRequest{
			RequestID: req.RequestID,
			Items:     items,
		})
		if err != nil {
			return operatortool.Result{}, safeNativeWorkError(err)
		}
		return operatortool.EncodeResult(resp)

	case operatortool.GetTriageSession:
		req, err := operatortool.DecodeGetTriageSession(call.Arguments)
		if err != nil {
			return operatortool.Result{}, err
		}
		scope, err := e.resolveTriageMCPScope(ctx, req.ProjectID, call.Name)
		if err != nil {
			return operatortool.Result{}, err
		}
		resp, err := e.service.getTriageSessionPageCommand(ctx, scope, req.SessionID, TriageSessionReadOptions{
			BucketKey:        req.BucketKey,
			Cursor:           req.Cursor,
			Limit:            req.Limit,
			CompactIssues:    true,
			MaxResponseBytes: operatortool.MaxResultBytes - 4096,
		})
		if err != nil {
			return operatortool.Result{}, safeNativeWorkError(err)
		}
		return operatortool.EncodeResult(resp)

	case operatortool.ListTriageSessions:
		req, err := operatortool.DecodeListTriageSessions(call.Arguments)
		if err != nil {
			return operatortool.Result{}, err
		}
		scope, err := e.resolveTriageMCPScope(ctx, req.ProjectID, call.Name)
		if err != nil {
			return operatortool.Result{}, err
		}
		resp, err := e.service.listTriageSessionsCommand(ctx, scope, req.Status, req.Limit)
		if err != nil {
			return operatortool.Result{}, safeNativeWorkError(err)
		}
		return operatortool.EncodeResult(resp)

	default:
		return operatortool.Result{}, operatortool.ErrUnknownTool
	}
}

func (e nativeOperatorExecutor) resolveTriageMCPScope(ctx context.Context, projectID, action string) (hubscope.NativeScope, error) {
	// Triage sessions require issue write/move grants and are completely hidden from Reporters.
	ctx, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeWrite, Action: action, ProjectID: projectID})
	if err != nil {
		return hubscope.NativeScope{}, err
	}
	resolve, ok := ctx.Value(hubscope.NativeOperatorScopeKey{}).(func(context.Context) (hubscope.NativeScope, error))
	if !ok {
		return hubscope.NativeScope{}, operatortool.ErrAccessDenied
	}
	scope, err := resolve(ctx)
	if err != nil {
		return hubscope.NativeScope{}, operatortool.ErrAccessDenied
	}
	if scope.Credential.HostedRole == "reporter" {
		return hubscope.NativeScope{}, operatortool.ErrAccessDenied
	}
	scope.Project = tracker.ProjectID(projectID)
	return scope, nil
}
