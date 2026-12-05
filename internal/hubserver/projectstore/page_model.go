package projectstore

import (
	"errors"
	"sort"
	"strings"

	"github.com/digitaldrywood/detent/internal/config"
)

func ModelParts(m config.ModelSelection) ([]ModelPart, error) {
	if len(m.Stages)+len(m.Sources) >= PagePartLimit {
		return nil, errors.New("project model exceeds page limit")
	}
	top := ModelPart{Kind: "model", Enabled: m.Enabled, StagesPresent: m.Stages != nil}
	parts := []ModelPart{top}
	keys := make([]string, 0, len(m.Sources))
	for k := range m.Sources {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, name := range keys {
		parts = append(parts, ModelPart{Kind: "source", Name: name, Model: new(m.Sources[name])})
	}
	names := make([]string, 0, len(m.Stages))
	for name := range m.Stages {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		v := m.Stages[name]
		parts = append(parts, ModelPart{Kind: "stage", Name: name, Backend: v.Backend, Model: v.Model, Effort: v.Effort})
	}
	if len(parts) > PagePartLimit {
		return nil, errors.New("project model exceeds page limit")
	}
	return parts, nil
}

func ModelFromParts(parts []ModelPart) (config.ModelSelection, error) {
	if len(parts) == 0 || len(parts) > PagePartLimit || parts[0].Kind != "model" {
		return config.ModelSelection{}, errors.New("invalid project model page")
	}
	top := parts[0]
	m := config.ModelSelection{Enabled: top.Enabled}
	if top.StagesPresent {
		m.Stages = map[string]config.ModelSelectionStage{}
	}
	presetSolFirst := top.Preset != nil && strings.TrimSpace(*top.Preset) == "sol_first"
	normalModel := ""
	if top.NormalModel != nil {
		normalModel = strings.TrimSpace(*top.NormalModel)
	}
	if normalModel == "" && presetSolFirst {
		normalModel = "gpt-5.6-sol"
	}
	complexModel := ""
	if top.ComplexModel != nil {
		complexModel = strings.TrimSpace(*top.ComplexModel)
	}
	if complexModel == "" && presetSolFirst {
		complexModel = "gpt-6-astra"
	}
	defaultLevel := ""
	if top.DefaultLevel != nil {
		defaultLevel = strings.TrimSpace(*top.DefaultLevel)
	}
	if defaultLevel == "" && presetSolFirst {
		defaultLevel = "normal"
	}
	resolveAlias := func(value *string) *string {
		if value == nil {
			return nil
		}
		trimmed := strings.TrimSpace(*value)
		switch trimmed {
		case "normal":
			if normalModel != "" {
				return new(normalModel)
			}
		case "complex":
			if complexModel != "" {
				return new(complexModel)
			}
		}
		return value
	}
	type levelDefaults struct {
		model  string
		effort string
	}
	levels := map[string]levelDefaults{}
	var stages []ModelPart
	for _, part := range parts[1:] {
		switch part.Kind {
		case "source":
			if part.Model == nil {
				return m, errors.New("invalid project model source")
			}
			if m.Sources == nil {
				m.Sources = map[string]string{}
			}
			m.Sources[part.Name] = *part.Model
		case "level":
			var def levelDefaults
			if resolved := resolveAlias(part.Model); resolved != nil {
				def.model = strings.TrimSpace(*resolved)
			}
			if part.Effort != nil {
				def.effort = strings.TrimSpace(*part.Effort)
			}
			levels[part.Name] = def
		case "stage":
			if m.Stages == nil {
				return m, errors.New("invalid project model stages")
			}
			stages = append(stages, part)
		case "rule", "selector":
			// Ignore legacy complexity-ladder read-model rows until refreshed.
		default:
			return m, errors.New("invalid project model part")
		}
	}
	levelDef := func(name string) (string, string) {
		if def, ok := levels[name]; ok {
			return def.model, def.effort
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
	for _, part := range stages {
		lvl := ""
		if part.Level != nil {
			lvl = strings.TrimSpace(*part.Level)
		}
		if lvl == "" {
			lvl = defaultLevel
		}
		lvlModel, lvlEffort := levelDef(lvl)
		model := resolveAlias(part.Model)
		hasBackend := part.Backend != nil && strings.TrimSpace(*part.Backend) != ""
		if model == nil && (part.Name != "review" || hasBackend) && lvlModel != "" {
			model = new(lvlModel)
		}
		effort := part.Effort
		if effort == nil && lvlEffort != "" {
			effort = new(lvlEffort)
		}
		m.Stages[part.Name] = config.ModelSelectionStage{
			Backend: part.Backend,
			Model:   model,
			Effort:  effort,
		}
	}
	return m, nil
}
