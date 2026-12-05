package doctor

import (
	"fmt"
	"sort"
	"strings"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
)

func CheckModelPolicy(id string, cfg workflowconfig.Config) Check {
	policy := cfg.EffectiveModelSelection()
	var details []string
	if !policy.Active() {
		details = append(details, "automatic selection disabled; backend/route defaults apply")
	}
	configuredBackends := cfg.AgentBackendConfigs()
	var stages []string
	for name := range policy.Stages {
		stages = append(stages, name)
	}
	sort.Strings(stages)
	if len(stages) == 0 {
		details = append(details, "no model-selection stages configured")
	}
	status := OK
	var missingBackends []string
	for _, name := range stages {
		stage := policy.Stages[name]
		backend := strings.TrimSpace(policyString(stage.Backend))
		model := strings.TrimSpace(policyString(stage.Model))
		effort := strings.TrimSpace(policyString(stage.Effort))
		if backend == "" && model == "" && effort == "" {
			continue
		}
		details = append(details, fmt.Sprintf("stage %s: backend=%s (source=%s), model=%s (source=%s), effort=%s (source=%s)", name, backend, policySource(policy, "stages."+name+".backend"), model, policySource(policy, "stages."+name+".model"), effort, policySource(policy, "stages."+name+".effort")))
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
