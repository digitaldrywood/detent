package doctor

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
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

type deprecatedConfigRule struct {
	issue string
	hint  string
}

var deprecatedConfigPaths = map[string]deprecatedConfigRule{
	"planphase": {
		issue: "uses deprecated planphase knob",
		hint:  "Remove planphase from detent.yaml; handle planning inside the native implementation and review workflow.",
	},
	"plan_phase": {
		issue: "uses deprecated plan_phase knob",
		hint:  "Remove plan_phase from detent.yaml; handle planning inside the native implementation and review workflow.",
	},
	"plan.planphase": {
		issue: "uses deprecated plan.planphase knob",
		hint:  "Remove plan.planphase from detent.yaml; handle planning inside the native implementation and review workflow.",
	},
	"plan.plan_phase": {
		issue: "uses deprecated plan.plan_phase knob",
		hint:  "Remove plan.plan_phase from detent.yaml; handle planning inside the native implementation and review workflow.",
	},
	"gate.planphase": {
		issue: "uses deprecated gate.planphase knob",
		hint:  "Remove gate.planphase from detent.yaml; handle planning inside the native implementation and review workflow.",
	},
	"gate.plan_phase": {
		issue: "uses deprecated gate.plan_phase knob",
		hint:  "Remove gate.plan_phase from detent.yaml; handle planning inside the native implementation and review workflow.",
	},
	"go_test_receipts": {
		issue: "uses deprecated go_test_receipts knob",
		hint:  "Remove go_test_receipts from detent.yaml; rely on Go's build/test cache and Hub ChangeVersion validation records.",
	},
	"gate.go_test_receipts": {
		issue: "uses deprecated gate.go_test_receipts knob",
		hint:  "Remove gate.go_test_receipts from detent.yaml; rely on Go's build/test cache and Hub ChangeVersion validation records.",
	},
	"agent.go_test_receipts": {
		issue: "uses deprecated agent.go_test_receipts knob",
		hint:  "Remove agent.go_test_receipts from detent.yaml; rely on Go's build/test cache and Hub ChangeVersion validation records.",
	},
	"runner.go_test_receipts": {
		issue: "uses deprecated runner.go_test_receipts knob",
		hint:  "Remove runner.go_test_receipts from detent.yaml; rely on Go's build/test cache and Hub ChangeVersion validation records.",
	},
	"cache.go_test_receipts": {
		issue: "uses deprecated cache.go_test_receipts knob",
		hint:  "Remove cache.go_test_receipts from detent.yaml; rely on Go's build/test cache and Hub ChangeVersion validation records.",
	},
	"round_verdict": {
		issue: "uses deprecated round_verdict in-band judge knob",
		hint:  "Remove round_verdict from detent.yaml; route failures directly to rework with bounded raw evidence.",
	},
	"agent.round_verdict": {
		issue: "uses deprecated agent.round_verdict in-band judge knob",
		hint:  "Remove agent.round_verdict from detent.yaml; route failures directly to rework with bounded raw evidence.",
	},
	"gate.round_verdict": {
		issue: "uses deprecated gate.round_verdict in-band judge knob",
		hint:  "Remove gate.round_verdict from detent.yaml; route failures directly to rework with bounded raw evidence.",
	},
	"recovery.round_verdict": {
		issue: "uses deprecated recovery.round_verdict in-band judge knob",
		hint:  "Remove recovery.round_verdict from detent.yaml; route failures directly to rework with bounded raw evidence.",
	},
	"round_blocked": {
		issue: "uses deprecated round_blocked parking knob",
		hint:  "Remove round_blocked from detent.yaml; Blocked is reserved for explicit human_action or operator stops.",
	},
	"agent.round_blocked": {
		issue: "uses deprecated agent.round_blocked parking knob",
		hint:  "Remove agent.round_blocked from detent.yaml; Blocked is reserved for explicit human_action or operator stops.",
	},
	"gate.round_blocked": {
		issue: "uses deprecated gate.round_blocked parking knob",
		hint:  "Remove gate.round_blocked from detent.yaml; Blocked is reserved for explicit human_action or operator stops.",
	},
	"recovery.round_blocked": {
		issue: "uses deprecated recovery.round_blocked parking knob",
		hint:  "Remove recovery.round_blocked from detent.yaml; Blocked is reserved for explicit human_action or operator stops.",
	},
	"tracker.round_blocked": {
		issue: "uses deprecated tracker.round_blocked parking knob",
		hint:  "Remove tracker.round_blocked from detent.yaml; Blocked is reserved for explicit human_action or operator stops.",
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
	backtickSpanPattern    = regexp.MustCompile("`([^`\n]+)`")
	scriptTokenPattern     = regexp.MustCompile(`(?:\./)?scripts/[A-Za-z0-9_./-]+\.[A-Za-z0-9]+`)
	makeTargetLineRegexp   = regexp.MustCompile(`^([A-Za-z0-9_.%-]+(?:\s+[A-Za-z0-9_.%-]+)*)\s*:(?:[^=]|$)`)
	makeIncludeLineRegexp  = regexp.MustCompile(`^(?:-?include|sinclude)\s+(.+)$`)
	fileExtensionPattern   = regexp.MustCompile(`^\.[A-Za-z][A-Za-z0-9_-]{0,9}$`)
	sentenceSplitPattern   = regexp.MustCompile(`[.!?]+(?:\s+|$)|;\s+`)
	prohibitionLinePattern = regexp.MustCompile(`(?i)\b(never|do not|don't|must not|avoid|forbid|forbids|forbidden|prohibit|prohibits|prohibited|deprecated|retired|removed|no longer|instead of|rather than|without|replace|replacing|migrate away)\b`)
	rootFileExtensions     = map[string]bool{
		".md": true,
	}
	examplePathPrefixes = []string{
		"example-org/",
		"owner/",
		"path/to/",
	}
	posixShellRunners  = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true}
	pythonShellRunners = map[string]bool{"python": true, "python3": true}
	nodeShellRunners   = map[string]bool{"node": true}
	pwshShellRunners   = map[string]bool{"pwsh": true, "powershell": true}
)

