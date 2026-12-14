package projectstore

import (
	"encoding/json"
	"errors"
	"sort"

	"github.com/digitaldrywood/detent/internal/config"
)

type legacyModelPartDefaults struct {
	Model                *string `json:"model,omitempty"`
	Effort               *string `json:"effort,omitempty"`
	MaxSessionDurationMS *int    `json:"max_session_duration_ms,omitempty"`
	MaxSessionTokens     *int64  `json:"max_session_tokens,omitempty"`
}

type legacyModelPartStage struct {
	Backend         *string `json:"backend,omitempty"`
	Model           *string `json:"model,omitempty"`
	Effort          *string `json:"effort,omitempty"`
	Level           *string `json:"level,omitempty"`
	IssueComplexity *bool   `json:"issue_complexity,omitempty"`
}

type legacyModelPartPayload struct {
	Enabled      *bool                              `json:"enabled,omitempty"`
	Preset       *string                            `json:"preset,omitempty"`
	NormalModel  *string                            `json:"normal_model,omitempty"`
	ComplexModel *string                            `json:"complex_model,omitempty"`
	BackendKinds *[]string                          `json:"backend_kinds,omitempty"`
	DefaultLevel *string                            `json:"default_level,omitempty"`
	Unavailable  *string                            `json:"unavailable,omitempty"`
	Levels       map[string]legacyModelPartDefaults `json:"levels,omitempty"`
	Stages       *map[string]legacyModelPartStage   `json:"stages,omitempty"`
	Sources      map[string]string                  `json:"sources,omitempty"`
}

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
	hasLegacy := top.Preset != nil || top.NormalModel != nil || top.ComplexModel != nil ||
		top.DefaultLevel != nil || top.Unavailable != nil || top.LevelsPresent || top.RulesPresent ||
		top.BackendKinds != nil || top.FallbackOrder != nil

	var sources map[string]string
	var levels map[string]legacyModelPartDefaults
	var stages map[string]legacyModelPartStage
	if top.StagesPresent {
		stages = map[string]legacyModelPartStage{}
	}
	for _, part := range parts[1:] {
		switch part.Kind {
		case "source":
			if part.Model == nil {
				return config.ModelSelection{}, errors.New("invalid project model source")
			}
			if sources == nil {
				sources = map[string]string{}
			}
			sources[part.Name] = *part.Model
		case "level":
			hasLegacy = true
			if levels == nil {
				levels = map[string]legacyModelPartDefaults{}
			}
			levels[part.Name] = legacyModelPartDefaults{
				Model:                part.Model,
				Effort:               part.Effort,
				MaxSessionDurationMS: part.Duration,
				MaxSessionTokens:     part.Tokens,
			}
		case "stage":
			if !top.StagesPresent {
				return config.ModelSelection{}, errors.New("invalid project model stages")
			}
			if part.Level != nil || part.IssueComplexity != nil {
				hasLegacy = true
			}
			stages[part.Name] = legacyModelPartStage{
				Backend:         part.Backend,
				Model:           part.Model,
				Effort:          part.Effort,
				Level:           part.Level,
				IssueComplexity: part.IssueComplexity,
			}
		case "rule", "selector":
			hasLegacy = true
		default:
			return config.ModelSelection{}, errors.New("invalid project model part")
		}
	}

	if !hasLegacy {
		m := config.ModelSelection{
			Enabled: top.Enabled,
			Sources: sources,
		}
		if top.StagesPresent {
			m.Stages = make(map[string]config.ModelSelectionStage, len(stages))
			for name, st := range stages {
				m.Stages[name] = config.ModelSelectionStage{
					Backend: st.Backend,
					Model:   st.Model,
					Effort:  st.Effort,
				}
			}
		}
		return m, nil
	}

	payload := legacyModelPartPayload{
		Enabled:      top.Enabled,
		Preset:       top.Preset,
		NormalModel:  top.NormalModel,
		ComplexModel: top.ComplexModel,
		DefaultLevel: top.DefaultLevel,
		Unavailable:  top.Unavailable,
		Levels:       levels,
		Sources:      sources,
	}
	if top.BackendKinds != nil {
		payload.BackendKinds = &top.BackendKinds
	}
	if top.StagesPresent {
		payload.Stages = &stages
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return config.ModelSelection{}, err
	}
	return config.UnmarshalStoredModelSelection(raw)
}
