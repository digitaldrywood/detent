package config

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	maxRequirementToolNameLen = 128
	maxRequirementVersionLen  = 64
	maxRequirementInstallLen  = 2000
)

type Requirements struct {
	OS    []string          `yaml:"os,omitempty" json:"os,omitempty"`
	Arch  []string          `yaml:"arch,omitempty" json:"arch,omitempty"`
	Tools []ToolRequirement `yaml:"tools,omitempty" json:"tools,omitempty"`
}

type ToolRequirement struct {
	Name       string      `yaml:"name" json:"name"`
	MinVersion string      `yaml:"min_version,omitempty" json:"min_version,omitempty"`
	OS         []string    `yaml:"os,omitempty" json:"os,omitempty"`
	Arch       []string    `yaml:"arch,omitempty" json:"arch,omitempty"`
	Install    ToolInstall `yaml:"install,omitempty" json:"install,omitempty"`
}

type ToolInstall struct {
	Command string            `json:"command,omitempty"`
	ByOS    map[string]string `json:"by_os,omitempty"`
}

func (r Requirements) IsZero() bool {
	return len(r.OS) == 0 && len(r.Arch) == 0 && len(r.Tools) == 0
}

func (r Requirements) Normalized() Requirements {
	out := Requirements{
		OS:   normalizeLowerTrimmedSlice(r.OS),
		Arch: normalizeLowerTrimmedSlice(r.Arch),
	}
	if len(r.Tools) > 0 {
		out.Tools = make([]ToolRequirement, len(r.Tools))
		for i, tool := range r.Tools {
			out.Tools[i] = tool.Normalized()
		}
	}
	return out
}

func (t ToolRequirement) Normalized() ToolRequirement {
	out := ToolRequirement{
		Name:       strings.TrimSpace(t.Name),
		MinVersion: strings.TrimSpace(t.MinVersion),
		OS:         normalizeLowerTrimmedSlice(t.OS),
		Arch:       normalizeLowerTrimmedSlice(t.Arch),
		Install:    t.Install.Normalized(),
	}
	return out
}

func (t ToolInstall) IsZero() bool {
	return strings.TrimSpace(t.Command) == "" && len(t.ByOS) == 0
}

