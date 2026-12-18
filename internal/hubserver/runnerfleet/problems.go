package runnerfleet

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/sprites"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/update"
)

const cachedProbeProblemWindow = 2 * time.Minute

func hubProblems(protocol int, rejected bool) []runnerauth.Problem {
	problems := []runnerauth.Problem{}
	if rejected {
		problems = append(problems, runnerauth.NewProblem("settings_rejected"))
	}
	if protocol != 0 && protocol != 2 {
		problems = append(problems, runnerauth.NewProblem("version_unsupported"))
	}
	return problems
}

func ApplyProblemView(r *runnerauth.Runner, spriteName string, now time.Time) {
	r.Problems = runnerauth.MergeProblems(r.Problems, r.Problems, r.LastHeartbeatAt)
	if r.IsCheckWorker() {
		r.Problems = slices.DeleteFunc(r.Problems, func(p runnerauth.Problem) bool {
			return p.IsLLMProviderProblem()
		})
	}
	if spriteName != "" {
		reported := r.Problems
		r.Problems = slices.DeleteFunc(slices.Clone(reported), func(p runnerauth.Problem) bool {
			return p.IsProviderSignInFailure() && runnerauth.BackendExecutableMissing(reported, p.ProjectID, p.Subject)
		})
	}
	if spriteName != "" && r.IsolationTier == isolation.Sandbox {
		for index := range r.Problems {
			if r.Problems[index].Code == "tier_unavailable" {
				r.Problems[index].Message = sprites.SandboxUnavailableReason
			}
		}
	}
	if obs := r.Update; obs != nil && obs.Receipt != nil && obs.Receipt.Applied != nil && obs.Receipt.Applied.VerifiedRelease && !obs.Running.Matches(*obs.Receipt.Applied) {
		comparison, err := update.CompareVersions(obs.Running.Version, obs.Receipt.Applied.Version)
		if err != nil || comparison <= 0 {
			problem := runnerauth.NewProblem("update_applied_not_running")
			problem.Message = fmt.Sprintf("The runner control process is running %s while verified release %s is applied.", obs.Running.Version, obs.Receipt.Applied.Version)
			problem.ReportedAt = obs.ObservedAt
			r.Problems = append(r.Problems, runnerauth.MergeProblems(nil, []runnerauth.Problem{problem}, obs.Receipt.ObservedAt)...)
		}
	}
	r.Problems = slices.DeleteFunc(r.Problems, func(p runnerauth.Problem) bool {
		return p.Code == "backend_probe_failed" && p.CachedCapabilities && p.Subject == "backend_isolation" && p.Check == "runner isolation probe" && !p.FirstSeen.IsZero() && now.Before(p.FirstSeen.Add(cachedProbeProblemWindow))
	})
	if len(r.Problems) > 0 && r.Health != "revoked" && r.Health != "expired" {
		r.Health = "needs_attention"
	}
}

func mergeHeartbeatProblems(previous []runnerauth.Problem, request NativeMachineHeartbeatRequest, project tracker.ProjectID, checkWorker bool, now time.Time) []runnerauth.Problem {
	current := slices.DeleteFunc(slices.Clone(request.Problems), func(p runnerauth.Problem) bool {
		return p.Code == "settings_rejected" || p.Code == "version_unsupported" || p.Code == "policy_mismatch" || p.IsProviderSignInFailure() || checkWorker && p.IsLLMProviderProblem()
	})
	current = append(current, hubProblems(request.ProtocolMajor, request.SettingsRejected)...)
	if !checkWorker {
		signIn := providerSignInProblems(previous, project, request.LocalChecks, runnerstore.MaxStoredProblems-len(current))
		current = append(current, signIn...)
	}
	return runnerauth.MergeProblems(previous, current, now)
}

func providerSignInProblems(previous []runnerauth.Problem, project tracker.ProjectID, checks *runnerauth.LocalChecks, limit int) []runnerauth.Problem {
	var problems []runnerauth.Problem
	if checks != nil {
		for _, result := range checks.BackendSignIn {
			if result.Status != runnerauth.BackendSignInFailed || len(problems) >= limit {
				continue
			}
			problem := runnerauth.Problem{Code: "backend_missing", ProjectID: string(project), Subject: result.ID,
				Check: runnerauth.ProviderSignInCheck, Message: "not signed in", FixHint: "Sign in on this runner, then wait for its next heartbeat.",
				ReportedAt: checks.ProviderAt}
			switch result.Kind {
			case "codex":
				problem.FixCommand = "codex login --device-auth"
			case "claude_code":
				problem.FixCommand = "claude auth login"
			case "antigravity":
				problem.FixCommand = runnerauth.AntigravityLoginCommand(result.Home)
				if result.Home == "" {
					problem.FixHint = "Run agy once and sign in (with AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1 HOME=<options.home> agy if options.home is configured)."
				}
			}
			problems = append(problems, problem)
		}
	}
	for _, problem := range previous {
		if problem.IsProviderSignInFailure() && (checks == nil || problem.ProjectID != string(project)) && len(problems) < limit {
			problems = append(problems, problem)
		}
	}
	return problems
}

func sameProviderSignInFailures(previous, current []runnerauth.Problem) bool {
	keys := func(problems []runnerauth.Problem) map[[2]string]bool {
		result := make(map[[2]string]bool)
		for _, problem := range problems {
			if problem.IsProviderSignInFailure() {
				result[[2]string{problem.ProjectID, problem.Subject}] = true
			}
		}
		return result
	}
	return maps.Equal(keys(previous), keys(current))
}

func AppendRuntimeProblems(r *runnerauth.Runner, lease runnerstore.FleetLease) {
	if lease.RuntimeAttemptID == "" || lease.RuntimeTimeoutAt == nil || !slices.Contains(r.ProjectIDs, lease.Lease.ProjectID) {
		return
	}
	switch sessiontimeout.Kind(lease.RuntimeTimeoutCode) {
	case sessiontimeout.Idle, sessiontimeout.CommandDeadline, sessiontimeout.TurnDeadline:
	default:
		return
	}
	at := *lease.RuntimeTimeoutAt
	r.Problems = append(r.Problems, runnerauth.Problem{Code: "runtime_expired", ProjectID: string(lease.Lease.ProjectID), Subject: lease.RuntimeAttemptID,
		Check: lease.RuntimeTimeoutCode, Message: "The runner reported that a provider session exceeded its execution deadline.",
		FixHint: "Inspect the attempt's provider session and command diagnostics.", FirstSeen: at, ReportedAt: at})
	if r.Health != "revoked" && r.Health != "expired" {
		r.Health = "needs_attention"
	}
}
