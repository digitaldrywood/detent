package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	literalModel    bool    `json:"-"`
}

const storedModelSelectionFormatVersion = 2

type legacyModelSelection struct {
	FormatVersion int                                     `json:"format_version,omitempty"`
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

func (raw legacyModelSelection) hasLegacyFields() bool {
	if raw.Preset != nil || raw.NormalModel != nil || raw.ComplexModel != nil ||
		raw.BackendKinds != nil || raw.DefaultLevel != nil || len(raw.Levels) > 0 ||
		len(raw.Rules) > 0 || raw.Unavailable != nil || raw.FallbackOrder != nil {
		return true
	}
	for _, st := range raw.Stages {
		if st.Level != nil || st.IssueComplexity != nil {
			return true
		}
	}
	return false
}

func NormalizeAllowedBackends(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	var allowed []string
	for candidate := range strings.SplitSeq(value, ",") {
		kind := strings.TrimSpace(candidate)
		if kind == "" || !ValidModelSelectionBackend(kind) || slices.Contains(allowed, kind) {
			continue
		}
		allowed = append(allowed, kind)
	}
	return strings.Join(allowed, ",")
}

func StageAllowedBackendsKey(stage string) string {
	return "stages." + strings.TrimSpace(stage) + ".allowed_backends"
}

func storedAllowedBackendSources(sources map[string]string) map[string]string {
	if len(sources) == 0 {
		return nil
	}
	var cleaned map[string]string
	set := func(key, value string) {
		if cleaned == nil {
			cleaned = map[string]string{}
		}
		cleaned[key] = value
	}
	if allowed := NormalizeAllowedBackends(sources["allowed_backends"]); allowed != "" {
		set("allowed_backends", allowed)
	}
	for key, value := range sources {
		if !strings.HasPrefix(key, "stages.") || !strings.HasSuffix(key, ".allowed_backends") {
			continue
		}
		stage := strings.TrimSuffix(strings.TrimPrefix(key, "stages."), ".allowed_backends")
		if !validModelSelectionStage(stage) {
			continue
		}
		if allowed := NormalizeAllowedBackends(value); allowed != "" {
			set(StageAllowedBackendsKey(stage), allowed)
		}
	}
	return cleaned
}

func (raw legacyModelSelection) toCurrentModelSelection() ModelSelection {
	p := ModelSelection{
		Enabled: raw.Enabled,
		Sources: storedAllowedBackendSources(raw.Sources),
	}
	if raw.Stages != nil {
		p.Stages = make(map[string]ModelSelectionStage, len(raw.Stages))
		for name, st := range raw.Stages {
			p.Stages[name] = ModelSelectionStage{
				Backend: st.Backend,
				Model:   st.Model,
				Effort:  st.Effort,
			}
		}
	}
	return p
}

const (
	legacyLevelSourcePrefix           = "legacy_level."
	legacyStageInheritSourcePrefix    = "legacy_stage_inherit."
	legacyStageLevelSourcePrefix      = "legacy_stage_level."
	legacyStageModelAliasSourcePrefix = "legacy_stage_model_alias."
	legacyStageModelSourcePrefix      = "legacy_stage_model."
	legacyStageEffortSourcePrefix     = "legacy_stage_effort."
	legacyDefaultLevelSource          = "legacy_default_level"
	legacyNormalModelSource           = "legacy_normal_model"
	legacyComplexModelSource          = "legacy_complex_model"
	legacyEnabledWithNoBackendsSource = "legacy_enabled_with_no_backends"
)

func isLegacyModelAlias(value string) bool {
	switch strings.TrimSpace(value) {
	case "normal", "complex":
		return true
	default:
		return false
	}
}

func storedRecoverySources(sources map[string]string) map[string]string {
	cleaned := storedAllowedBackendSources(sources)
	set := func(key, value string) {
		if cleaned == nil {
			cleaned = map[string]string{}
		}
		cleaned[key] = value
	}
	for key, value := range sources {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		switch key {
		case legacyDefaultLevelSource, legacyNormalModelSource, legacyComplexModelSource:
			set(key, trimmed)
		case legacyEnabledWithNoBackendsSource:
			if trimmed == "true" {
				set(key, trimmed)
			}
		default:
			if strings.HasPrefix(key, legacyStageInheritSourcePrefix) {
				stage := strings.TrimSpace(strings.TrimPrefix(key, legacyStageInheritSourcePrefix))
				if validModelSelectionStage(stage) {
					set(legacyStageInheritSourcePrefix+stage, trimmed)
				}
				continue
			}
			if strings.HasPrefix(key, legacyStageLevelSourcePrefix) {
				stage := strings.TrimSpace(strings.TrimPrefix(key, legacyStageLevelSourcePrefix))
				if validModelSelectionStage(stage) {
					set(legacyStageLevelSourcePrefix+stage, trimmed)
				}
				continue
			}
			if strings.HasPrefix(key, legacyStageModelAliasSourcePrefix) {
				stage := strings.TrimSpace(strings.TrimPrefix(key, legacyStageModelAliasSourcePrefix))
				if validModelSelectionStage(stage) && isLegacyModelAlias(trimmed) {
					set(legacyStageModelAliasSourcePrefix+stage, trimmed)
				}
				continue
			}
			if strings.HasPrefix(key, legacyStageModelSourcePrefix) {
				stage := strings.TrimSpace(strings.TrimPrefix(key, legacyStageModelSourcePrefix))
				if validModelSelectionStage(stage) {
					set(legacyStageModelSourcePrefix+stage, trimmed)
				}
				continue
			}
			if strings.HasPrefix(key, legacyStageEffortSourcePrefix) {
				stage := strings.TrimSpace(strings.TrimPrefix(key, legacyStageEffortSourcePrefix))
				if validModelSelectionStage(stage) {
					set(legacyStageEffortSourcePrefix+stage, trimmed)
				}
				continue
			}
			if !strings.HasPrefix(key, legacyLevelSourcePrefix) {
				continue
			}
			rest := strings.TrimPrefix(key, legacyLevelSourcePrefix)
			switch {
			case strings.HasSuffix(rest, ".model"):
				if name := strings.TrimSpace(strings.TrimSuffix(rest, ".model")); name != "" {
					set(legacyLevelSourcePrefix+name+".model", trimmed)
				}
			case strings.HasSuffix(rest, ".effort"):
				if name := strings.TrimSpace(strings.TrimSuffix(rest, ".effort")); name != "" {
					set(legacyLevelSourcePrefix+name+".effort", trimmed)
				}
			}
		}
	}
	return cleaned
}

func recoveredLegacyLevelsFromSources(sources map[string]string) map[string]legacyModelSelectionDefaults {
	if len(sources) == 0 {
		return nil
	}
	var levels map[string]legacyModelSelectionDefaults
	for key, value := range sources {
		if !strings.HasPrefix(key, legacyLevelSourcePrefix) {
			continue
		}
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		rest := strings.TrimPrefix(key, legacyLevelSourcePrefix)
		switch {
		case strings.HasSuffix(rest, ".model"):
			name := strings.TrimSpace(strings.TrimSuffix(rest, ".model"))
			if name == "" {
				continue
			}
			if levels == nil {
				levels = map[string]legacyModelSelectionDefaults{}
			}
			def := levels[name]
			def.Model = new(trimmed)
			levels[name] = def
		case strings.HasSuffix(rest, ".effort"):
			name := strings.TrimSpace(strings.TrimSuffix(rest, ".effort"))
			if name == "" {
				continue
			}
			if levels == nil {
				levels = map[string]legacyModelSelectionDefaults{}
			}
			def := levels[name]
			def.Effort = new(trimmed)
			levels[name] = def
		}
	}
	return levels
}

func PublicModelSelectionSources(sources map[string]string) map[string]string {
	return storedAllowedBackendSources(sources)
}

func PreserveLegacyModelSelectionSources(target *ModelSelection, previous ModelSelection, previousRaw, defaultsRaw []byte) error {
	if target == nil || len(bytes.TrimSpace(previousRaw)) == 0 {
		return nil
	}
	raw, err := decodeLegacyModelSelection(previousRaw)
	if err != nil {
		return err
	}
	set := func(key, value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if target.Sources == nil {
			target.Sources = map[string]string{}
		}
		target.Sources[key] = value
	}
	reviewCleared := func(stageName string) bool {
		if stageName != "review" {
			return false
		}
		targetSt, hasTarget := target.Stages[stageName]
		return hasTarget &&
			selectionString(targetSt.Backend) == "" &&
			selectionString(targetSt.Model) == "" &&
			selectionString(targetSt.Effort) == ""
	}
	if raw.FormatVersion == storedModelSelectionFormatVersion {
		recovered := storedRecoverySources(raw.Sources)
		keepEnabledWithNoBackends := recovered[legacyEnabledWithNoBackendsSource] == "true" && !target.Active()
		if keepEnabledWithNoBackends {
			target.Enabled = new(false)
			set(legacyEnabledWithNoBackendsSource, "true")
		}
		for key, value := range recovered {
			if strings.HasPrefix(key, legacyStageModelSourcePrefix) {
				if !keepEnabledWithNoBackends {
					continue
				}
				stageName := strings.TrimSpace(strings.TrimPrefix(key, legacyStageModelSourcePrefix))
				prevModel := selectionString(raw.Stages[stageName].Model)
				if prevModel == "" {
					prevModel = selectionString(previous.Stages[stageName].Model)
				}
				if targetSt, ok := target.Stages[stageName]; !ok || targetSt.Model == nil || selectionString(targetSt.Model) == prevModel {
					set(key, value)
				}
				continue
			}
			if strings.HasPrefix(key, legacyStageEffortSourcePrefix) {
				if !keepEnabledWithNoBackends {
					continue
				}
				stageName := strings.TrimSpace(strings.TrimPrefix(key, legacyStageEffortSourcePrefix))
				prevEffort := selectionString(raw.Stages[stageName].Effort)
				if prevEffort == "" {
					prevEffort = selectionString(previous.Stages[stageName].Effort)
				}
				if targetSt, ok := target.Stages[stageName]; !ok || targetSt.Effort == nil || selectionString(targetSt.Effort) == prevEffort {
					set(key, value)
				}
				continue
			}
			if strings.HasPrefix(key, legacyStageModelAliasSourcePrefix) {
				stageName := strings.TrimSpace(strings.TrimPrefix(key, legacyStageModelAliasSourcePrefix))
				if targetSt, ok := target.Stages[stageName]; !ok || targetSt.Model == nil || selectionString(targetSt.Model) == selectionString(raw.Stages[stageName].Model) {
					set(key, value)
				}
				continue
			}
			if strings.HasPrefix(key, legacyStageInheritSourcePrefix) {
				stageName := strings.TrimSpace(strings.TrimPrefix(key, legacyStageInheritSourcePrefix))
				targetSt, hasTarget := target.Stages[stageName]
				rawSt := raw.Stages[stageName]
				var kept []string
				for part := range strings.SplitSeq(value, ",") {
					switch strings.TrimSpace(part) {
					case "model":
						if !hasTarget || targetSt.Model == nil || selectionString(targetSt.Model) == selectionString(rawSt.Model) {
							kept = append(kept, "model")
						}
					case "effort":
						if !hasTarget || targetSt.Effort == nil || selectionString(targetSt.Effort) == selectionString(rawSt.Effort) {
							kept = append(kept, "effort")
						}
					}
				}
				if len(kept) > 0 {
					set(key, strings.Join(kept, ","))
				}
				continue
			}
			if strings.HasPrefix(key, legacyStageLevelSourcePrefix) {
				stageName := strings.TrimSpace(strings.TrimPrefix(key, legacyStageLevelSourcePrefix))
				if !reviewCleared(stageName) {
					set(key, value)
				}
				continue
			}
			if key == legacyDefaultLevelSource || key == legacyNormalModelSource || key == legacyComplexModelSource ||
				strings.HasPrefix(key, legacyLevelSourcePrefix) {
				set(key, value)
			}
		}
		return nil
	}
	var base legacyModelSelection
	if len(bytes.TrimSpace(defaultsRaw)) > 0 {
		base, err = decodeLegacyModelSelection(defaultsRaw)
		if err != nil {
			return err
		}
	}
	merged := mergeLegacyModelSelection(base, raw)
	recoverEnabledWithNoBackends := merged.Enabled != nil && *merged.Enabled &&
		merged.BackendKinds != nil && len(*merged.BackendKinds) == 0 &&
		!previous.Active() && !target.Active()
	if recoverEnabledWithNoBackends {
		target.Enabled = new(false)
		set(legacyEnabledWithNoBackendsSource, "true")
	}
	hasLegacyStageAlias := false
	hasLegacyStageLevel := false
	for _, st := range merged.Stages {
		if !st.literalModel && isLegacyModelAlias(selectionString(st.Model)) {
			hasLegacyStageAlias = true
		}
		if selectionString(st.Level) != "" {
			hasLegacyStageLevel = true
		}
	}
	hasLegacyLadder := selectionString(merged.Preset) == "sol_first" || merged.NormalModel != nil || merged.ComplexModel != nil || merged.DefaultLevel != nil || len(merged.Levels) > 0 || hasLegacyStageAlias || hasLegacyStageLevel
	if !hasLegacyLadder && !recoverEnabledWithNoBackends {
		return nil
	}
	presetSolFirst := selectionString(merged.Preset) == "sol_first"
	normalModel := selectionString(merged.NormalModel)
	if normalModel == "" && presetSolFirst {
		normalModel = "gpt-5.6-sol"
	}
	complexModel := selectionString(merged.ComplexModel)
	if complexModel == "" && presetSolFirst {
		complexModel = "gpt-6-astra"
	}
	if merged.NormalModel != nil || presetSolFirst || normalModel != "" {
		set(legacyNormalModelSource, normalModel)
	}
	if merged.ComplexModel != nil || presetSolFirst || complexModel != "" {
		set(legacyComplexModelSource, complexModel)
	}
	if merged.DefaultLevel != nil || presetSolFirst {
		defaultLevel := selectionString(merged.DefaultLevel)
		if defaultLevel == "" && presetSolFirst {
			defaultLevel = "normal"
		}
		set(legacyDefaultLevelSource, defaultLevel)
	}
	for name, def := range merged.Levels {
		trimmedName := strings.TrimSpace(name)
		if trimmedName == "" {
			continue
		}
		set(legacyLevelSourcePrefix+trimmedName+".model", selectionString(def.Model))
		set(legacyLevelSourcePrefix+trimmedName+".effort", selectionString(def.Effort))
	}
	resolveAlias := func(alias string) string {
		switch alias {
		case "normal":
			if normalModel != "" {
				return normalModel
			}
		case "complex":
			if complexModel != "" {
				return complexModel
			}
		}
		return alias
	}
	flattenedPrev := flattenLegacyModelSelection(merged, nil)
	if recoverEnabledWithNoBackends {
		flattenedPrev = previous
	}
	for _, stageName := range []string{"plan", "code", "rework", "review", "merge", "validator", "routine", "security_audit"} {
		st := merged.Stages[stageName]
		stModel := selectionString(st.Model)
		stEffort := selectionString(st.Effort)
		stLevel := selectionString(st.Level)
		prevStage := flattenedPrev.Stages[stageName]
		prevModel := selectionString(prevStage.Model)
		prevEffort := selectionString(prevStage.Effort)
		targetSt, hasTarget := target.Stages[stageName]
		modelUnchanged := !hasTarget || targetSt.Model == nil || selectionString(targetSt.Model) == prevModel
		effortUnchanged := !hasTarget || targetSt.Effort == nil || selectionString(targetSt.Effort) == prevEffort
		var inherited []string
		if stModel == "" {
			if modelUnchanged {
				inherited = append(inherited, "model")
			}
		} else if !st.literalModel && isLegacyModelAlias(stModel) {
			resolved := resolveAlias(stModel)
			if modelUnchanged || selectionString(targetSt.Model) == resolved {
				set(legacyStageModelAliasSourcePrefix+stageName, stModel)
			}
		} else if recoverEnabledWithNoBackends && modelUnchanged {
			set(legacyStageModelSourcePrefix+stageName, stModel)
		}
		if stEffort == "" {
			if effortUnchanged {
				inherited = append(inherited, "effort")
			}
		} else if recoverEnabledWithNoBackends && effortUnchanged {
			set(legacyStageEffortSourcePrefix+stageName, stEffort)
		}
		if len(inherited) > 0 {
			set(legacyStageInheritSourcePrefix+stageName, strings.Join(inherited, ","))
		}
		if stLevel != "" && !reviewCleared(stageName) {
			set(legacyStageLevelSourcePrefix+stageName, stLevel)
		}
	}
	return nil
}

func MarshalStoredModelSelection(p ModelSelection) ([]byte, error) {
	p.Sources = storedRecoverySources(p.Sources)
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	fields := make(map[string]json.RawMessage)
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	fields["format_version"] = json.RawMessage(`2`)
	return json.Marshal(fields)
}

func decodeLegacyModelSelection(data []byte) (legacyModelSelection, error) {
	var raw legacyModelSelection
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return legacyModelSelection{}, err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return legacyModelSelection{}, errors.New("unexpected trailing JSON data in model_selection")
		}
		return legacyModelSelection{}, err
	}
	if raw.FormatVersion != 0 {
		if raw.FormatVersion != storedModelSelectionFormatVersion {
			return legacyModelSelection{}, fmt.Errorf("unsupported stored model_selection format_version %d", raw.FormatVersion)
		}
		if raw.hasLegacyFields() {
			return legacyModelSelection{}, fmt.Errorf("stored model_selection format_version %d must not contain legacy fields", raw.FormatVersion)
		}
		for name, st := range raw.Stages {
			if st.Model != nil {
				st.literalModel = true
				raw.Stages[name] = st
			}
		}
	}
	return raw, nil
}

