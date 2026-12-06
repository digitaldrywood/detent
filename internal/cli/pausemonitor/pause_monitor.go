package pausemonitor

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/pause"
)

const defaultPauseExitPollInterval = 30 * time.Second

type Deps struct {
	Read             func() (globalconfig.Config, error)
	Write            func(globalconfig.Config) error
	Unpause          func(context.Context, string) error
	Pause            func(context.Context, string) error
	ConnectorFor     func(string) connector.Connector
	RepositoryFor    func(string) string
	TrackerKindFor   func(string) string
	PauseStatus      func(string) (pause.ExitStatus, bool)
	SetPauseStatus   func(pause.ExitStatus)
	ClearPauseStatus func(string)
	Now              func() time.Time
	Interval         time.Duration
	Logger           *slog.Logger
}

func CheckExitConditions(ctx context.Context, deps Deps) {
	deps = normalizePauseMonitorDeps(deps)
	cfg, err := deps.Read()
	if err != nil {
		deps.Logger.Warn("read pause exit conditions failed", "error", err)
		return
	}

	type transition struct {
		projectID string
		detail    string
		pause     globalconfig.Project
	}
	transitions := make([]transition, 0)
	now := deps.Now().UTC()
	trackers := pauseMonitorTrackers(cfg, deps)
	for index := range cfg.Projects {
		configuredProject := cfg.Projects[index]
		if !configuredProject.Paused {
			deps.ClearPauseStatus(configuredProject.ID)
			continue
		}
		if strings.TrimSpace(configuredProject.PausedUntilIssue) == "" {
			deps.ClearPauseStatus(configuredProject.ID)
		}
		var resolver connector.IssueReferenceResolver
		resolverProjectID := configuredProject.ID
		trackerRepository := deps.RepositoryFor(configuredProject.ID)
		if strings.TrimSpace(configuredProject.PausedUntilIssue) != "" {
			resolution, resolveErr := pause.ResolveReference(configuredProject.ID, configuredProject.PausedUntilIssue, trackers)
			if resolveErr != nil {
				recordPauseEvaluationFailure(deps, configuredProject, "", now, resolveErr)
				deps.Logger.Error(
					"check project pause exit condition failed",
					"project_id", configuredProject.ID,
					"pause_exit_issue", configuredProject.PausedUntilIssue,
					"error", resolveErr,
				)
				continue
			}
			resolverProjectID = resolution.ProjectID
			trackerRepository = resolution.Repository
			candidate := deps.ConnectorFor(resolverProjectID)
			if resolved, ok := candidate.(connector.IssueReferenceResolver); ok {
				resolver = resolved
			}
		}
		result, err := pause.Evaluate(ctx, configuredProject, now, trackerRepository, resolver)
		if err != nil {
			recordPauseEvaluationFailure(deps, configuredProject, resolverProjectID, now, err)
			deps.Logger.Error(
				"check project pause exit condition failed",
				"project_id", configuredProject.ID,
				"pause_exit_issue", configuredProject.PausedUntilIssue,
				"resolver_project_id", resolverProjectID,
				"error", err,
			)
			continue
		}
		if strings.TrimSpace(configuredProject.PausedUntilIssue) != "" {
			deps.SetPauseStatus(pause.ExitStatus{
				ProjectID:         configuredProject.ID,
				Reference:         strings.TrimSpace(configuredProject.PausedUntilIssue),
				ResolverProjectID: resolverProjectID,
				Evaluable:         true,
				EvaluatedAt:       now,
			})
		}
		if !result.Met {
			continue
		}
		transitions = append(transitions, transition{
			projectID: configuredProject.ID,
			detail:    result.Detail,
			pause:     configuredProject,
		})
	}
	for _, item := range transitions {
		if !commitAutomaticUnpause(ctx, deps, item.projectID, item.pause) {
			continue
		}
		deps.ClearPauseStatus(item.projectID)
		deps.Logger.Info(
			"project automatically unpaused",
			"project_id", item.projectID,
			"exit_condition", item.detail,
		)
	}
}

func pauseMonitorTrackers(cfg globalconfig.Config, deps Deps) []pause.Tracker {
	trackers := make([]pause.Tracker, 0, len(cfg.Projects))
	for _, project := range cfg.Projects {
		trackers = append(trackers, pause.Tracker{
			ProjectID:  project.ID,
			Kind:       deps.TrackerKindFor(project.ID),
			Repository: deps.RepositoryFor(project.ID),
		})
	}
	return trackers
}

