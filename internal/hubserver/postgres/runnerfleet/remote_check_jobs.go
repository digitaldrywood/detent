package runnerfleet

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	defaultRemoteCheckMaxAttempts = 2
	defaultRemoteCheckLeaseSec    = 120
	defaultMaxOrgRunningCheckJobs = 10
)

func SubmitRemoteCheckJob(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, jobID string, input tracker.RemoteCheckJobSubmitRequest, now time.Time) (tracker.RemoteCheckJob, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	existing, err := tx.Queries.GetRemoteCheckJobByIdempotencyKey(ctx, pgquery.GetRemoteCheckJobByIdempotencyKeyParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
		IdempotencyKey: input.IdempotencyKey,
	})
	if err == nil {
		return matchIdempotentRemoteCheckJob(remoteCheckJobFromRow(existing), input)
	}
	if err = pgcore.MapError(ctx, err); !errors.Is(err, corestore.ErrNotFound) {
		return tracker.RemoteCheckJob{}, err
	}

	if input.AllowReceiptReuse && strings.TrimSpace(input.RequiredOS) != "" && strings.TrimSpace(input.RequiredArch) != "" {
		reused, reuseErr := tx.Queries.FindPassingRemoteCheckJob(ctx, pgquery.FindPassingRemoteCheckJobParams{
			OrganizationID:    tx.Organization,
			ProjectID:         project,
			HeadSHA:           input.HeadSHA,
			Command:           input.Command,
			RequiredOs:        strings.TrimSpace(input.RequiredOS),
			RequiredArch:      strings.TrimSpace(input.RequiredArch),
			RequiredGoVersion: strings.TrimSpace(input.RequiredGoVersion),
		})
		if reuseErr == nil {
			job := remoteCheckJobFromRow(reused)
			job.ReusedReceipt = true
			return job, nil
		}
		if reuseErr = pgcore.MapError(ctx, reuseErr); !errors.Is(reuseErr, corestore.ErrNotFound) {
			return tracker.RemoteCheckJob{}, reuseErr
		}
	}

	maxAttempts := input.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultRemoteCheckMaxAttempts
	}
	row, err := tx.Queries.InsertRemoteCheckJob(ctx, pgquery.InsertRemoteCheckJobParams{
		OrganizationID:      tx.Organization,
		ProjectID:           project,
		JobID:               jobID,
		IdempotencyKey:      input.IdempotencyKey,
		WorkItemID:          input.WorkItemID,
		HeadSHA:             input.HeadSHA,
		BaseSHA:             input.BaseSHA,
		GitRef:              input.GitRef,
		Command:             input.Command,
		RequiredCapability:  input.RequiredCapability,
		RequiredOs:          input.RequiredOS,
		RequiredArch:        input.RequiredArch,
		RequestedByRunnerID: input.RequestedByRunnerID,
		MaxAttempts:         int32(maxAttempts),
		CreatedAt:           now.UTC(),
	})
	if err != nil {
		mapped := pgcore.MapError(ctx, err)
		if errors.Is(mapped, corestore.ErrNotFound) {
			reread, rereadErr := tx.Queries.GetRemoteCheckJobByIdempotencyKey(ctx, pgquery.GetRemoteCheckJobByIdempotencyKeyParams{
				OrganizationID: tx.Organization,
				ProjectID:      project,
				IdempotencyKey: input.IdempotencyKey,
			})
			if rereadErr != nil {
				return tracker.RemoteCheckJob{}, pgcore.MapError(ctx, rereadErr)
			}
			return matchIdempotentRemoteCheckJob(remoteCheckJobFromRow(reread), input)
		}
		return tracker.RemoteCheckJob{}, mapped
	}
	return remoteCheckJobFromRow(row), nil
}

func matchIdempotentRemoteCheckJob(job tracker.RemoteCheckJob, input tracker.RemoteCheckJobSubmitRequest) (tracker.RemoteCheckJob, error) {
	if job.HeadSHA != input.HeadSHA || job.Command != input.Command || job.RequiredOS != input.RequiredOS || job.RequiredArch != input.RequiredArch || job.RequiredCapability != input.RequiredCapability {
		return tracker.RemoteCheckJob{}, mutation.ErrConflict
	}
	return job, nil
}

