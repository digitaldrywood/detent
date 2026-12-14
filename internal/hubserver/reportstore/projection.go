package reportstore

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type EventProjection struct {
	ActivityStage           string
	ActivityNoChangeStatus  string
	ProcessEvidenceStatus   string
	ProcessPeakMemoryBytes  int64
	ProcessUserCPUSeconds   float64
	ProcessSystemCPUSeconds float64
	ProcessWallSeconds      float64
	ProcessLeaseID          string
	ProcessFencingToken     int64
	ProcessRunnerID         string
	ProcessMachineID        string
	DurationSeconds         float64
	PhaseTimingStatus       string
	RuntimePhase            string
	PhaseStartedAt          *time.Time
	PhasesDropped           int32
	PhaseTimingLive         string
	RunSequence             int64
	RunStatus               string
	Role                    string
	Model                   string
	Effort                  string
	Failed                  bool
	FailureClass            string
	FailureKind             string
	LandingReceipt          bool
	Landed                  bool
	LandingChangeID         string
	ReworkClass             string
	ReworkKind              string
}

func ProjectEvent(event tracker.CollaborationEvent) *EventProjection {
	if event.Data.Run == nil && (event.Type != "workflow.transitioned" || event.Data.ToState != "Rework") {
		return nil
	}
	out := &EventProjection{ProcessEvidenceStatus: "unknown"}
	if event.Type == "workflow.transitioned" && event.Data.ToState == "Rework" {
		class := ClassifyReworkReason(event.Data.FromState, event.Data.ReasonDetail)
		out.ReworkClass, out.ReworkKind = class.Name, class.Kind
	}
	if run := event.Data.Run; run != nil {
		out.ActivityStage, out.ActivityNoChangeStatus = activityFacts(*run)
		out.PhaseTimingStatus = "partial"
		out.PhaseTimingLive = "partial"
		out.RunSequence, out.RunStatus = run.Sequence, "running"
		if event.Type == "run.finished" {
			out.ProcessEvidenceStatus = "unavailable"
			out.ProcessLeaseID, out.ProcessFencingToken, out.ProcessRunnerID, out.ProcessMachineID = string(run.LeaseID), int64(run.FencingToken), run.RunnerID, string(run.MachineID)
		}
		if u := run.ProcessUsage; event.Type == "run.finished" && u != nil && u.PeakMemoryBytes > 0 && u.WallSeconds > 0 && u.UserCPUSeconds >= 0 && u.SystemCPUSeconds >= 0 && !math.IsInf(u.WallSeconds+u.UserCPUSeconds+u.SystemCPUSeconds, 0) && !math.IsNaN(u.WallSeconds+u.UserCPUSeconds+u.SystemCPUSeconds) {
			cores := (u.UserCPUSeconds + u.SystemCPUSeconds) / u.WallSeconds
			if !math.IsInf(cores, 0) && !math.IsNaN(cores) {
				out.ProcessEvidenceStatus = "usable"
				out.ProcessPeakMemoryBytes, out.ProcessUserCPUSeconds, out.ProcessSystemCPUSeconds, out.ProcessWallSeconds = u.PeakMemoryBytes, u.UserCPUSeconds, u.SystemCPUSeconds, u.WallSeconds
			}
		}
		if event.Type == "run.finished" {
			out.RunStatus = run.Outcome
		}
		if runtime := run.Runtime; runtime != nil {
			out.RuntimePhase = runtime.Phase
			if runtime.PhasesDropped > 0 {
				out.PhasesDropped = int32(min(runtime.PhasesDropped, math.MaxInt32))
			}
			if len(runtime.Phases) > 0 && runtime.PhasesDropped == 0 {
				out.PhaseTimingStatus = "complete"
			}
			allPriorClosed := runtime.PhasesDropped == 0
			for i, phase := range runtime.Phases {
				if phase.StartedAt.IsZero() || phase.FinishedAt.IsZero() || phase.FinishedAt.Before(phase.StartedAt) {
					out.PhaseTimingStatus = "partial"
				}
				if !phase.FinishedAt.IsZero() {
					out.DurationSeconds += max(0, phase.FinishedAt.Sub(phase.StartedAt).Seconds())
				}
				if i < len(runtime.Phases)-1 {
					if phase.StartedAt.IsZero() || phase.FinishedAt.IsZero() || phase.FinishedAt.Before(phase.StartedAt) || phase.FinishedAt.After(runtime.Phases[i+1].StartedAt) {
						allPriorClosed = false
					}
				} else if !phase.StartedAt.IsZero() {
					startedAt := phase.StartedAt.UTC().Truncate(time.Microsecond)
					out.PhaseStartedAt = &startedAt
					if allPriorClosed {
						if phase.FinishedAt.IsZero() {
							out.PhaseTimingLive = "open"
						} else if !phase.FinishedAt.Before(phase.StartedAt) {
							out.PhaseTimingLive = "complete"
						}
					}
				}
			}
			out.Role, out.Model, out.Effort = runtime.Identity.Role, runtime.Identity.Model(), runtime.Identity.ReasoningEffort.Value
			if landing := runtime.Landing; landing != nil {
				out.LandingReceipt, out.Landed, out.LandingChangeID = true, landing.Landed, landing.ChangeID
			}
		}
		text := failureText(*run, out.RunStatus)
		if text != "" {
			class := ClassifyFailure(text)
			out.Failed, out.FailureClass, out.FailureKind = true, class.Name, class.Kind
		}
	}
	return out
}

