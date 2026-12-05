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
	normalModel := ""
	if top.NormalModel != nil {
		normalModel = strings.TrimSpace(*top.NormalModel)
	}
	complexModel := ""
	if top.ComplexModel != nil {
		complexModel = strings.TrimSpace(*top.ComplexModel)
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
		case "stage":
			if m.Stages == nil {
				return m, errors.New("invalid project model stages")
			}
			m.Stages[part.Name] = config.ModelSelectionStage{
				Backend: part.Backend,
				Model:   resolveAlias(part.Model),
				Effort:  part.Effort,
			}
		case "level", "rule", "selector":
			// Ignore legacy complexity-ladder read-model rows until refreshed.
		default:
			return m, errors.New("invalid project model part")
		}
	}
	return m, nil
}