func (t ToolInstall) Normalized() ToolInstall {
	out := ToolInstall{Command: strings.TrimSpace(t.Command)}
	if len(t.ByOS) > 0 {
		out.ByOS = make(map[string]string, len(t.ByOS))
		for key, val := range t.ByOS {
			out.ByOS[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(val)
		}
	}
	return out
}

func (t ToolInstall) ForOS(goos string) string {
	if cmd := strings.TrimSpace(t.Command); cmd != "" {
		return cmd
	}
	key := strings.ToLower(strings.TrimSpace(goos))
	for osKey, cmd := range t.ByOS {
		if strings.ToLower(strings.TrimSpace(osKey)) == key {
			return strings.TrimSpace(cmd)
		}
	}
	return ""
}

func (t *ToolInstall) UnmarshalYAML(value *yaml.Node) error {
	if value == nil || value.Tag == "!!null" {
		*t = ToolInstall{}
		return nil
	}
	switch value.Kind {
	case yaml.ScalarNode:
		if value.Tag != "" && value.Tag != "!!str" {
			return errors.New("install must be a string or a map of OS names to install commands")
		}
		var cmd string
		if err := value.Decode(&cmd); err != nil {
			return err
		}
		*t = ToolInstall{Command: cmd}
		return nil
	case yaml.MappingNode:
		if len(value.Content)%2 != 0 {
			return errors.New("install must be a string or a map of OS names to install commands")
		}
		byOS := make(map[string]string, len(value.Content)/2)
		for i := 0; i < len(value.Content); i += 2 {
			keyNode, valNode := value.Content[i], value.Content[i+1]
			if keyNode.Kind != yaml.ScalarNode || valNode.Kind != yaml.ScalarNode || (valNode.Tag != "" && valNode.Tag != "!!str") {
				return errors.New("install map values must be strings")
			}
			byOS[keyNode.Value] = valNode.Value
		}
		*t = ToolInstall{ByOS: byOS}
		return nil
	default:
		return errors.New("install must be a string or a map of OS names to install commands")
	}
}

func (t ToolInstall) MarshalYAML() (any, error) {
	if t.Command != "" {
		return t.Command, nil
	}
	if len(t.ByOS) > 0 {
		return maps.Clone(t.ByOS), nil
	}
	return "", nil
}

func (r Requirements) Validate(prefix string) []string {
	var problems []string
	validateRequirementOSList(prefix+".os", r.OS, &problems)
	validateRequirementArchList(prefix+".arch", r.Arch, &problems)
	for i, tool := range r.Tools {
		toolPrefix := fmt.Sprintf("%s.tools[%d]", prefix, i)
		name := strings.TrimSpace(tool.Name)
		if name == "" {
			problems = append(problems, toolPrefix+".name is required")
		} else if !IsValidRequirementToolName(name) {
			problems = append(problems, toolPrefix+".name must be a valid executable name without path separators, leading dashes, or whitespace")
		}
		if minVersion := strings.TrimSpace(tool.MinVersion); minVersion != "" && !IsValidRequirementVersion(minVersion) {
			problems = append(problems, toolPrefix+".min_version must be a dotted numeric version such as 1.26 or 20.11.0")
		}
		validateRequirementOSList(toolPrefix+".os", tool.OS, &problems)
		validateRequirementArchList(toolPrefix+".arch", tool.Arch, &problems)
		validateToolInstall(toolPrefix+".install", tool.Install, &problems)
	}
	return problems
}

func IsValidRequirementToolName(name string) bool {
	if len(name) == 0 || len(name) > maxRequirementToolNameLen {
		return false
	}
	if strings.Contains(name, "..") {
		return false
	}
	for i := range len(name) {
		ch := name[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		if i == 0 {
			if !isAlphaNum {
				return false
			}
			continue
		}
		if !isAlphaNum && ch != '.' && ch != '_' && ch != '+' && ch != '-' {
			return false
		}
	}
	return true
}

func IsValidRequirementVersion(version string) bool {
	if len(version) == 0 || len(version) > maxRequirementVersionLen {
		return false
	}
	trimmed := strings.TrimPrefix(version, "v")
	if trimmed == "" {
		return false
	}
	parts := strings.Split(trimmed, ".")
	for _, part := range parts {
		if part == "" {
			return false
		}
		for i := range len(part) {
			if part[i] < '0' || part[i] > '9' {
				return false
			}
		}
	}
	return true
}

func isSupportedRequirementOS(value string) bool {
	switch value {
	case "darwin", "linux", "windows":
		return true
	default:
		return false
	}
}

func isSupportedRequirementArch(value string) bool {
	switch value {
	case "amd64", "arm64":
		return true
	default:
		return false
	}
}

func validateRequirementOSList(field string, values []string, problems *[]string) {
	seen := make(map[string]struct{}, len(values))
	for _, raw := range values {
		normalized := strings.ToLower(strings.TrimSpace(raw))
		if !isSupportedRequirementOS(normalized) {
			*problems = append(*problems, fmt.Sprintf("%s contains unsupported OS %q (allowed: darwin, linux, windows)", field, raw))
			continue
		}
		if _, dup := seen[normalized]; dup {
			*problems = append(*problems, fmt.Sprintf("%s contains duplicate OS %q", field, normalized))
			continue
		}
		seen[normalized] = struct{}{}
	}
}

func validateRequirementArchList(field string, values []string, problems *[]string) {
	seen := make(map[string]struct{}, len(values))
	for _, raw := range values {
		normalized := strings.ToLower(strings.TrimSpace(raw))
		if !isSupportedRequirementArch(normalized) {
			*problems = append(*problems, fmt.Sprintf("%s contains unsupported arch %q (allowed: amd64, arm64)", field, raw))
			continue
		}
		if _, dup := seen[normalized]; dup {
			*problems = append(*problems, fmt.Sprintf("%s contains duplicate arch %q", field, normalized))
			continue
		}
		seen[normalized] = struct{}{}
	}
}

func validateToolInstall(field string, install ToolInstall, problems *[]string) {
	if install.Command != "" && len(install.ByOS) > 0 {
		*problems = append(*problems, field+" must be either a string or an OS map, not both")
		return
	}
	if install.Command != "" {
		if strings.TrimSpace(install.Command) == "" || len(install.Command) > maxRequirementInstallLen || strings.ContainsRune(install.Command, 0) {
			*problems = append(*problems, field+" must be a non-empty bounded install command")
		}
		return
	}
	if len(install.ByOS) == 0 {
		return
	}
	keys := slices.Sorted(maps.Keys(install.ByOS))
	seen := make(map[string]struct{}, len(keys))
	for _, rawKey := range keys {
		normalizedKey := strings.ToLower(strings.TrimSpace(rawKey))
		if !isSupportedRequirementOS(normalizedKey) {
			*problems = append(*problems, fmt.Sprintf("%s contains unsupported OS key %q (allowed: darwin, linux, windows)", field, rawKey))
			continue
		}
		if _, dup := seen[normalizedKey]; dup {
			*problems = append(*problems, fmt.Sprintf("%s contains duplicate OS key %q", field, normalizedKey))
			continue
		}
		seen[normalizedKey] = struct{}{}
		cmd := install.ByOS[rawKey]
		if strings.TrimSpace(cmd) == "" || len(cmd) > maxRequirementInstallLen || strings.ContainsRune(cmd, 0) {
			*problems = append(*problems, fmt.Sprintf("%s.%s must be a non-empty bounded install command", field, normalizedKey))
		}
	}
}

func normalizeLowerTrimmedSlice(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		normalized := strings.ToLower(strings.TrimSpace(value))
		if normalized != "" {
			out = append(out, normalized)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
