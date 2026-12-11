package doctor

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/gate"
)

const (
	idiomCategoryConfig       = "config_idioms"
	idiomCategoryGate         = "gate_alignment"
	idiomCategoryInstructions = "instruction_alignment"
)

var deprecatedConfigKeys = map[string]struct {
	issue string
	hint  string
}{
	"planphase": {
		issue: "uses deprecated planphase knob",
		hint:  "Remove planphase from detent.yaml; handle planning inside the native implementation and review workflow.",
	},
	"plan_phase": {
		issue: "uses deprecated plan_phase knob",
		hint:  "Remove plan_phase from detent.yaml; handle planning inside the native implementation and review workflow.",
	},
	"go_test_receipts": {
		issue: "uses deprecated go_test_receipts knob",
		hint:  "Remove go_test_receipts from detent.yaml; rely on Go's build/test cache and Hub ChangeVersion validation records.",
	},
	"round_verdict": {
		issue: "uses deprecated round_verdict in-band judge knob",
		hint:  "Remove round_verdict from detent.yaml; route failures directly to rework with bounded raw evidence.",
	},
	"round_blocked": {
		issue: "uses deprecated round_blocked parking knob",
		hint:  "Remove round_blocked from detent.yaml; Blocked is reserved for explicit human_action or operator stops.",
	},
}

var idiomInstructionRules = []struct {
	phrase     string
	nativeOnly bool
	issue      string
	hint       string
}{
	{
		phrase: "ai round verdict",
		issue:  "references deprecated in-band AI round verdict parking",
		hint:   "Remove in-band AI round-verdict blocking; Blocked is a closed list (explicit human_action or operator stop) and machine failures retry in a dispatchable lane.",
	},
	{
		phrase: "roundblocked",
		issue:  "references deprecated RoundBlocked park path",
		hint:   "Remove RoundBlocked expectations; route source failures directly to rework with raw failure evidence.",
	},
	{
		phrase: "round_blocked",
		issue:  "references deprecated round_blocked park path",
		hint:   "Remove round_blocked expectations; route source failures directly to rework with raw failure evidence.",
	},
	{
		phrase: "non-convergence judged by",
		issue:  "expects in-band non-convergence parking",
		hint:   "Remove in-band non-convergence parking; keep non-convergence diagnosis async and observational without a dispatch veto.",
	},
	{
		phrase: "go test receipts",
		issue:  "references deprecated Hub go test receipts",
		hint:   "Remove go test receipts references; rely on Go's standard test cache and Hub ChangeVersion validation records.",
	},
	{
		phrase: "go_test_receipts",
		issue:  "references deprecated go_test_receipts",
		hint:   "Remove go_test_receipts references; rely on Go's standard test cache and Hub ChangeVersion validation records.",
	},
	{
		phrase:     "local orchestrator",
		nativeOnly: true,
		issue:      "references legacy local orchestrator workflow on a hub_native project",
		hint:       "Update instructions to describe Hub-owned board/lease state and stateless runner execution.",
	},
	{
		phrase:     "standalone mode",
		nativeOnly: true,
		issue:      "references legacy standalone mode on a hub_native project",
		hint:       "Remove standalone mode instructions; runners connect to the Hub under hub_native.",
	},
}

var (
	backtickSpanPattern  = regexp.MustCompile("`([^`\n]+)`")
	scriptTokenPattern   = regexp.MustCompile(`(?:\./)?scripts/[A-Za-z0-9_./-]+\.[A-Za-z0-9]+`)
	makeTargetLineRegexp = regexp.MustCompile(`^([A-Za-z0-9_.-]+(?:\s+[A-Za-z0-9_.-]+)*)\s*:(?:[^=]|$)`)
	shellRunners         = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "pwsh": true, "python": true, "python3": true, "node": true}
	checkedPathExts      = map[string]bool{
		".go": true, ".md": true, ".yaml": true, ".yml": true, ".sh": true,
		".json": true, ".sql": true, ".ts": true, ".tsx": true, ".js": true,
		".py": true, ".toml": true,
	}
	ignoredGeneratedPaths = map[string]bool{
		"docs/config.md":        true,
		"config.reference.yaml": true,
		"static/css/output.css": true,
	}
	ignoredPathPrefixes = []string{
		"tmp/",
		".detent/",
		"static/app/conversation/",
		"example-org/",
		"owner/",
		"path/to/",
		"var/",
		"coverage/",
	}
)

