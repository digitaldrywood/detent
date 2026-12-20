package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/digitaldrywood/detent/internal/cli/doctor"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
)

func doctorProjectID(project globalconfig.Project) string { return doctor.ProjectID(project) }

func projectSourceRoot(project globalconfig.Project, cfg workflowconfig.Config) string {
	return doctor.ProjectSourceRoot(project, cfg)
}

func expandDoctorWorkspacePath(path string) (string, error) {
	return doctor.ExpandWorkspacePath(path)
}

func resolveDoctorProjectPath(project globalconfig.Project, path string) (string, error) {
	return doctor.ResolveProjectPath(project, path)
}

const doctorWorkflowRuleRunawaySessionTokens = doctor.WorkflowRuleRunawaySessionTokens

const doctorWorkflowRulePinnedRouteModelRejected = doctor.WorkflowRulePinnedRouteModelRejected

type doctorWorkflowOptimizationReport = doctor.WorkflowOptimizationReport

type doctorWorkflowOptimizationFinding = doctor.WorkflowOptimizationFinding
type doctorWorkflowOptimizationPatch = doctor.WorkflowOptimizationPatch

func doctorReviewFlowWorkflowFindings(projectID string, workflowPath string, cfg workflowconfig.Config, prompt string) []doctorWorkflowOptimizationFinding {
	return doctor.ReviewFlowWorkflowFindings(projectID, workflowPath, cfg, prompt)
}

func doctorObsoleteGateLimitFindings(projectID string, configPath string, raw []byte) []doctorWorkflowOptimizationFinding {
	return doctor.ObsoleteGateLimitFindings(projectID, configPath, raw)
}

func doctorWorkflowWorkerModelChoice(cfg workflowconfig.Config) doctorWorkflowModelChoice {
	return doctor.WorkflowWorkerModelChoice(cfg)
}

func doctorWorkflowBackendConfigsByID(cfg workflowconfig.Config) map[string]workflowconfig.AgentBackend {
	return doctor.WorkflowBackendConfigsByID(cfg)
}

func doctorWorkflowBackendCommandModel(backend workflowconfig.AgentBackend) string {
	return doctor.WorkflowBackendCommandModel(backend)
}

func doctorWorkflowCommandFields(command string) []string {
	return doctor.WorkflowCommandFields(command)
}

func doctorWorkflowOptimizationWorkflowPath(project globalconfig.Project) (string, error) {
	return doctor.WorkflowOptimizationWorkflowPath(project)
}

func writeDoctorWorkflowOptimizationPretty(out io.Writer, report doctorWorkflowOptimizationReport) error {
	return doctor.WriteDoctorWorkflowOptimizationPretty(out, report)
}

func writeDoctorWorkflowOptimizationPatches(report doctorWorkflowOptimizationReport) ([]string, error) {
	return doctor.WriteDoctorWorkflowOptimizationPatches(report)
}

func doctorWorkflowOptimizationPatchesByWorkflow(report doctorWorkflowOptimizationReport) map[string][]doctorWorkflowOptimizationPatch {
	return doctor.WorkflowOptimizationPatchesByWorkflow(report)
}

func doctorWorkflowOptimizationDiff(report doctorWorkflowOptimizationReport) string {
	return doctor.WorkflowOptimizationDiff(report)
}

func doctorReviewFlowChoice(cfg workflowconfig.Config) string { return doctor.ReviewFlowChoice(cfg) }

func doctorReviewFlowGateWaitState(cfg workflowconfig.Config) string {
	return doctor.ReviewFlowGateWaitState(cfg)
}
func nativeWorkflowGitHubSteps(cfg workflowconfig.Config, prompt string) []string {
	return doctor.NativeWorkflowGitHubSteps(cfg, prompt)
}
func nativeWorkflowGitHubStepsWarning(steps []string) string {
	return doctor.NativeWorkflowGitHubStepsWarning(steps)
}

func checkDoctorNativeWorkflowInstructions(id string, cfg workflowconfig.Config, prompt string) doctorCheck {
	return doctorCheckResultFrom(doctor.CheckNativeWorkflowInstructions(id, cfg, prompt))
}

type doctorShipSkill = doctor.ShipSkill