func UnmarshalStoredModelSelection(data []byte) (ModelSelection, error) {
	return UnmarshalStoredModelSelectionWithBases(data)
}

func UnmarshalStoredModelSelectionWithBase(data, baseData []byte) (ModelSelection, error) {
	return UnmarshalStoredModelSelectionWithBases(data, baseData)
}

func UnmarshalStoredModelSelectionWithBases(data []byte, baseData ...[]byte) (ModelSelection, error) {
	raw, err := decodeLegacyModelSelection(data)
	if err != nil {
		return ModelSelection{}, err
	}
	var base *legacyModelSelection
	for _, item := range baseData {
		if len(bytes.TrimSpace(item)) == 0 {
			continue
		}
		decodedBase, err := decodeLegacyModelSelection(item)
		if err != nil {
			return ModelSelection{}, err
		}
		if base == nil {
			base = &decodedBase
		} else {
			merged := mergeLegacyModelSelection(*base, decodedBase)
			base = &merged
		}
	}
	if raw.FormatVersion != 0 {
		if (raw.Enabled == nil || *raw.Enabled) && base != nil && base.BackendKinds != nil && len(*base.BackendKinds) == 0 && base.Enabled != nil && *base.Enabled {
			for _, st := range mergeLegacyStages(base.Stages, raw.Stages) {
				if selectionString(st.Backend) != "" {
					return flattenLegacyModelSelection(raw, base), nil
				}
			}
		}
		return raw.toCurrentModelSelection(), nil
	}
	return flattenLegacyModelSelection(raw, base), nil
}

