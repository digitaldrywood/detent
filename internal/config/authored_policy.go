package config

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/digitaldrywood/detent/internal/policy"
)

const (
	PolicyCanonicalizationVersion       = 2
	NativePolicyCanonicalizationVersion = 3
)

func nativeAuthoredSources(sources ProjectDefinitionSources, version int, compareLocal bool) (ProjectDefinitionSources, error) {
	for _, input := range []struct {
		raw      *[]byte
		markdown bool
		present  *bool
	}{
		{&sources.Workflow, true, nil}, {&sources.Config, false, nil}, {&sources.LocalWorkflow, true, &sources.HasLocalWorkflow}, {&sources.LocalConfig, false, &sources.HasLocalConfig},
	} {
		if len(*input.raw) == 0 {
			if version >= 3 && input.present != nil {
				*input.present = false
			}
			continue
		}
		raw := *input.raw
		var document projectWorkflowDocument
		var err error
		if input.markdown {
			document, err = splitProjectWorkflow(raw)
			if err != nil {
				return sources, err
			}
			raw = document.frontmatter
		}
		var node yaml.Node
		if err := yaml.Unmarshal(raw, &node); err != nil {
			return sources, err
		}
		empty := len(node.Content) == 0
		if len(node.Content) > 0 {
			expanded, err := expandAuthoredAliases(&node, make(map[*yaml.Node]bool))
			if err != nil {
				return sources, err
			}
			node = *expanded
			if input.present != nil {
				clearAuthoredComments(&node)
			}
			root := node.Content[0]
			retainAuthoredKeys(root, "schema", "review", "runners", "workpad", "deliverable", "dependencies", "recovery", "agent", "gate", "plan", "budget", "release", "retro", "operator", "backlog_admission", "tracker", "server", "worker")
			retainAuthoredPath(root, []string{"tracker"}, "kind", "repository", "lanes", "active_states", "observed_states", "terminal_states", "state_map", "priority_map", "dependency_auto_unblock", "blocked_recovery", "blocker_auto_promote")
			retainAuthoredPath(root, []string{"worker"}, "extra_network_domains", "allow_local_binding")
			retainAuthoredPath(root, []string{"server"}, "kanban")
			retainAuthoredPath(root, []string{"server", "kanban"}, "allowed_transitions")
			for _, path := range []string{"deliverable.output_root", "deliverable.review_url", "agent.max_concurrent_agents", "agent.max_concurrent_agents_by_state", "agent.rate_window_pacing", "agent.shutdown"} {
				removeAuthoredPath(root, strings.Split(path, "."))
			}
			normalizeAuthoredInputIdentities(root, compareLocal && input.present != nil)
			empty = emptyAuthoredOverlay(root)
			sortAuthoredMappings(&node)
			raw, err = yaml.Marshal(&node)
			if err != nil {
				return sources, err
			}
		}
		if version >= 3 && input.present != nil && empty && strings.TrimSpace(string(normalizeProjectDefinitionPrompt(document.prompt))) == "" {
			*input.present = false
			*input.raw = []byte{}
			continue
		}
		if input.raw == &sources.LocalWorkflow && empty && strings.TrimSpace(string(document.prompt)) != "" {
			document.hasFrontmatter = false
		}
		prompt := strings.TrimSpace(string(normalizeProjectDefinitionPrompt(document.prompt)))
		if input.raw == &sources.LocalWorkflow && prompt != "" {
			if sources.localDigestOnly {
				if err := validateLocalWorkflowDigest(prompt); err != nil {
					return sources, err
				}
			} else {
				prompt = "sha256:" + policy.Digest([]byte(prompt))
			}
		}
		if input.markdown && document.hasFrontmatter {
			*input.raw = append(append(append([]byte("---\n"), raw...), []byte("---\n")...), []byte(prompt)...)
		} else if input.markdown {
			*input.raw = []byte(prompt)
		} else {
			*input.raw = raw
		}
	}
	sources.localDigestOnly = true
	return sources, nil
}

