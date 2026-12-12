package doctor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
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
	maxMakefileBytes          = 1 << 20
	maxMakefileIncludeDepth   = 8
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
	backtickSpanPattern         = regexp.MustCompile("`([^`\n]+)`")
	scriptTokenPattern          = regexp.MustCompile(`(?:\./)?scripts/[A-Za-z0-9_./-]+\.[A-Za-z0-9]+`)
	makeTargetLineRegexp        = regexp.MustCompile(`^([A-Za-z0-9_.%-]+(?:\s+[A-Za-z0-9_.%-]+)*)\s*:(?:[^=]|$)`)
	makeIncludeLineRegexp       = regexp.MustCompile(`^(?:-?include|sinclude)\s+(.+)$`)
	fileExtensionPattern        = regexp.MustCompile(`^\.[A-Za-z][A-Za-z0-9_-]{0,9}$`)
	clauseSplitPattern          = regexp.MustCompile(`[.!?]+(?:\s+|$)|[;,]\s+`)
	prohibitionPrefixPattern    = regexp.MustCompile(`(?i)\b(never|do not|don't|must not|avoid|forbid|forbids|forbidden|prohibit|prohibits|prohibited|deprecated|retired|removed|no longer|instead of|rather than|without|replace|replacing|migrate away)\b`)
	conjunctionDirectivePattern = regexp.MustCompile(`(?i)\b(?:and|but|then|so)\s+(?:use|using|rely|keep|keeping|enable|enabling|park|parking|move|moving|route|routing|run|running|set|setting)\b`)
	replaceWithPattern          = regexp.MustCompile(`(?i)\bwith\b`)
	directNegationBeforeVerb    = regexp.MustCompile(`(?i)\b(?:never|do not|don't|must not|not|avoid|avoids|avoiding|forbid|forbids|forbidden|prohibit|prohibits|prohibited|ban|bans|banned|disallow|disallows|disallowed|no longer|without)\s+(?:to\s+)?$`)
	deprecationSuffixPattern    = regexp.MustCompile(`(?i)^[\s"'` + "`" + `)]*(?:(?:is|are|was|were|has been|have been)\s+)?(?:deprecated|retired|removed|obsolete|no longer\b)`)
	rootFileExtensions          = map[string]bool{".md": true}
	domainPrefixTLDs            = map[string]bool{".com": true, ".org": true, ".io": true, ".net": true, ".dev": true, ".in": true, ".edu": true, ".gov": true, ".test": true, ".local": true}
	examplePathPrefixes         = []string{"example-org/", "owner/", "path/to/"}
	posixShellRunners           = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true}
	pythonShellRunners          = map[string]bool{"python": true, "python3": true}
	nodeShellRunners            = map[string]bool{"node": true}
	pwshShellRunners            = map[string]bool{"pwsh": true, "powershell": true}
)

type makefileInfo struct {
	exists         bool
	targets        map[string]bool
	patternTargets []string
	missingFiles   []string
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
	if ctx == nil {
		ctx = context.Background()
	}
	name := "Project " + id + " idiom_alignment"
	sourceRoot := resolveExistingSourceRoot(project, workflow.Config)
	findings := make([]IdiomFinding, 0)

	findings = append(findings, auditConfigIdioms(ctx, project, workflow, sourceRoot)...)
	findings = append(findings, auditGateAlignment(ctx, workflow, sourceRoot)...)
	findings = append(findings, auditInstructionAlignment(ctx, workflow, files, sourceRoot)...)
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
		lowerLine := strings.ToLower(line)
		if !strings.Contains(lowerLine, target) {
			continue
		}
		for _, lowerClause := range clauseSplitPattern.Split(lowerLine, -1) {
			offset := 0
			for {
				idx := strings.Index(lowerClause[offset:], target)
				if idx < 0 {
					break
				}
				start := offset + idx
				end := start + len(target)
				prefix := lowerClause[:start]
				suffix := lowerClause[end:]
				if !prefixSuppressesTarget(prefix) && !deprecationSuffixPattern.MatchString(suffix) {
					return true
				}
				offset = end
			}
		}
	}
	return false
}

