package hubserver

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	remoteCheckMaxCommandBytes = 4096
	remoteCheckMaxSummaryBytes = 64 << 10
	remoteCheckMaxLeaseSec     = 600
)

func validRemoteCheckSHA(sha string) bool {
	return (len(sha) == 40 || len(sha) == 64) && changerequest.ValidHash(sha, len(sha)) && strings.Trim(sha, "0") != ""
}

func validRemoteCheckGitRef(ref string) bool {
	if len(ref) == 0 || len(ref) > 256 || strings.HasPrefix(ref, "-") || strings.Contains(ref, "..") || strings.Contains(ref, "@{") ||
		strings.ContainsAny(ref, " ~^:?*[\\") || strings.ContainsFunc(ref, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return false
	}
	return strings.HasPrefix(ref, "refs/detent/checks/") || strings.HasPrefix(ref, "refs/detent/checkpoints/")
}

func enrolledRemoteCheckRunnerID(scope hubscope.NativeScope) string {
	return strings.TrimSpace(scope.Credential.Runner.RunnerID)
}

func remoteCheckForbidden(message string) error {
	return &hubapi.NativeError{Code: "forbidden", Message: message, Status: http.StatusForbidden, PublicMessage: true}
}

func redactRemoteCheckLeaseToken(job tracker.RemoteCheckJob) tracker.RemoteCheckJob {
	job.LeaseToken = ""
	return job
}

func randomRemoteCheckID(prefix string) (string, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(raw[:]), nil
}

func (s *Service) submitRemoteCheckJob(c echo.Context) error {
	var input tracker.RemoteCheckJobSubmitRequest
	if err := hubapi.DecodeAPIJSON(c, &input); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	scope := hubscope.NativeRequestScope(c)
	input.IdempotencyKey = strings.TrimSpace(input.IdempotencyKey)
	input.HeadSHA = strings.TrimSpace(input.HeadSHA)
	input.BaseSHA = strings.TrimSpace(input.BaseSHA)
	input.GitRef = strings.TrimSpace(input.GitRef)
	input.Command = strings.TrimSpace(input.Command)
	input.RequiredCapability = strings.TrimSpace(input.RequiredCapability)
	input.RequiredOS = strings.TrimSpace(input.RequiredOS)
	input.RequiredArch = strings.TrimSpace(input.RequiredArch)
	input.RequiredGoVersion = strings.TrimSpace(input.RequiredGoVersion)
	input.RequestedByRunnerID = enrolledRemoteCheckRunnerID(scope)
	input.WorkItemID = strings.TrimSpace(input.WorkItemID)
	if input.RequestedByRunnerID == "" {
		return s.NativeAPIError(c, remoteCheckForbidden("Remote check job submission requires an enrolled runner identity"))
	}
	if input.WorkItemID == "" {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("Remote check job requires work_item_id"))
	}
	if input.IdempotencyKey == "" || len(input.IdempotencyKey) > 256 || !validRemoteCheckSHA(input.HeadSHA) || input.Command == "" || len(input.Command) > remoteCheckMaxCommandBytes {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("Remote check job requires a valid idempotency_key, head_sha, and command"))
	}
	if input.BaseSHA != "" && !validRemoteCheckSHA(input.BaseSHA) {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("Remote check job base_sha is invalid"))
	}
	if !validRemoteCheckGitRef(input.GitRef) {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("Remote check job git_ref must be under refs/detent/checks/ or refs/detent/checkpoints/"))
	}
	if input.MaxAttempts < 0 || input.MaxAttempts > 10 {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("Remote check job max_attempts must be between 1 and 10"))
	}
	jobID, err := randomRemoteCheckID("chk_")
	if err != nil {
		return s.NativeAPIError(c, hubapi.ProjectRecordError(err))
	}

	ctx := c.Request().Context()
	now := time.Now().UTC()
	var job tracker.RemoteCheckJob
	err = s.config.TenantRepository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := s.AuthorizeAccessScope(ctx, w, scope, true); err != nil {
			return err
		}
		if _, err := w.Project(ctx, scope.Project); err != nil {
			return err
		}
		owner, ok := w.(leasestore.RemoteCheckJobStore)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		job, err = owner.SubmitRemoteCheckJob(ctx, scope.Project, jobID, input, now)
		return err
	})
	if err != nil {
		return s.NativeAPIError(c, hubapi.ProjectRecordError(err))
	}
	if job.Status == tracker.RemoteCheckJobStatusQueued {
		s.StartSpritePoolForQueue(ctx, scope)
	}
	return c.JSON(http.StatusOK, redactRemoteCheckLeaseToken(job))
}

