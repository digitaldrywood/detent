package cli

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/digitaldrywood/detent/internal/cli/doctor"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	ghconnector "github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/gate"
)

func defaultDoctorWorkflowSources(ctx context.Context, cfg workflowconfig.Config, repository string) (_ map[string]string, resultErr error) {
	conn, err := ghconnector.NewConnector(doctorGitHubConnectorConfig(cfg))
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, conn.Close()) }()
	return conn.FetchWorkflowSources(ctx, repository)
}

func checkDoctorCITriggerShape(ctx context.Context, id string, cfg workflowconfig.Config, deps doctorDeps) doctorCheck {
	check := doctorCheck{Name: "Project " + id + " ci_trigger_shape", Status: doctorOK}
	if !doctorTrackerUsesGitHubReads(cfg.Tracker.Kind) {
		check.Detail = "not a GitHub tracker; not applicable"
		return check
	}
	var policyProblems []string
	if deps.githubBranchPolicy != nil && strings.TrimSpace(cfg.Tracker.Repository) != "" {
		policy, err := deps.githubBranchPolicy(ctx, cfg, cfg.Tracker.Repository)
		if err != nil {
			policyProblems = append(policyProblems, "branch policy evidence unavailable: "+err.Error())
		} else {
			if policy.RulesUnavailableOnPlan {
				policyProblems = append(policyProblems, "branch rules unavailable on the repository plan")
			}
			cfg.Gate.RequiredStatusChecks = uniqueDoctorStrings(append(append([]string(nil), cfg.Gate.RequiredStatusChecks...), policy.RequiredStatusChecks...))
		}
	}
	if len(cfg.Gate.RequiredStatusChecks) == 0 {
		check.Detail = "no required status checks configured or discovered"
		if len(policyProblems) > 0 {
			check.Status = doctorWarn
			check.Detail = strings.Join(policyProblems, "; ")
		}
		return check
	}
	if gate.Effective(cfg.Gate).Kind == gate.KindCommand {
		cfg.Gate.RequiredStatusChecks = slices.DeleteFunc(append([]string(nil), cfg.Gate.RequiredStatusChecks...), func(name string) bool {
			return name == "local-gate"
		})
	}
	if len(cfg.Gate.RequiredStatusChecks) == 0 {
		check.Detail = "local-gate is published as a commit status after the command gate; no Actions producer is required"
		if len(policyProblems) > 0 {
			check.Status = doctorWarn
			check.Detail = strings.Join(policyProblems, "; ")
		}
		return check
	}
	read := deps.githubWorkflows
	if read == nil {
		check.Status = doctorWarn
		check.Detail = "workflow evidence reader unavailable"
		return check
	}
	sources, err := read(ctx, cfg, cfg.Tracker.Repository)
	if err != nil {
		check.Status = doctorWarn
		check.Detail = "workflow evidence unavailable: " + err.Error()
		return check
	}
	problems := append(policyProblems, doctor.AnalyzeCITriggerShape(sources, cfg.Gate.RequiredStatusChecks, cfg.Gate.CITriggerLabel)...)
	if len(problems) > 0 {
		check.Status = doctorWarn
		check.Detail = strings.Join(problems, "; ")
	} else {
		check.Detail = "required-check workflows have no labeled trigger without head-SHA concurrency"
	}
	check.Hint = "Configure gate.ci_trigger_label for label-gated required checks or enable automatic PR CI. Use a concurrency group containing ${{ github.event.pull_request.head.sha }}; workflow files are read from the remote default branch."
	return check
}