func CheckProjectIdiomAlignment(id string, project globalconfig.Project, workflow workflowconfig.Workflow, files []InstructionFile) Check {
	name := "Project " + id + " idiom_alignment"
	sourceRoot := resolveExistingSourceRoot(project, workflow.Config)
	findings := make([]IdiomFinding, 0)

	findings = append(findings, auditConfigIdioms(project, workflow, sourceRoot)...)
	findings = append(findings, auditGateAlignment(workflow, sourceRoot)...)
	findings = append(findings, auditInstructionAlignment(workflow, files, sourceRoot)...)
	findings = dedupeIdiomFindings(findings)

	if len(findings) == 0 {
		return Check{
			Name:   name,
			Status: OK,
			Detail: "detent.yaml, WORKFLOW.md, AGENTS.md, and gate configuration align with current Detent idioms.",
		}
	}

	details := make([]string, 0, len(findings))
	hints := make([]string, 0, len(findings))
	for _, finding := range findings {
		details = append(details, fmt.Sprintf("[%s] %s: %s", finding.Category, finding.Source, finding.Issue))
		if finding.Hint != "" && !slices.Contains(hints, finding.Hint) {
			hints = append(hints, finding.Hint)
		}
	}
	return Check{
		Name:          name,
		Status:        Warn,
		Detail:        strings.Join(details, "; "),
		Hint:          strings.Join(hints, " "),
		IdiomFindings: findings,
	}
}

func resolveExistingSourceRoot(project globalconfig.Project, cfg workflowconfig.Config) string {
	root := strings.TrimSpace(cfg.Workspace.SourceRoot)
	if root != "" {
		if !filepath.IsAbs(root) && !strings.HasPrefix(root, "~/") && root != "~" {
			base := strings.TrimSpace(project.Workdir)
			if base == "" && strings.TrimSpace(project.Workflow) != "" {
				if wfPath, wfErr := ExpandWorkspacePath(strings.TrimSpace(project.Workflow)); wfErr == nil {
					base = filepath.Dir(wfPath)
				}
			}
			if base != "" {
				if expandedBase, baseErr := ExpandWorkspacePath(base); baseErr == nil {
					root = filepath.Join(expandedBase, root)
				}
			}
		}
		if expanded, err := ExpandWorkspacePath(root); err == nil {
			if info, err := os.Stat(expanded); err == nil && info.IsDir() {
				return filepath.Clean(expanded)
			}
		}
	}
	fallback := strings.TrimSpace(project.Workdir)
	if fallback == "" {
		fallback = strings.TrimSpace(cfg.Workspace.Root)
	}
	if fallback == "" {
		return ""
	}
	expanded, err := ExpandWorkspacePath(fallback)
	if err != nil {
		return ""
	}
	info, err := os.Stat(expanded)
	if err != nil || !info.IsDir() {
		return ""
	}
	return filepath.Clean(expanded)
}

