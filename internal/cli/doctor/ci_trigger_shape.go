package doctor

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

func AnalyzeCITriggerShape(sources map[string]string, requiredChecks []string, triggerLabel string) []string {
	var paths []string
	for path := range sources {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	matched := map[string]bool{}
	var problems []string
	producers := map[string][]ciProducer{}
	for _, path := range paths {
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(sources[path]), &doc); err != nil {
			problems = append(problems, path+": "+err.Error())
			continue
		}
		if len(doc.Content) == 0 {
			problems = append(problems, path+": empty workflow")
			continue
		}
		root := doc.Content[0]
		jobs := YAMLMapValue(root, "jobs")
		if jobs == nil || jobs.Kind != yaml.MappingNode {
			continue
		}
		for i := 0; i+1 < len(jobs.Content); i += 2 {
			jobID, job := jobs.Content[i].Value, jobs.Content[i+1]
			for _, required := range requiredChecks {
				if !RequiredCheckMatchesJob(required, jobID, YAMLScalarValue(YAMLMapValue(job, "name"))) && !jobPostsContext(job, required) {
					continue
				}
				matched[required] = true
				producers[required] = append(producers[required], ciProducersForContext(root, job, jobID, required)...)
				if !workflowHasLabeled(YAMLMapValue(root, "on")) {
					continue
				}
				concurrency := YAMLMapValue(job, "concurrency")
				if concurrency == nil {
					concurrency = YAMLMapValue(root, "concurrency")
				}
				if !headSHAConcurrency(concurrency) {
					problems = append(problems, fmt.Sprintf("%s job %s (%s) triggers on labeled without head-SHA concurrency", path, jobID, required))
				}
			}
		}
	}
	for _, required := range requiredChecks {
		if !matched[required] {
			problems = append(problems, "required check "+required+" has no matching workflow job")
		}
	}
	return append(problems, ciTriggerGaps(requiredChecks, triggerLabel, producers)...)
}

func workflowHasLabeled(on *yaml.Node) bool {
	return workflowHasLabeledEvents(on, []string{"pull_request", "pull_request_target"})
}

func workflowHasLabeledEvents(on *yaml.Node, events []string) bool {
	if on == nil {
		return false
	}
	if on.Kind == yaml.ScalarNode {
		return false
	}
	if on.Kind == yaml.SequenceNode {
		return slices.ContainsFunc(on.Content, func(node *yaml.Node) bool { return workflowHasLabeledEvents(node, events) })
	}
	for _, event := range events {
		spec := YAMLMapValue(on, event)
		if spec == nil {
			continue
		}
		types := YAMLMapValue(spec, "types")
		if types == nil {
			continue
		}
		for _, activity := range types.Content {
			if activity.Value == "labeled" {
				return true
			}
		}
	}
	return false
}

func headSHAConcurrency(node *yaml.Node) bool {
	if node == nil {
		return false
	}
	if node.Kind == yaml.MappingNode {
		node = YAMLMapValue(node, "group")
	}
	group := YAMLScalarValue(node)
	return strings.Contains(group, "${{") && strings.Contains(group, "github.event.pull_request.head.sha") && strings.Contains(group, "}}")
}

type ciProducer struct {
	automatic     bool
	labeled       bool
	label         string
	unconditional bool
}

var ciLabelEquality = regexp.MustCompile(`^\s*(?:\$\{\{\s*)?github\.event\.label\.name\s*==\s*['"]([^'"]+)['"]\s*(?:\}\})?\s*$`)
var ciLabelContains = regexp.MustCompile(`^\s*(?:\$\{\{\s*)?contains\(\s*github\.event\.pull_request\.labels\.\*\.name\s*,\s*['"]([^'"]+)['"]\s*\)\s*(?:\}\})?\s*$`)

