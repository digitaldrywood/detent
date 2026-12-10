package remoterunner

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/buildinfo"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

type Lifecycle struct {
	routingState     string
	shutdownDraining bool
	mu               sync.Mutex
	report           runnerauth.LifecycleReport
	activation       runnerauth.LifecycleCommand
	pending          *runnerauth.LifecycleCommand
	send             func(context.Context, runnerauth.LifecycleCommand) error
}

func StartLifecycle(ctx context.Context, settings globalconfig.HubClient, build buildinfo.Info, version string) (*Lifecycle, error) {
	settings = settings.Normalized()
	client, err := api.New(api.Config{URL: settings.URL, IdentityFile: settings.IdentityFile, HTTPClient: &http.Client{Timeout: settings.RequestTimeout()}})
	if err != nil {
		return nil, err
	}
	if build.Version == "" {
		build.Version = version
	}
	build = buildinfo.Normalize(build)
	owner := NewLifecycle(build.Version, build.Commit, client.ReportRunnerLifecycle)
	if err := owner.Report(ctx, runnerauth.LifecycleStarting, "", ""); err != nil {
		return nil, err
	}
	return owner, nil
}

func (l *Lifecycle) ReportStartupFailure(ctx context.Context) {
	if l == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := l.Report(ctx, runnerauth.LifecycleStartFailed, "", ""); err != nil {
		slog.Warn("report runner startup failure", "error", err)
	}
}

func NewLifecycle(version, revision string, send func(context.Context, runnerauth.LifecycleCommand) error) *Lifecycle {
	return &Lifecycle{report: runnerauth.LifecycleReport{ProcessID: rand.Text(), Version: version, BuildRevision: revision}, send: send}
}

func (l *Lifecycle) Report(ctx context.Context, state runnerauth.LifecycleState, reason, target string) error {
	return l.ReportTransition(ctx, state, reason, target, "")
}

func (l *Lifecycle) ReportTransition(ctx context.Context, state runnerauth.LifecycleState, reason, target, requestID string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.reportLocked(ctx, state, reason, target, requestID); err != nil {
		return err
	}
	if state == runnerauth.LifecycleReady && (l.shutdownDraining || l.routingState == "draining" || l.routingState == "disabled") {
		return l.reportLocked(ctx, runnerauth.LifecycleDraining, "", "", "")
	}
	return nil
}

func (l *Lifecycle) Drain(ctx context.Context) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.shutdownDraining = true
	if err := l.reconcilePendingLocked(ctx, l.matchesPending(runnerauth.LifecycleDraining, "", "", "")); err != nil {
		return err
	}
	if l.report.State != runnerauth.LifecycleReady {
		return nil
	}
	return l.reportLocked(ctx, runnerauth.LifecycleDraining, "", "", "")
}

func (l *Lifecycle) Shutdown(ctx context.Context, reason string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	samePending := l.pending != nil && l.pending.State == runnerauth.LifecycleShuttingDown && l.pending.Reason == reason
	if err := l.reconcilePendingLocked(ctx, samePending); err != nil {
		return err
	}
	if l.report.State == runnerauth.LifecycleShuttingDown && l.report.Reason == reason {
		return nil
	}
	var target string
	if reason == "update" {
		target = l.report.TargetVersion
	}
	return l.reportLocked(ctx, runnerauth.LifecycleShuttingDown, reason, target, "")
}

func isDefiniteLifecycleRejection(err error) (int, bool) {
	var apiErr *api.APIError
	if !errors.As(err, &apiErr) {
		return 0, false
	}
	if apiErr.Status >= http.StatusBadRequest && apiErr.Status < http.StatusInternalServerError && apiErr.Status != http.StatusRequestTimeout {
		return apiErr.Status, true
	}
	return apiErr.Status, false
}

func (l *Lifecycle) matchesPending(state runnerauth.LifecycleState, reason, target, requestID string) bool {
	if l.pending == nil {
		return false
	}
	return l.pending.State == state &&
		l.pending.Reason == reason &&
		l.pending.TargetVersion == target &&
		l.pending.UpdateRequestID == requestID
}

func (l *Lifecycle) reconcilePendingLocked(ctx context.Context, failOnConflict bool) error {
	if l.pending == nil {
		return nil
	}
	err := l.sendCommandLocked(ctx, *l.pending)
	if err == nil {
		return nil
	}
	if !failOnConflict {
		if status, definite := isDefiniteLifecycleRejection(err); definite && status == http.StatusConflict {
			return nil
		}
	}
	return err
}

func (l *Lifecycle) sendCommandLocked(ctx context.Context, command runnerauth.LifecycleCommand) error {
	err := l.send(ctx, command)
	var refusal *api.APIError
	if command.State == runnerauth.LifecycleStarting && errors.As(err, &refusal) &&
		refusal.Status == http.StatusConflict && refusal.Code == runnerauth.LifecycleStartGenerationChanged && refusal.CurrentRevision > 0 {
		command.PreviousGeneration = int64(refusal.CurrentRevision)
		err = l.send(ctx, command)
	}
	if err != nil {
		if status, definite := isDefiniteLifecycleRejection(err); definite {
			l.pending = nil
			if status == http.StatusConflict {
				l.report.Sequence = command.Sequence
			}
		} else {
			pending := command
			l.pending = &pending
		}
		return fmt.Errorf("report runner lifecycle: %w", err)
	}
	l.pending = nil
	l.report = command.LifecycleReport
	l.activation = runnerauth.LifecycleCommand{}
	if command.State == runnerauth.LifecycleUpdating {
		l.activation = command
	}
	return nil
}

func (l *Lifecycle) reportLocked(ctx context.Context, state runnerauth.LifecycleState, reason, target, requestID string) error {
	if l.pending != nil {
		same := l.matchesPending(state, reason, target, requestID)
		if err := l.reconcilePendingLocked(ctx, same); err != nil {
			return err
		}
		if same {
			return nil
		}
	}
	if state == runnerauth.LifecycleUpdating && l.activation.State == state && l.activation.Reason == reason &&
		l.activation.TargetVersion == target && l.activation.UpdateRequestID == requestID {
		if err := l.send(ctx, l.activation); err != nil {
			return fmt.Errorf("recheck runner update authorization: %w", err)
		}
		return nil
	}
	next := l.report
	next.Sequence++
	next.State, next.Reason, next.TargetVersion = state, reason, target
	next.ErrorCode = ""
	if state == runnerauth.LifecycleStartFailed {
		next.ErrorCode = "startup_error"
	}
	return l.sendCommandLocked(ctx, runnerauth.LifecycleCommand{LifecycleReport: next, UpdateRequestID: requestID})
}

func (l *Lifecycle) ObserveRouting(ctx context.Context, state string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.routingState = state
	next := runnerauth.LifecycleReady
	if state == "draining" || state == "disabled" {
		next = runnerauth.LifecycleDraining
	}
	if err := l.reconcilePendingLocked(ctx, !l.shutdownDraining && l.matchesPending(next, "", "", "")); err != nil {
		return err
	}
	if l.shutdownDraining || (l.report.State != runnerauth.LifecycleReady && (l.report.State != runnerauth.LifecycleDraining || l.report.TargetVersion != "")) {
		return nil
	}
	if next == l.report.State {
		return nil
	}
	return l.reportLocked(ctx, next, "", "", "")
}