func auditConfigIdioms(project globalconfig.Project, workflow workflowconfig.Workflow, sourceRoot string) []IdiomFinding {
	var findings []IdiomFinding
	cfg := workflow.Config
	isNative := cfg.Tracker.Kind == workflowconfig.TrackerHubNative

	if workflow.Definition.Layout == workflowconfig.ProjectDefinitionLegacy {
		findings = append(findings, IdiomFinding{
			Category: idiomCategoryConfig,
			Source:   "WORKFLOW.md",
			Issue:    "uses legacy single-file WORKFLOW.md frontmatter instead of split detent.yaml + WORKFLOW.md",
			Hint:     "Split configuration into detent.yaml and instructions into WORKFLOW.md with `detent project migrate`.",
		})
	} else if sourceRoot != "" {
		detentYAMLPath := filepath.Join(sourceRoot, "detent.yaml")
		if _, err := os.Stat(detentYAMLPath); os.IsNotExist(err) {
			findings = append(findings, IdiomFinding{
				Category: idiomCategoryConfig,
				Source:   "detent.yaml",
				Issue:    "detent.yaml is missing from the repository root",
				Hint:     "Add detent.yaml at the repository root to declare project workflow, gate, and backend configuration.",
			})
		}
		workflowMDPath := filepath.Join(sourceRoot, "WORKFLOW.md")
		if _, err := os.Stat(workflowMDPath); os.IsNotExist(err) {
			findings = append(findings, IdiomFinding{
				Category: idiomCategoryConfig,
				Source:   "WORKFLOW.md",
				Issue:    "WORKFLOW.md is missing from the repository root",
				Hint:     "Add WORKFLOW.md at the repository root with agent process and completion instructions.",
			})
		}
	}

	findings = append(findings, auditRawConfigDeprecatedKeys(project, workflow, sourceRoot)...)

	if cfg.Plan.Enabled {
		findings = append(findings, IdiomFinding{
			Category: idiomCategoryConfig,
			Source:   "detent.yaml",
			Issue:    "plan.enabled=true enables legacy in-band plan-phase gating",
			Hint:     "Set plan.enabled: false in detent.yaml and let native implementation and independent review handle planning.",
		})
	}

	if TrackerUsesGitHubReads(cfg.Tracker.Kind) {
		findings = append(findings, IdiomFinding{
			Category: idiomCategoryConfig,
			Source:   "detent.yaml",
			Issue:    fmt.Sprintf("tracker.kind=%q uses legacy GitHub working-state polling", cfg.Tracker.Kind),
			Hint:     "Migrate to tracker.kind: hub_native so Detent Hub owns board lanes and GitHub integration stays scoped to ingest/close-out.",
		})
	}

	if isNative {
		if cfg.Deliverable.GitHubPullRequest && (len(cfg.Gate.RequiredStatusChecks) > 0 || strings.TrimSpace(cfg.Gate.CITriggerLabel) != "") {
			findings = append(findings, IdiomFinding{
				Category: idiomCategoryConfig,
				Source:   "detent.yaml",
				Issue:    "configures GitHub PR CI polling (required_status_checks or ci_trigger_label) on a hub_native project",
				Hint:     "Scope GitHub integration to ingest/close-out and clear gate.required_status_checks and gate.ci_trigger_label for native landing.",
			})
		}
		var enabledLegacyLoops []string
		if cfg.Tracker.BlockedRecovery.Enabled {
			enabledLegacyLoops = append(enabledLegacyLoops, "tracker.blocked_recovery")
		}
		if cfg.Tracker.DependencyAutoUnblock.Enabled {
			enabledLegacyLoops = append(enabledLegacyLoops, "tracker.dependency_auto_unblock")
		}
		if cfg.Tracker.BlockerAutoPromote.Enabled {
			enabledLegacyLoops = append(enabledLegacyLoops, "tracker.blocker_auto_promote")
		}
		if cfg.Agent.AutoPromote.Enabled {
			enabledLegacyLoops = append(enabledLegacyLoops, "agent.auto_promote")
		}
		if len(enabledLegacyLoops) > 0 {
			findings = append(findings, IdiomFinding{
				Category: idiomCategoryConfig,
				Source:   "detent.yaml",
				Issue:    "enables legacy local-orchestrator loop(s): " + strings.Join(enabledLegacyLoops, ", "),
				Hint:     "Disable legacy recovery and auto-promote loops in detent.yaml; Hub native transitions and direct retry own progression.",
			})
		}
		var legacyHooks []string
		if strings.TrimSpace(cfg.Hooks.AfterCreate) != "" {
			legacyHooks = append(legacyHooks, "hooks.after_create")
		}
		if strings.TrimSpace(cfg.Hooks.BeforeRun) != "" {
			legacyHooks = append(legacyHooks, "hooks.before_run")
		}
		if len(legacyHooks) > 0 {
			findings = append(findings, IdiomFinding{
				Category: idiomCategoryConfig,
				Source:   "detent.yaml",
				Issue:    "configures legacy workspace hook(s): " + strings.Join(legacyHooks, ", "),
				Hint:     "Move workspace setup into WORKFLOW.md so the AI agent owns repository setup directly.",
			})
		}
	}

	return findings
}