func mergeLegacyStages(base, overlay map[string]legacyModelSelectionStage) map[string]legacyModelSelectionStage {
	if overlay == nil {
		return maps.Clone(base)
	}
	if len(overlay) == 0 {
		return map[string]legacyModelSelectionStage{}
	}
	merged := maps.Clone(base)
	if merged == nil {
		merged = make(map[string]legacyModelSelectionStage, len(overlay))
	}
	for name, value := range overlay {
		stage := merged[name]
		if value.Backend != nil {
			stage.Backend = value.Backend
		}
		if value.Model != nil {
			stage.Model = value.Model
			stage.literalModel = value.literalModel
		}
		if value.Effort != nil {
			stage.Effort = value.Effort
		}
		if value.Level != nil {
			stage.Level = value.Level
		}
		if value.IssueComplexity != nil {
			stage.IssueComplexity = value.IssueComplexity
		}
		merged[name] = stage
	}
	return merged
}

func mergeLegacyModelSelection(base, overlay legacyModelSelection) legacyModelSelection {
	merged := base
	if overlay.Enabled != nil {
		merged.Enabled = overlay.Enabled
	}
	if overlay.Preset != nil {
		merged.Preset = overlay.Preset
	}
	if overlay.NormalModel != nil {
		merged.NormalModel = overlay.NormalModel
	}
	if overlay.ComplexModel != nil {
		merged.ComplexModel = overlay.ComplexModel
	}
	if overlay.BackendKinds != nil {
		merged.BackendKinds = overlay.BackendKinds
		merged.Sources = nil
	}
	if overlay.DefaultLevel != nil {
		merged.DefaultLevel = overlay.DefaultLevel
	}
	if overlay.Levels != nil {
		if len(overlay.Levels) == 0 {
			merged.Levels = map[string]legacyModelSelectionDefaults{}
		} else {
			levels := maps.Clone(base.Levels)
			if levels == nil {
				levels = make(map[string]legacyModelSelectionDefaults, len(overlay.Levels))
			}
			for name, value := range overlay.Levels {
				def := levels[name]
				if value.Model != nil {
					def.Model = value.Model
				}
				if value.Effort != nil {
					def.Effort = value.Effort
				}
				levels[name] = def
			}
			merged.Levels = levels
		}
	}
	merged.Stages = mergeLegacyStages(base.Stages, overlay.Stages)
	if overlay.FormatVersion == storedModelSelectionFormatVersion {
		merged.Sources = storedAllowedBackendSources(overlay.Sources)
		if overlay.Sources[legacyEnabledWithNoBackendsSource] == "true" {
			merged.Enabled = new(true)
			merged.BackendKinds = new([]string{})
		} else if allowed := NormalizeAllowedBackends(overlay.Sources["allowed_backends"]); allowed != "" {
			kinds := strings.Split(allowed, ",")
			merged.BackendKinds = &kinds
		} else {
			merged.BackendKinds = nil
		}
		if st, ok := overlay.Stages["code"]; ok {
			if candidate := selectionString(st.Model); candidate != "" {
				merged.NormalModel = new(candidate)
			}
		}
		if st, ok := overlay.Stages["plan"]; ok {
			if candidate := selectionString(st.Model); candidate != "" {
				merged.ComplexModel = new(candidate)
			}
		}
		if v := strings.TrimSpace(overlay.Sources[legacyNormalModelSource]); v != "" {
			merged.NormalModel = new(v)
		}
		if v := strings.TrimSpace(overlay.Sources[legacyComplexModelSource]); v != "" {
			merged.ComplexModel = new(v)
		}
		if v := strings.TrimSpace(overlay.Sources[legacyDefaultLevelSource]); v != "" {
			merged.DefaultLevel = new(v)
		}
		if recoveredLevels := recoveredLegacyLevelsFromSources(overlay.Sources); len(recoveredLevels) > 0 {
			levels := maps.Clone(merged.Levels)
			if levels == nil {
				levels = make(map[string]legacyModelSelectionDefaults, len(recoveredLevels))
			}
			for name, def := range recoveredLevels {
				levels[name] = def
			}
			merged.Levels = levels
		}
		for key, value := range overlay.Sources {
			if !strings.HasPrefix(key, legacyStageInheritSourcePrefix) {
				continue
			}
			stageName := strings.TrimSpace(strings.TrimPrefix(key, legacyStageInheritSourcePrefix))
			if !validModelSelectionStage(stageName) {
				continue
			}
			st, ok := merged.Stages[stageName]
			if !ok {
				continue
			}
			for part := range strings.SplitSeq(value, ",") {
				switch strings.TrimSpace(part) {
				case "model":
					st.Model = nil
				case "effort":
					st.Effort = nil
				}
			}
			merged.Stages[stageName] = st
		}
		for key, value := range overlay.Sources {
			if !strings.HasPrefix(key, legacyStageLevelSourcePrefix) {
				continue
			}
			stageName := strings.TrimSpace(strings.TrimPrefix(key, legacyStageLevelSourcePrefix))
			levelName := strings.TrimSpace(value)
			if !validModelSelectionStage(stageName) || levelName == "" {
				continue
			}
			if merged.Stages == nil {
				merged.Stages = map[string]legacyModelSelectionStage{}
			}
			st := merged.Stages[stageName]
			st.Level = &levelName
			merged.Stages[stageName] = st
		}
		for key, value := range overlay.Sources {
			if !strings.HasPrefix(key, legacyStageModelAliasSourcePrefix) {
				continue
			}
			stageName := strings.TrimSpace(strings.TrimPrefix(key, legacyStageModelAliasSourcePrefix))
			if !validModelSelectionStage(stageName) || !isLegacyModelAlias(value) {
				continue
			}
			st, ok := merged.Stages[stageName]
			if !ok {
				continue
			}
			alias := strings.TrimSpace(value)
			st.Model = &alias
			st.literalModel = false
			merged.Stages[stageName] = st
		}
		if overlay.Sources[legacyEnabledWithNoBackendsSource] == "true" {
			for key, value := range overlay.Sources {
				if !strings.HasPrefix(key, legacyStageModelSourcePrefix) {
					continue
				}
				stageName := strings.TrimSpace(strings.TrimPrefix(key, legacyStageModelSourcePrefix))
				modelName := strings.TrimSpace(value)
				if !validModelSelectionStage(stageName) || modelName == "" {
					continue
				}
				if merged.Stages == nil {
					merged.Stages = map[string]legacyModelSelectionStage{}
				}
				st := merged.Stages[stageName]
				st.Model = &modelName
				st.literalModel = true
				merged.Stages[stageName] = st
			}
			for key, value := range overlay.Sources {
				if !strings.HasPrefix(key, legacyStageEffortSourcePrefix) {
					continue
				}
				stageName := strings.TrimSpace(strings.TrimPrefix(key, legacyStageEffortSourcePrefix))
				effortName := strings.TrimSpace(value)
				if !validModelSelectionStage(stageName) || effortName == "" {
					continue
				}
				if merged.Stages == nil {
					merged.Stages = map[string]legacyModelSelectionStage{}
				}
				st := merged.Stages[stageName]
				st.Effort = &effortName
				merged.Stages[stageName] = st
			}
		}
	}
	return merged
}

