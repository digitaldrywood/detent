package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

type ModelSelection struct {
	Enabled *bool                          `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Stages  map[string]ModelSelectionStage `yaml:"stages,omitempty" json:"stages,omitempty"`
	Sources map[string]string              `yaml:"-" json:"sources,omitempty"`
}

type ModelSelectionStage struct {
	Backend *string `yaml:"backend,omitempty" json:"backend,omitempty"`
	Model   *string `yaml:"model,omitempty" json:"model,omitempty"`
	Effort  *string `yaml:"effort,omitempty" json:"effort,omitempty"`
}

type legacyModelSelectionDefaults struct {
	Model                *string `json:"model,omitempty"`
	Effort               *string `json:"effort,omitempty"`
	MaxSessionDurationMS *int    `json:"max_session_duration_ms,omitempty"`
	MaxSessionTokens     *int64  `json:"max_session_tokens,omitempty"`
}

type legacyModelSelectionStage struct {
	Backend         *string `json:"backend,omitempty"`
	Model           *string `json:"model,omitempty"`
	Effort          *string `json:"effort,omitempty"`
	Level           *string `json:"level,omitempty"`
	IssueComplexity *bool   `json:"issue_complexity,omitempty"`
}

type legacyModelSelection struct {
	Enabled       *bool                                   `json:"enabled,omitempty"`
	Preset        *string                                 `json:"preset,omitempty"`
	NormalModel   *string                                 `json:"normal_model,omitempty"`
	ComplexModel  *string                                 `json:"complex_model,omitempty"`
	BackendKinds  *[]string                               `json:"backend_kinds,omitempty"`
	DefaultLevel  *string                                 `json:"default_level,omitempty"`
	Levels        map[string]legacyModelSelectionDefaults `json:"levels,omitempty"`
	Stages        map[string]legacyModelSelectionStage    `json:"stages,omitempty"`
	Rules         json.RawMessage                         `json:"rules,omitempty"`
	Unavailable   *string                                 `json:"unavailable,omitempty"`
	FallbackOrder *[]string                               `json:"fallback_order,omitempty"`
	Sources       map[string]string                       `json:"sources,omitempty"`
}

func decodeLegacyModelSelection(data []byte) (legacyModelSelection, error) {
	var raw legacyModelSelection
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return legacyModelSelection{}, err
	}
	return raw, nil
}

func UnmarshalStoredModelSelection(data []byte) (ModelSelection, error) {
	return UnmarshalStoredModelSelectionWithBase(data, nil)
}

func UnmarshalStoredModelSelectionWithBase(data, baseData []byte) (ModelSelection, error) {
	raw, err := decodeLegacyModelSelection(data)
	if err != nil {
		return ModelSelection{}, err
	}
	var base *legacyModelSelection
	if len(bytes.TrimSpace(baseData)) > 0 {
		decodedBase, err := decodeLegacyModelSelection(baseData)
		if err != nil {
			return ModelSelection{}, err
		}
		base = &decodedBase
	}
	return flattenLegacyModelSelection(raw, base), nil
}

func flattenLegacyModelSelection(raw legacyModelSelection, base *legacyModelSelection) ModelSelection {
	p := ModelSelection{
		Enabled: raw.Enabled,
		Sources: raw.Sources,
	}

	rawPresetSolFirst := selectionString(raw.Preset) == "sol_first"
	basePresetSolFirst := base != nil && selectionString(base.Preset) == "sol_first"
	presetSolFirst := rawPresetSolFirst || basePresetSolFirst

	normalModel := selectionString(raw.NormalModel)
	if normalModel == "" && base != nil {
		normalModel = selectionString(base.NormalModel)
	}
	if normalModel == "" && presetSolFirst {
		normalModel = "gpt-5.6-sol"
	}
	if normalModel == "" && base != nil {
		if st, ok := base.Stages["code"]; ok {
			if candidate := selectionString(st.Model); candidate != "" && candidate != "normal" && candidate != "complex" {
				normalModel = candidate
			}
		}
	}

	complexModel := selectionString(raw.ComplexModel)
	if complexModel == "" && base != nil {
		complexModel = selectionString(base.ComplexModel)
	}
	if complexModel == "" && presetSolFirst {
		complexModel = "gpt-6-astra"
	}
	if complexModel == "" && base != nil {
		if st, ok := base.Stages["plan"]; ok {
			if candidate := selectionString(st.Model); candidate != "" && candidate != "normal" && candidate != "complex" {
				complexModel = candidate
			}
		}
	}

	defaultLevel := selectionString(raw.DefaultLevel)
	if defaultLevel == "" && base != nil {
		defaultLevel = selectionString(base.DefaultLevel)
	}
	if defaultLevel == "" && presetSolFirst {
		defaultLevel = "normal"
	}

	resolveAlias := func(value string) string {
		value = strings.TrimSpace(value)
		switch value {
		case "normal":
			if normalModel != "" {
				return normalModel
			}
		case "complex":
			if complexModel != "" {
				return complexModel
			}
		}
		return value
	}

	levelDef := func(name string) (string, string) {
		var model, effort string
		if base != nil {
			if def, ok := base.Levels[name]; ok {
				model = resolveAlias(selectionString(def.Model))
				effort = selectionString(def.Effort)
			}
		}
		if def, ok := raw.Levels[name]; ok {
			if m := resolveAlias(selectionString(def.Model)); m != "" {
				model = m
			}
			if e := selectionString(def.Effort); e != "" {
				effort = e
			}
		}
		if model != "" || effort != "" {
			return model, effort
		}
		if presetSolFirst {
			switch name {
			case "normal":
				return normalModel, "medium"
			case "complex":
				return complexModel, "medium"
			case "very_complex":
				return complexModel, "high"
			}
		}
		return "", ""
	}

	rawHasLegacyLadder := rawPresetSolFirst || raw.NormalModel != nil || raw.ComplexModel != nil || raw.DefaultLevel != nil || len(raw.Levels) > 0

	if raw.Stages != nil {
		p.Stages = make(map[string]ModelSelectionStage, len(raw.Stages))
		for name, st := range raw.Stages {
			stage := ModelSelectionStage{
				Backend: st.Backend,
				Effort:  st.Effort,
			}
			explicitLevel := selectionString(st.Level)
			inheritLevelDefaults := base == nil || explicitLevel != "" || rawHasLegacyLadder
			lvl := explicitLevel
			if lvl == "" && inheritLevelDefaults {
				lvl = defaultLevel
			}
			var lvlModel, lvlEffort string
			if lvl != "" {
				lvlModel, lvlEffort = levelDef(lvl)
			}
			if st.Model != nil {
				resolved := resolveAlias(*st.Model)
				stage.Model = &resolved
			} else if inheritLevelDefaults && (name != "review" || selectionString(st.Backend) != "") {
				if lvlModel != "" {
					stage.Model = new(lvlModel)
				}
			}
			if stage.Effort == nil && inheritLevelDefaults && lvlEffort != "" {
				stage.Effort = new(lvlEffort)
			}
			p.Stages[name] = stage
		}
		return p
	}

	if rawHasLegacyLadder {
		if base != nil && base.Stages != nil {
			merged := raw
			merged.Stages = base.Stages
			return flattenLegacyModelSelection(merged, base)
		}
		stages := map[string]ModelSelectionStage{}
		lvlModel, lvlEffort := levelDef(defaultLevel)
		if lvlModel == "" {
			lvlModel = normalModel
		}
		for _, name := range []string{"code", "rework", "merge", "routine", "security_audit"} {
			var st ModelSelectionStage
			if lvlModel != "" {
				st.Model = new(lvlModel)
			}
			if lvlEffort != "" {
				st.Effort = new(lvlEffort)
			}
			if st.Model != nil || st.Effort != nil {
				stages[name] = st
			}
		}
		for _, name := range []string{"plan", "validator"} {
			var st ModelSelectionStage
			if presetSolFirst {
				if lvlModel != "" {
					st.Model = new(lvlModel)
				}
				if lvlEffort != "" {
					st.Effort = new(lvlEffort)
				}
			} else if complexModel != "" {
				st.Model = new(complexModel)
			}
			if st.Model != nil || st.Effort != nil {
				stages[name] = st
			}
		}
		if presetSolFirst && lvlEffort != "" {
			stages["review"] = ModelSelectionStage{Effort: new(lvlEffort)}
		}
		if len(stages) > 0 {
			p.Stages = stages
		}
	}
	return p
}

func (p ModelSelection) MarshalYAML() (any, error) {
	type plain ModelSelection
	var node yaml.Node
	if err := node.Encode(plain(p)); err != nil {
		return nil, err
	}
	if p.Stages != nil && len(p.Stages) == 0 {
		node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "stages"}, &yaml.Node{Kind: yaml.MappingNode})
	}
	return &node, nil
}

func (p ModelSelection) MarshalJSON() ([]byte, error) {
	type plain ModelSelection
	raw, err := json.Marshal(plain(p))
	if err != nil {
		return nil, err
	}
	if p.Stages != nil && len(p.Stages) == 0 {
		fields := make(map[string]json.RawMessage)
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		fields["stages"] = json.RawMessage(`{}`)
		return json.Marshal(fields)
	}
	return raw, nil
}

func (p ModelSelection) Active() bool {
	return p.Enabled != nil && *p.Enabled
}

func (p ModelSelection) Configured() bool {
	return p.Enabled != nil || p.Stages != nil
}

func selectionString(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func ResolveModelSelection(instance, project ModelSelection) ModelSelection {
	result := ModelSelection{Sources: map[string]string{}}
	result.overlay(instance, "instance")
	result.overlay(project, "project")
	return result
}

func selectionOverride[T any](target **T, value *T, sources map[string]string, key, source string) {
	if value != nil {
		*target = value
		sources[key] = source
	}
}

func (p *ModelSelection) overlay(v ModelSelection, source string) {
	selectionOverride(&p.Enabled, v.Enabled, p.Sources, "enabled", source)
	if v.Stages != nil {
		p.Stages = maps.Clone(p.Stages)
		if len(v.Stages) == 0 || p.Stages == nil {
			p.Stages = map[string]ModelSelectionStage{}
			maps.DeleteFunc(p.Sources, func(key, _ string) bool { return strings.HasPrefix(key, "stages.") })
		}
		p.Sources["stages"] = source
		for name, value := range v.Stages {
			stage := p.Stages[name]
			selectionOverride(&stage.Backend, value.Backend, p.Sources, "stages."+name+".backend", source)
			selectionOverride(&stage.Model, value.Model, p.Sources, "stages."+name+".model", source)
			selectionOverride(&stage.Effort, value.Effort, p.Sources, "stages."+name+".effort", source)
			p.Stages[name] = stage
		}
	}
}

func validModelSelectionStage(name string) bool {
	switch name {
	case "plan", "code", "rework", "review", "merge", "validator", "routine", "security_audit":
		return true
	default:
		return false
	}
}

func validModelSelectionBackend(value string) bool {
	switch value {
	case AgentBackendCodex, AgentBackendClaudeCode, AgentBackendAntigravity, AgentBackendOpenCode, AgentBackendPiAgent:
		return true
	default:
		return false
	}
}

func validModelSelectionEffort(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "none", "minimal", "low", "medium", "high", "xhigh":
		return true
	default:
		return false
	}
}

func (p ModelSelection) Validate() []string {
	var problems []string
	add := func(field, reason string) { problems = append(problems, "agents.model_selection."+field+" "+reason) }
	if !p.Active() {
		return problems
	}
	if len(p.Stages) == 0 {
		add("stages", "is required when enabled")
	}
	for name, stage := range p.Stages {
		if !validModelSelectionStage(name) {
			add("stages."+name, "is not a supported stage")
		}
		if backend := selectionString(stage.Backend); backend != "" && !validModelSelectionBackend(backend) {
			add("stages."+name+".backend", "must be one of codex, claude_code, antigravity, opencode, pi_agent")
		}
		if effort := selectionString(stage.Effort); effort != "" {
			if strings.EqualFold(effort, "max") {
				add("stages."+name+".effort", "must not automatically assign max")
			} else if !validModelSelectionEffort(effort) {
				add("stages."+name+".effort", "must be one of none, minimal, low, medium, high, xhigh")
			}
		}
	}
	return problems
}

func (a Agents) ValidateDefaults() error {
	a.Backends = slices.Clone(a.Backends)
	a.Routes = slices.Clone(a.Routes)
	a.normalize()
	var problems []string
	for _, route := range a.Routes {
		if route.Name == "" {
			problems = append(problems, "inherited agent routes require a name")
		}
	}
	a.validate(&problems)
	if len(problems) > 0 {
		return fmt.Errorf("invalid agent defaults: %s", strings.Join(problems, "; "))
	}
	return nil
}

func ResolveCloudModelSelection(organization, project ModelSelection) ModelSelection {
	result := ResolveModelSelection(organization, project)
	for key, source := range result.Sources {
		if source == "instance" {
			result.Sources[key] = "organization"
		}
	}
	result.Sources["authority"] = "cloud"
	return result
}

func (a *Agents) UnmarshalYAML(node *yaml.Node) error {
	type plain Agents
	var value plain
	if err := node.Decode(&value); err != nil {
		return err
	}
	*a = Agents(value)
	a.legacyModelSelection = nestedFieldSet(node, "model_selection")
	for field := range configuredFieldPaths(node) {
		if field == "model_selection" || strings.HasPrefix(field, "model_selection.") {
			a.legacyModelSelection = true
		}
	}
	a.ModelSelection = ModelSelection{}
	return nil
}

func (a Agents) ModelSelectionWarnings() []string {
	if !a.legacyModelSelection {
		return nil
	}
	return []string{"agents.model_selection is ignored; configure model selection in Cloud organization or project settings; remove it before the next release, which will reject it"}
}