func checkDoctorWorkflowLint(ctx context.Context, projectID string, project globalconfig.Project, cfg workflowconfig.Config, prompt string, workflowTokenThreshold int, deps doctorDeps) []doctorCheck {
	return doctorCheckResultsFrom(doctor.CheckWorkflowLint(ctx, projectID, project, cfg, prompt, workflowTokenThreshold, doctorCheckDeps(deps)))
}

func probeDoctorShipSkill(codexHome string) (doctorShipSkill, error) {
	return doctor.ProbeShipSkill(codexHome)
}

type doctorGitWorktree = doctor.GitWorktree

func checkDoctorWorkspaceGrowth(
	ctx context.Context,
	projectID string,
	workspaceRoot string,
	sourceRoot string,
	deps doctorDeps,
) (doctorCheck, bool) {
	check, ok := doctor.CheckWorkspaceGrowth(ctx, projectID, workspaceRoot, sourceRoot, doctorCheckDeps(deps))
	return doctorCheckResultFrom(check), ok
}

func checkDoctorExternalBranchWorktrees(
	ctx context.Context,
	projectID string,
	sourceRoot string,
	workspaceRoot string,
	deps doctorDeps,
) doctorCheck {
	return doctorCheckResultFrom(doctor.CheckExternalBranchWorktrees(ctx, projectID, sourceRoot, workspaceRoot, doctorCheckDeps(deps)))
}

func defaultDoctorGitWorktrees(ctx context.Context, sourceRoot string) ([]doctorGitWorktree, error) {
	return doctor.DefaultGitWorktrees(ctx, sourceRoot)
}

func uniqueDoctorStrings(values []string) []string { return doctor.UniqueStrings(values) }

func doctorTrackerUsesGitHubReads(kind string) bool { return doctor.TrackerUsesGitHubReads(kind) }

type doctorWorkflowImprovementProposal = doctor.WorkflowImprovementProposal

type doctorWorkflowProposalConnector = doctor.WorkflowProposalConnector

func doctorWorkflowProposalsForFindings(projectID string, findings []doctorWorkflowOptimizationFinding, threshold int) []doctorWorkflowImprovementProposal {
	return doctor.WorkflowProposalsForFindings(projectID, findings, threshold)
}

func doctorNormalizedWorkflowPolicy(raw []byte) []byte { return doctor.NormalizedWorkflowPolicy(raw) }

func doctorWorkflowSourceGit(ctx context.Context, sourceRoot string, args ...string) (string, error) {
	return doctor.WorkflowSourceGit(ctx, sourceRoot, args...)
}

func doctorCommandEnvironment(base []string, overrides []string) []string {
	return doctor.CommandEnvironment(base, overrides)
}

type doctorInstructionFile = doctor.InstructionFile

func doctorInstructionFiles(ctx context.Context, root, prompt, workflowPath string) ([]doctorInstructionFile, []string) {
	return doctor.InstructionFiles(ctx, root, prompt, workflowPath)
}

func checkDoctorInstructionBudget(id string, files []doctorInstructionFile, problems []string) doctorCheck {
	return doctorCheckResultFrom(doctor.CheckInstructionBudget(id, files, problems))
}
func checkDoctorGateInstructionConflict(id, command string, files []doctorInstructionFile, problems []string) doctorCheck {
	return doctorCheckResultFrom(doctor.CheckGateInstructionConflict(id, command, files, problems))
}
func checkDoctorWorkflowSourceDrift(ctx context.Context, id string, project globalconfig.Project, cfg workflowconfig.Config, deps doctorDeps) doctorCheck {
	return doctorCheckResultFrom(doctor.CheckWorkflowSourceDrift(ctx, id, project, cfg, doctorCheckDeps(deps)))
}

func checkDoctorModelPolicy(id string, cfg workflowconfig.Config) doctorCheck {
	return doctorCheckResultFrom(doctor.CheckModelPolicy(id, cfg))
}

func checkDoctorHarnessHygiene(id string, cfg workflowconfig.Config, files []doctorInstructionFile) doctorCheck {
	return doctorCheckResultFrom(doctor.CheckHarnessHygiene(id, cfg, files))
}

func checkDoctorProjectIdiomAlignment(ctx context.Context, id string, project globalconfig.Project, workflow workflowconfig.Workflow, files []doctorInstructionFile) doctorCheck {
	return doctorCheckResultFrom(doctor.CheckProjectIdiomAlignment(ctx, id, project, workflow, files))
}

