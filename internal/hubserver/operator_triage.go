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
		resp, err := e.service.triageSessions().Create(ctx, scope, TriageCreateRequest{
			RequestID:  req.RequestID,
			Title:      req.Title,
			SourceKind: req.SourceKind,
		})
		if err != nil {
			return operatortool.Result{}, safeNativeWorkError(err)
		}
		if len(resp.Items) > 0 {
			resp, err = e.service.triageSessions().GetPage(ctx, scope, resp.Session.ID, TriageSessionReadOptions{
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
		resp, err := e.service.triageSessions().UpsertItems(ctx, scope, req.SessionID, TriageUpsertItemsRequest{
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
		resp, err := e.service.triageSessions().GetPage(ctx, scope, req.SessionID, TriageSessionReadOptions{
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

	case operatortool.UpdateTriageSession:
		req, err := operatortool.DecodeUpdateTriageSession(call.Arguments)
		if err != nil {
			return operatortool.Result{}, err
		}
		scope, err := e.resolveTriageMCPScope(ctx, req.ProjectID, call.Name)
		if err != nil {
			return operatortool.Result{}, err
		}
		session, err := e.service.triageSessions().Update(ctx, scope, req.SessionID, TriageUpdateRequest{
			Title:  req.Title,
			Status: req.Status,
		})
		if err != nil {
			return operatortool.Result{}, safeNativeWorkError(err)
		}
		return operatortool.EncodeResult(map[string]any{"session": session})

	case operatortool.UpdateTriageItemStage:
		req, err := operatortool.DecodeUpdateTriageItemStage(call.Arguments)
		if err != nil {
			return operatortool.Result{}, err
		}
		scope, err := e.resolveTriageMCPScope(ctx, req.ProjectID, call.Name)
		if err != nil {
			return operatortool.Result{}, err
		}
		item, err := e.service.triageSessions().UpdateItemStage(ctx, scope, req.SessionID, req.WorkItemID, TriageStageEditRequest{
			StagedAction:          req.StagedAction,
			StagedTargetProjectID: req.StagedTargetProjectID,
			StagedPriority:        req.StagedPriority,
			StagedNote:            req.StagedNote,
			DecisionOrigin:        req.DecisionOrigin,
		})
		if err != nil {
			return operatortool.Result{}, safeNativeWorkError(err)
		}
		return operatortool.EncodeResult(map[string]any{"item": item})

	case operatortool.ClearTriageBucket:
		req, err := operatortool.DecodeClearTriageBucket(call.Arguments)
		if err != nil {
			return operatortool.Result{}, err
		}
		scope, err := e.resolveTriageMCPScope(ctx, req.ProjectID, call.Name)
		if err != nil {
			return operatortool.Result{}, err
		}
		if err := e.service.triageSessions().ClearBucket(ctx, scope, req.SessionID, req.BucketKey); err != nil {
			return operatortool.Result{}, safeNativeWorkError(err)
		}
		session, err := e.service.triageSessions().GetSummary(ctx, scope, req.SessionID)
		if err != nil {
			return operatortool.Result{}, safeNativeWorkError(err)
		}
		return operatortool.EncodeResult(map[string]any{
			"session":    session,
			"bucket_key": req.BucketKey,
		})

	case operatortool.ApplyTriageSession:
		req, err := operatortool.DecodeApplyTriageSession(call.Arguments)
		if err != nil {
			return operatortool.Result{}, err
		}
		scope, err := e.resolveTriageMCPScope(ctx, req.ProjectID, call.Name)
		if err != nil {
			return operatortool.Result{}, err
		}
		resp, err := e.service.triageSessions().Apply(ctx, scope, req.SessionID, TriageApplyRequest{
			RequestID:       req.RequestID,
			BucketKey:       req.BucketKey,
			WorkItemIDs:     req.WorkItemIDs,
			RetryFailedOnly: req.RetryFailedOnly,
			Revisions:       req.Revisions,
			ExpectedActions: req.ExpectedActions,
		})
		if err != nil {
			return operatortool.Result{}, safeNativeWorkError(err)
		}
		return operatortool.EncodeResult(resp)

	case operatortool.AnalyzeTriageSession:
		req, err := operatortool.DecodeAnalyzeTriageSession(call.Arguments)
		if err != nil {
			return operatortool.Result{}, err
		}
		scope, err := e.resolveTriageMCPScope(ctx, req.ProjectID, call.Name)
		if err != nil {
			return operatortool.Result{}, err
		}
		resp, err := e.service.triageSessions().AnalyzeWithLunaSummary(ctx, scope, req.SessionID, TriageAnalyzeRequest{
			Scope: req.Scope,
			Limit: req.Limit,
			Focus: req.Focus,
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
		resp, err := e.service.triageSessions().List(ctx, scope, req.Status, req.Limit)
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