func (s *Service) getRemoteCheckJob(c echo.Context) error {
	jobID := strings.TrimSpace(c.Param("job"))
	if jobID == "" || len(jobID) > 128 {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("Remote check job ID is required"))
	}
	scope := hubscope.NativeRequestScope(c)
	if enrolledRemoteCheckRunnerID(scope) == "" {
		return s.NativeAPIError(c, remoteCheckForbidden("Remote check job read requires an enrolled runner identity"))
	}
	ctx := c.Request().Context()
	var job tracker.RemoteCheckJob
	err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
			return err
		}
		if _, err := r.Project(ctx, scope.Project); err != nil {
			return err
		}
		owner, ok := r.(leasestore.RemoteCheckJobStore)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		job, err = owner.GetRemoteCheckJob(ctx, scope.Project, jobID)
		return err
	})
	if err != nil {
		return s.NativeAPIError(c, hubapi.ProjectRecordError(err))
	}
	switch job.Status {
	case tracker.RemoteCheckJobStatusQueued:
		if s.startSpritePoolForQueue != nil {
			s.startSpritePoolForQueue(ctx, scope)
		}
	case tracker.RemoteCheckJobStatusRunning:
		if strings.TrimSpace(job.ClaimedByRunnerID) != "" && s.wakePausedSpriteRunner != nil {
			s.wakePausedSpriteRunner(ctx, scope, job.ClaimedByRunnerID)
		}
	}
	return c.JSON(http.StatusOK, redactRemoteCheckLeaseToken(job))
}

func (s *Service) claimRemoteCheckJob(c echo.Context) error {
	var input tracker.RemoteCheckJobClaimRequest
	if err := hubapi.DecodeAPIJSON(c, &input); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	scope := hubscope.NativeRequestScope(c)
	input.RunnerID = enrolledRemoteCheckRunnerID(scope)
	input.RunnerOS = strings.TrimSpace(input.RunnerOS)
	input.RunnerArch = strings.TrimSpace(input.RunnerArch)
	if input.RunnerID == "" {
		return s.NativeAPIError(c, remoteCheckForbidden("Remote check job claim requires an enrolled runner identity"))
	}
	if input.RunnerOS == "" || input.RunnerArch == "" {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("Remote check job claim requires runner_os and runner_arch"))
	}
	if input.LeaseDurationSecond > remoteCheckMaxLeaseSec {
		input.LeaseDurationSecond = remoteCheckMaxLeaseSec
	}
	leaseToken, err := randomRemoteCheckID("clt_")
	if err != nil {
		return s.NativeAPIError(c, hubapi.ProjectRecordError(err))
	}

	ctx := c.Request().Context()
	now := time.Now().UTC()
	var (
		job     tracker.RemoteCheckJob
		claimed bool
	)
	err = s.config.TenantRepository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := s.AuthorizeAccessScope(ctx, w, scope, true); err != nil {
			return err
		}
		if _, err := w.Project(ctx, scope.Project); err != nil {
			return err
		}
		owner, ok := w.(leasestore.RemoteCheckJobStore)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		job, claimed, err = owner.ClaimNextRemoteCheckJob(ctx, scope.Project, leaseToken, input, now)
		return err
	})
	if err != nil {
		return s.NativeAPIError(c, hubapi.ProjectRecordError(err))
	}
	if !claimed {
		return c.NoContent(http.StatusNoContent)
	}
	return c.JSON(http.StatusOK, job)
}

func (s *Service) renewRemoteCheckJob(c echo.Context) error {
	jobID := strings.TrimSpace(c.Param("job"))
	var input tracker.RemoteCheckJobRenewRequest
	if err := hubapi.DecodeAPIJSON(c, &input); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	scope := hubscope.NativeRequestScope(c)
	input.RunnerID = enrolledRemoteCheckRunnerID(scope)
	input.LeaseToken = strings.TrimSpace(input.LeaseToken)
	if input.RunnerID == "" {
		return s.NativeAPIError(c, remoteCheckForbidden("Remote check job renew requires an enrolled runner identity"))
	}
	if jobID == "" || input.LeaseToken == "" {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("Remote check job renew requires job ID and lease_token"))
	}
	if input.LeaseDurationSecond > remoteCheckMaxLeaseSec {
		input.LeaseDurationSecond = remoteCheckMaxLeaseSec
	}

	ctx := c.Request().Context()
	now := time.Now().UTC()
	var resp tracker.RemoteCheckJobRenewResponse
	err := s.config.TenantRepository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := s.AuthorizeAccessScope(ctx, w, scope, true); err != nil {
			return err
		}
		if _, err := w.Project(ctx, scope.Project); err != nil {
			return err
		}
		owner, ok := w.(leasestore.RemoteCheckJobStore)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		resp, err = owner.RenewRemoteCheckJobLease(ctx, scope.Project, jobID, input, now)
		return err
	})
	if err != nil {
		return s.NativeAPIError(c, hubapi.ProjectRecordError(err))
	}
	if resp.Job != nil {
		redacted := redactRemoteCheckLeaseToken(*resp.Job)
		resp.Job = &redacted
	}
	return c.JSON(http.StatusOK, resp)
}