func GetRemoteCheckJob(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, jobID string) (tracker.RemoteCheckJob, error) {
	row, err := tx.Queries.GetRemoteCheckJob(ctx, pgquery.GetRemoteCheckJobParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
		JobID:          jobID,
	})
	return remoteCheckJobFromRow(row), pgcore.MapError(ctx, err)
}

func CountClaimableRemoteCheckJobs(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, runnerOS string, now time.Time, maxCount int) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if maxCount <= 0 {
		maxCount = 1
	}
	count, err := tx.Queries.CountClaimableRemoteCheckJobs(ctx, pgquery.CountClaimableRemoteCheckJobsParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
		Now:            now.UTC(),
		RunnerOs:       strings.TrimSpace(runnerOS),
		MaxCount:       int32(maxCount),
	})
	return count, pgcore.MapError(ctx, err)
}

func CountOrgRunningRemoteCheckJobs(ctx context.Context, tx pgcore.Transaction, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	count, err := tx.Queries.CountOrgRunningRemoteCheckJobs(ctx, pgquery.CountOrgRunningRemoteCheckJobsParams{
		OrganizationID: tx.Organization,
		Now:            now.UTC(),
	})
	return count, pgcore.MapError(ctx, err)
}

func ListRemoteCheckRunners(ctx context.Context, tx pgcore.Transaction, runnerIDs []string) (map[string]bool, error) {
	if len(runnerIDs) == 0 {
		return map[string]bool{}, nil
	}
	rows, err := tx.Queries.ListRemoteCheckRunners(ctx, pgquery.ListRemoteCheckRunnersParams{
		OrganizationID: tx.Organization,
		RunnerIds:      runnerIDs,
	})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	result := make(map[string]bool, len(rows))
	for _, runnerID := range rows {
		result[runnerID] = true
	}
	return result, nil
}

func QueuedRemoteCheckJobSummary(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, now time.Time, maxCount int) (leasestore.RemoteCheckQueueSummary, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if maxCount <= 0 {
		maxCount = corestore.MaxPageSize
	}
	row, err := tx.Queries.QueuedRemoteCheckJobSummary(ctx, pgquery.QueuedRemoteCheckJobSummaryParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
		Now:            now.UTC(),
		MaxCount:       int32(maxCount),
	})
	if err != nil {
		mapped := pgcore.MapError(ctx, err)
		if errors.Is(mapped, corestore.ErrNotFound) {
			return leasestore.RemoteCheckQueueSummary{}, nil
		}
		return leasestore.RemoteCheckQueueSummary{}, mapped
	}
	return leasestore.RemoteCheckQueueSummary{
		Count:           int(row.QueuedCount),
		OldestCreatedAt: row.OldestCreatedAt.UTC(),
	}, nil
}

func SummarizeRemoteCheckJobs(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, since, until time.Time, maxRows int) (tracker.RemoteCheckJobSummary, error) {
	if maxRows <= 0 {
		maxRows = 10000
	}
	row, err := tx.Queries.SummarizeRemoteCheckJobs(ctx, pgquery.SummarizeRemoteCheckJobsParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
		Since:          since.UTC(),
		Until:          until.UTC(),
		MaxRows:        int32(maxRows),
	})
	if err != nil {
		return tracker.RemoteCheckJobSummary{}, pgcore.MapError(ctx, err)
	}
	return tracker.RemoteCheckJobSummary{
		TotalJobs:             row.TotalJobs,
		QueuedJobs:            row.QueuedJobs,
		RunningJobs:           row.RunningJobs,
		SucceededJobs:         row.SucceededJobs,
		FailedJobs:            row.FailedJobs,
		CancelledJobs:         row.CancelledJobs,
		FailedSourceJobs:      row.FailedSourceJobs,
		FailedInstanceJobs:    row.FailedInstanceJobs,
		FailedOtherJobs:       row.FailedOtherJobs,
		ClaimedJobs:           row.ClaimedJobs,
		FinishedJobs:          row.FinishedJobs,
		QueueWaitP50Seconds:   row.QueueWaitP50Seconds,
		QueueWaitP90Seconds:   row.QueueWaitP90Seconds,
		RunDurationP50Seconds: row.RunDurationP50Seconds,
		RunDurationP90Seconds: row.RunDurationP90Seconds,
		SpriteActiveMinutes:   row.SpriteActiveMinutes,
	}, nil
}