func auditRawConfigDeprecatedKeys(project globalconfig.Project, workflow workflowconfig.Workflow, sourceRoot string) []IdiomFinding {
	candidates := make([]string, 0, 2)
	if path := strings.TrimSpace(workflow.Definition.ConfigPath); path != "" {
		candidates = append(candidates, path)
	} else if sourceRoot != "" {
		candidates = append(candidates, filepath.Join(sourceRoot, "detent.yaml"))
	} else if path, err := ResolveProjectPath(project, project.Workflow); err == nil {
		candidates = append(candidates, workflowconfig.DefinitionPath(path))
	}

	var findings []IdiomFinding
	seenPaths := make(map[string]bool)
	for _, path := range candidates {
		cleaned := filepath.Clean(path)
		if seenPaths[cleaned] {
			continue
		}
		seenPaths[cleaned] = true
		raw, err := os.ReadFile(cleaned)
		if err != nil {
			continue
		}
		var doc yaml.Node
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			continue
		}
		sourceName := filepath.Base(cleaned)
		walkYAMLKeys(&doc, "", func(fullPath, key string) {
			if rule, ok := deprecatedConfigKeys[strings.ToLower(strings.TrimSpace(key))]; ok {
				findings = append(findings, IdiomFinding{
					Category: idiomCategoryConfig,
					Source:   sourceName,
					Issue:    fmt.Sprintf("%s: %s", fullPath, rule.issue),
					Hint:     rule.hint,
				})
			}
		})
	}
	return findings
}

func walkYAMLKeys(node *yaml.Node, prefix string, visit func(fullPath, key string)) {
	if node == nil {
		return
	}
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			walkYAMLKeys(child, prefix, visit)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := strings.TrimSpace(node.Content[i].Value)
			fullPath := key
			if prefix != "" {
				fullPath = prefix + "." + key
			}
			visit(fullPath, key)
			walkYAMLKeys(node.Content[i+1], fullPath, visit)
		}
	case yaml.SequenceNode:
		for _, child := range node.Content {
			walkYAMLKeys(child, prefix, visit)
		}
	}
}