func (s *Service) completeRemoteCheckJob(c echo.Context) error {
	jobID := strings.TrimSpace(c.Param("job"))
	var input tracker.RemoteCheckJobCompleteRequest
	if err := hubapi.DecodeAPIJSON(c, &input); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	scope := hubscope.NativeRequestScope(c)
	input.RunnerID = enrolledRemoteCheckRunnerID(scope)
	input.LeaseToken = strings.TrimSpace(input.LeaseToken)
	input.RunnerOS = strings.TrimSpace(input.RunnerOS)
	input.RunnerArch = strings.TrimSpace(input.RunnerArch)
	input.GoVersion = strings.TrimSpace(input.GoVersion)
	input.FailureAttribution = strings.TrimSpace(input.FailureAttribution)
	if input.RunnerID == "" {
		return s.NativeAPIError(c, remoteCheckForbidden("Remote check job completion requires an enrolled runner identity"))
	}
	if jobID == "" || input.LeaseToken == "" || input.RunnerOS == "" || input.RunnerArch == "" {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("Remote check job completion requires job ID, authenticated runner, lease_token, runner_os, and runner_arch"))
	}
	if input.FailureAttribution != tracker.RemoteCheckFailureNone && input.FailureAttribution != tracker.RemoteCheckFailureSource && input.FailureAttribution != tracker.RemoteCheckFailureInstance {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("Remote check job failure_attribution must be empty, source, or instance"))
	}
	if len(input.OutputSummary) > remoteCheckMaxSummaryBytes {
		input.OutputSummary = input.OutputSummary[:remoteCheckMaxSummaryBytes]
		input.OutputTruncated = true
	}

	ctx := c.Request().Context()
	now := time.Now().UTC()
	var job tracker.RemoteCheckJob
	err := s.config.TenantRepository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := s.AuthorizeAccessScope(ctx, w, scope, true); err != nil {
			return err
		}
		if _, err := w.Project(ctx, scope.Project); err != nil {
			return err
		}
		owner, ok := w.(leasestore.RemoteCheckJobStore)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		job, err = owner.CompleteRemoteCheckJob(ctx, scope.Project, jobID, input, now)
		return err
	})
	if err != nil {
		if errors.Is(err, corestore.ErrNotFound) {
			return s.NativeAPIError(c, hubapi.NativeNotFound())
		}
		return s.NativeAPIError(c, hubapi.ProjectRecordError(err))
	}
	if job.StartedAt != nil && job.FinishedAt != nil {
		if costErr := s.costService().RecordSpriteCheckJobCost(ctx, scope.Organization, scope.Project, input.RunnerID, job.JobID, job.Attempt, *job.StartedAt, *job.FinishedAt, now); costErr != nil && s.config.Logger != nil {
			s.config.Logger.Warn("record sprite remote check job cost", "job_id", job.JobID, "error", costErr)
		}
	}
	return c.JSON(http.StatusOK, redactRemoteCheckLeaseToken(job))
}

func (s *Service) cancelRemoteCheckJob(c echo.Context) error {
	jobID := strings.TrimSpace(c.Param("job"))
	if jobID == "" || len(jobID) > 128 {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("Remote check job ID is required"))
	}
	scope := hubscope.NativeRequestScope(c)
	if enrolledRemoteCheckRunnerID(scope) == "" {
		return s.NativeAPIError(c, remoteCheckForbidden("Remote check job cancellation requires an enrolled runner identity"))
	}
	ctx := c.Request().Context()
	now := time.Now().UTC()
	var job tracker.RemoteCheckJob
	err := s.config.TenantRepository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := s.AuthorizeAccessScope(ctx, w, scope, true); err != nil {
			return err
		}
		if _, err := w.Project(ctx, scope.Project); err != nil {
			return err
		}
		owner, ok := w.(leasestore.RemoteCheckJobStore)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		job, err = owner.CancelRemoteCheckJob(ctx, scope.Project, jobID, now)
		return err
	})
	if err != nil {
		return s.NativeAPIError(c, hubapi.ProjectRecordError(err))
	}
	return c.JSON(http.StatusOK, redactRemoteCheckLeaseToken(job))
}
