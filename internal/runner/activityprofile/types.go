package activityprofile

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
)

type UpdateType string

const (
	UpdateTurnStarted   UpdateType = "turn_started"
	UpdateTurnCompleted UpdateType = "turn_completed"
	UpdateToolStarted   UpdateType = "tool_started"
	UpdateToolOutput    UpdateType = "tool_output"
	UpdateToolCompleted UpdateType = "tool_completed"
)

type NativeCommandAction struct {
	Type    string `json:"type,omitempty"`
	Command string `json:"command,omitempty"`
	Name    string `json:"name,omitempty"`
	Path    string `json:"path,omitempty"`
}

type Update struct {
	Type              UpdateType
	ItemID            string
	TurnID            string
	ThreadID          string
	ProviderSessionID string
	Tool              string
	Command           string
	Delta             string
	Status            string
	ExitCode          *int
	NativeActions     []NativeCommandAction
	CWD               string
}

type Store interface {
	SaveWorkflowActivityProfile(context.Context, int64, store.WorkflowPhaseEvent, workflowmetrics.ActivityProfile) (int64, error)
}

type StartParams struct {
	Store          Store
	ProjectID      string
	SessionID      int64
	WorkAttemptID  int64
	Generation     uint64
	StartedAt      time.Time
	IssueID        string
	Identifier     string
	IssueURL       string
	PRNumber       *int64
	Workspace      string
	Workflow       config.Workflow
	Stage          string
	HasExecution   bool
	ObserveRuntime func(context.Context, tracker.NativeRuntimeObservation) error
	RecordPipeline func(gate.PipelineTiming)
	Logger         *slog.Logger
	Now            func() time.Time
}

type Recorder = activityRecorder

func (r *Recorder) Observe(update Update, at time.Time, head string, headAt time.Time) {
	r.observe(update, at, head, headAt)
}

func (r *Recorder) Finish() {
	r.finish()
}

func (r *Recorder) Flush() {
	if r == nil {
		return
	}
	r.wake <- struct{}{}
}

func Hash(value string) string {
	return activityHash(value)
}

func (r *Recorder) SetRuntimePhase(phase string) {
	if r == nil {
		return
	}
	r.runtimeMu.Lock()
	defer r.runtimeMu.Unlock()
	r.phase = phase
}

func (r *Recorder) SetCacheWait(lock string) {
	if r == nil {
		return
	}
	r.runtimeMu.Lock()
	defer r.runtimeMu.Unlock()
	r.cacheWait = lock
}

func ShellCommandSegments(command string) []string {
	segments := make([]string, 0, 4)
	start := 0
	quote := byte(0)
	escaped := false
	appendSegment := func(end int) {
		if segment := strings.TrimSpace(command[start:end]); segment != "" {
			segments = append(segments, segment)
		}
	}
	for index := 0; index < len(command); index++ {
		current := command[index]
		if escaped {
			escaped = false
			continue
		}
		if current == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if current == quote {
				quote = 0
			}
			continue
		}
		if current == '\'' || current == '"' {
			quote = current
			continue
		}
		separatorLength := 0
		switch current {
		case ';', '\n':
			separatorLength = 1
		case '&':
			if index+1 < len(command) && command[index+1] == '&' {
				separatorLength = 2
			}
		case '|':
			separatorLength = 1
			if index+1 < len(command) && command[index+1] == '|' {
				separatorLength = 2
			}
		}
		if separatorLength == 0 {
			continue
		}
		appendSegment(index)
		index += separatorLength - 1
		start = index + 1
	}
	appendSegment(len(command))
	return segments
}

func shellCommandSegments(command string) []string {
	return ShellCommandSegments(command)
}
