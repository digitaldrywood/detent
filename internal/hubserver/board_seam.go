package hubserver

import (
	"context"
	"net/url"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/boardops"
	"github.com/digitaldrywood/detent/internal/hubserver/boardview"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workitemchange"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const BoardMaintenanceBytes = hubmaintenance.ByteLimit

type workBoardView = boardops.WorkBoardView
type workBoardRequest = boardops.WorkBoardRequest

func (s *Service) boardOps() *boardops.Service {
	return boardops.New(boardops.Deps{
		TenantRepository:                   s.config.TenantRepository,
		AccessRepository:                   s.config.AccessRepository,
		Clock:                              s.config.Clock,
		Logger:                             s.config.Logger,
		SecretKeys:                         s.config.SecretKeys,
		Hosted:                             s.config.Hosted != nil,
		AccessCache:                        &s.boardAccess,
		AppOrganizationID:                  s.appOrganizationID,
		AuthorizeAccessScope:               s.AuthorizeAccessScope,
		RequireRunnerAdministration:        s.requireRunnerAdministrationTenant,
		AccessAuthority:                    s.accessAuthority,
		ProjectAccessFilter:                projectAccessFilter,
		GrantedAccessProjects:              s.grantedAccessProjects,
		RunDetailStore:                     s.RunDetailStore,
		RunDetailStoreFor:                  s.runDetailStoreFor,
		RunDetailContext:                   s.runDetailContext,
		RequestDetails:                     s.withRequestDetails,
		PrefetchDetails:                    s.prefetchDetails,
		NativeAPIError:                     func(c echo.Context, err error) error { return s.NativeAPIError(c, err) },
		NativeReadQuery:                    nativeReadQuery,
		ReadNativePageLimit:                s.readNativePageLimit,
		WorkItemReader:                     s.workItemReader,
		HydrateWorkItemRecord:              s.HydrateWorkItemRecord,
		HydrateWorkItemActorNames:          s.hydrateWorkItemActorNames,
		HydrateWorkItemRelationshipFacts:   s.hydrateWorkItemRelationshipFacts,
		RelationshipProjectAccess:          s.relationshipProjectAccess,
		NativeIssueResponse:                s.nativeIssueResponse,
		ReadRuntimeAdmissionTenant:         s.readRuntimeAdmissionTenant,
		HydrateChangeSummaryPolicy:         hydrateChangeSummaryPolicy,
		HydrateCurrentChangeDetailWithFact: s.hydrateCurrentChangeDetailWithFacts,
		SelectedChangeDetail:               s.selectedChangeDetail,
		ReadableOrganizationSlug:           s.readableOrganizationSlug,
		PrepareAttemptClaimFacts:           s.prepareAttemptClaimFacts,
		HydrateNativeAttemptTenant:         s.hydrateNativeAttemptTenant,
		RecordedAttemptIdentity:            nativeRecordedAttemptIdentity,
		AttemptDisplayIdentity:             nativeAttemptDisplayIdentity,
		PrepareNativeIssueChange: func(snapshot workitemchange.Snapshot, issue *tracker.NativeIssue) {
			s.workItemChangeService().Prepare(snapshot, issue)
		},
	})
}

func boardRecordSelection(scope hubscope.NativeScope, params url.Values) (viewstore.BoardSelection, error) {
	return boardops.RecordSelection(scope, params)
}

func nativeCreatedBy(scope hubscope.NativeScope, params url.Values) (string, error) {
	return boardops.CreatedBy(scope, params)
}

func boardCurrentApproval(ctx context.Context, content *eventstore.Content, scope hubscope.NativeScope, rows hubrecords.CurrentChangePolicyRows, approval *hubrecords.ChangeVersionApproval) (hubrecords.ChangeVersionApproval, error) {
	if approval != nil {
		return *approval, nil
	}
	return hydrateChangeSummaryPolicy(ctx, content, scope, rows)
}

func filterBoardChangeRecord(scope hubscope.NativeScope, change tracker.ChangeRequest, rows tenantstore.BoardChangeRows) (tracker.ChangeRequest, bool, error) {
	return boardops.FilterChangeRecord(scope, change, rows)
}

func defaultWorkBoardState() boardview.SavedViewState {
	return boardops.DefaultWorkBoardState()
}

func parseWorkBoardRequest(params url.Values) (workBoardRequest, error) {
	return boardops.ParseWorkBoardRequest(params)
}

func (s *Service) boardModelCounts(c echo.Context) error {
	return s.boardOps().BoardModelEndpoint(c, false)
}

func (s *Service) boardModelStatus(c echo.Context) error {
	return s.boardOps().BoardModelEndpoint(c, true)
}

func (s *Service) readBoardRecords(ctx context.Context, scope hubscope.NativeScope, params url.Values) (tracker.NativeIssuePage, error) {
	return s.boardOps().ReadBoardProjection(ctx, scope, params, false, false, false)
}

func (s *Service) readBoardRecordsFor(ctx context.Context, scope hubscope.NativeScope, params url.Values, legacy bool) (tracker.NativeIssuePage, error) {
	return s.boardOps().ReadBoardProjection(ctx, scope, params, legacy, false, false)
}

func (s *Service) readBoardProjection(ctx context.Context, scope hubscope.NativeScope, params url.Values, legacy, compact, bodies bool) (tracker.NativeIssuePage, error) {
	return s.boardOps().ReadBoardProjection(ctx, scope, params, legacy, compact, bodies)
}

func (s *Service) boardAccessVersion(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope) (string, error) {
	return s.boardOps().BoardAccessVersion(ctx, r, scope)
}

func (s *Service) requireBoardRecordProject(ctx context.Context, scope hubscope.NativeScope) error {
	return s.boardOps().RequireBoardRecordProject(ctx, scope)
}

func (s *Service) dashboardBoardRecordPage(ctx context.Context, d *dashboardDelivery, sub *dashboardSubscription, scope hubscope.NativeScope) (bool, error) {
	state := &boardops.StreamSubscription{
		PageSize:     d.config.PageSize,
		Sequence:     sub.sequence,
		Initial:      sub.initial,
		GrantVersion: sub.grantVersion,
		Params:       sub.params,
		Enqueue: func(sequence int64, event, data string) bool {
			return sub.enqueue(dashboardFrame{sequence: sequence, event: event, data: data})
		},
	}
	more, err := s.boardOps().DashboardBoardRecordPage(ctx, state, scope)
	sub.sequence, sub.initial, sub.grantVersion = state.Sequence, state.Initial, state.GrantVersion
	return more, err
}

func (s *Service) maintainBoardRecords(ctx context.Context) error {
	return s.boardOps().MaintainBoardRecords(ctx, tracker.OrganizationID(s.appOrganizationID()), &s.boardRefreshCursor)
}

func (s *Service) boardFeature(name string, bytes int64, dirtyOnly bool) hubmaintenance.Feature {
	return s.boardOps().BoardFeature(name, bytes, dirtyOnly)
}

func (s *Service) MaintainBoardRecord(ctx context.Context, organization tracker.OrganizationID, after tracker.NativeWorkItemID, attempted ...tracker.NativeWorkItemID) (tracker.NativeWorkItemID, bool, error) {
	return s.boardOps().MaintainBoardRecord(ctx, organization, BoardMaintenanceBytes, after, attempted...)
}

func (s *Service) workBoard(c echo.Context) error {
	return s.boardOps().WorkBoard(c)
}

func (s *Service) readWorkBoardFor(ctx context.Context, credential hubapi.APICredential, organization string, request workBoardRequest) (workBoardView, error) {
	return s.boardOps().ReadWorkBoardFor(ctx, credential, organization, request)
}
