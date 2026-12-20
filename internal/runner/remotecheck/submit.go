package remotecheck

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	defaultPollInitial   = 500 * time.Millisecond
	defaultPollMax       = 5 * time.Second
	defaultCancelTimeout = 10 * time.Second
)

type SubmitOptions struct {
	PollInitial time.Duration
	PollMax     time.Duration
	Sleep       func(context.Context, time.Duration) error
	OnPoll      func(context.Context, tracker.RemoteCheckJob)
}

func SubmitAndWait(ctx context.Context, client Client, req tracker.RemoteCheckJobSubmitRequest, opts SubmitOptions) (tracker.RemoteCheckJob, error) {
	job, err := client.SubmitRemoteCheckJob(ctx, req)
	if err != nil {
		return tracker.RemoteCheckJob{}, fmt.Errorf("submit remote check job: %w", err)
	}
	if isTerminalStatus(job.Status) {
		return job, nil
	}

	pollDelay := opts.PollInitial
	if pollDelay <= 0 {
		pollDelay = defaultPollInitial
	}
	pollMax := opts.PollMax
	if pollMax <= 0 {
		pollMax = defaultPollMax
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = sleepWithContext
	}

	cancelRemote := func() {
		cancelCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), defaultCancelTimeout)
		defer stop()
		if _, cancelErr := client.CancelRemoteCheckJob(cancelCtx, job.JobID); cancelErr != nil {
			return
		}
	}

	for {
		jittered := pollDelay + cryptoJitter(pollDelay/4+1)
		if err := sleepFn(ctx, jittered); err != nil {
			cancelRemote()
			if cause := context.Cause(ctx); cause != nil {
				return tracker.RemoteCheckJob{}, cause
			}
			return tracker.RemoteCheckJob{}, err
		}
		current, err := client.GetRemoteCheckJob(ctx, job.JobID)
		if err != nil {
			if ctx.Err() != nil {
				cancelRemote()
				return tracker.RemoteCheckJob{}, context.Cause(ctx)
			}
			if isDefinitePollRejection(err) {
				return tracker.RemoteCheckJob{}, fmt.Errorf("poll remote check job %s: %w", job.JobID, err)
			}
			pollDelay = min(pollDelay*2, pollMax)
			continue
		}
		if isTerminalStatus(current.Status) {
			return current, nil
		}
		if opts.OnPoll != nil {
			opts.OnPoll(ctx, current)
		}
		pollDelay = min(pollDelay*2, pollMax)
	}
}

func isDefinitePollRejection(err error) bool {
	var statusErr interface{ HTTPStatusCode() int }
	if !errors.As(err, &statusErr) {
		return false
	}
	switch statusErr.HTTPStatusCode() {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return true
	default:
		return false
	}
}

func isTerminalStatus(status string) bool {
	return status == tracker.RemoteCheckJobStatusCompleted ||
		status == tracker.RemoteCheckJobStatusFailed ||
		status == tracker.RemoteCheckJobStatusCancelled
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-timer.C:
		return nil
	}
}
