package hubserver

import (
	"context"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/executionapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) remoteCheckJobsHandler() executionapi.RemoteCheckJobs {
	return executionapi.RemoteCheckJobs{
		TenantRepository:        s.config.TenantRepository,
		AuthorizeAccessScope:    s.AuthorizeAccessScope,
		InvalidAPIRequest:       s.InvalidAPIRequest,
		NativeAPIError:          s.NativeAPIError,
		StartSpritePoolForQueue: s.startSpritePoolForQueue,
		WakePausedSpriteRunner:  s.wakePausedSpriteRunner,
		OnJobCompleted: func(ctx context.Context, scope hubscope.NativeScope, runnerID string, job tracker.RemoteCheckJob, now time.Time) {
			if job.StartedAt == nil || job.FinishedAt == nil {
				return
			}
			if costErr := s.costService().RecordSpriteCheckJobCost(ctx, scope.Organization, scope.Project, runnerID, job.JobID, job.Attempt, *job.StartedAt, *job.FinishedAt, now); costErr != nil && s.config.Logger != nil {
				s.config.Logger.Warn("record sprite remote check job cost", "job_id", job.JobID, "error", costErr)
			}
		},
	}
}

func (s *Service) submitRemoteCheckJob(c echo.Context) error {
	h := s.remoteCheckJobsHandler()
	h.StartSpritePoolForQueue = s.StartSpritePoolForQueue
	return h.Submit(c)
}

func (s *Service) getRemoteCheckJob(c echo.Context) error {
	return s.remoteCheckJobsHandler().Get(c)
}

func (s *Service) claimRemoteCheckJob(c echo.Context) error {
	return s.remoteCheckJobsHandler().Claim(c)
}

func (s *Service) renewRemoteCheckJob(c echo.Context) error {
	return s.remoteCheckJobsHandler().Renew(c)
}

func (s *Service) completeRemoteCheckJob(c echo.Context) error {
	return s.remoteCheckJobsHandler().Complete(c)
}

func (s *Service) cancelRemoteCheckJob(c echo.Context) error {
	return s.remoteCheckJobsHandler().Cancel(c)
}