func clearAuthoredComments(node *yaml.Node) {
	node.HeadComment, node.LineComment, node.FootComment = "", "", ""
	for _, child := range node.Content {
		clearAuthoredComments(child)
	}
}

func validateLocalWorkflowDigest(value string) error {
	digest, ok := strings.CutPrefix(value, "sha256:")
	if !ok || len(digest) != 64 || digest != strings.ToLower(digest) {
		return errors.New("policy_mismatch: invalid local workflow digest")
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return errors.New("policy_mismatch: invalid local workflow digest")
	}
	return nil
}

func emptyAuthoredOverlay(node *yaml.Node) bool {
	if node.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i < len(node.Content); i += 2 {
		if node.Content[i].Value != "schema" && !emptyAuthoredOverlay(node.Content[i+1]) {
			return false
		}
	}
	return true
}

func expandAuthoredAliases(node *yaml.Node, ancestors map[*yaml.Node]bool) (*yaml.Node, error) {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if node == nil || ancestors[node] {
		return nil, errors.New("recursive authored YAML alias")
	}
	ancestors[node] = true
	defer delete(ancestors, node)
	copy := *node
	copy.Anchor, copy.Alias = "", nil
	copy.Content = make([]*yaml.Node, len(node.Content))
	for i, child := range node.Content {
		expanded, err := expandAuthoredAliases(child, ancestors)
		if err != nil {
			return nil, err
		}
		copy.Content[i] = expanded
	}
	return &copy, nil
}

func sortAuthoredMappings(node *yaml.Node) {
	node.Style = 0
	for _, child := range node.Content {
		sortAuthoredMappings(child)
	}
	if node.Kind != yaml.MappingNode {
		return
	}
	type pair struct{ key, value *yaml.Node }
	pairs := make([]pair, 0, len(node.Content)/2)
	for i := 0; i < len(node.Content); i += 2 {
		pairs = append(pairs, pair{node.Content[i], node.Content[i+1]})
	}
	slices.SortFunc(pairs, func(a, b pair) int { return strings.Compare(a.key.Value, b.key.Value) })
	for i, pair := range pairs {
		node.Content[2*i], node.Content[2*i+1] = pair.key, pair.value
	}
}

func retainAuthoredKeys(node *yaml.Node, names ...string) {
	if node == nil || node.Kind != yaml.MappingNode {
		return
	}
	var content []*yaml.Node
	for i := 0; i < len(node.Content); i += 2 {
		if slices.Contains(names, node.Content[i].Value) {
			content = append(content, node.Content[i], node.Content[i+1])
		}
	}
	node.Content = content
}

func retainAuthoredPath(root *yaml.Node, path []string, names ...string) {
	node := root
	for _, name := range path {
		node = mappingValue(node, name)
	}
	if node == nil {
		return
	}
	previous := len(node.Content)
	retainAuthoredKeys(node, names...)
	if previous > 0 && len(node.Content) == 0 {
		removeAuthoredPath(root, path)
	}
}

func removeAuthoredPath(node *yaml.Node, path []string) {
	if node == nil || node.Kind != yaml.MappingNode {
		return
	}
	index := mappingKeyIndex(node, path[0])
	if index < 0 {
		return
	}
	if len(path) == 1 {
		node.Content = append(node.Content[:index], node.Content[index+2:]...)
		return
	}
	child := node.Content[index+1]
	previous := len(child.Content)
	removeAuthoredPath(child, path[1:])
	if child.Kind == yaml.MappingNode && previous > 0 && len(child.Content) == 0 {
		node.Content = append(node.Content[:index], node.Content[index+2:]...)
	}
}

func normalizeAuthoredInputIdentities(root *yaml.Node, exclude bool) {
	for _, field := range []string{"agent.lessons.path", "agent.skills.path", "agent.budget.pricing_path", "budget.pricing_path"} {
		path := strings.Split(field, ".")
		if exclude {
			removeAuthoredPath(root, path)
		} else {
			sanitizeAuthoredRepoPath(root, path)
		}
	}
	if exclude {
		removeAuthoredPath(root, []string{"agent", "knowledge", "sources"})
	} else {
		sanitizeAuthoredKnowledgeSources(root)
	}
}