func failureText(data tracker.NativeRunData, status string) string {
	if r := data.Runtime; r != nil && r.Landing != nil && !r.Landing.Landed {
		if r.Landing.RefusalKind == "conflict" || r.Landing.RefusalKind == "base_protected" {
			return "landing refused: " + r.Landing.RefusalKind
		}
	}
	if f := data.TerminalFailure; f != nil && f.Error != "" && status != "cancelled" {
		return f.Error
	}
	if r := data.Runtime; r != nil && r.Landing != nil && r.Landing.GateFailed && r.Landing.Gate != nil {
		return fmt.Sprintf("landing gate failed: exit status %d", r.Landing.Gate.ExitCode)
	}
	if status != "failed" && status != "interrupted" {
		return ""
	}
	if r := data.Runtime; r != nil && r.Validation != nil && r.Validation.ExitCode != 0 && r.Validation.Stage == gate.StageSourceFinalization {
		return fmt.Sprintf("source finalization gate failed: exit status %d", r.Validation.ExitCode)
	}
	if f := data.Finalization; f != nil {
		if f.VersionError != "" {
			return f.VersionCode + ": " + f.VersionError
		}
		if f.Error != "" {
			return f.Error
		}
	}
	if f := data.TerminalFailure; f != nil {
		return strings.TrimSpace(f.Provider + " " + f.Operation + " " + f.ProviderCode + ": " + f.Summary)
	}
	if status == "failed" {
		return "attempt failed: recorded error unavailable"
	}
	return ""
}

func activityFacts(run tracker.NativeRunData) (stage, noChangeStatus string) {
	runtime := run.Runtime
	if runtime != nil {
		stage = runtime.Phase
		if stage == "" || stage == "completed" {
			stage = ""
			for i := len(runtime.Phases) - 1; runtime.PhasesDropped == 0 && i >= 0; i-- {
				if name := runtime.Phases[i].Name; name != "" && name != "completed" {
					stage = name
					break
				}
			}
		}
	}
	if failure := run.TerminalFailure; failure != nil && failure.Stage != "" {
		stage = failure.Stage
	}
	if stage == "" {
		stage = "unknown"
	}
	final := run.Finalization
	switch {
	case final != nil && final.NoChange != nil && final.NoChange.VerifiedSHA != "" && !final.Changed:
		if runtime != nil && runtime.Completion != nil {
			if runtime.Completion.AcceptanceRecorded {
				return stage, "accepted"
			}
			return stage, "unaccepted"
		}
	case final != nil && final.Changed, runtime != nil && runtime.Landing != nil && runtime.Landing.Landed:
		return stage, "not_applicable"
	}
	return stage, "unknown"
}