func recordPauseEvaluationFailure(
	deps Deps,
	project globalconfig.Project,
	resolverProjectID string,
	now time.Time,
	err error,
) {
	failures := 1
	if previous, ok := deps.PauseStatus(project.ID); ok &&
		strings.EqualFold(strings.TrimSpace(previous.Reference), strings.TrimSpace(project.PausedUntilIssue)) {
		failures = previous.ConsecutiveFailures + 1
	}
	deps.SetPauseStatus(pause.ExitStatus{
		ProjectID:           project.ID,
		Reference:           strings.TrimSpace(project.PausedUntilIssue),
		ResolverProjectID:   strings.TrimSpace(resolverProjectID),
		LastError:           err.Error(),
		ConsecutiveFailures: failures,
		NeedsAttention:      failures >= pause.DefaultEvaluationFailureThreshold,
		EvaluatedAt:         now,
	})
}

func commitAutomaticUnpause(
	ctx context.Context,
	deps Deps,
	projectID string,
	evaluated globalconfig.Project,
) bool {
	latest, err := deps.Read()
	if err != nil {
		deps.Logger.Warn("re-read automatic project unpause failed", "project_id", projectID, "error", err)
		return false
	}
	index := projectIndex(latest.Projects, projectID)
	if index < 0 || !sameProjectPause(latest.Projects[index], evaluated) {
		return false
	}

	if err := deps.Unpause(ctx, projectID); err != nil {
		deps.Logger.Warn("apply automatic project unpause failed", "project_id", projectID, "error", err)
		return false
	}

	latest, err = deps.Read()
	if err != nil {
		rollbackAutomaticUnpause(ctx, deps, projectID, err)
		return false
	}
	index = projectIndex(latest.Projects, projectID)
	if index < 0 {
		return false
	}
	if !sameProjectPause(latest.Projects[index], evaluated) {
		if latest.Projects[index].Paused {
			rollbackAutomaticUnpause(ctx, deps, projectID, errors.New("pause condition changed during automatic unpause"))
		}
		return false
	}

	clearProjectPause(&latest.Projects[index])
	if err := deps.Write(latest); err != nil {
		rollbackAutomaticUnpause(ctx, deps, projectID, err)
		return false
	}
	return true
}

func sameProjectPause(current globalconfig.Project, evaluated globalconfig.Project) bool {
	return current.Paused == evaluated.Paused &&
		current.PausedReason == evaluated.PausedReason &&
		current.PausedAt == evaluated.PausedAt &&
		current.PausedUntilIssue == evaluated.PausedUntilIssue &&
		current.PausedUntil == evaluated.PausedUntil
}

func rollbackAutomaticUnpause(ctx context.Context, deps Deps, projectID string, cause error) {
	if err := deps.Pause(ctx, projectID); err != nil {
		deps.Logger.Error(
			"rollback automatic project unpause failed",
			"project_id", projectID,
			"error", errors.Join(cause, err),
		)
		return
	}
	deps.Logger.Warn("automatic project unpause rolled back", "project_id", projectID, "error", cause)
}

func normalizePauseMonitorDeps(deps Deps) Deps {
	if deps.Read == nil {
		deps.Read = func() (globalconfig.Config, error) {
			return globalconfig.Config{}, errors.New("pause monitor config reader is required")
		}
	}
	if deps.Write == nil {
		deps.Write = func(globalconfig.Config) error {
			return errors.New("pause monitor config writer is required")
		}
	}
	if deps.Unpause == nil {
		deps.Unpause = func(context.Context, string) error {
			return errors.New("pause monitor runtime unpause is required")
		}
	}
	if deps.Pause == nil {
		deps.Pause = func(context.Context, string) error {
			return errors.New("pause monitor runtime pause is required")
		}
	}
	if deps.ConnectorFor == nil {
		deps.ConnectorFor = func(string) connector.Connector {
			return nil
		}
	}
	if deps.RepositoryFor == nil {
		deps.RepositoryFor = func(string) string {
			return ""
		}
	}
	if deps.TrackerKindFor == nil {
		deps.TrackerKindFor = func(string) string {
			return ""
		}
	}
	if deps.PauseStatus == nil {
		deps.PauseStatus = func(string) (pause.ExitStatus, bool) {
			return pause.ExitStatus{}, false
		}
	}
	if deps.SetPauseStatus == nil {
		deps.SetPauseStatus = func(pause.ExitStatus) {}
	}
	if deps.ClearPauseStatus == nil {
		deps.ClearPauseStatus = func(string) {}
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Interval <= 0 {
		deps.Interval = defaultPauseExitPollInterval
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	return deps
}

func clearProjectPause(project *globalconfig.Project) {
	if project == nil {
		return
	}
	project.Paused = false
	project.PausedReason = ""
	project.PausedAt = ""
	project.PausedUntilIssue = ""
	project.PausedUntil = ""
}

func projectIndex(projects []globalconfig.Project, id string) int {
	id = strings.TrimSpace(id)
	for index, project := range projects {
		if strings.TrimSpace(project.ID) == id {
			return index
		}
	}
	return -1
}
