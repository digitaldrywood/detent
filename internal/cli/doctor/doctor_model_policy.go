package doctor

import (
	"fmt"
	"sort"
	"strings"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
)

func CheckModelPolicy(id string, cfg workflowconfig.Config) Check {
	policy := cfg.EffectiveModelSelection()
	var levels []string
	for level := range policy.Levels {
		levels = append(levels, level)
	}
	sort.Strings(levels)
	var details []string
	for _, name := range levels {
		level := policy.Levels[name]
		alias := policyString(level.Model)
		model := policy.Model(alias)
		modelSource := policySource(policy, "levels."+name+".model")
		if alias == "normal" || alias == "complex" {
			modelSource += "; " + alias + "_model=" + policySource(policy, alias+"_model")
		}
		details = append(details, fmt.Sprintf("level %s: model=%s (source=%s), effort=%s (source=%s)", name, model, modelSource, policyString(level.Effort), policySource(policy, "levels."+name+".effort")))
	}
	if !policy.Active() {
		details = append(details, "automatic selection disabled; backend/route defaults apply")
	}
	if len(levels) == 0 {
		details = append(details, "no model-selection levels configured")
	}
	configuredBackends := cfg.AgentBackendConfigs()
	var stages []string
	for name := range policy.Stages {
		stages = append(stages, name)
	}
	sort.Strings(stages)
	status := OK
	var missingBackends []string
	for _, name := range stages {
		stage := policy.Stages[name]
		backend := strings.TrimSpace(policyString(stage.Backend))
		model := strings.TrimSpace(policyString(stage.Model))
		if backend == "" && model == "" {
			continue
		}
		details = append(details, fmt.Sprintf("stage %s: backend=%s (source=%s), model=%s (source=%s)", name, backend, policySource(policy, "stages."+name+".backend"), model, policySource(policy, "stages."+name+".model")))
		if backend != "" && !backendConfigured(configuredBackends, backend) {
			missingBackends = append(missingBackends, fmt.Sprintf("%s->%s", name, backend))
		}
	}
	hint := "Compare printed policy sources with the operator's intended fleet policy."
	if len(missingBackends) > 0 {
		status = Warn
		details = append(details, "unconfigured stage backends: "+strings.Join(missingBackends, ", "))
		hint = "Configure matching agent backends for every stage backend override, or update organization/project model selection."
	}
	return Check{
		Name:   "Project " + id + " model_policy",
		Status: status,
		Detail: strings.Join(details, "; "),
		Hint:   hint,
	}
}

func backendConfigured(backends []workflowconfig.AgentBackend, target string) bool {
	for _, b := range backends {
		if strings.TrimSpace(b.ID) == target || strings.EqualFold(strings.TrimSpace(b.Kind), target) {
			return true
		}
	}
	return false
}

func policyString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func policySource(policy workflowconfig.ModelSelection, key string) string {
	if source := policy.Sources[key]; source != "" {
		return source
	}
	return "unspecified"
}