func ClaimNextRemoteCheckJob(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, leaseToken string, input tracker.RemoteCheckJobClaimRequest, now time.Time) (tracker.RemoteCheckJob, bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if err := tx.Queries.LockOrgRemoteCheckJobs(ctx, string(tx.Organization)); err != nil {
		return tracker.RemoteCheckJob{}, false, pgcore.MapError(ctx, err)
	}
	if err := tx.Queries.ExpireExhaustedRemoteCheckJobs(ctx, pgquery.ExpireExhaustedRemoteCheckJobsParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
		Now:            now.UTC(),
	}); err != nil {
		return tracker.RemoteCheckJob{}, false, pgcore.MapError(ctx, err)
	}

	orgCap := defaultMaxOrgRunningCheckJobs
	if input.MaxOrgRunning > 0 && input.MaxOrgRunning < orgCap {
		orgCap = input.MaxOrgRunning
	}
	running, err := tx.Queries.CountOrgRunningRemoteCheckJobs(ctx, pgquery.CountOrgRunningRemoteCheckJobsParams{
		OrganizationID: tx.Organization,
		Now:            now.UTC(),
	})
	if err != nil {
		return tracker.RemoteCheckJob{}, false, pgcore.MapError(ctx, err)
	}
	if running >= int64(orgCap) {
		return tracker.RemoteCheckJob{}, false, nil
	}

	leaseSec := input.LeaseDurationSecond
	if leaseSec <= 0 {
		leaseSec = defaultRemoteCheckLeaseSec
	}
	capabilities := input.Capabilities
	if capabilities == nil {
		capabilities = []string{}
	}
	row, err := tx.Queries.ClaimNextRemoteCheckJob(ctx, pgquery.ClaimNextRemoteCheckJobParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
		Now:            now.UTC(),
		RunnerOs:       strings.TrimSpace(input.RunnerOS),
		RunnerArch:     strings.TrimSpace(input.RunnerArch),
		Capabilities:   capabilities,
		RunnerID:       strings.TrimSpace(input.RunnerID),
		LeaseToken:     leaseToken,
		LeaseExpiresAt: now.UTC().Add(time.Duration(leaseSec) * time.Second),
	})
	if err != nil {
		mapped := pgcore.MapError(ctx, err)
		if errors.Is(mapped, corestore.ErrNotFound) {
			return tracker.RemoteCheckJob{}, false, nil
		}
		return tracker.RemoteCheckJob{}, false, mapped
	}
	return remoteCheckJobFromRow(row), true, nil
}

func RenewRemoteCheckJobLease(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, jobID string, input tracker.RemoteCheckJobRenewRequest, now time.Time) (tracker.RemoteCheckJobRenewResponse, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	leaseSec := input.LeaseDurationSecond
	if leaseSec <= 0 {
		leaseSec = defaultRemoteCheckLeaseSec
	}
	row, err := tx.Queries.RenewRemoteCheckJobLease(ctx, pgquery.RenewRemoteCheckJobLeaseParams{
		OrganizationID:  tx.Organization,
		ProjectID:       project,
		JobID:           jobID,
		LeaseExpiresAt:  now.UTC().Add(time.Duration(leaseSec) * time.Second),
		OutputSummary:   input.OutputSummary,
		OutputTruncated: input.OutputTruncated,
		OutputBytes:     max(input.OutputBytes, 0),
		Now:             now.UTC(),
		RunnerID:        strings.TrimSpace(input.RunnerID),
		LeaseToken:      strings.TrimSpace(input.LeaseToken),
	})
	if err == nil {
		job := remoteCheckJobFromRow(row)
		return tracker.RemoteCheckJobRenewResponse{Job: &job, Cancelled: false}, nil
	}
	mapped := pgcore.MapError(ctx, err)
	if !errors.Is(mapped, corestore.ErrNotFound) {
		return tracker.RemoteCheckJobRenewResponse{}, mapped
	}
	current, getErr := tx.Queries.GetRemoteCheckJob(ctx, pgquery.GetRemoteCheckJobParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
		JobID:          jobID,
	})
	if getErr != nil {
		return tracker.RemoteCheckJobRenewResponse{}, pgcore.MapError(ctx, getErr)
	}
	job := remoteCheckJobFromRow(current)
	if job.Status == tracker.RemoteCheckJobStatusCancelled {
		return tracker.RemoteCheckJobRenewResponse{Job: &job, Cancelled: true}, nil
	}
	return tracker.RemoteCheckJobRenewResponse{}, mutation.ErrConflict
}

