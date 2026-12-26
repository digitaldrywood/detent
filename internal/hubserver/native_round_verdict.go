package hubserver

import (
	"context"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/roundverdict"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/progresscheck"
)

func (s *Service) roundVerdictService() *roundverdict.Service {
	return roundverdict.New(roundverdict.Deps{
		Repository: func() tenantstore.Repository { return s.config.TenantRepository },
		Clock:      func() time.Time { return s.config.Clock() },
		NativeAPIError: func(c echo.Context, err error) error {
			return s.NativeAPIError(c, err)
		},
		RunDetailContext: func(ctx context.Context) context.Context {
			return s.runDetailContext(s.ContentContext(ctx))
		},
		RunDetailStoreFor:          s.runDetailStoreFor,
		NativeExecutionItem:        s.nativeExecutionItem,
		AuthorizeProgressRunner:    s.authorizeProgressRunner,
		NativeExecutionAttempt:     s.nativeExecutionAttempt,
		LockNativeExecutionAttempt: s.lockNativeExecutionAttempt,
		ReadWorkItem:               s.readWorkItem,
		ProjectPolicyDescriptor:    s.projectPolicyDescriptor,
		ReadNativeAttemptTenant:    s.readNativeAttemptTenant,
		ReceiptActor:               nativeProgressReceiptActor,
		ReceiptOperation:           nativeProgressReceiptOperation,
	})
}

func (s *Service) publishNativeRoundVerdict(c echo.Context, scope hubscope.NativeScope, input progresscheck.Publication) error {
	return s.roundVerdictService().Publish(c, scope, input)
}

func (s *Service) getNativeRoundVerdict(c echo.Context, scope hubscope.NativeScope, round string) error {
	return s.roundVerdictService().Get(c, scope, round)
}
