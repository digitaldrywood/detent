package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
)

type AIHarnessFinding struct {
	Severity       string `json:"severity"`
	File           string `json:"file"`
	Issue          string `json:"issue"`
	Recommendation string `json:"recommendation"`
}

type AIHarnessAuditResult struct {
	Status   string             `json:"status"`
	Findings []AIHarnessFinding `json:"findings"`
}

var deprecatedHarnessInstructionPhrases = []struct {
	phrase         string
	recommendation string
}{
	{
		phrase:         "ai round verdict",
		recommendation: "Remove in-band AI round-verdict parking; Blocked is a closed list (explicit human_action or operator stop) and machine failures retry in a dispatchable lane with raw failure evidence.",
	},
	{
		phrase:         "roundblocked",
		recommendation: "Remove deprecated RoundBlocked parking expectations; machine failures retry in a dispatchable lane and non-convergence diagnosis is async and observational only.",
	},
	{
		phrase:         "non-convergence judged by",
		recommendation: "Remove in-band non-convergence parking; route source failures directly to rework with bounded raw evidence.",
	},
	{
		phrase:         "go test receipts",
		recommendation: "Remove stale Hub go test receipt instructions; rely on Go's build/test cache and immutable Hub ChangeVersion validation records.",
	},
	{
		phrase:         "go_test_receipts",
		recommendation: "Remove deprecated go_test_receipts references; rely on Go's build/test cache and Hub ChangeVersion validation records.",
	},
}

func CheckHarnessHygiene(id string, cfg workflowconfig.Config, files []InstructionFile) Check {
	var findings []string
	for _, file := range files {
		lower := strings.ToLower(file.text)
		for _, rule := range deprecatedHarnessInstructionPhrases {
			if strings.Contains(lower, rule.phrase) {
				findings = append(findings, fmt.Sprintf("%s contains deprecated harness directive %q — %s", file.path, rule.phrase, rule.recommendation))
			}
		}
	}
	policy := cfg.EffectiveModelSelection()
	if policy.Active() {
		if reviewStage, ok := policy.Stages["review"]; ok && reviewStage.Backend != nil {
			target := strings.TrimSpace(*reviewStage.Backend)
			if target != "" && !backendConfigured(cfg.AgentBackendConfigs(), target) {
				findings = append(findings, fmt.Sprintf("model_selection.stages.review.backend=%q is not configured in agents.backends", target))
			}
		}
	}
	if len(findings) == 0 {
		return Check{
			Name:   "Project " + id + " harness_hygiene",
			Status: OK,
			Detail: "No deprecated harness directives or broken stage backend overrides detected.",
		}
	}
	return Check{
		Name:   "Project " + id + " harness_hygiene",
		Status: Warn,
		Detail: strings.Join(findings, "; "),
		Hint:   "Update AGENTS.md / WORKFLOW.md / model selection to remove deprecated in-band round-verdict or go_test_receipts directives and ensure review stages resolve to configured backends. Run `detent doctor --ai` for deeper AI-assisted recommendations.",
	}
}

func CheckAIHarnessAudit(ctx context.Context, id string, cfg workflowconfig.Config, files []InstructionFile, runAI func(context.Context, string) (string, error)) Check {
	name := "Project " + id + " ai_harness_audit"
	if runAI == nil {
		return Check{
			Name:   name,
			Status: Warn,
			Detail: "AI audit runner not available.",
			Hint:   "Install or configure agy, claude, or codex in PATH and rerun `detent doctor --ai`.",
		}
	}
	prompt := BuildAIHarnessAuditPrompt(cfg, files)
	raw, err := runAI(ctx, prompt)
	if err != nil {
		return Check{
			Name:   name,
			Status: Warn,
			Detail: fmt.Sprintf("AI harness audit failed: %v", err),
			Hint:   "Verify your configured AI CLI works interactively, then rerun `detent doctor --ai`.",
		}
	}
	parsed, err := parseAIHarnessAudit(raw)
	if err != nil {
		return Check{
			Name:   name,
			Status: Warn,
			Detail: fmt.Sprintf("AI harness audit returned unparseable output: %v", err),
			Hint:   "Rerun `detent doctor --ai` or inspect the model output.",
		}
	}
	if len(parsed.Findings) == 0 {
		return Check{
			Name:   name,
			Status: OK,
			Detail: "AI audit found no loop traps, conflicting workflow rules, or misconfigured agent/review routing.",
		}
	}
	parts := make([]string, 0, len(parsed.Findings))
	for _, f := range parsed.Findings {
		sev := strings.ToUpper(strings.TrimSpace(f.Severity))
		if sev == "" {
			sev = "WARN"
		}
		parts = append(parts, fmt.Sprintf("[%s] %s: %s -> %s", sev, strings.TrimSpace(f.File), strings.TrimSpace(f.Issue), strings.TrimSpace(f.Recommendation)))
	}
	return Check{
		Name:   name,
		Status: Warn,
		Detail: strings.Join(parts, " | "),
		Hint:   "Review and apply the recommended AGENTS.md, WORKFLOW.md, or model-selection updates.",
	}
}

func BuildAIHarnessAuditPrompt(cfg workflowconfig.Config, files []InstructionFile) string {
	var b strings.Builder
	b.WriteString("Audit this Detent project's agent instructions, workflow, and model/backend configuration for:\n")
	b.WriteString("1. Deprecated harness rules (in-band AI round-verdict / RoundBlocked parking, go_test_receipts, legacy planphase gates, or GitHub working-state polling loops).\n")
	b.WriteString("2. Over-engineered harness rules or conflicting gate/finalization instructions that should be delegated to the AI with direct raw failure evidence.\n")
	b.WriteString("3. Broken or inconsistent cross-model review / stage backend routing (Org defaults vs project overrides) or stale file/script references.\n")
	b.WriteString("Return ONLY one JSON object: {\"status\":\"ok\"|\"warn\",\"findings\":[{\"severity\":\"p1\"|\"p2\",\"file\":\"...\",\"issue\":\"...\",\"recommendation\":\"...\"}]}.\n\n")

	policy := cfg.EffectiveModelSelection()
	if rawPolicy, err := json.Marshal(policy); err == nil {
		b.WriteString("Effective model selection:\n")
		b.Write(rawPolicy)
		b.WriteString("\n\n")
	}
	backends := cfg.AgentBackendConfigs()
	backendNames := make([]string, 0, len(backends))
	for _, backend := range backends {
		backendNames = append(backendNames, fmt.Sprintf("%s(%s)", backend.ID, backend.Kind))
	}
	sort.Strings(backendNames)
	fmt.Fprintf(&b, "Configured backends: %s\nGate command: %q\n\n", strings.Join(backendNames, ", "), cfg.Gate.Run)

	const maxFileBytes = 8 << 10
	for _, file := range files {
		text := file.text
		if len(text) > maxFileBytes {
			text = text[:maxFileBytes] + "\n...[truncated]"
		}
		fmt.Fprintf(&b, "--- FILE: %s ---\n%s\n\n", file.path, text)
	}
	return b.String()
}

func parseAIHarnessAudit(raw string) (AIHarnessAuditResult, error) {
	trimmed := strings.TrimSpace(raw)
	if start := strings.IndexByte(trimmed, '{'); start >= 0 {
		if end := strings.LastIndexByte(trimmed, '}'); end > start {
			trimmed = trimmed[start : end+1]
		}
	}
	var result AIHarnessAuditResult
	if err := json.Unmarshal([]byte(trimmed), &result); err != nil {
		return AIHarnessAuditResult{}, err
	}
	return result, nil
}