func CompleteRemoteCheckJob(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, jobID string, input tracker.RemoteCheckJobCompleteRequest, now time.Time) (tracker.RemoteCheckJob, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	row, err := tx.Queries.CompleteRemoteCheckJob(ctx, pgquery.CompleteRemoteCheckJobParams{
		OrganizationID:     tx.Organization,
		ProjectID:          project,
		JobID:              jobID,
		FailureAttribution: strings.TrimSpace(input.FailureAttribution),
		ExitCode:           int32(input.ExitCode),
		OutputSummary:      input.OutputSummary,
		OutputTruncated:    input.OutputTruncated,
		ArtifactID:         strings.TrimSpace(input.ArtifactID),
		RunnerOs:           strings.TrimSpace(input.RunnerOS),
		RunnerArch:         strings.TrimSpace(input.RunnerArch),
		GoVersion:          strings.TrimSpace(input.GoVersion),
		Now:                now.UTC(),
		RunnerID:           strings.TrimSpace(input.RunnerID),
		LeaseToken:         strings.TrimSpace(input.LeaseToken),
	})
	if err != nil {
		mapped := pgcore.MapError(ctx, err)
		if errors.Is(mapped, corestore.ErrNotFound) {
			return tracker.RemoteCheckJob{}, mutation.ErrConflict
		}
		return tracker.RemoteCheckJob{}, mapped
	}
	return remoteCheckJobFromRow(row), nil
}

func CancelRemoteCheckJob(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, jobID string, now time.Time) (tracker.RemoteCheckJob, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	row, err := tx.Queries.CancelRemoteCheckJob(ctx, pgquery.CancelRemoteCheckJobParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
		JobID:          jobID,
		Now:            now.UTC(),
	})
	if err == nil {
		return remoteCheckJobFromRow(row), nil
	}
	mapped := pgcore.MapError(ctx, err)
	if !errors.Is(mapped, corestore.ErrNotFound) {
		return tracker.RemoteCheckJob{}, mapped
	}
	return GetRemoteCheckJob(ctx, tx, project, jobID)
}

func remoteCheckJobFromRow(row pgquery.RemoteCheckJob) tracker.RemoteCheckJob {
	job := tracker.RemoteCheckJob{
		OrganizationID:      row.OrganizationID,
		ProjectID:           row.ProjectID,
		JobID:               row.JobID,
		IdempotencyKey:      row.IdempotencyKey,
		WorkItemID:          row.WorkItemID,
		HeadSHA:             row.HeadSHA,
		BaseSHA:             row.BaseSHA,
		GitRef:              row.GitRef,
		Command:             row.Command,
		RequiredCapability:  row.RequiredCapability,
		RequiredOS:          row.RequiredOs,
		RequiredArch:        row.RequiredArch,
		Status:              row.Status,
		RequestedByRunnerID: row.RequestedByRunnerID,
		ClaimedByRunnerID:   row.ClaimedByRunnerID,
		LeaseToken:          row.LeaseToken,
		Attempt:             int(row.Attempt),
		MaxAttempts:         int(row.MaxAttempts),
		OutputSummary:       row.OutputSummary,
		OutputTruncated:     row.OutputTruncated,
		OutputBytes:         row.OutputBytes,
		ArtifactID:          row.ArtifactID,
		RunnerOS:            row.RunnerOs,
		RunnerArch:          row.RunnerArch,
		GoVersion:           row.GoVersion,
		FailureAttribution:  row.FailureAttribution,
		LeaseExpiresAt:      row.LeaseExpiresAt,
		StartedAt:           row.StartedAt,
		FinishedAt:          row.FinishedAt,
		CreatedAt:           row.CreatedAt,
		UpdatedAt:           row.UpdatedAt,
	}
	if row.ExitCode.Valid {
		code := int(row.ExitCode.Int32)
		job.ExitCode = &code
	}
	return job
}