func prefixSuppressesTarget(prefix string) bool {
	matches := prohibitionPrefixPattern.FindAllStringIndex(prefix, -1)
	if len(matches) == 0 {
		return false
	}
	last := matches[len(matches)-1]
	matchedWord := strings.ToLower(prefix[last[0]:last[1]])
	tail := prefix[last[1]:]
	if (matchedWord == "replace" || matchedWord == "replacing") && replaceWithPattern.MatchString(tail) {
		return directNegationBeforeVerb.MatchString(prefix[:last[0]])
	}
	if conjunctionDirectivePattern.MatchString(tail) {
		return false
	}
	return true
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
		expanded, err := ExpandWorkspacePath(root)
		if err != nil {
			return ""
		}
		info, err := os.Stat(expanded)
		if err != nil || !info.IsDir() {
			return ""
		}
		return filepath.Clean(expanded)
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
		if !hasPinnedConfig && !isPinnedRevisionDefinition(project, workflow.Definition) {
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
		if !hasPinnedWorkflow && !isPinnedRevisionDefinition(project, workflow.Definition) {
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

func isPinnedRevisionDefinition(project globalconfig.Project, definition workflowconfig.ProjectDefinition) bool {
	if strings.TrimSpace(definition.Revision) != "" || strings.TrimSpace(project.WorkflowRef) != "" {
		return true
	}
	return isGitRevisionPathSpec(definition.ConfigPath) || isGitRevisionPathSpec(definition.WorkflowPath)
}

func isGitRevisionPathSpec(spec string) bool {
	spec = strings.TrimSpace(spec)
	if spec == "" || filepath.IsAbs(spec) {
		return false
	}
	before, after, ok := strings.Cut(spec, ":")
	return ok && before != "" && after != "" && len(before) > 1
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
	sources, unavailableFindings := collectSelectedRawYAMLSources(ctx, project, workflow, sourceRoot)
	findings := append([]IdiomFinding(nil), unavailableFindings...)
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

func collectSelectedRawYAMLSources(ctx context.Context, project globalconfig.Project, workflow workflowconfig.Workflow, sourceRoot string) ([]rawYAMLSource, []IdiomFinding) {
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
		return sources, nil
	}

	configPath := strings.TrimSpace(workflow.Definition.ConfigPath)
	if isPinnedRevisionDefinition(project, workflow.Definition) {
		pinnedSpec := configPath
		if pinnedSpec == "" {
			ref := strings.TrimSpace(workflow.Definition.Revision)
			if ref == "" {
				ref = strings.TrimSpace(project.WorkflowRef)
			}
			if ref != "" {
				pinnedSpec = ref + ":detent.yaml"
			}
		}
		if pinnedSpec != "" {
			if raw, ok := readPinnedGitObject(ctx, pinnedSpec, sourceRoot); ok {
				return []rawYAMLSource{{
					name: rawConfigSourceLabel(pinnedSpec, "detent.yaml"),
					data: raw,
				}}, nil
			}
		}
		return nil, []IdiomFinding{{
			Category: idiomCategoryConfig,
			Source:   rawConfigSourceLabel(pinnedSpec, "detent.yaml"),
			Issue:    fmt.Sprintf("selected pinned configuration %q could not be read; deprecated-key audit skipped", pinnedSpec),
			Hint:     "Fetch the pinned workflow revision locally or load the project definition with embedded sources before rerunning detent doctor.",
		}}
	}

	if configPath != "" {
		if raw, err := os.ReadFile(filepath.Clean(configPath)); err == nil {
			return []rawYAMLSource{{
				name: rawConfigSourceLabel(configPath, "detent.yaml"),
				data: raw,
			}}, nil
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
			return []rawYAMLSource{{
				name: filepath.Base(fallbackPath),
				data: raw,
			}}, nil
		}
	}
	return nil, nil
}

func readPinnedGitObject(ctx context.Context, spec, sourceRoot string) ([]byte, bool) {
	if sourceRoot == "" || ctx == nil || !isGitRevisionPathSpec(spec) {
		return nil, false
	}
	out, err := WorkflowSourceGit(ctx, sourceRoot, "show", spec)
	if err != nil {
		return nil, false
	}
	return []byte(out), true
}

func rawConfigSourceLabel(spec, fallback string) string {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return fallback
	}
	if isGitRevisionPathSpec(spec) {
		_, after, _ := strings.Cut(spec, ":")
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

func auditGateAlignment(ctx context.Context, workflow workflowconfig.Workflow, sourceRoot string) []IdiomFinding {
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
		findings = append(findings, auditCommandReference(ctx, "detent.yaml", "gate.run", cfg.Gate.Run, sourceRoot, makefileCache)...)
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
		findings = append(findings, auditCommandReference(ctx, "detent.yaml", hook.field, hook.cmd, sourceRoot, makefileCache)...)
	}

	findings = append(findings, auditWorkflowPromptCommands(ctx, workflow.Prompt, sourceRoot, makefileCache)...)
	return findings
}

func auditCommandReference(ctx context.Context, source, field, command, sourceRoot string, makefileCache map[string]makefileInfo) []IdiomFinding {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return nil
	}
	var findings []IdiomFinding
	currentDir := sourceRoot
	dirKnown := true
	pendingCDDir := ""
	pendingCDKnown := false
	hasPendingCD := false
	for _, item := range splitShellCommandLists(trimmed) {
		if len(item.stages) == 1 {
			fields := WorkflowCommandFields(item.stages[0])
			execIdx := workflowExecutableIndex(fields)
			if execIdx >= 0 && execIdx < len(fields) && fields[execIdx] == "cd" {
				nextDir, nextKnown := applyShellCD(sourceRoot, currentDir, dirKnown, item.sep, fields[execIdx+1:])
				if hasPendingCD {
					if !pendingCDKnown || !nextKnown || nextDir != pendingCDDir {
						pendingCDKnown = false
					}
					if item.sep != "||" {
						currentDir = pendingCDDir
						dirKnown = pendingCDKnown
						hasPendingCD = false
					}
				} else if item.sep == "||" {
					pendingCDDir = nextDir
					pendingCDKnown = nextKnown
					hasPendingCD = true
				} else {
					currentDir = nextDir
					dirKnown = nextKnown
				}
				continue
			}
		}
		itemDir := currentDir
		itemDirKnown := dirKnown
		if hasPendingCD {
			if item.sep != "||" {
				if shellItemExitsOnFailure(item) {
					currentDir = pendingCDDir
					dirKnown = pendingCDKnown
				} else {
					dirKnown = false
				}
				hasPendingCD = false
			}
		}
		if !itemDirKnown {
			continue
		}
		for _, segment := range item.stages {
			fields := WorkflowCommandFields(segment)
			execIdx := workflowExecutableIndex(fields)
			if execIdx < 0 || execIdx >= len(fields) {
				continue
			}
			executable := fields[execIdx]
			args := fields[execIdx+1:]
			if executable == "cd" {
				continue
			}

			if makeExecutable(executable) {
				inv := parseMakeInvocation(itemDir, args)
				if len(inv.targets) == 0 && len(inv.files) == 0 {
					continue
				}
				info := cachedMakefileInfo(ctx, makefileCache, sourceRoot, inv.dir, inv.files)
				for _, missingFile := range info.missingFiles {
					findings = append(findings, IdiomFinding{
						Category: idiomCategoryGate,
						Source:   source,
						Issue:    fmt.Sprintf("%s references missing Makefile %q", field, missingFile),
						Hint:     fmt.Sprintf("Create %s or update %s in %s.", missingFile, field, source),
					})
				}
				if !info.exists {
					if len(info.missingFiles) == 0 && len(inv.targets) > 0 {
						findings = append(findings, IdiomFinding{
							Category: idiomCategoryGate,
							Source:   source,
							Issue:    fmt.Sprintf("%s invokes %q but no Makefile exists in %s", field, segment, inv.dir),
							Hint:     fmt.Sprintf("Add a Makefile defining %s or update %s in %s to reference an existing script.", strings.Join(inv.targets, ", "), field, source),
						})
					}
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
			if !repoRelativePathExists(itemDir, scriptPath) {
				findings = append(findings, IdiomFinding{
					Category: idiomCategoryGate,
					Source:   source,
					Issue:    fmt.Sprintf("%s references missing script %q", field, scriptPath),
					Hint:     fmt.Sprintf("Create %s or update %s in %s to point to an existing script.", scriptPath, field, source),
				})
			}
		}
	}
	return findings
}

func auditWorkflowPromptCommands(ctx context.Context, prompt, sourceRoot string, makefileCache map[string]makefileInfo) []IdiomFinding {
	if strings.TrimSpace(prompt) == "" {
		return nil
	}
	var findings []IdiomFinding
	for _, match := range backtickSpanPattern.FindAllStringSubmatch(prompt, -1) {
		span := strings.TrimSpace(match[1])
		if span == "" {
			continue
		}
		currentDir := sourceRoot
		dirKnown := true
		pendingCDDir := ""
		pendingCDKnown := false
		hasPendingCD := false
		for _, item := range splitShellCommandLists(span) {
			if len(item.stages) == 1 {
				fields := WorkflowCommandFields(item.stages[0])
				execIdx := workflowExecutableIndex(fields)
				if execIdx >= 0 && execIdx < len(fields) && fields[execIdx] == "cd" {
					nextDir, nextKnown := applyShellCD(sourceRoot, currentDir, dirKnown, item.sep, fields[execIdx+1:])
					if hasPendingCD {
						if !pendingCDKnown || !nextKnown || nextDir != pendingCDDir {
							pendingCDKnown = false
						}
						if item.sep != "||" {
							currentDir = pendingCDDir
							dirKnown = pendingCDKnown
							hasPendingCD = false
						}
					} else if item.sep == "||" {
						pendingCDDir = nextDir
						pendingCDKnown = nextKnown
						hasPendingCD = true
					} else {
						currentDir = nextDir
						dirKnown = nextKnown
					}
					continue
				}
			}
			itemDir := currentDir
			itemDirKnown := dirKnown
			if hasPendingCD {
				if item.sep != "||" {
					if shellItemExitsOnFailure(item) {
						currentDir = pendingCDDir
						dirKnown = pendingCDKnown
					} else {
						dirKnown = false
					}
					hasPendingCD = false
				}
			}
			if !itemDirKnown {
				continue
			}
			for _, segment := range item.stages {
				fields := WorkflowCommandFields(segment)
				execIdx := workflowExecutableIndex(fields)
				if execIdx < 0 || execIdx >= len(fields) {
					continue
				}
				executable := fields[execIdx]
				args := fields[execIdx+1:]
				if executable == "cd" {
					continue
				}

				if makeExecutable(executable) {
					inv := parseMakeInvocation(itemDir, args)
					if len(inv.targets) > 0 || len(inv.files) > 0 {
						info := cachedMakefileInfo(ctx, makefileCache, sourceRoot, inv.dir, inv.files)
						for _, missingFile := range info.missingFiles {
							findings = append(findings, IdiomFinding{
								Category: idiomCategoryGate,
								Source:   "WORKFLOW.md",
								Issue:    fmt.Sprintf("references missing Makefile %q in %q", missingFile, span),
								Hint:     fmt.Sprintf("Create %s or update the command in WORKFLOW.md.", missingFile),
							})
						}
						if !info.exists {
							if len(info.missingFiles) == 0 && len(inv.targets) > 0 {
								findings = append(findings, IdiomFinding{
									Category: idiomCategoryGate,
									Source:   "WORKFLOW.md",
									Issue:    fmt.Sprintf("references %q but no Makefile exists in %s", segment, inv.dir),
									Hint:     fmt.Sprintf("Add a Makefile defining %s or update the command in WORKFLOW.md.", strings.Join(inv.targets, ", ")),
								})
							}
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
				if scriptPath := promptCommandScriptTarget(executable, args); scriptPath != "" && !repoRelativePathExists(itemDir, scriptPath) {
					findings = append(findings, IdiomFinding{
						Category: idiomCategoryGate,
						Source:   "WORKFLOW.md",
						Issue:    fmt.Sprintf("references missing script %q", scriptPath),
						Hint:     fmt.Sprintf("Add %s or update the script reference in WORKFLOW.md.", scriptPath),
					})
				}
				for _, script := range scriptTokenPattern.FindAllString(segment, -1) {
					cleanScript := strings.TrimPrefix(script, "./")
					if containsTemplatePlaceholder(cleanScript) {
						continue
					}
					if !repoRelativePathExists(itemDir, cleanScript) {
						findings = append(findings, IdiomFinding{
							Category: idiomCategoryGate,
							Source:   "WORKFLOW.md",
							Issue:    fmt.Sprintf("references missing script %q", cleanScript),
							Hint:     fmt.Sprintf("Add %s or update the script reference in WORKFLOW.md.", cleanScript),
						})
					}
				}
			}
		}
	}
	return findings
}

func shellItemExitsOnFailure(item shellListItem) bool {
	if len(item.stages) != 1 {
		return false
	}
	fields := WorkflowCommandFields(item.stages[0])
	execIdx := workflowExecutableIndex(fields)
	if execIdx < 0 || execIdx >= len(fields) {
		return false
	}
	return fields[execIdx] == "exit" || fields[execIdx] == "return"
}

func applyShellCD(sourceRoot, currentDir string, dirKnown bool, sep string, args []string) (string, bool) {
	target := ""
	for _, arg := range args {
		if arg == "--" {
			continue
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			continue
		}
		target = arg
		break
	}
	if target == "" || target == "-" || strings.HasPrefix(target, "~") || containsTemplatePlaceholder(target) {
		return currentDir, false
	}
	var dest string
	if filepath.IsAbs(target) {
		dest = filepath.Clean(target)
	} else {
		if !dirKnown {
			return currentDir, false
		}
		dest = resolveMakeDir(currentDir, target)
	}
	if !pathWithinRoot(sourceRoot, dest) {
		return currentDir, false
	}
	dirStatus := checkConfinedDir(sourceRoot, dest)
	switch dirStatus {
	case confinedFileUnverifiable:
		return currentDir, false
	case confinedFileNotExist:
		if sep == ";" || sep == "\n" {
			return currentDir, dirKnown
		}
	}
	return dest, true
}

func checkConfinedDir(sourceRoot, candidate string) confinedFileStatus {
	if strings.TrimSpace(sourceRoot) == "" {
		return confinedFileUnverifiable
	}
	rel, err := filepath.Rel(filepath.Clean(sourceRoot), filepath.Clean(candidate))
	if err != nil || !filepath.IsLocal(rel) {
		return confinedFileUnverifiable
	}
	root, err := os.OpenRoot(sourceRoot)
	if err != nil {
		return confinedFileUnverifiable
	}
	st, err := root.Stat(rel)
	closeErr := root.Close()
	if err != nil {
		if os.IsNotExist(err) || isNotDirError(err) {
			return confinedFileNotExist
		}
		return confinedFileUnverifiable
	}
	if closeErr != nil {
		return confinedFileUnverifiable
	}
	if !st.IsDir() {
		return confinedFileNotExist
	}
	return confinedFileOK
}

type shellListItem struct {
	stages []string
	sep    string
}

func splitShellCommandLists(command string) []shellListItem {
	var lists []shellListItem
	var currentPipeline []string
	var current strings.Builder
	var quote rune
	escaped := false
	pendingPipe := false

	flushStage := func() {
		segment := strings.TrimSpace(current.String())
		if segment != "" {
			currentPipeline = append(currentPipeline, segment)
		}
		current.Reset()
	}

	flushList := func(sep string) {
		flushStage()
		if len(currentPipeline) > 0 {
			lists = append(lists, shellListItem{stages: currentPipeline, sep: sep})
			currentPipeline = nil
		}
		pendingPipe = false
	}

	runes := []rune(command)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if escaped {
			current.WriteRune(r)
			escaped = false
			pendingPipe = false
			continue
		}
		if r == '\\' && quote != '\'' {
			current.WriteRune(r)
			escaped = true
			pendingPipe = false
			continue
		}
		if quote != 0 {
			current.WriteRune(r)
			if r == quote {
				quote = 0
			}
			pendingPipe = false
			continue
		}
		if r == '\'' || r == '"' {
			current.WriteRune(r)
			quote = r
			pendingPipe = false
			continue
		}
		if r == '#' && (i == 0 || runes[i-1] == ' ' || runes[i-1] == '\t' || runes[i-1] == '\n' || runes[i-1] == ';' || runes[i-1] == '&' || runes[i-1] == '|') {
			for i < len(runes) && runes[i] != '\n' {
				i++
			}
			if !pendingPipe {
				flushList("\n")
			}
			continue
		}
		if r == ';' {
			flushList(";")
			continue
		}
		if r == '\n' {
			if !pendingPipe {
				flushList("\n")
			}
			continue
		}
		if r == '&' && i+1 < len(runes) && runes[i+1] == '&' {
			flushList("&&")
			i++
			continue
		}
		if r == '|' && i+1 < len(runes) && runes[i+1] == '|' {
			flushList("||")
			i++
			continue
		}
		if r == '|' {
			flushStage()
			pendingPipe = true
			continue
		}
		if pendingPipe && (r == ' ' || r == '\t' || r == '\r') {
			continue
		}
		pendingPipe = false
		current.WriteRune(r)
	}
	flushList("")
	return lists
}

func auditInstructionAlignment(ctx context.Context, workflow workflowconfig.Workflow, files []InstructionFile, sourceRoot string) []IdiomFinding {
	var findings []IdiomFinding
	isNative := workflow.Config.Tracker.Kind == workflowconfig.TrackerHubNative

	type missingRef struct {
		display   string
		candidate string
	}
	var pendingMissing []missingRef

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
			seen := make(map[string]bool)
			for _, match := range backtickSpanPattern.FindAllStringSubmatch(file.text, -1) {
				token := strings.TrimSpace(match[1])
				candidate, ok := extractRepoRelativeFilePath(token)
				if !ok || seen[candidate] {
					continue
				}
				seen[candidate] = true
				if !repoRelativePathExists(sourceRoot, candidate) {
					pendingMissing = append(pendingMissing, missingRef{display: display, candidate: candidate})
				}
			}
		}
	}

	if len(pendingMissing) > 0 && sourceRoot != "" {
		uniqueCandidates := make([]string, 0, len(pendingMissing))
		for _, ref := range pendingMissing {
			if !slices.Contains(uniqueCandidates, ref.candidate) {
				uniqueCandidates = append(uniqueCandidates, ref.candidate)
			}
		}
		ignored := resolveIgnoredPaths(ctx, sourceRoot, uniqueCandidates)
		for _, ref := range pendingMissing {
			if ignored[ref.candidate] {
				continue
			}
			findings = append(findings, IdiomFinding{
				Category: idiomCategoryInstructions,
				Source:   ref.display,
				Issue:    fmt.Sprintf("references missing repository path %q", ref.candidate),
				Hint:     fmt.Sprintf("Remove or update the stale path %q in %s.", ref.candidate, ref.display),
			})
		}
	}

	return findings
}

func resolveIgnoredPaths(ctx context.Context, sourceRoot string, candidates []string) map[string]bool {
	if ignored, ok := gitCheckIgnorePaths(ctx, sourceRoot, candidates); ok {
		return ignored
	}
	rules := loadGitignoreRules(sourceRoot)
	ignored := make(map[string]bool)
	for _, candidate := range candidates {
		if matchesGitignoreRules(rules, candidate) {
			ignored[candidate] = true
		}
	}
	return ignored
}

func gitCheckIgnorePaths(ctx context.Context, sourceRoot string, candidates []string) (map[string]bool, bool) {
	if len(candidates) == 0 || sourceRoot == "" {
		return nil, false
	}
	cmdCtx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()

	var stdin bytes.Buffer
	for _, candidate := range candidates {
		stdin.WriteString(candidate)
		stdin.WriteByte(0)
	}
	cmd := exec.CommandContext(cmdCtx, "git", "check-ignore", "--stdin", "-z")
	cmd.Dir = sourceRoot
	cmd.Stdin = &stdin
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if !isExitCode(err, &exitErr, 1) {
			return nil, false
		}
		return map[string]bool{}, true
	}
	ignored := make(map[string]bool)
	for _, entry := range bytes.Split(stdout.Bytes(), []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		ignored[filepath.ToSlash(string(entry))] = true
	}
	return ignored, true
}

func isExitCode(err error, target **exec.ExitError, code int) bool {
	if err == nil {
		return false
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		*target = ee
		return ee.ExitCode() == code
	}
	return false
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
		if !explicitDotSlash && strings.Contains(cleaned, "/") {
			firstSegment, _, _ := strings.Cut(cleaned, "/")
			if looksLikeDomainPrefix(firstSegment) {
				return "", false
			}
		}
		return cleaned, true
	}
	if !rootFileExtensions[ext] {
		return "", false
	}
	stem := strings.TrimSuffix(cleaned, ext)
	if stem == "" {
		return "", false
	}
	return cleaned, true
}

func looksLikeDomainPrefix(segment string) bool {
	if strings.HasPrefix(segment, ".") || !strings.Contains(segment, ".") {
		return false
	}
	ext := strings.ToLower(filepath.Ext(segment))
	return domainPrefixTLDs[ext]
}

type gitignoreRule struct {
	negated  bool
	dirOnly  bool
	anchored bool
	pattern  string
}

func loadGitignoreRules(sourceRoot string) []gitignoreRule {
	raw, _, status := readConfinedRegularFile(sourceRoot, filepath.Join(sourceRoot, ".gitignore"), maxMakefileBytes)
	if status != confinedFileOK {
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
	if strings.Contains(rule.pattern, "**") {
		return matchGlobstar(rule.pattern, relPath)
	}
	if rule.dirOnly {
		if rule.anchored {
			return strings.HasPrefix(relPath, rule.pattern+"/")
		}
		parts := strings.Split(relPath, "/")
		for i := range len(parts) - 1 {
			if ok, err := path.Match(rule.pattern, parts[i]); err == nil && ok {
				return true
			}
		}
		return false
	}
	if rule.anchored {
		if ok, err := path.Match(rule.pattern, relPath); err == nil && ok {
			return true
		}
		return strings.HasPrefix(relPath, rule.pattern+"/")
	}
	if ok, err := path.Match(rule.pattern, path.Base(relPath)); err == nil && ok {
		return true
	}
	if ok, err := path.Match(rule.pattern, relPath); err == nil && ok {
		return true
	}
	return false
}

func matchGlobstar(pattern, relPath string) bool {
	patParts := strings.Split(pattern, "/")
	pathParts := strings.Split(relPath, "/")
	return matchGlobstarParts(patParts, pathParts)
}

func matchGlobstarParts(patParts, pathParts []string) bool {
	if len(patParts) == 0 {
		return len(pathParts) == 0
	}
	if patParts[0] == "**" {
		if len(patParts) == 1 {
			return true
		}
		for i := 0; i <= len(pathParts); i++ {
			if matchGlobstarParts(patParts[1:], pathParts[i:]) {
				return true
			}
		}
		return false
	}
	if len(pathParts) == 0 {
		return false
	}
	if ok, err := path.Match(patParts[0], pathParts[0]); err != nil || !ok {
		return false
	}
	return matchGlobstarParts(patParts[1:], pathParts[1:])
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
	files   []string
	targets []string
}

func parseMakeInvocation(baseDir string, args []string) makeInvocation {
	inv := makeInvocation{dir: baseDir}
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
				inv.files = append(inv.files, args[i])
			}
			continue
		}
		if after, ok := strings.CutPrefix(arg, "--file="); ok {
			inv.files = append(inv.files, after)
			continue
		}
		if after, ok := strings.CutPrefix(arg, "--makefile="); ok {
			inv.files = append(inv.files, after)
			continue
		}
		if after, ok := strings.CutPrefix(arg, "-f"); ok && after != "" {
			inv.files = append(inv.files, after)
			continue
		}
		if arg == "-j" {
			if i+1 < len(args) && isAllDigits(args[i+1]) {
				i++
			}
			continue
		}
		if arg == "-I" || arg == "-o" || arg == "-W" {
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

func isAllDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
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

func cachedMakefileInfo(ctx context.Context, cache map[string]makefileInfo, sourceRoot, dir string, explicitFiles []string) makefileInfo {
	key := dir + "\x00" + strings.Join(explicitFiles, "\x01")
	if info, ok := cache[key]; ok {
		return info
	}
	info := readMakefileInfo(ctx, sourceRoot, dir, explicitFiles)
	cache[key] = info
	return info
}

type confinedFileStatus int

const (
	confinedFileOK confinedFileStatus = iota
	confinedFileNotExist
	confinedFileUnverifiable
)

func readMakefileInfo(ctx context.Context, sourceRoot, dir string, explicitFiles []string) makefileInfo {
	if len(explicitFiles) > 0 {
		info := makefileInfo{targets: make(map[string]bool)}
		visited := make(map[string]bool)
		for _, explicitFile := range explicitFiles {
			if strings.TrimSpace(explicitFile) == "-" {
				info.exists = true
				info.dynamicInclude = true
				continue
			}
			candidate := explicitFile
			if !filepath.IsAbs(candidate) {
				candidate = filepath.Join(dir, candidate)
			}
			if !pathWithinRoot(sourceRoot, candidate) {
				info.exists = true
				info.dynamicInclude = true
				continue
			}
			_, _, status := readConfinedRegularFile(sourceRoot, candidate, maxMakefileBytes)
			switch status {
			case confinedFileNotExist:
				info.missingFiles = append(info.missingFiles, explicitFile)
				continue
			case confinedFileUnverifiable:
				info.exists = true
				info.dynamicInclude = true
				continue
			}
			info.exists = true
			parseMakefileRecursive(ctx, candidate, sourceRoot, dir, 0, visited, &info)
		}
		return info
	}

	candidates := []string{
		filepath.Join(dir, "GNUmakefile"),
		filepath.Join(dir, "makefile"),
		filepath.Join(dir, "Makefile"),
	}
	for _, candidate := range candidates {
		if !pathWithinRoot(sourceRoot, candidate) {
			continue
		}
		_, _, status := readConfinedRegularFile(sourceRoot, candidate, maxMakefileBytes)
		if status == confinedFileNotExist {
			continue
		}
		info := makefileInfo{
			exists:  true,
			targets: make(map[string]bool),
		}
		if status == confinedFileUnverifiable {
			info.dynamicInclude = true
			return info
		}
		visited := make(map[string]bool)
		parseMakefileRecursive(ctx, candidate, sourceRoot, dir, 0, visited, &info)
		return info
	}
	return makefileInfo{}
}

func parseMakefileRecursive(ctx context.Context, filePath, sourceRoot, baseDir string, depth int, visited map[string]bool, info *makefileInfo) {
	if ctx != nil && ctx.Err() != nil {
		info.dynamicInclude = true
		return
	}
	if depth > maxMakefileIncludeDepth {
		info.dynamicInclude = true
		return
	}
	cleaned := filepath.Clean(filePath)
	if visited[cleaned] {
		return
	}
	visited[cleaned] = true
	raw, truncated, status := readConfinedRegularFile(sourceRoot, cleaned, maxMakefileBytes)
	if status != confinedFileOK {
		if status == confinedFileUnverifiable {
			info.dynamicInclude = true
		}
		return
	}
	if truncated {
		info.dynamicInclude = true
	}
	for _, rawLine := range strings.Split(string(raw), "\n") {
		if ctx != nil && ctx.Err() != nil {
			info.dynamicInclude = true
			return
		}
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
				if !pathWithinRoot(sourceRoot, incPath) {
					info.dynamicInclude = true
					continue
				}
				parseMakefileRecursive(ctx, incPath, sourceRoot, baseDir, depth+1, visited, info)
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

func pathWithinRoot(root, candidate string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(candidate))
	if err != nil {
		return false
	}
	return filepath.IsLocal(rel)
}

func readConfinedRegularFile(sourceRoot, filePath string, limit int64) (content []byte, truncated bool, status confinedFileStatus) {
	if strings.TrimSpace(sourceRoot) == "" {
		return nil, false, confinedFileUnverifiable
	}
	rel, err := filepath.Rel(filepath.Clean(sourceRoot), filepath.Clean(filePath))
	if err != nil || !filepath.IsLocal(rel) {
		return nil, false, confinedFileUnverifiable
	}
	root, err := os.OpenRoot(sourceRoot)
	if err != nil {
		return nil, false, confinedFileUnverifiable
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil && status == confinedFileOK {
			content, truncated, status = nil, false, confinedFileUnverifiable
		}
	}()
	preStat, err := root.Stat(rel)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, confinedFileNotExist
		}
		return nil, false, confinedFileUnverifiable
	}
	if !preStat.Mode().IsRegular() {
		return nil, false, confinedFileUnverifiable
	}
	f, err := openConfinedFileNonBlocking(root, rel)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, confinedFileNotExist
		}
		return nil, false, confinedFileUnverifiable
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil && status == confinedFileOK {
			content, truncated, status = nil, false, confinedFileUnverifiable
		}
	}()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil, false, confinedFileUnverifiable
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, false, confinedFileUnverifiable
	}
	if int64(len(data)) > limit {
		return data[:limit], true, confinedFileOK
	}
	return data, false, confinedFileOK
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
	for i := range args {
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