func auditGateAlignment(workflow workflowconfig.Workflow, sourceRoot string) []IdiomFinding {
	var findings []IdiomFinding
	cfg := workflow.Config
	isNative := cfg.Tracker.Kind == workflowconfig.TrackerHubNative

	if isNative {
		if !cfg.Gate.Validator.Enabled {
			findings = append(findings, IdiomFinding{
				Category: idiomCategoryGate,
				Source:   "detent.yaml",
				Issue:    "gate.validator.enabled=false disables AI-owned acceptance validation",
				Hint:     "Set gate.validator.enabled: true in detent.yaml so changes are validated against issue acceptance criteria before landing.",
			})
		}
		if !cfg.Deliverable.GitHubPullRequest && strings.EqualFold(strings.TrimSpace(cfg.Gate.AutomatedReview), gate.AutomatedReviewRequired) {
			findings = append(findings, IdiomFinding{
				Category: idiomCategoryGate,
				Source:   "detent.yaml",
				Issue:    "gate.automated_review=required expects an external PR review bot on a native non-PR project",
				Hint:     "Set gate.automated_review: off in detent.yaml and rely on Detent's native independent review and validator.",
			})
		}
		if !cfg.Review.Human && gate.NormalizeKind(cfg.Gate.Kind) == gate.KindHumanReview {
			findings = append(findings, IdiomFinding{
				Category: idiomCategoryGate,
				Source:   "detent.yaml",
				Issue:    "gate.kind=human_review conflicts with review.human=false",
				Hint:     "Set gate.kind: command in detent.yaml or enable review.human: true if manual review is intended.",
			})
		}
	}

	if sourceRoot == "" {
		return findings
	}

	makeTargets, hasMakefile := readMakefileTargets(sourceRoot)

	if gate.NormalizeKind(cfg.Gate.Kind) == gate.KindCommand {
		findings = append(findings, auditCommandReference("detent.yaml", "gate.run", cfg.Gate.Run, sourceRoot, makeTargets, hasMakefile)...)
	}

	hookCommands := []struct {
		field string
		cmd   string
	}{
		{field: "hooks.runner_setup", cmd: cfg.Hooks.RunnerSetup},
		{field: "hooks.after_create", cmd: cfg.Hooks.AfterCreate},
		{field: "hooks.before_run", cmd: cfg.Hooks.BeforeRun},
		{field: "hooks.after_run", cmd: cfg.Hooks.AfterRun},
		{field: "hooks.before_remove", cmd: cfg.Hooks.BeforeRemove},
	}
	for _, hook := range hookCommands {
		if strings.TrimSpace(hook.cmd) == "" {
			continue
		}
		findings = append(findings, auditCommandReference("detent.yaml", hook.field, hook.cmd, sourceRoot, makeTargets, hasMakefile)...)
	}

	findings = append(findings, auditWorkflowPromptCommands(workflow.Prompt, sourceRoot, makeTargets, hasMakefile)...)
	return findings
}

func auditCommandReference(source, field, command, sourceRoot string, makeTargets map[string]bool, hasMakefile bool) []IdiomFinding {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return nil
	}
	fields := WorkflowCommandFields(workflowCommandPrefix(trimmed))
	execIdx := workflowExecutableIndex(fields)
	if execIdx < 0 || execIdx >= len(fields) {
		return nil
	}
	executable := fields[execIdx]
	args := fields[execIdx+1:]

	if makeExecutable(executable) {
		targets := extractMakeTargetsFromArgs(args)
		if len(targets) == 0 {
			return nil
		}
		if !hasMakefile {
			return []IdiomFinding{{
				Category: idiomCategoryGate,
				Source:   source,
				Issue:    fmt.Sprintf("%s invokes %q but no Makefile exists in %s", field, trimmed, sourceRoot),
				Hint:     fmt.Sprintf("Add a Makefile defining %s or update %s in %s to reference an existing script.", strings.Join(targets, ", "), field, source),
			}}
		}
		var findings []IdiomFinding
		for _, target := range targets {
			if !makeTargets[target] {
				findings = append(findings, IdiomFinding{
					Category: idiomCategoryGate,
					Source:   source,
					Issue:    fmt.Sprintf("%s references missing Makefile target %q", field, target),
					Hint:     fmt.Sprintf("Define target %q in Makefile or update %s in %s.", target, field, source),
				})
			}
		}
		return findings
	}

	scriptPath := commandScriptTarget(executable, args)
	if scriptPath == "" {
		return nil
	}
	if !repoRelativePathExists(sourceRoot, scriptPath) {
		return []IdiomFinding{{
			Category: idiomCategoryGate,
			Source:   source,
			Issue:    fmt.Sprintf("%s references missing script %q", field, scriptPath),
			Hint:     fmt.Sprintf("Create %s or update %s in %s to point to an existing script.", scriptPath, field, source),
		}}
	}
	return nil
}