type makefileInfo struct {
	exists         bool
	targets        map[string]bool
	patternTargets []string
	dynamicInclude bool
}

func (m makefileInfo) hasTarget(target string) bool {
	if m.targets[target] {
		return true
	}
	for _, pattern := range m.patternTargets {
		if matchMakePattern(pattern, target) {
			return true
		}
	}
	return m.dynamicInclude
}

func matchMakePattern(pattern, target string) bool {
	before, after, ok := strings.Cut(pattern, "%")
	if !ok {
		return pattern == target
	}
	return len(target) >= len(before)+len(after) &&
		strings.HasPrefix(target, before) &&
		strings.HasSuffix(target, after)
}

func CheckProjectIdiomAlignment(ctx context.Context, id string, project globalconfig.Project, workflow workflowconfig.Workflow, files []InstructionFile) Check {
	name := "Project " + id + " idiom_alignment"
	sourceRoot := resolveExistingSourceRoot(project, workflow.Config)
	findings := make([]IdiomFinding, 0)

	findings = append(findings, auditConfigIdioms(ctx, project, workflow, sourceRoot)...)
	findings = append(findings, auditGateAlignment(workflow, sourceRoot)...)
	findings = append(findings, auditInstructionAlignment(workflow, files, sourceRoot)...)
	if sourceRoot == "" {
		findings = append(findings, IdiomFinding{
			Category: idiomCategoryConfig,
			Source:   "workspace",
			Issue:    "repository checkout is unavailable locally; filesystem, Makefile, script, and stale-path checks were skipped",
			Hint:     "Set workspace.source_root or project workdir to an existing local checkout so detent doctor can verify repository files and scripts.",
		})
	}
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

func containsActiveDeprecatedPhrase(text, phrase string) bool {
	target := strings.ToLower(strings.TrimSpace(phrase))
	if target == "" {
		return false
	}
	for _, line := range strings.Split(text, "\n") {
		if !strings.Contains(strings.ToLower(line), target) {
			continue
		}
		for _, sentence := range sentenceSplitPattern.Split(line, -1) {
			if !strings.Contains(strings.ToLower(sentence), target) {
				continue
			}
			if prohibitionLinePattern.MatchString(sentence) {
				continue
			}
			return true
		}
	}
	return false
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

func auditConfigIdioms(ctx context.Context, project globalconfig.Project, workflow workflowconfig.Workflow, sourceRoot string) []IdiomFinding {
	var findings []IdiomFinding
	cfg := workflow.Config
	isNative := cfg.Tracker.Kind == workflowconfig.TrackerHubNative

	if workflow.Definition.Layout == workflowconfig.ProjectDefinitionLegacy {
		migrationPath := legacyMigrationWorkflowPath(project, workflow.Definition)
		findings = append(findings, IdiomFinding{
			Category: idiomCategoryConfig,
			Source:   "WORKFLOW.md",
			Issue:    "uses legacy single-file WORKFLOW.md frontmatter instead of split detent.yaml + WORKFLOW.md",
			Hint:     "Migrate without changing runtime behavior: detent fix workflow-layout --workflow " + shellSingleQuote(migrationPath),
		})
	} else if sourceRoot != "" {
		hasPinnedConfig := workflow.DefinitionSources != nil && workflow.DefinitionSources.HasConfig
		if !hasPinnedConfig {
			detentYAMLPath := filepath.Join(sourceRoot, "detent.yaml")
			if _, err := os.Stat(detentYAMLPath); os.IsNotExist(err) {
				findings = append(findings, IdiomFinding{
					Category: idiomCategoryConfig,
					Source:   "detent.yaml",
					Issue:    "detent.yaml is missing from the repository root",
					Hint:     "Add detent.yaml at the repository root to declare project workflow, gate, and backend configuration.",
				})
			}
		}
		hasPinnedWorkflow := workflow.DefinitionSources != nil && len(workflow.DefinitionSources.Workflow) > 0
		if !hasPinnedWorkflow {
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
	}

	findings = append(findings, auditRawConfigDeprecatedKeys(ctx, project, workflow, sourceRoot)...)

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

func legacyMigrationWorkflowPath(project globalconfig.Project, definition workflowconfig.ProjectDefinition) string {
	if strings.TrimSpace(project.WorkflowRef) == "" && strings.TrimSpace(definition.WorkflowPath) != "" {
		return definition.WorkflowPath
	}
	workflowPath := strings.TrimSpace(project.Workflow)
	if workflowPath == "" {
		return "WORKFLOW.md"
	}
	if filepath.IsAbs(workflowPath) || strings.TrimSpace(project.Workdir) == "" {
		return workflowPath
	}
	return filepath.Join(project.Workdir, filepath.FromSlash(workflowPath))
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

type rawYAMLSource struct {
	name string
	data []byte
}

func auditRawConfigDeprecatedKeys(ctx context.Context, project globalconfig.Project, workflow workflowconfig.Workflow, sourceRoot string) []IdiomFinding {
	sources := collectSelectedRawYAMLSources(ctx, project, workflow, sourceRoot)
	var findings []IdiomFinding
	for _, src := range sources {
		if len(bytes.TrimSpace(src.data)) == 0 {
			continue
		}
		var doc yaml.Node
		if err := yaml.Unmarshal(src.data, &doc); err != nil {
			continue
		}
		walkYAMLKeys(&doc, "", func(fullPath string) {
			if rule, ok := deprecatedConfigPaths[strings.ToLower(strings.TrimSpace(fullPath))]; ok {
				findings = append(findings, IdiomFinding{
					Category: idiomCategoryConfig,
					Source:   src.name,
					Issue:    fmt.Sprintf("%s: %s", fullPath, rule.issue),
					Hint:     rule.hint,
				})
			}
		})
	}
	return findings
}

func collectSelectedRawYAMLSources(ctx context.Context, project globalconfig.Project, workflow workflowconfig.Workflow, sourceRoot string) []rawYAMLSource {
	if workflow.DefinitionSources != nil {
		var sources []rawYAMLSource
		if workflow.DefinitionSources.HasConfig && len(workflow.DefinitionSources.Config) > 0 {
			sources = append(sources, rawYAMLSource{
				name: rawConfigSourceLabel(workflow.DefinitionSources.ConfigPath, "detent.yaml"),
				data: workflow.DefinitionSources.Config,
			})
		}
		if workflow.DefinitionSources.HasLocalConfig && len(workflow.DefinitionSources.LocalConfig) > 0 {
			sources = append(sources, rawYAMLSource{
				name: rawConfigSourceLabel(workflow.DefinitionSources.LocalConfigPath, "detent.local.yaml"),
				data: workflow.DefinitionSources.LocalConfig,
			})
		}
		if fm := extractYAMLFrontmatter(workflow.DefinitionSources.Workflow); len(fm) > 0 {
			sources = append(sources, rawYAMLSource{
				name: rawConfigSourceLabel(workflow.DefinitionSources.WorkflowPath, "WORKFLOW.md"),
				data: fm,
			})
		}
		if workflow.DefinitionSources.HasLocalWorkflow {
			if fm := extractYAMLFrontmatter(workflow.DefinitionSources.LocalWorkflow); len(fm) > 0 {
				sources = append(sources, rawYAMLSource{
					name: rawConfigSourceLabel(workflow.DefinitionSources.LocalWorkflowPath, "WORKFLOW.local.md"),
					data: fm,
				})
			}
		}
		return sources
	}

	var sources []rawYAMLSource
	configPath := strings.TrimSpace(workflow.Definition.ConfigPath)
	if configPath != "" {
		if raw, ok := readConfigOrRefBytes(ctx, configPath, workflow.Definition.Revision, sourceRoot); ok {
			sources = append(sources, rawYAMLSource{
				name: rawConfigSourceLabel(configPath, "detent.yaml"),
				data: raw,
			})
			return sources
		}
	}
	fallbackPath := ""
	if sourceRoot != "" {
		fallbackPath = filepath.Join(sourceRoot, "detent.yaml")
	} else if resolved, err := ResolveProjectPath(project, project.Workflow); err == nil {
		fallbackPath = workflowconfig.DefinitionPath(resolved)
	}
	if fallbackPath != "" {
		if raw, err := os.ReadFile(filepath.Clean(fallbackPath)); err == nil {
			sources = append(sources, rawYAMLSource{
				name: filepath.Base(fallbackPath),
				data: raw,
			})
		}
	}
	return sources
}

func readConfigOrRefBytes(ctx context.Context, configPath, revision, sourceRoot string) ([]byte, bool) {
	if revision != "" && strings.HasPrefix(configPath, revision+":") {
		if sourceRoot == "" || ctx == nil {
			return nil, false
		}
		out, err := WorkflowSourceGit(ctx, sourceRoot, "show", configPath)
		if err != nil {
			return nil, false
		}
		return []byte(out), true
	}
	raw, err := os.ReadFile(filepath.Clean(configPath))
	if err != nil {
		return nil, false
	}
	return raw, true
}

func rawConfigSourceLabel(spec, fallback string) string {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return fallback
	}
	if _, after, ok := strings.Cut(spec, ":"); ok && !filepath.IsAbs(spec) {
		if base := path.Base(after); base != "" && base != "." {
			return base
		}
	}
	return filepath.Base(spec)
}

func extractYAMLFrontmatter(raw []byte) []byte {
	normalized := bytes.TrimPrefix(NormalizedWorkflowPolicy(raw), []byte{0xef, 0xbb, 0xbf})
	if !bytes.HasPrefix(normalized, []byte("---\n")) {
		return nil
	}
	body := normalized[len("---\n"):]
	if before, _, ok := bytes.Cut(body, []byte("\n---\n")); ok {
		return before
	}
	if before, ok := bytes.CutSuffix(body, []byte("\n---")); ok {
		return before
	}
	return nil
}

func walkYAMLKeys(node *yaml.Node, prefix string, visit func(fullPath string)) {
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
			visit(fullPath)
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

	makefileCache := make(map[string]makefileInfo)

	if gate.NormalizeKind(cfg.Gate.Kind) == gate.KindCommand {
		findings = append(findings, auditCommandReference("detent.yaml", "gate.run", cfg.Gate.Run, sourceRoot, makefileCache)...)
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
		findings = append(findings, auditCommandReference("detent.yaml", hook.field, hook.cmd, sourceRoot, makefileCache)...)
	}

	findings = append(findings, auditWorkflowPromptCommands(workflow.Prompt, sourceRoot, makefileCache)...)
	return findings
}

func auditCommandReference(source, field, command, sourceRoot string, makefileCache map[string]makefileInfo) []IdiomFinding {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return nil
	}
	var findings []IdiomFinding
	for _, segment := range splitShellCommandSegments(trimmed) {
		fields := WorkflowCommandFields(segment)
		execIdx := workflowExecutableIndex(fields)
		if execIdx < 0 || execIdx >= len(fields) {
			continue
		}
		executable := fields[execIdx]
		args := fields[execIdx+1:]

		if makeExecutable(executable) {
			inv := parseMakeInvocation(sourceRoot, args)
			if len(inv.targets) == 0 {
				continue
			}
			info := cachedMakefileInfo(makefileCache, inv.dir, inv.file)
			if !info.exists {
				findings = append(findings, IdiomFinding{
					Category: idiomCategoryGate,
					Source:   source,
					Issue:    fmt.Sprintf("%s invokes %q but no Makefile exists in %s", field, segment, inv.dir),
					Hint:     fmt.Sprintf("Add a Makefile defining %s or update %s in %s to reference an existing script.", strings.Join(inv.targets, ", "), field, source),
				})
				continue
			}
			for _, target := range inv.targets {
				if !info.hasTarget(target) {
					findings = append(findings, IdiomFinding{
						Category: idiomCategoryGate,
						Source:   source,
						Issue:    fmt.Sprintf("%s references missing Makefile target %q", field, target),
						Hint:     fmt.Sprintf("Define target %q in Makefile or update %s in %s.", target, field, source),
					})
				}
			}
			continue
		}

		scriptPath := commandScriptTarget(executable, args)
		if scriptPath == "" {
			continue
		}
		if !repoRelativePathExists(sourceRoot, scriptPath) {
			findings = append(findings, IdiomFinding{
				Category: idiomCategoryGate,
				Source:   source,
				Issue:    fmt.Sprintf("%s references missing script %q", field, scriptPath),
				Hint:     fmt.Sprintf("Create %s or update %s in %s to point to an existing script.", scriptPath, field, source),
			})
		}
	}
	return findings
}

func auditWorkflowPromptCommands(prompt, sourceRoot string, makefileCache map[string]makefileInfo) []IdiomFinding {
	if strings.TrimSpace(prompt) == "" {
		return nil
	}
	var findings []IdiomFinding
	for _, match := range backtickSpanPattern.FindAllStringSubmatch(prompt, -1) {
		span := strings.TrimSpace(match[1])
		if span == "" || containsTemplatePlaceholder(span) {
			continue
		}
		for _, segment := range splitShellCommandSegments(span) {
			fields := WorkflowCommandFields(segment)
			execIdx := workflowExecutableIndex(fields)
			if execIdx >= 0 && execIdx < len(fields) && makeExecutable(fields[execIdx]) {
				inv := parseMakeInvocation(sourceRoot, fields[execIdx+1:])
				if len(inv.targets) > 0 {
					info := cachedMakefileInfo(makefileCache, inv.dir, inv.file)
					if !info.exists {
						findings = append(findings, IdiomFinding{
							Category: idiomCategoryGate,
							Source:   "WORKFLOW.md",
							Issue:    fmt.Sprintf("references %q but no Makefile exists in %s", segment, inv.dir),
							Hint:     fmt.Sprintf("Add a Makefile defining %s or update the command in WORKFLOW.md.", strings.Join(inv.targets, ", ")),
						})
					} else {
						for _, target := range inv.targets {
							if !info.hasTarget(target) {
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
			}
			if execIdx >= 0 && execIdx < len(fields) {
				if scriptPath := promptCommandScriptTarget(fields[execIdx], fields[execIdx+1:]); scriptPath != "" && !repoRelativePathExists(sourceRoot, scriptPath) {
					findings = append(findings, IdiomFinding{
						Category: idiomCategoryGate,
						Source:   "WORKFLOW.md",
						Issue:    fmt.Sprintf("references missing script %q", scriptPath),
						Hint:     fmt.Sprintf("Add %s or update the script reference in WORKFLOW.md.", scriptPath),
					})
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

func splitShellCommandSegments(command string) []string {
	var segments []string
	var current strings.Builder
	var quote rune
	escaped := false

	flush := func() {
		segment := strings.TrimSpace(current.String())
		if segment != "" {
			segments = append(segments, segment)
		}
		current.Reset()
	}

	runes := []rune(command)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if escaped {
			current.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			current.WriteRune(r)
			escaped = true
			continue
		}
		if quote != 0 {
			current.WriteRune(r)
			if r == quote {
				quote = 0
			}
			continue
		}
		if r == '\'' || r == '"' {
			current.WriteRune(r)
			quote = r
			continue
		}
		if r == ';' || r == '\n' {
			flush()
			continue
		}
		if (r == '&' || r == '|') && i+1 < len(runes) && runes[i+1] == r {
			flush()
			i++
			continue
		}
		if r == '|' {
			flush()
			continue
		}
		current.WriteRune(r)
	}
	flush()
	return segments
}

func auditInstructionAlignment(workflow workflowconfig.Workflow, files []InstructionFile, sourceRoot string) []IdiomFinding {
	var findings []IdiomFinding
	isNative := workflow.Config.Tracker.Kind == workflowconfig.TrackerHubNative
	var ignoreRules []gitignoreRule
	if sourceRoot != "" {
		ignoreRules = loadGitignoreRules(sourceRoot)
	}

	for _, file := range files {
		display := instructionDisplayName(file.path, sourceRoot)
		for _, rule := range idiomInstructionRules {
			if rule.nativeOnly && !isNative {
				continue
			}
			if containsActiveDeprecatedPhrase(file.text, rule.phrase) {
				findings = append(findings, IdiomFinding{
					Category: idiomCategoryInstructions,
					Source:   display,
					Issue:    fmt.Sprintf("%s (%q)", rule.issue, rule.phrase),
					Hint:     rule.hint,
				})
			}
		}
		if sourceRoot != "" && isPrimaryInstructionFile(display) {
			findings = append(findings, auditStaleInstructionPaths(display, file.text, sourceRoot, ignoreRules)...)
		}
	}
	return findings
}

func auditStaleInstructionPaths(display, text, sourceRoot string, ignoreRules []gitignoreRule) []IdiomFinding {
	var findings []IdiomFinding
	seen := make(map[string]bool)
	for _, match := range backtickSpanPattern.FindAllStringSubmatch(text, -1) {
		token := strings.TrimSpace(match[1])
		candidate, ok := extractRepoRelativeFilePath(token)
		if !ok || seen[candidate] {
			continue
		}
		seen[candidate] = true
		if matchesGitignoreRules(ignoreRules, candidate) {
			continue
		}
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
	explicitDotSlash := strings.HasPrefix(token, "./")
	token = strings.TrimPrefix(token, "./")
	if token == "" || strings.HasPrefix(token, "../") || strings.Contains(token, "/../") || strings.HasSuffix(token, "/") {
		return "", false
	}
	cleaned := filepath.ToSlash(filepath.Clean(token))
	for _, prefix := range examplePathPrefixes {
		if strings.HasPrefix(cleaned, prefix) {
			return "", false
		}
	}
	ext := strings.ToLower(filepath.Ext(cleaned))
	if !fileExtensionPattern.MatchString(ext) {
		return "", false
	}
	if strings.Contains(cleaned, "/") || explicitDotSlash {
		firstSegment, _, _ := strings.Cut(cleaned, "/")
		if strings.Contains(cleaned, "/") && strings.Contains(firstSegment, ".") && !strings.HasPrefix(firstSegment, ".") {
			return "", false
		}
		return cleaned, true
	}
	if !rootFileExtensions[ext] {
		return "", false
	}
	stem := strings.TrimSuffix(cleaned, ext)
	if stem == "" || strings.Contains(stem, ".") {
		return "", false
	}
	return cleaned, true
}

type gitignoreRule struct {
	negated  bool
	dirOnly  bool
	anchored bool
	pattern  string
}

func loadGitignoreRules(sourceRoot string) []gitignoreRule {
	raw, err := os.ReadFile(filepath.Join(sourceRoot, ".gitignore"))
	if err != nil {
		return nil
	}
	var rules []gitignoreRule
	for _, rawLine := range strings.Split(string(raw), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		rule := gitignoreRule{}
		if strings.HasPrefix(line, "!") {
			rule.negated = true
			line = strings.TrimPrefix(line, "!")
		}
		if strings.HasSuffix(line, "/") {
			rule.dirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		if strings.HasPrefix(line, "/") {
			rule.anchored = true
			line = strings.TrimPrefix(line, "/")
		} else if strings.Contains(line, "/") {
			rule.anchored = true
		}
		if line == "" {
			continue
		}
		rule.pattern = filepath.ToSlash(line)
		rules = append(rules, rule)
	}
	return rules
}

func matchesGitignoreRules(rules []gitignoreRule, relPath string) bool {
	if len(rules) == 0 {
		return false
	}
	relPath = filepath.ToSlash(strings.TrimPrefix(relPath, "./"))
	ignored := false
	for _, rule := range rules {
		if matchGitignoreRule(rule, relPath) {
			ignored = !rule.negated
		}
	}
	return ignored
}

func matchGitignoreRule(rule gitignoreRule, relPath string) bool {
	if rule.dirOnly {
		if rule.anchored {
			return strings.HasPrefix(relPath, rule.pattern+"/")
		}
		parts := strings.Split(relPath, "/")
		for i := 0; i < len(parts)-1; i++ {
			if ok, _ := path.Match(rule.pattern, parts[i]); ok {
				return true
			}
		}
		return false
	}
	if rule.anchored {
		if ok, _ := path.Match(rule.pattern, relPath); ok {
			return true
		}
		return strings.HasPrefix(relPath, rule.pattern+"/")
	}
	if ok, _ := path.Match(rule.pattern, path.Base(relPath)); ok {
		return true
	}
	if ok, _ := path.Match(rule.pattern, relPath); ok {
		return true
	}
	return false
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

func instructionDisplayName(pathStr, sourceRoot string) string {
	if sourceRoot != "" && filepath.IsAbs(pathStr) {
		if rel, err := filepath.Rel(sourceRoot, pathStr); err == nil && filepath.IsLocal(rel) {
			return filepath.ToSlash(rel)
		}
	}
	return pathStr
}

type makeInvocation struct {
	dir     string
	file    string
	targets []string
}

func parseMakeInvocation(sourceRoot string, args []string) makeInvocation {
	inv := makeInvocation{dir: sourceRoot}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "&&" || arg == "||" || arg == ";" || arg == "|" {
			break
		}
		if arg == "-C" || arg == "--directory" {
			if i+1 < len(args) {
				i++
				inv.dir = resolveMakeDir(inv.dir, args[i])
			}
			continue
		}
		if after, ok := strings.CutPrefix(arg, "--directory="); ok {
			inv.dir = resolveMakeDir(inv.dir, after)
			continue
		}
		if after, ok := strings.CutPrefix(arg, "-C"); ok && after != "" {
			inv.dir = resolveMakeDir(inv.dir, after)
			continue
		}
		if arg == "-f" || arg == "--file" || arg == "--makefile" {
			if i+1 < len(args) {
				i++
				inv.file = args[i]
			}
			continue
		}
		if after, ok := strings.CutPrefix(arg, "--file="); ok {
			inv.file = after
			continue
		}
		if after, ok := strings.CutPrefix(arg, "--makefile="); ok {
			inv.file = after
			continue
		}
		if after, ok := strings.CutPrefix(arg, "-f"); ok && after != "" {
			inv.file = after
			continue
		}
		if arg == "-j" || arg == "-I" || arg == "-o" || arg == "-W" {
			if i+1 < len(args) {
				i++
			}
			continue
		}
		if strings.HasPrefix(arg, "-") || strings.Contains(arg, "=") || containsTemplatePlaceholder(arg) {
			continue
		}
		inv.targets = append(inv.targets, arg)
	}
	return inv
}

func resolveMakeDir(current, next string) string {
	next = strings.TrimSpace(next)
	if next == "" {
		return current
	}
	if filepath.IsAbs(next) {
		return filepath.Clean(next)
	}
	return filepath.Clean(filepath.Join(current, next))
}

func cachedMakefileInfo(cache map[string]makefileInfo, dir, explicitFile string) makefileInfo {
	key := dir + "\x00" + explicitFile
	if info, ok := cache[key]; ok {
		return info
	}
	info := readMakefileInfo(dir, explicitFile)
	cache[key] = info
	return info
}

func readMakefileInfo(dir, explicitFile string) makefileInfo {
	var candidates []string
	if strings.TrimSpace(explicitFile) != "" {
		if filepath.IsAbs(explicitFile) {
			candidates = []string{explicitFile}
		} else {
			candidates = []string{filepath.Join(dir, explicitFile)}
		}
	} else {
		candidates = []string{
			filepath.Join(dir, "GNUmakefile"),
			filepath.Join(dir, "makefile"),
			filepath.Join(dir, "Makefile"),
		}
	}

	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err != nil {
			continue
		}
		info := makefileInfo{
			exists:  true,
			targets: make(map[string]bool),
		}
		visited := make(map[string]bool)
		parseMakefileRecursive(candidate, dir, visited, &info)
		return info
	}
	return makefileInfo{}
}

func parseMakefileRecursive(filePath, baseDir string, visited map[string]bool, info *makefileInfo) {
	cleaned := filepath.Clean(filePath)
	if visited[cleaned] {
		return
	}
	visited[cleaned] = true
	raw, err := os.ReadFile(cleaned)
	if err != nil {
		return
	}
	for _, rawLine := range strings.Split(string(raw), "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == "" || line[0] == '\t' || line[0] == ' ' || line[0] == '#' {
			continue
		}
		if incMatch := makeIncludeLineRegexp.FindStringSubmatch(line); len(incMatch) == 2 {
			for _, field := range strings.Fields(incMatch[1]) {
				if strings.ContainsAny(field, "$*?[") {
					info.dynamicInclude = true
					continue
				}
				incPath := field
				if !filepath.IsAbs(incPath) {
					incPath = filepath.Join(baseDir, incPath)
				}
				parseMakefileRecursive(incPath, baseDir, visited, info)
			}
			continue
		}
		matches := makeTargetLineRegexp.FindStringSubmatch(line)
		if len(matches) < 2 {
			continue
		}
		for _, target := range strings.Fields(matches[1]) {
			if strings.HasPrefix(target, ".") {
				continue
			}
			if strings.Contains(target, "%") {
				info.patternTargets = append(info.patternTargets, target)
				continue
			}
			info.targets[target] = true
		}
	}
}

func promptCommandScriptTarget(executable string, args []string) string {
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(executable, "\\", "/")))
	if posixShellRunners[base] || pythonShellRunners[base] || nodeShellRunners[base] || pwshShellRunners[base] {
		return commandScriptTarget(executable, args)
	}
	if strings.HasPrefix(executable, "./") || strings.HasPrefix(executable, "scripts/") {
		if looksLikeRepoRelativeScript(executable) {
			return strings.TrimPrefix(executable, "./")
		}
	}
	return ""
}

func commandScriptTarget(executable string, args []string) string {
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(executable, "\\", "/")))
	if posixShellRunners[base] {
		return posixShellScriptArg(args)
	}
	if pythonShellRunners[base] {
		return pythonScriptArg(args)
	}
	if nodeShellRunners[base] {
		return nodeScriptArg(args)
	}
	if pwshShellRunners[base] {
		return pwshScriptArg(args)
	}
	if looksLikeRepoRelativeScript(executable) {
		return strings.TrimPrefix(executable, "./")
	}
	return ""
}

func posixShellScriptArg(args []string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) && looksLikeRepoRelativeScript(args[i+1]) {
				return strings.TrimPrefix(args[i+1], "./")
			}
			return ""
		}
		if arg == "-o" || arg == "+o" {
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			if strings.HasPrefix(arg, "--") {
				if arg == "--command" {
					return ""
				}
				continue
			}
			flags := arg[1:]
			if strings.ContainsRune(flags, 'c') || strings.ContainsRune(flags, 's') {
				return ""
			}
			if strings.HasSuffix(flags, "o") {
				i++
			}
			continue
		}
		if strings.HasPrefix(arg, "+") && len(arg) > 1 {
			continue
		}
		if looksLikeRepoRelativeScript(arg) {
			return strings.TrimPrefix(arg, "./")
		}
		return ""
	}
	return ""
}

func pythonScriptArg(args []string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-c" || arg == "-m" {
			return ""
		}
		if arg == "-W" || arg == "-X" {
			i++
			continue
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

func nodeScriptArg(args []string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-e" || arg == "--eval" || arg == "-p" || arg == "--print" {
			return ""
		}
		if arg == "-r" || arg == "--require" || arg == "--import" {
			i++
			continue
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

func pwshScriptArg(args []string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		lower := strings.ToLower(arg)
		if lower == "-c" || lower == "-command" || lower == "-encodedcommand" {
			return ""
		}
		if lower == "-f" || lower == "-file" {
			if i+1 < len(args) && looksLikeRepoRelativeScript(args[i+1]) {
				return strings.TrimPrefix(args[i+1], "./")
			}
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