func clearAuthoredPathAncestorComments(root *yaml.Node, path []string) {
	node := root
	for _, segment := range path {
		if node == nil || node.Kind != yaml.MappingNode {
			return
		}
		index := mappingKeyIndex(node, segment)
		if index < 0 {
			return
		}
		keyNode := node.Content[index]
		valueNode := node.Content[index+1]
		keyNode.HeadComment, keyNode.LineComment, keyNode.FootComment = "", "", ""
		valueNode.HeadComment, valueNode.LineComment, valueNode.FootComment = "", "", ""
		node = valueNode
	}
}

func sanitizeAuthoredRepoPath(root *yaml.Node, path []string) {
	if root == nil || len(path) == 0 {
		return
	}
	parent := root
	for _, segment := range path[:len(path)-1] {
		parent = mappingValue(parent, segment)
		if parent == nil {
			return
		}
	}
	key := path[len(path)-1]
	index := mappingKeyIndex(parent, key)
	if index < 0 {
		return
	}
	val := parent.Content[index+1]
	if val != nil && val.Kind == yaml.ScalarNode {
		if cleaned, ok := sanitizeNativeRepoPath(val.Value); ok {
			clearAuthoredPathAncestorComments(root, path[:len(path)-1])
			parent.Content[index] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
			parent.Content[index+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: cleaned}
			return
		}
	}
	removeAuthoredPath(root, path)
}

func sanitizeAuthoredKnowledgeSources(root *yaml.Node) {
	knowledge := mappingValue(mappingValue(root, "agent"), "knowledge")
	if knowledge == nil || knowledge.Kind != yaml.MappingNode {
		return
	}
	index := mappingKeyIndex(knowledge, "sources")
	if index < 0 {
		return
	}
	sources := knowledge.Content[index+1]
	if sources.Kind != yaml.SequenceNode {
		removeAuthoredPath(root, []string{"agent", "knowledge", "sources"})
		return
	}
	filtered := make([]*yaml.Node, 0, len(sources.Content))
	for _, item := range sources.Content {
		if item == nil || item.Kind != yaml.MappingNode {
			continue
		}
		pathNode := mappingValue(item, "path")
		if pathNode == nil || pathNode.Kind != yaml.ScalarNode {
			continue
		}
		cleaned, ok := sanitizeNativeRepoPath(pathNode.Value)
		if !ok {
			continue
		}
		pathNode.Value = cleaned
		pathNode.Tag = "!!str"
		retainAuthoredKeys(item, "name", "path")
		clearAuthoredComments(item)
		filtered = append(filtered, item)
	}
	if len(filtered) == 0 {
		removeAuthoredPath(root, []string{"agent", "knowledge", "sources"})
		return
	}
	clearAuthoredPathAncestorComments(root, []string{"agent", "knowledge"})
	knowledge.Content[index] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "sources"}
	knowledge.Content[index+1] = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: filtered}
}

func authoredSourceFiles(sources ProjectDefinitionSources) map[string]string {
	files := map[string]string{"WORKFLOW.md": string(sources.Workflow)}
	if sources.HasConfig {
		files["detent.yaml"] = string(sources.Config)
	}
	if sources.HasLocalWorkflow {
		files["WORKFLOW.local.md"] = string(sources.LocalWorkflow)
	}
	if sources.HasLocalConfig {
		files["detent.local.yaml"] = string(sources.LocalConfig)
	}
	if sources.HasAgents {
		files["AGENTS.md"] = string(sources.Agents)
	}
	return files
}

func sourcesFromAuthoredFiles(files map[string]string) ProjectDefinitionSources {
	sources := ProjectDefinitionSources{localDigestOnly: true, Workflow: []byte(files["WORKFLOW.md"]), WorkflowPath: "WORKFLOW.md", ConfigPath: "detent.yaml"}
	value, present := files["detent.yaml"]
	sources.Config, sources.HasConfig = []byte(value), present
	value, present = files["WORKFLOW.local.md"]
	sources.LocalWorkflow, sources.HasLocalWorkflow = []byte(value), present
	value, present = files["detent.local.yaml"]
	sources.LocalConfig, sources.HasLocalConfig = []byte(value), present
	value, present = files["AGENTS.md"]
	sources.Agents, sources.HasAgents = []byte(value), present
	return sources
}