func auditWorkflowPromptCommands(prompt, sourceRoot string, makeTargets map[string]bool, hasMakefile bool) []IdiomFinding {
	if strings.TrimSpace(prompt) == "" {
		return nil
	}
	var findings []IdiomFinding
	for _, match := range backtickSpanPattern.FindAllStringSubmatch(prompt, -1) {
		span := strings.TrimSpace(match[1])
		if span == "" || containsTemplatePlaceholder(span) {
			continue
		}
		fields := WorkflowCommandFields(workflowCommandPrefix(span))
		execIdx := workflowExecutableIndex(fields)
		if execIdx >= 0 && execIdx < len(fields) && makeExecutable(fields[execIdx]) {
			if hasMakefile {
				for _, target := range extractMakeTargetsFromArgs(fields[execIdx+1:]) {
					if !makeTargets[target] {
						findings = append(findings, IdiomFinding{
							Category: idiomCategoryGate,
							Source:   "WORKFLOW.md",
							Issue:    fmt.Sprintf("references missing Makefile target %q in %q", target, span),
							Hint:     fmt.Sprintf("Define target %q in Makefile or update the command in WORKFLOW.md.", target),
						})
					}
				}
			}
		}
		for _, script := range scriptTokenPattern.FindAllString(span, -1) {
			cleanScript := strings.TrimPrefix(script, "./")
			if containsTemplatePlaceholder(cleanScript) {
				continue
			}
			if !repoRelativePathExists(sourceRoot, cleanScript) {
				findings = append(findings, IdiomFinding{
					Category: idiomCategoryGate,
					Source:   "WORKFLOW.md",
					Issue:    fmt.Sprintf("references missing script %q", cleanScript),
					Hint:     fmt.Sprintf("Add %s or update the script reference in WORKFLOW.md.", cleanScript),
				})
			}
		}
	}
	return findings
}

func auditInstructionAlignment(workflow workflowconfig.Workflow, files []InstructionFile, sourceRoot string) []IdiomFinding {
	var findings []IdiomFinding
	isNative := workflow.Config.Tracker.Kind == workflowconfig.TrackerHubNative

	for _, file := range files {
		display := instructionDisplayName(file.path, sourceRoot)
		lower := strings.ToLower(file.text)
		for _, rule := range idiomInstructionRules {
			if rule.nativeOnly && !isNative {
				continue
			}
			if strings.Contains(lower, rule.phrase) {
				findings = append(findings, IdiomFinding{
					Category: idiomCategoryInstructions,
					Source:   display,
					Issue:    fmt.Sprintf("%s (%q)", rule.issue, rule.phrase),
					Hint:     rule.hint,
				})
			}
		}
		if sourceRoot != "" && isPrimaryInstructionFile(display) {
			findings = append(findings, auditStaleInstructionPaths(display, file.text, sourceRoot)...)
		}
	}
	return findings
}

func auditStaleInstructionPaths(display, text, sourceRoot string) []IdiomFinding {
	var findings []IdiomFinding
	seen := make(map[string]bool)
	for _, match := range backtickSpanPattern.FindAllStringSubmatch(text, -1) {
		token := strings.TrimSpace(match[1])
		candidate, ok := extractRepoRelativeFilePath(token)
		if !ok || seen[candidate] {
			continue
		}
		seen[candidate] = true
		if !repoRelativePathExists(sourceRoot, candidate) {
			findings = append(findings, IdiomFinding{
				Category: idiomCategoryInstructions,
				Source:   display,
				Issue:    fmt.Sprintf("references missing repository path %q", candidate),
				Hint:     fmt.Sprintf("Remove or update the stale path %q in %s.", candidate, display),
			})
		}
	}
	return findings
}

func extractRepoRelativeFilePath(token string) (string, bool) {
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", false
	}
	if strings.HasPrefix(token, "/") || strings.HasPrefix(token, "~/") || strings.HasPrefix(token, "-") || strings.Contains(token, "://") {
		return "", false
	}
	if containsTemplatePlaceholder(token) {
		return "", false
	}
	if idx := strings.IndexByte(token, '#'); idx >= 0 {
		token = token[:idx]
	}
	if idx := strings.IndexByte(token, ':'); idx >= 0 {
		token = token[:idx]
	}
	token = strings.TrimPrefix(token, "./")
	if !strings.Contains(token, "/") || strings.HasPrefix(token, "../") || strings.Contains(token, "/../") {
		return "", false
	}
	ext := strings.ToLower(filepath.Ext(token))
	if !checkedPathExts[ext] {
		return "", false
	}
	cleaned := filepath.ToSlash(filepath.Clean(token))
	if ignoredGeneratedPaths[cleaned] {
		return "", false
	}
	for _, prefix := range ignoredPathPrefixes {
		if strings.HasPrefix(cleaned, prefix) {
			return "", false
		}
	}
	return cleaned, true
}