func checkDoctorAIHarnessAudit(ctx context.Context, id string, cfg workflowconfig.Config, files []doctorInstructionFile, runAI func(context.Context, string) (string, error)) doctorCheck {
	return doctorCheckResultFrom(doctor.CheckAIHarnessAudit(ctx, id, cfg, files, runAI))
}

func defaultDoctorAIHarnessAudit(_ doctorDeps) func(context.Context, string, string) (string, error) {
	return func(ctx context.Context, _ string, prompt string) (result string, retErr error) {
		isolatedDir, err := os.MkdirTemp("", "detent-doctor-ai-*")
		if err != nil {
			return "", fmt.Errorf("create isolated doctor audit dir: %w", err)
		}
		defer func() {
			retErr = errors.Join(retErr, os.RemoveAll(isolatedDir))
		}()

		readOnlyPrompt := "READ-ONLY AUDIT MODE: Do not create, edit, or delete any files and do not run commands. Return only the requested JSON.\n\n" + prompt
		for _, bin := range []string{"agy", "claude", "codex"} {
			if _, err := exec.LookPath(bin); err != nil {
				continue
			}
			var cmd *exec.Cmd
			switch bin {
			case "agy":
				cmd = exec.CommandContext(ctx, "agy", "--disable-slash-commands", "--sandbox", "--print-timeout", "120s", "--print", readOnlyPrompt) // #nosec G204 -- doctor runs an allowlisted AI CLI in an isolated temp directory.
			case "claude":
				cmd = exec.CommandContext(ctx, "claude", "-p", readOnlyPrompt) // #nosec G204 -- doctor runs an allowlisted AI CLI in an isolated temp directory.
			case "codex":
				cmd = exec.CommandContext(ctx, "codex", "exec", readOnlyPrompt) // #nosec G204 -- doctor runs an allowlisted AI CLI in an isolated temp directory.
			}
			cmd.Dir = isolatedDir
			out, runErr := cmd.CombinedOutput()
			if runErr != nil {
				return "", fmt.Errorf("%s audit failed: %w (%s)", bin, runErr, strings.TrimSpace(string(out)))
			}
			return string(out), nil
		}
		return "", errors.New("no supported AI CLI (agy, claude, codex) found in PATH")
	}
}

type doctorCapabilityState = doctor.CapabilityState

const doctorCapabilityConfigured = doctor.CapabilityConfigured
const doctorCapabilityUnused = doctor.CapabilityUnused

type doctorCapabilityReport = doctor.CapabilityReport

func checkDoctorCapabilities(project globalconfig.Project, workflow workflowconfig.Workflow) doctorCheck {
	return doctorCheckResultFrom(doctor.CheckCapabilities(project, workflow))
}
func findDoctorIssueEffortGuidance(sourceRoot string) (_ string, resultErr error) {
	return doctor.FindIssueEffortGuidance(sourceRoot)
}

const doctorWorkflowDefaultTokenThreshold = doctor.WorkflowDefaultTokenThreshold

type doctorWorkflowSkillSuggestion = doctor.WorkflowSkillSuggestion

func doctorCheckDeps(deps doctorDeps) doctor.Deps {
	return doctor.Deps{
		LookupEnv:            deps.lookupEnv,
		ResolveCommandInDir:  deps.resolveCommandInDir,
		RunCommandInDir:      deps.runCommandInDir,
		ShipSkillProbe:       deps.shipSkillProbe,
		GitHubRepositoryInfo: deps.githubRepositoryInfo,
		GitWorktrees:         deps.gitWorktrees,
	}
}

func doctorCheckResultFrom(check doctor.Check) doctorCheck {
	return doctorCheck{
		Name:                     check.Name,
		Status:                   check.Status,
		Detail:                   check.Detail,
		Hint:                     check.Hint,
		IdiomFindings:            check.IdiomFindings,
		WorkflowSkillSuggestions: check.WorkflowSkillSuggestions,
		Capabilities:             check.Capabilities,
		WorkflowOptimization:     check.WorkflowOptimization,
	}
}

func doctorCheckResultsFrom(checks []doctor.Check) []doctorCheck {
	if checks == nil {
		return nil
	}
	out := make([]doctorCheck, len(checks))
	for i, check := range checks {
		out[i] = doctorCheckResultFrom(check)
	}
	return out
}

const doctorWorkflowRuleRepositoryMergePolicy = doctor.WorkflowRuleRepositoryMergePolicy

type doctorWorkflowModelChoice = doctor.WorkflowModelChoice
