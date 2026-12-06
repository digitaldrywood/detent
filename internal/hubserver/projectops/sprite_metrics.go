package projectops

import (
	"context"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	defaultSpriteMetricsWindow = "24h"
	maxSpriteMetricsRows       = 10000
)

type SpriteFailureAttributionCount struct {
	Source       int64 `json:"source"`
	Instance     int64 `json:"instance"`
	Unattributed int64 `json:"unattributed"`
}

type SpriteOffloadSummary struct {
	RemoteJobsTotal     int64 `json:"remote_jobs_total"`
	RemoteJobsSucceeded int64 `json:"remote_jobs_succeeded"`
	RemoteJobsFailed    int64 `json:"remote_jobs_failed"`
	RemoteJobsInFlight  int64 `json:"remote_jobs_in_flight"`
}

type ProjectSpriteMetrics struct {
	ProjectID             tracker.ProjectID             `json:"project_id"`
	Window                string                        `json:"window"`
	WindowStart           time.Time                     `json:"window_start"`
	WindowEnd             time.Time                     `json:"window_end"`
	SampleTruncated       bool                          `json:"sample_truncated,omitempty"`
	TotalJobs             int64                         `json:"total_jobs"`
	QueuedJobs            int64                         `json:"queued_jobs"`
	RunningJobs           int64                         `json:"running_jobs"`
	SucceededJobs         int64                         `json:"succeeded_jobs"`
	FailedJobs            int64                         `json:"failed_jobs"`
	CancelledJobs         int64                         `json:"cancelled_jobs"`
	FailureAttribution    SpriteFailureAttributionCount `json:"failure_attribution"`
	ClaimedJobs           int64                         `json:"claimed_jobs"`
	FinishedJobs          int64                         `json:"finished_jobs"`
	QueueWaitP50Seconds   float64                       `json:"queue_wait_p50_seconds"`
	QueueWaitP90Seconds   float64                       `json:"queue_wait_p90_seconds"`
	RunDurationP50Seconds float64                       `json:"run_duration_p50_seconds"`
	RunDurationP90Seconds float64                       `json:"run_duration_p90_seconds"`
	SpriteActiveMinutes   float64                       `json:"sprite_active_minutes"`
	Offload               SpriteOffloadSummary          `json:"offload"`
}

func parseSpriteMetricsWindow(raw string) (string, time.Duration, error) {
	switch strings.TrimSpace(raw) {
	case "", defaultSpriteMetricsWindow:
		return defaultSpriteMetricsWindow, 24 * time.Hour, nil
	case "1h":
		return "1h", time.Hour, nil
	case "6h":
		return "6h", 6 * time.Hour, nil
	case "7d":
		return "7d", 7 * 24 * time.Hour, nil
	default:
		return "", 0, spritePoolInvalid("Window must be one of 1h, 6h, 24h, or 7d")
	}
}

func roundMetric(value float64) float64 {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return 0
	}
	return math.Round(value*100) / 100
}

func (s *SpriteService) getProjectSpriteMetrics(c echo.Context) error {
	result, err := s.ReadProjectSpriteMetrics(c.Request().Context(), hubscope.NativeRequestScope(c), c.QueryParam("window"))
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, result)
}

func (s *SpriteService) ReadProjectSpriteMetrics(ctx context.Context, scope hubscope.NativeScope, rawWindow string) (ProjectSpriteMetrics, error) {
	window, duration, err := parseSpriteMetricsWindow(rawWindow)
	if err != nil {
		return ProjectSpriteMetrics{}, err
	}
	until := s.deps.Clock().UTC()
	since := until.Add(-duration)
	result := ProjectSpriteMetrics{
		ProjectID:   scope.Project,
		Window:      window,
		WindowStart: since,
		WindowEnd:   until,
	}
	err = s.deps.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.deps.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
			return err
		}
		store, ok := r.(leasestore.RemoteCheckJobStore)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		summary, err := store.SummarizeRemoteCheckJobs(ctx, scope.Project, since, until, maxSpriteMetricsRows)
		if err != nil {
			return err
		}
		result.SampleTruncated = summary.TotalJobs >= maxSpriteMetricsRows
		result.TotalJobs = summary.TotalJobs
		result.QueuedJobs = summary.QueuedJobs
		result.RunningJobs = summary.RunningJobs
		result.SucceededJobs = summary.SucceededJobs
		result.FailedJobs = summary.FailedJobs
		result.CancelledJobs = summary.CancelledJobs
		result.FailureAttribution = SpriteFailureAttributionCount{
			Source:       summary.FailedSourceJobs,
			Instance:     summary.FailedInstanceJobs,
			Unattributed: summary.FailedOtherJobs,
		}
		result.ClaimedJobs = summary.ClaimedJobs
		result.FinishedJobs = summary.FinishedJobs
		result.QueueWaitP50Seconds = roundMetric(summary.QueueWaitP50Seconds)
		result.QueueWaitP90Seconds = roundMetric(summary.QueueWaitP90Seconds)
		result.RunDurationP50Seconds = roundMetric(summary.RunDurationP50Seconds)
		result.RunDurationP90Seconds = roundMetric(summary.RunDurationP90Seconds)
		result.SpriteActiveMinutes = roundMetric(summary.SpriteActiveMinutes)
		result.Offload = SpriteOffloadSummary{
			RemoteJobsTotal:     summary.TotalJobs,
			RemoteJobsSucceeded: summary.SucceededJobs,
			RemoteJobsFailed:    summary.FailedJobs,
			RemoteJobsInFlight:  summary.QueuedJobs + summary.RunningJobs,
		}
		return nil
	})
	return result, hubapi.ProjectRecordError(err)
}
