package claimapi

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workpad"
)

type AttemptFactsDeps struct {
	ReadAttempt    func(context.Context, hubrecords.TenantAttemptSnapshot) (tracker.NativeRunData, error)
	ReadCheckpoint func(context.Context, hubrecords.TenantAttemptSnapshot) (*tracker.NativeCheckpoint, error)
	AttemptStatus  func(tracker.NativeRunEvent) (string, error)
}

func AnsweredClaimKind(data tracker.NativeRunData, checkpoint *tracker.NativeCheckpoint) string {
	disposition := data.Disposition
	publication := checkpoint != nil && (checkpoint.ExternalEffect == "git_push" || checkpoint.ExternalEffect == "pr_create")
	if publication && (disposition == nil || checkpoint.EffectState == "pending" || checkpoint.EffectState == "ambiguous") {
		return ""
	}
	if disposition != nil && disposition.Status == workpad.StatusInProgress && !disposition.Blockers && !disposition.HumanAction && disposition.ReasonCode == "" {
		return ""
	}
	if disposition == nil || disposition.HumanAction {
		if signal, reported := workpad.SignalFromComment(data.CompletionBody, "", ""); reported && signal != nil && signal.Invalid == nil && signal.HumanAction != "" {
			return "human_action"
		}
	}
	if data.Runtime != nil && data.Runtime.Completion != nil && data.Runtime.Completion.AcceptanceRecorded {
		return "recorded_acceptance"
	}
	return ""
}