func authoredProjectDefinitionVersion(sources ProjectDefinitionSources, version int) (*policy.Authored, error) {
	files := make(map[string]any)
	for _, source := range []struct {
		name     string
		raw      []byte
		present  bool
		markdown bool
	}{
		{"WORKFLOW.md", sources.Workflow, true, true},
		{"detent.yaml", sources.Config, sources.HasConfig, false},
		{"WORKFLOW.local.md", sources.LocalWorkflow, sources.HasLocalWorkflow, true},
		{"detent.local.yaml", sources.LocalConfig, sources.HasLocalConfig, false},
		{"AGENTS.md", sources.Agents, sources.HasAgents, true},
	} {
		if !source.present {
			continue
		}
		raw := source.raw
		prompt := ""
		if source.markdown {
			document, err := splitProjectWorkflow(raw)
			if err != nil {
				return nil, err
			}
			raw = document.frontmatter
			prompt = strings.TrimSpace(string(normalizeProjectDefinitionPrompt(document.prompt)))
		}
		var node yaml.Node
		if err := yaml.Unmarshal(raw, &node); err != nil {
			return nil, fmt.Errorf("canonicalize %s: %w", source.name, err)
		}
		value, err := canonicalAuthoredNode(&node)
		if err != nil {
			return nil, fmt.Errorf("canonicalize %s: %w", source.name, err)
		}
		files[source.name] = struct {
			Config any
			Prompt string
		}{value, prompt}
	}
	var value any
	switch version {
	case 1:
		value = files
	case 2, 3:
		value = struct{ Files map[string]any }{files}
	default:
		return nil, fmt.Errorf("unsupported policy canonicalization version %d", version)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return &policy.Authored{Version: version, Digest: policy.Digest(raw)}, nil
}

func canonicalAuthoredNode(node *yaml.Node) (result any, resultErr error) {
	defer func() {
		if node.HeadComment != "" || node.LineComment != "" || node.FootComment != "" {
			result = struct {
				Head, Line, Foot string
				Value            any
			}{node.HeadComment, node.LineComment, node.FootComment, result}
		}
	}()
	switch node.Kind {
	case 0:
		return json.RawMessage("null"), nil
	case yaml.DocumentNode:
		return canonicalAuthoredNode(node.Content[0])
	case yaml.MappingNode:
		type entry struct{ Key, Value any }
		entries := make(map[string]entry)
		keys := make([]string, 0, len(node.Content)/2)
		for i := 0; i < len(node.Content); i += 2 {
			key, err := canonicalAuthoredNode(node.Content[i])
			if err != nil {
				return nil, err
			}
			raw, err := json.Marshal(key)
			if err != nil {
				return nil, err
			}
			name := string(raw)
			if _, exists := entries[name]; exists {
				return nil, fmt.Errorf("duplicate YAML key %s", name)
			}
			value, err := canonicalAuthoredNode(node.Content[i+1])
			if err != nil {
				return nil, err
			}
			entries[name] = entry{key, value}
			keys = append(keys, name)
		}
		sort.Strings(keys)
		result := make([]entry, 0, len(keys))
		for _, key := range keys {
			result = append(result, entries[key])
		}
		return result, nil
	case yaml.SequenceNode:
		result := make([]any, 0, len(node.Content))
		for _, child := range node.Content {
			value, err := canonicalAuthoredNode(child)
			if err != nil {
				return nil, err
			}
			result = append(result, value)
		}
		return result, nil
	case yaml.ScalarNode:
		return struct{ Tag, Value string }{node.Tag, node.Value}, nil
	case yaml.AliasNode:
		return struct{ Alias string }{node.Value}, nil
	default:
		return nil, fmt.Errorf("unsupported YAML node %d", node.Kind)
	}
}
