package executionapi

import (
	"strings"

	"github.com/digitaldrywood/detent/internal/hubserver/healthsignals"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/reports"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func AttemptFailureSummary(data tracker.NativeRunData, status string) *leasestore.AttemptFailure {
	example, class := reports.FailureFromAttempt(data, status)
	summary := &leasestore.AttemptFailure{}
	if example = hubapi.BoundedFailureText(strings.ReplaceAll(example, "\x00", "\uFFFD"), leasestore.MaxAttemptFailureExampleBytes); example == "" {
		return summary
	}
	summary.Example, summary.Class = example, class
	if data.Runtime != nil && data.Runtime.Landing != nil && !data.Runtime.Landing.ObservedAt.IsZero() {
		summary.LandingObservedAt = new(data.Runtime.Landing.ObservedAt.UTC())
	}
	return summary
}

func ApplyHealthAttemptData(a *healthsignals.RateAttempt, data tracker.NativeRunData) {
	a.Session = data.SessionID
	if data.TerminalFailure != nil {
		a.Stage = data.TerminalFailure.Stage
	}
	if f := data.Finalization; f != nil && f.Settled && f.Changed {
		a.SourceVersion = f.VersionID
	}
	if isInstanceSetupRefusal(a.Status, data) {
		a.InstanceSetupFailure = true
	}
	projected := tracker.NativeRunData{TerminalFailure: data.TerminalFailure, Finalization: data.Finalization}
	if data.Runtime != nil {
		projected.Runtime = &tracker.NativeRuntimeObservation{HeartbeatAt: data.Runtime.HeartbeatAt, Landing: data.Runtime.Landing}
	}
	text, _ := reports.FailureFromAttempt(projected, a.Status)
	if a.InstanceSetupFailure && text == "" && data.TerminalFailure != nil {
		f := data.TerminalFailure
		switch {
		case f.Error != "":
			text = f.Error
		case f.ErrorClass != "":
			text = f.ErrorClass
		default:
			text = strings.TrimSpace(f.Summary)
		}
	}
	a.Recovery = healthsignals.New(healthsignals.Deps{NormalizeFailureSignature: reports.NormalizeFailureSignature}).RecoveryReason(text)
	if text != "" && a.Recovery == "" {
		a.Signature = reports.NormalizeFailureSignature(text)
	}
	if r := data.Runtime; r != nil {
		a.Heartbeat = r.HeartbeatAt
		if l := r.Landing; l != nil {
			if l.Landed || l.RefusalKind != "" {
				a.LandingAt = l.ObservedAt
				a.Landing, a.Landed, a.Conflict = true, l.Landed, !l.Landed && l.RefusalKind == "conflict"
				if l.Landed && l.ChangeID != "" {
					a.LandingKey = l.ChangeID + "\x00" + l.VersionID + "\x00" + l.MergeSHA
				}
			}
		}
	}
}

func isRunnerSetupRefusalClass(class string) bool {
	if strings.HasPrefix(class, "provider_identity_mismatch") {
		return true
	}
	if tracker.WorkspaceResourceMessage(class) != "" {
		return true
	}
	switch class {
	case "backend_startup", "protocol", "workspace_hook", "provider_refusal",
		"provider_report_source_missing", "provider_reservation_missing",
		"provider_capacity_decreased", "provider_capability_changed",
		"provider_phase_reservation_mismatch", "provider_reservation_refused":
		return true
	default:
		return false
	}
}

func isInstanceSetupRefusal(status string, data tracker.NativeRunData) bool {
	if status != "failed" && status != "cancelled" {
		return false
	}
	f := data.TerminalFailure
	if f == nil || f.ErrorClass == "lease_released" || f.Attribution == "issue" {
		return false
	}
	switch f.Stage {
	case "pre_provider", "workspace_preparation":
		return f.Attribution == "instance" || isRunnerSetupRefusalClass(f.ErrorClass)
	case "review":
		if status == "cancelled" && (f.Attribution == "instance" || isRunnerSetupRefusalClass(f.ErrorClass) || f.Error != "" || f.ErrorClass != "") {
			return true
		}
		return data.Identity == nil && (f.Attribution == "instance" || isRunnerSetupRefusalClass(f.ErrorClass))
	default:
		return false
	}
}