func flattenLegacyModelSelection(raw legacyModelSelection, base *legacyModelSelection) ModelSelection {
	p := ModelSelection{
		Enabled: raw.Enabled,
		Sources: maps.Clone(raw.Sources),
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
			if candidate := selectionString(st.Model); candidate != "" && (st.literalModel || (candidate != "normal" && candidate != "complex")) {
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
			if candidate := selectionString(st.Model); candidate != "" && (st.literalModel || (candidate != "normal" && candidate != "complex")) {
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
	rawClearedBackendKinds := raw.BackendKinds != nil && len(*raw.BackendKinds) == 0
	baseClearedBackendKinds := base != nil && base.BackendKinds != nil && len(*base.BackendKinds) == 0
	rawRestoredBackendKinds := baseClearedBackendKinds && raw.BackendKinds != nil && len(*raw.BackendKinds) > 0
	effectiveClearedBackendKinds := rawClearedBackendKinds || (baseClearedBackendKinds && raw.BackendKinds == nil)
	if rawRestoredBackendKinds {
		if p.Enabled == nil && base.Enabled != nil && *base.Enabled {
			p.Enabled = new(true)
		}
		rawHasLegacyLadder = true
	}

	var effectiveBackendKinds []string
	if raw.BackendKinds != nil {
		effectiveBackendKinds = *raw.BackendKinds
	} else if base != nil && base.BackendKinds != nil {
		effectiveBackendKinds = *base.BackendKinds
	} else if presetSolFirst {
		effectiveBackendKinds = []string{AgentBackendCodex}
	}
	if !effectiveClearedBackendKinds && len(effectiveBackendKinds) > 0 {
		allowed := make([]string, 0, len(effectiveBackendKinds))
		for _, kind := range effectiveBackendKinds {
			if trimmed := strings.TrimSpace(kind); trimmed != "" && !slices.Contains(allowed, trimmed) {
				allowed = append(allowed, trimmed)
			}
		}
		if len(allowed) > 0 {
			if p.Sources == nil {
				p.Sources = map[string]string{}
			}
			p.Sources["allowed_backends"] = strings.Join(allowed, ",")
		}
	} else if !effectiveClearedBackendKinds && raw.BackendKinds == nil && base != nil {
		for key, value := range storedAllowedBackendSources(base.Sources) {
			if p.Sources == nil {
				p.Sources = map[string]string{}
			}
			if _, exists := p.Sources[key]; !exists {
				p.Sources[key] = value
			}
		}
	}

	flattenStage := func(name string, st legacyModelSelectionStage) ModelSelectionStage {
		stage := ModelSelectionStage{
			Backend: st.Backend,
			Effort:  st.Effort,
		}
		var baseStage legacyModelSelectionStage
		if base != nil {
			baseStage = base.Stages[name]
		}
		baseHasModel := selectionString(baseStage.Model) != ""
		baseHasEffort := selectionString(baseStage.Effort) != ""
		explicitLevel := selectionString(st.Level)
		explicitLevelEmpty := st.Level != nil && explicitLevel == ""
		explicitModelEmpty := st.Model != nil && selectionString(st.Model) == ""
		explicitEffortEmpty := st.Effort != nil && selectionString(st.Effort) == ""
		effectiveReviewBackend := selectionString(st.Backend)
		if st.Backend == nil {
			effectiveReviewBackend = selectionString(baseStage.Backend)
		}
		effectiveReviewLevel := explicitLevel
		if st.Level == nil {
			effectiveReviewLevel = selectionString(baseStage.Level)
		}
		baseReviewConfigured := name == "review" && (selectionString(baseStage.Backend) != "" || selectionString(baseStage.Level) != "")
		reviewConfigured := name != "review" || effectiveReviewBackend != "" || effectiveReviewLevel != ""
		reviewActivatedBackend := name == "review" && selectionString(st.Backend) != "" && selectionString(baseStage.Backend) == "" && !baseHasModel
		reviewDeactivated := name == "review" && baseReviewConfigured && !reviewConfigured && !baseHasModel
		inheritLevelDefaults := base == nil || explicitLevel != "" || explicitLevelEmpty || rawHasLegacyLadder || effectiveClearedBackendKinds
		lvl := explicitLevel
		if lvl == "" && (inheritLevelDefaults || explicitModelEmpty || explicitEffortEmpty || reviewActivatedBackend) {
			if !explicitLevelEmpty {
				lvl = selectionString(baseStage.Level)
			}
			if lvl == "" {
				lvl = defaultLevel
			}
		}
		var lvlModel, lvlEffort string
		if lvl != "" {
			lvlModel, lvlEffort = levelDef(lvl)
		}
		if st.Model != nil && !explicitModelEmpty {
			if st.literalModel {
				stage.Model = st.Model
			} else {
				resolved := resolveAlias(*st.Model)
				stage.Model = &resolved
			}
		} else {
			if explicitModelEmpty || reviewDeactivated {
				stage.Model = new("")
			}
			if (explicitModelEmpty || reviewActivatedBackend || (inheritLevelDefaults && !baseHasModel)) && reviewConfigured && lvlModel != "" {
				stage.Model = new(lvlModel)
			}
		}
		if explicitEffortEmpty {
			if lvlEffort != "" {
				stage.Effort = new(lvlEffort)
			}
		} else if stage.Effort == nil && inheritLevelDefaults && !baseHasEffort && lvlEffort != "" {
			stage.Effort = new(lvlEffort)
		}
		return stage
	}

	if effectiveClearedBackendKinds {
		var effectiveStages map[string]legacyModelSelectionStage
		if base != nil {
			effectiveStages = mergeLegacyStages(base.Stages, raw.Stages)
		} else {
			effectiveStages = raw.Stages
		}
		stages := map[string]ModelSelectionStage{}
		hasExplicitBackendStage := false
		for name, st := range effectiveStages {
			if selectionString(st.Backend) != "" {
				hasExplicitBackendStage = true
				stages[name] = flattenStage(name, st)
			}
		}
		if !hasExplicitBackendStage {
			p.Enabled = new(false)
			return p
		}
		if raw.FormatVersion != 0 {
			for name, st := range raw.Stages {
				if _, kept := stages[name]; kept {
					continue
				}
				if selectionString(st.Model) == "" && selectionString(st.Effort) == "" {
					continue
				}
				stage := ModelSelectionStage{
					Backend: st.Backend,
					Model:   st.Model,
					Effort:  st.Effort,
				}
				if stage.Model == nil {
					stage.Model = new("")
				}
				if stage.Effort == nil {
					stage.Effort = new("")
				}
				stages[name] = stage
			}
		}
		if p.Enabled == nil && base != nil && base.Enabled != nil && *base.Enabled {
			p.Enabled = new(true)
		}
		if base != nil {
			clearStage := func(name string, baseStage legacyModelSelectionStage) {
				if _, kept := stages[name]; kept {
					return
				}
				cleared := ModelSelectionStage{
					Model:  new(""),
					Effort: new(""),
				}
				if selectionString(baseStage.Backend) != "" {
					cleared.Backend = new("")
				}
				stages[name] = cleared
			}
			for name, baseStage := range base.Stages {
				clearStage(name, baseStage)
			}
			for _, name := range []string{"plan", "code", "rework", "review", "merge", "validator", "routine", "security_audit"} {
				clearStage(name, base.Stages[name])
			}
		}
		p.Stages = stages
		return p
	}

	if raw.Stages != nil && len(raw.Stages) == 0 {
		lvlModel, lvlEffort := levelDef(defaultLevel)
		if lvlModel == "" {
			lvlModel = normalModel
		}
		stages := map[string]ModelSelectionStage{}
		for _, name := range []string{"plan", "code", "rework", "merge", "validator", "routine", "security_audit"} {
			var st ModelSelectionStage
			if base != nil {
				if baseStage, ok := base.Stages[name]; ok && selectionString(baseStage.Backend) != "" {
					st.Backend = new("")
				}
			}
			if lvlModel != "" {
				st.Model = new(lvlModel)
			}
			if lvlEffort != "" {
				st.Effort = new(lvlEffort)
			}
			if st.Backend != nil || st.Model != nil || st.Effort != nil {
				stages[name] = st
			}
		}
		var reviewStage ModelSelectionStage
		if base != nil {
			if baseStage, ok := base.Stages["review"]; ok {
				if selectionString(baseStage.Backend) != "" {
					reviewStage.Backend = new("")
					reviewStage.Model = new("")
				}
				if selectionString(baseStage.Model) != "" || selectionString(baseStage.Level) != "" {
					reviewStage.Model = new("")
				}
			}
		}
		if lvlEffort != "" {
			reviewStage.Effort = new(lvlEffort)
		}
		if reviewStage.Backend != nil || reviewStage.Model != nil || reviewStage.Effort != nil {
			stages["review"] = reviewStage
		}
		p.Stages = stages
		return p
	}

	if rawHasLegacyLadder {
		if base != nil && len(base.Stages) > 0 {
			effectiveStages := mergeLegacyStages(base.Stages, raw.Stages)
			p.Stages = make(map[string]ModelSelectionStage, len(effectiveStages))
			for name, st := range effectiveStages {
				p.Stages[name] = flattenStage(name, st)
			}
			return p
		}
		stages := map[string]ModelSelectionStage{}
		lvlModel, lvlEffort := levelDef(defaultLevel)
		if lvlModel == "" {
			lvlModel = normalModel
		}
		for _, name := range []string{"plan", "code", "rework", "merge", "validator", "routine", "security_audit"} {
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
		if lvlEffort != "" {
			stages["review"] = ModelSelectionStage{Effort: new(lvlEffort)}
		}
		for name, st := range raw.Stages {
			stages[name] = flattenStage(name, st)
		}
		if len(stages) > 0 {
			p.Stages = stages
		}
		return p
	}

	if raw.Stages != nil {
		p.Stages = make(map[string]ModelSelectionStage, len(raw.Stages))
		for name, st := range raw.Stages {
			p.Stages[name] = flattenStage(name, st)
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

func (p ModelSelection) StageAllowedBackends(stage string) string {
	name := strings.TrimSpace(stage)
	if validModelSelectionStage(name) {
		if allowed := NormalizeAllowedBackends(p.Sources[StageAllowedBackendsKey(name)]); allowed != "" {
			return allowed
		}
	}
	return NormalizeAllowedBackends(p.Sources["allowed_backends"])
}

func (p ModelSelection) AppliesToStageBackendKind(stage, backendKind string) bool {
	allowed := p.StageAllowedBackends(stage)
	if allowed == "" {
		return true
	}
	kind := strings.TrimSpace(backendKind)
	for candidate := range strings.SplitSeq(allowed, ",") {
		if strings.TrimSpace(candidate) == kind {
			return true
		}
	}
	return false
}

func (p ModelSelection) AppliesToBackendKind(backendKind string) bool {
	allowed := strings.TrimSpace(p.Sources["allowed_backends"])
	if allowed == "" {
		return true
	}
	kind := strings.TrimSpace(backendKind)
	for candidate := range strings.SplitSeq(allowed, ",") {
		if strings.TrimSpace(candidate) == kind {
			return true
		}
	}
	return false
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
	vPolicyAllowed := NormalizeAllowedBackends(v.Sources["allowed_backends"])
	if vPolicyAllowed != "" {
		maps.DeleteFunc(p.Sources, func(key, _ string) bool {
			return strings.HasPrefix(key, "stages.") && strings.HasSuffix(key, ".allowed_backends")
		})
		p.Sources["allowed_backends"] = vPolicyAllowed
	}
	if v.Stages != nil {
		if vPolicyAllowed == "" {
			if prevAllowed := NormalizeAllowedBackends(p.Sources["allowed_backends"]); prevAllowed != "" {
				for name := range p.Stages {
					if _, overridden := v.Stages[name]; !overridden && validModelSelectionStage(name) {
						key := StageAllowedBackendsKey(name)
						if NormalizeAllowedBackends(p.Sources[key]) == "" {
							p.Sources[key] = prevAllowed
						}
					}
				}
				delete(p.Sources, "allowed_backends")
			}
		}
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
			if vPolicyAllowed == "" && validModelSelectionStage(name) {
				delete(p.Sources, StageAllowedBackendsKey(name))
			}
		}
	}
	for key, value := range storedAllowedBackendSources(v.Sources) {
		if key == "allowed_backends" {
			continue
		}
		p.Sources[key] = value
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

func ValidModelSelectionBackend(value string) bool {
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
	return p.validate(nil, nil)
}

func (p ModelSelection) ValidateWithBackends(backends []AgentBackend) []string {
	return p.validate(backends, nil)
}

func (p ModelSelection) ValidatePreservingStageBackends(previous ...ModelSelection) []string {
	var preserved map[string]map[string]struct{}
	for _, prev := range previous {
		for name, stage := range prev.Stages {
			backend := selectionString(stage.Backend)
			if backend == "" || ValidModelSelectionBackend(backend) {
				continue
			}
			if preserved == nil {
				preserved = map[string]map[string]struct{}{}
			}
			allowed := preserved[name]
			if allowed == nil {
				allowed = map[string]struct{}{}
				preserved[name] = allowed
			}
			allowed[backend] = struct{}{}
		}
	}
	return p.validate(nil, preserved)
}

func (p ModelSelection) validate(backends []AgentBackend, preservedStageBackends map[string]map[string]struct{}) []string {
	var problems []string
	add := func(field, reason string) { problems = append(problems, "agents.model_selection."+field+" "+reason) }
	configuredIDs := make(map[string]struct{}, len(backends))
	for _, backend := range backends {
		if backend.Disabled {
			continue
		}
		if id := strings.TrimSpace(backend.ID); id != "" {
			configuredIDs[id] = struct{}{}
		}
	}
	if p.Active() && len(p.Stages) == 0 {
		add("stages", "is required when enabled")
	}
	for name, stage := range p.Stages {
		if !validModelSelectionStage(name) {
			add("stages."+name, "is not a supported stage")
		}
		if backend := selectionString(stage.Backend); backend != "" && !ValidModelSelectionBackend(backend) {
			_, ok := configuredIDs[backend]
			if !ok {
				_, ok = preservedStageBackends[name][backend]
			}
			if !ok {
				if len(configuredIDs) > 0 {
					add("stages."+name+".backend", "must be one of codex, claude_code, antigravity, opencode, pi_agent or a configured backend id")
				} else {
					add("stages."+name+".backend", "must be one of codex, claude_code, antigravity, opencode, pi_agent")
				}
			}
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
