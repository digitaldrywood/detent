package runner

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/runner/activityprofile"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type activityRecorder = activityprofile.Recorder

var shellCommandSegments = activityprofile.ShellCommandSegments

func (r *Runner) startActivityProfile(ctx context.Context, request RunRequest, sessionID int64, workspace string, workflow config.Workflow, stage string) *activityprofile.Recorder {
	backend, ok := r.store.(activityprofile.Store)
	if !ok || sessionID <= 0 {
		return nil
	}
	var observeRuntime func(context.Context, tracker.NativeRuntimeObservation) error
	if runtime, ok := request.Execution.(RuntimeExecution); ok {
		observeRuntime = runtime.ObserveRuntime
	}
	return activityprofile.Start(ctx, activityprofile.StartParams{
		Store:          backend,
		ProjectID:      r.projectID,
		SessionID:      sessionID,
		WorkAttemptID:  request.WorkAttemptID,
		Generation:     request.Generation,
		StartedAt:      request.StartedAt,
		IssueID:        request.Issue.ID,
		Identifier:     request.Issue.Identifier,
		IssueURL:       request.Issue.URL,
		PRNumber:       pullRequestNumber(request.Issue),
		Workspace:      workspace,
		Workflow:       workflow,
		Stage:          stage,
		HasExecution:   request.Execution != nil,
		ObserveRuntime: observeRuntime,
		RecordPipeline: func(timing gate.PipelineTiming) {
			r.recordPipeline(request, timing)
		},
		Logger: r.logger,
		Now:    r.now,
	})
}

func observeActivity(recorder *activityprofile.Recorder, update AgentUpdate, at time.Time, head string, headAt time.Time) {
	if recorder == nil {
		return
	}
	var actions []activityprofile.NativeCommandAction
	if len(update.NativeActions) > 0 {
		actions = make([]activityprofile.NativeCommandAction, len(update.NativeActions))
		for i, action := range update.NativeActions {
			actions[i] = activityprofile.NativeCommandAction{
				Type:    action.Type,
				Command: action.Command,
				Name:    action.Name,
				Path:    action.Path,
			}
		}
	}
	recorder.Observe(activityprofile.Update{
		Type:              activityprofile.UpdateType(update.Type),
		ItemID:            update.ItemID,
		TurnID:            update.TurnID,
		ThreadID:          update.ThreadID,
		ProviderSessionID: update.ProviderSessionID,
		Tool:              update.Tool,
		Command:           update.Command,
		Delta:             update.Delta,
		Status:            update.Status,
		ExitCode:          update.ExitCode,
		NativeActions:     actions,
		CWD:               update.CWD,
	}, at, head, headAt)
}
