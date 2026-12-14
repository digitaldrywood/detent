package remotecheck

import (
	"context"
	"fmt"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	defaultPollInitial       = 500 * time.Millisecond
	defaultPollMax           = 5 * time.Second
	defaultCancelTimeout     = 10 * time.Second
	maxConsecutivePollErrors = 5
)

type SubmitOptions struct {
	PollInitial      time.Duration
	PollMax          time.Duration
	ExecutionTimeout time.Duration
	QueueTimeout     time.Duration
	Now              func() time.Time
	Sleep            func(context.Context, time.Duration) error
	OnPoll           func(context.Context, tracker.RemoteCheckJob)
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
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = sleepWithContext
	}

	queuedAt := nowFn()
	var runStartedAt time.Time
	activeAttempt := job.Attempt
	if job.Status == tracker.RemoteCheckJobStatusRunning {
		runStartedAt = queuedAt
	}
	activeDeadline := func() (time.Time, string, time.Duration, bool) {
		if !runStartedAt.IsZero() {
			if opts.ExecutionTimeout > 0 {
				return runStartedAt.Add(opts.ExecutionTimeout), "execution", opts.ExecutionTimeout, true
			}
			return time.Time{}, "", 0, false
		}
		if opts.QueueTimeout > 0 {
			return queuedAt.Add(opts.QueueTimeout), "queue wait", opts.QueueTimeout, true
		}
		return time.Time{}, "", 0, false
	}
	deadlineErr := func(phase string, limit time.Duration) error {
		return fmt.Errorf("remote check %s exceeded %s: %w", phase, limit, context.DeadlineExceeded)
	}

	cancelRemote := func() {
		cancelCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), defaultCancelTimeout)
		defer stop()
		if _, cancelErr := client.CancelRemoteCheckJob(cancelCtx, job.JobID); cancelErr != nil {
			return
		}
	}

	consecutiveErrors := 0
	for {
		jittered := pollDelay + cryptoJitter(pollDelay/4+1)
		if deadline, phase, limit, ok := activeDeadline(); ok {
			remaining := deadline.Sub(nowFn())
			if remaining <= 0 {
				cancelRemote()
				return tracker.RemoteCheckJob{}, deadlineErr(phase, limit)
			}
			jittered = min(jittered, remaining)
		}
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
			if deadline, phase, limit, ok := activeDeadline(); ok && !nowFn().Before(deadline) {
				cancelRemote()
				return tracker.RemoteCheckJob{}, deadlineErr(phase, limit)
			}
			consecutiveErrors++
			if consecutiveErrors >= maxConsecutivePollErrors {
				cancelRemote()
				return tracker.RemoteCheckJob{}, fmt.Errorf("poll remote check job %s: %w", job.JobID, err)
			}
			pollDelay = min(pollDelay*2, pollMax)
			continue
		}
		consecutiveErrors = 0
		if isTerminalStatus(current.Status) {
			return current, nil
		}
		switch current.Status {
		case tracker.RemoteCheckJobStatusQueued:
			if !runStartedAt.IsZero() || current.Attempt > activeAttempt {
				runStartedAt = time.Time{}
				queuedAt = nowFn()
				activeAttempt = current.Attempt
			}
		case tracker.RemoteCheckJobStatusRunning:
			if runStartedAt.IsZero() || current.Attempt > activeAttempt {
				runStartedAt = nowFn()
				activeAttempt = current.Attempt
			}
		}
		if deadline, phase, limit, ok := activeDeadline(); ok && !nowFn().Before(deadline) {
			cancelRemote()
			return tracker.RemoteCheckJob{}, deadlineErr(phase, limit)
		}
		if opts.OnPoll != nil {
			opts.OnPoll(ctx, current)
		}
		pollDelay = min(pollDelay*2, pollMax)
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
