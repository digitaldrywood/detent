package hubserver

import (
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/genkitbackend"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/triagesessions"
	"github.com/digitaldrywood/detent/internal/runner"
)

type TriageSessionResponse = triagesessions.TriageSessionResponse
type TriageSessionReadOptions = triagesessions.TriageSessionReadOptions
type TriageSessionListResponse = triagesessions.TriageSessionListResponse
type TriageSessionItemView = triagesessions.TriageSessionItemView
type TriageIssueSummary = triagesessions.TriageIssueSummary
type TriageCreateRequest = triagesessions.TriageCreateRequest
type TriageUpdateRequest = triagesessions.TriageUpdateRequest
type TriageUpsertItemInput = triagesessions.TriageUpsertItemInput
type TriageUpsertItemsRequest = triagesessions.TriageUpsertItemsRequest
type TriageUpsertItemsResponse = triagesessions.TriageUpsertItemsResponse
type TriageStageEditRequest = triagesessions.TriageStageEditRequest
type TriageClearBucketRequest = triagesessions.TriageClearBucketRequest
type TriageApplyRequest = triagesessions.TriageApplyRequest
type TriageApplyItemResult = triagesessions.TriageApplyItemResult
type TriageApplyResponse = triagesessions.TriageApplyResponse
type TriageAnalyzeRequest = triagesessions.TriageAnalyzeRequest
type TriageAnalyzeSummaryResponse = triagesessions.TriageAnalyzeSummaryResponse
type LunaTriageProposal = triagesessions.LunaTriageProposal

func (s *Service) triageSessions() *triagesessions.Service {
	return triagesessions.New(triagesessions.Deps{
		Repository:                   func() tenantstore.Repository { return s.config.TenantRepository },
		Clock:                        s.config.Clock,
		RunDetailStore:               s.RunDetailStore,
		LunaBackend:                  s.triageLunaBackend,
		HostedOrganizationBase:       hostedOrganizationBase,
		AppOrganizationID:            s.appOrganizationID,
		AppCredential:                s.appCredential,
		AccessAuthority:              s.accessAuthority,
		AuthorizeNativeWorkflowScope: s.authorizeNativeWorkflowScope,
		NativeAPIError:               func(c echo.Context, err error) error { return s.NativeAPIError(c, err) },
		InvalidAPIRequest:            s.InvalidAPIRequest,
		HydrateCanonicalWorkItem:     s.HydrateCanonicalWorkItemRecord,
		ReadWorkItem:                 s.readWorkItem,
		ResolveOperatorNativeItem:    s.resolveOperatorNativeItem,
		CreateNativeIssue:            s.CreateNativeIssueCommand,
		UpdateNativeIssue:            s.updateNativeIssueCommand,
		TransitionNativeIssue:        s.transitionNativeIssueCommand,
		CreateNativeComment:          s.createNativeCommentCommand,
		ClassifyFallbackError: func(err error) *triagesessions.ApplyItemError {
			classified := classifyBulkItemError(safeNativeWorkError(err))
			if classified == nil {
				return nil
			}
			return &triagesessions.ApplyItemError{
				Code:            classified.Code,
				Message:         classified.Message,
				CurrentRevision: classified.CurrentRevision,
			}
		},
	})
}

func (s *Service) registerTriageRoutes(e *echo.Echo, middleware echo.MiddlewareFunc) {
	s.triageSessions().RegisterRoutes(e, middleware)
}

func (s *Service) triageLunaBackend() (runner.AgentBackend, string, error) {
	if s.config.Conversation != nil {
		if s.config.Conversation.Backend != nil {
			model := s.config.Conversation.Model
			if model == "" {
				model = genkitbackend.Model
			}
			return s.config.Conversation.Backend, model, nil
		}
		if s.config.Conversation.ModelBackend != nil {
			return s.config.Conversation.ModelBackend()
		}
	}
	return nil, "", &hubapi.NativeError{Code: "luna_unavailable", Message: "Luna is not configured on this Hub", Status: http.StatusServiceUnavailable, PublicMessage: true}
}
