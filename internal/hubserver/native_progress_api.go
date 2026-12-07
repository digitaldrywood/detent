package hubserver

import (
	"context"
	"net/http"
	"slices"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const nativeProgressReceiptActor = "native-progress"

func nativeProgressReceiptOperation(scope hubscope.NativeScope, issue string) string {
	return "native progress/" + string(scope.Project) + "/" + issue
}

func (s *Service) authorizeProgressRunner(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, attempt leasestore.Attempt, input *tracker.Mutation) error {
	if scope.Credential.Scope != hubapi.APIScopeWorker {
		if input != nil {
			return hubscope.RunnerUnauthorized()
		}
		return nil
	}
	now := s.config.Clock().UTC()
	identity, err := r.RunnerIdentityByCredential(ctx, scope.Credential.ID)
	if err != nil {
		return err
	}
	runner := scope.Credential.Runner
	if !runnerIdentityMatchesHeldLease(identity, scope.Organization, runner.RunnerID, scope.Credential.ID, runner.MachineID, now) || identity.State == "disabled" || !slices.Contains(identity.Operations, runnerauth.Read) {
		return hubscope.RunnerUnauthorized()
	}
	allowed, err := r.RunnerProjectAuthorized(ctx, identity.RunnerID, scope.Project, now)
	if err != nil {
		return err
	}
	if !allowed {
		return corestore.ErrNotFound
	}
	if input == nil {
		return nil
	}
	if string(input.LeaseID) != attempt.LeaseID || int64(input.FencingToken) != attempt.FencingToken {
		return tracker.ErrStaleFencingToken
	}
	assigned, err := r.RunnerForLease(ctx, attempt.LeaseID)
	if err != nil {
		return err
	}
	if assigned.RunnerID != identity.RunnerID || !slices.Contains(identity.Operations, runnerauth.Collaborate) {
		return hubscope.RunnerUnauthorized()
	}
	lease, err := r.Lease(ctx, attempt.LeaseID)
	if err != nil {
		return err
	}
	if lease.OrganizationID != scope.Organization || lease.IssueID != attempt.IssueID || lease.FencingToken != attempt.FencingToken || lease.MachineID != string(identity.MachineID) || lease.ReleasedAt != nil || !lease.ExpiresAt.After(now) {
		return tracker.ErrStaleFencingToken
	}
	return nil
}

func (s *Service) getNativeProgress(c echo.Context) error {
	scope := hubscope.NativeRequestScope(c)
	if round := c.QueryParam("round"); round != "" {
		return s.getNativeRoundVerdict(c, scope, round)
	}
	if attempt := c.QueryParam("checklist_attempt"); attempt != "" {
		ctx := c.Request().Context()
		if _, err := s.readNativeAttemptTenant(ctx, scope, c.Param("item"), attempt); err != nil {
			return s.NativeAPIError(c, err)
		}
		list, err := s.readExecutionChecklist(ctx, scope, attempt)
		if err != nil {
			return s.NativeAPIError(c, err)
		}
		return c.JSON(http.StatusOK, list)
	}
	return s.NativeAPIError(c, hubapi.NativeInvalid("round or checklist_attempt query parameter is required"))
}

func (s *Service) publishNativeProgress(c echo.Context) error {
	var input progresscheck.Publication
	if err := hubapi.DecodeAPIJSON(c, &input); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	scope := hubscope.NativeRequestScope(c)
	if input.Checklist != nil {
		return s.publishNativeChecklist(c, scope, input)
	}
	if input.RoundID != "" {
		return s.publishNativeRoundVerdict(c, scope, input)
	}
	return s.NativeAPIError(c, hubapi.NativeInvalid("checklist or round_id is required"))
}