func ciProducerFor(root, job *yaml.Node) ciProducer {
	on := YAMLMapValue(root, "on")
	condition := strings.TrimSpace(YAMLScalarValue(YAMLMapValue(job, "if")))
	p := ciProducer{labeled: workflowHasLabeledEvents(on, []string{"pull_request"}), unconditional: condition == "" || condition == "true" || condition == "${{ true }}" || condition == "always()" || condition == "${{ always() }}"}
	for _, pattern := range []*regexp.Regexp{ciLabelEquality, ciLabelContains} {
		if match := pattern.FindStringSubmatch(condition); len(match) > 1 {
			p.label = match[1]
		}
	}
	p.automatic = p.unconditional && workflowAutomaticPR(on)
	return p
}

func workflowAutomaticPR(on *yaml.Node) bool {
	if on == nil {
		return false
	}
	if on.Kind == yaml.ScalarNode {
		return on.Value == "pull_request" || on.Value == "push"
	}
	if on.Kind == yaml.SequenceNode {
		return slices.ContainsFunc(on.Content, workflowAutomaticPR)
	}
	for _, event := range []string{"pull_request", "push"} {
		spec := YAMLMapValue(on, event)
		if spec == nil {
			continue
		}
		filtered := false
		for _, key := range []string{"branches", "branches-ignore", "paths", "paths-ignore", "tags", "tags-ignore"} {
			if YAMLMapValue(spec, key) != nil {
				filtered = true
			}
		}
		if filtered {
			continue
		}
		types := YAMLMapValue(spec, "types")
		if types == nil {
			return true
		}
		opened, synchronize := false, false
		for _, activity := range types.Content {
			opened = opened || activity.Value == "opened"
			synchronize = synchronize || activity.Value == "synchronize"
		}
		if opened && synchronize {
			return true
		}
	}
	return false
}

func ciTriggerGaps(required []string, configured string, producers map[string][]ciProducer) []string {
	var problems []string
	for _, context := range required {
		automatic, triggered := false, false
		var labels []string
		for _, p := range producers[context] {
			automatic = automatic || p.automatic
			if p.labeled {
				if p.label != "" {
					labels = append(labels, p.label)
				}
				triggered = triggered || (configured != "" && (p.unconditional || p.label == configured))
			}
		}
		if automatic || triggered {
			continue
		}
		labels = UniqueStrings(labels)
		sort.Strings(labels)
		detail := "required status " + context + " has no verified automatic PR producer; "
		if len(labels) > 0 {
			detail += "configure gate.ci_trigger_label: " + strings.Join(labels, " or gate.ci_trigger_label: ")
		} else {
			detail += "Detent cannot trigger a verified producer; enable pull_request opened/synchronize CI or configure the status producer"
		}
		problems = append(problems, detail)
	}
	return problems
}

func jobPostsContext(job *yaml.Node, required string) bool {
	steps := YAMLMapValue(job, "steps")
	if steps == nil {
		return false
	}
	return nodePostsContext(steps, required)
}

func nodePostsContext(node *yaml.Node, required string) bool {
	raw, err := yaml.Marshal(node)
	if err != nil {
		return false
	}
	pattern := regexp.MustCompile(`(?:['"]?context['"]?\s*:\s*['"]|context=['"]?)([^'"\n]+)`)
	for _, match := range pattern.FindAllStringSubmatch(string(raw), -1) {
		if strings.TrimSpace(match[1]) == required {
			return true
		}
	}
	return false
}

func ciProducersForContext(root, job *yaml.Node, jobID, required string) []ciProducer {
	if RequiredCheckMatchesJob(required, jobID, YAMLScalarValue(YAMLMapValue(job, "name"))) {
		return []ciProducer{ciProducerFor(root, job)}
	}
	var result []ciProducer
	steps := YAMLMapValue(job, "steps")
	if steps == nil {
		return nil
	}
	for _, step := range steps.Content {
		if !nodePostsContext(step, required) {
			continue
		}
		producer := ciProducerFor(root, job)
		condition := strings.TrimSpace(YAMLScalarValue(YAMLMapValue(step, "if")))
		if producer.unconditional && condition != "" {
			producer = ciProducerFor(root, step)
		} else if condition != "" && condition != "always()" && condition != "${{ always() }}" {
			producer.automatic = false
			producer.label = ""
			producer.unconditional = false
		}
		result = append(result, producer)
	}
	return result
}