func containsTemplatePlaceholder(value string) bool {
	return strings.ContainsAny(value, "<>*${}[]()") ||
		strings.Contains(value, "...") ||
		strings.Contains(value, "X.Y") ||
		strings.Contains(value, "YYYY")
}

func isPrimaryInstructionFile(display string) bool {
	base := filepath.Base(display)
	return base == "AGENTS.md" || base == "AGENTS.override.md" || strings.HasPrefix(display, "WORKFLOW.md")
}

func instructionDisplayName(path, sourceRoot string) string {
	if sourceRoot != "" && filepath.IsAbs(path) {
		if rel, err := filepath.Rel(sourceRoot, path); err == nil && filepath.IsLocal(rel) {
			return filepath.ToSlash(rel)
		}
	}
	return path
}

func readMakefileTargets(sourceRoot string) (map[string]bool, bool) {
	for _, name := range []string{"Makefile", "GNUmakefile", "makefile"} {
		raw, err := os.ReadFile(filepath.Join(sourceRoot, name))
		if err != nil {
			continue
		}
		targets := make(map[string]bool)
		for _, line := range strings.Split(string(raw), "\n") {
			if line == "" || line[0] == '\t' || line[0] == ' ' || line[0] == '#' {
				continue
			}
			matches := makeTargetLineRegexp.FindStringSubmatch(line)
			if len(matches) < 2 {
				continue
			}
			for _, target := range strings.Fields(matches[1]) {
				if strings.HasPrefix(target, ".") || strings.Contains(target, "%") {
					continue
				}
				targets[target] = true
			}
		}
		return targets, true
	}
	return nil, false
}

func extractMakeTargetsFromArgs(args []string) []string {
	var targets []string
	skipNext := false
	for _, arg := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if arg == "&&" || arg == "||" || arg == ";" || arg == "|" {
			break
		}
		if arg == "-f" || arg == "-C" || arg == "-j" || arg == "-I" || arg == "-o" || arg == "-W" {
			skipNext = true
			continue
		}
		if strings.HasPrefix(arg, "-") || strings.Contains(arg, "=") || containsTemplatePlaceholder(arg) {
			continue
		}
		targets = append(targets, arg)
	}
	return targets
}

func commandScriptTarget(executable string, args []string) string {
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(executable, "\\", "/")))
	if shellRunners[base] {
		for _, arg := range args {
			if arg == "-c" || arg == "-e" {
				return ""
			}
			if strings.HasPrefix(arg, "-") {
				continue
			}
			if looksLikeRepoRelativeScript(arg) {
				return strings.TrimPrefix(arg, "./")
			}
			return ""
		}
		return ""
	}
	if looksLikeRepoRelativeScript(executable) {
		return strings.TrimPrefix(executable, "./")
	}
	return ""
}

func looksLikeRepoRelativeScript(value string) bool {
	if value == "" || filepath.IsAbs(value) || strings.HasPrefix(value, "~/") || containsTemplatePlaceholder(value) {
		return false
	}
	return strings.Contains(value, "/")
}

func repoRelativePathExists(sourceRoot, rel string) bool {
	cleaned := filepath.Clean(rel)
	if !filepath.IsLocal(cleaned) {
		return true
	}
	_, err := os.Stat(filepath.Join(sourceRoot, cleaned))
	return err == nil
}

func dedupeIdiomFindings(findings []IdiomFinding) []IdiomFinding {
	if len(findings) <= 1 {
		return findings
	}
	out := make([]IdiomFinding, 0, len(findings))
	seen := make(map[string]bool, len(findings))
	for _, finding := range findings {
		key := finding.Category + "\x00" + finding.Source + "\x00" + finding.Issue
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, finding)
	}
	return out
}
