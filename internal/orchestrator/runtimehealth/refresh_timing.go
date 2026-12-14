package runtimehealth

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

type RefreshTiming struct {
	refreshID    string
	restScope    *connector.RESTScope
	points       *connector.GraphQLPoints
	phasePoints  int64
	progress     *atomic.Pointer[telemetry.RefreshProgress]
	logger       *slog.Logger
	projectID    string
	message      string
	manual       bool
	startedAt    time.Time
	phaseStarted time.Time
	phase        string
	stepName     string
	stepStarted  time.Time
	phases       []any
}

var refreshSequence atomic.Uint64

func NewRefreshTiming(logger *slog.Logger, projectID string, manual bool) *RefreshTiming {
	now := time.Now()
	return &RefreshTiming{
		refreshID:    strconv.FormatInt(now.UTC().UnixNano(), 36) + "-" + strconv.FormatUint(refreshSequence.Add(1), 36),
		logger:       logger,
		message:      "project refresh timing",
		projectID:    strings.TrimSpace(projectID),
		manual:       manual,
		startedAt:    now,
		phaseStarted: now,
		phase:        "preflight",
	}
}

func (t *RefreshTiming) RefreshID() string {
	if t == nil {
		return ""
	}
	return t.refreshID
}

func (t *RefreshTiming) SetRESTScope(scope *connector.RESTScope) {
	if t == nil {
		return
	}
	t.restScope = scope
}

func (t *RefreshTiming) SetPoints(points *connector.GraphQLPoints) {
	if t == nil {
		return
	}
	t.points = points
}

func (t *RefreshTiming) SetProgress(progress *atomic.Pointer[telemetry.RefreshProgress]) {
	if t == nil {
		return
	}
	t.progress = progress
}

func (t *RefreshTiming) SetMessage(message string) {
	if t == nil {
		return
	}
	t.message = message
}

func (t *RefreshTiming) SetPhase(phase string) {
	if t == nil {
		return
	}
	t.phase = phase
}

func (t *RefreshTiming) SetLogger(logger *slog.Logger) {
	if t == nil {
		return
	}
	t.logger = logger
}

func (t *RefreshTiming) AppendAttr(key string, value any) {
	if t == nil {
		return
	}
	t.phases = append(t.phases, key, value)
}

func (t *RefreshTiming) Next(phase string) {
	if t == nil {
		return
	}
	now := time.Now()
	if t.phase != strings.TrimSpace(phase) {
		t.finishPhase(now)
	}
	t.phase = strings.TrimSpace(phase)
	t.restScope.Set(t.phase, "")
	t.phaseStarted = now
	if t.progress != nil {
		t.progress.Store(&telemetry.RefreshProgress{Stage: t.phase, StartedAt: t.startedAt, StageStartedAt: now})
	}
	if t.logger != nil {
		t.logger.Info("project refresh stage", "project_id", t.projectID, "refresh_id", t.refreshID, "stage", t.phase, "elapsed", now.Sub(t.startedAt))
	}
}

func (t *RefreshTiming) Log(ctx context.Context, completed bool, status string, lastError string, includeStatus bool) time.Duration {
	if t == nil {
		return 0
	}
	now := time.Now()
	t.finishPhase(now)
	duration := now.Sub(t.startedAt)
	if t.logger == nil {
		return duration
	}
	attrs := []any{
		"project_id", t.projectID,
		"refresh_id", t.refreshID,
		"manual", t.manual,
		"completed", completed,
		"total_duration", duration,
	}
	if includeStatus {
		attrs = append(attrs,
			"refresh_status", status,
			"last_error", strings.TrimSpace(lastError),
		)
	}
	attrs = append(attrs, t.phases...)
	t.logger.InfoContext(ctx, t.message, attrs...)
	if t.restScope != nil {
		connector.LogRESTScope(t.logger, t.restScope)
	}
	return duration
}

func (t *RefreshTiming) finishPhase(now time.Time) {
	t.FinishStep(now)
	if t.phase == "" {
		return
	}
	points := t.points.Total()
	t.phases = append(t.phases, t.phase+"_duration", now.Sub(t.phaseStarted), t.phase+"_graphql_points", points-t.phasePoints)
	t.phasePoints = points
	t.phase = ""
}

func (t *RefreshTiming) Step(name string) {
	if t == nil {
		return
	}
	now := time.Now()
	t.FinishStep(now)
	t.stepName, t.stepStarted = name, now
	t.restScope.Set(t.phase, name)
	if t.logger != nil {
		t.logger.Info("project refresh sub-step started", "project_id", t.projectID, "refresh_id", t.refreshID, "stage", t.phase, "step", name)
	}
}

func (t *RefreshTiming) FinishStep(now time.Time) {
	if t.stepName == "" {
		return
	}
	if t.logger != nil {
		t.logger.Info("project refresh sub-step completed", "project_id", t.projectID, "refresh_id", t.refreshID, "stage", t.phase, "step", t.stepName, "duration", now.Sub(t.stepStarted))
	}
	t.stepName = ""
	t.restScope.Set(t.phase, "")
}
