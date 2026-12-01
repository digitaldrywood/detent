package orchestrator

import (
	"strings"

	"github.com/digitaldrywood/detent/internal/connector"
)

func mergeIssueSlices(left []connector.Issue, right []connector.Issue) []connector.Issue {
	out := make([]connector.Issue, 0, len(left)+len(right))
	seen := map[string]struct{}{}
	for _, issue := range append(cloneIssues(left), right...) {
		key := issueIdentityKey(issue)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, cloneIssue(issue))
	}
	return out
}

func mergeIssueMaps(maps ...map[string]connector.Issue) map[string]connector.Issue {
	out := map[string]connector.Issue{}
	for _, issues := range maps {
		for key, issue := range issues {
			key = strings.TrimSpace(key)
			if key == "" {
				key = issueIdentityKey(issue)
			}
			if key == "" {
				continue
			}
			out[key] = cloneIssue(issue)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizedIssueIdentifier(identifier string) string {
	return strings.ToLower(strings.TrimSpace(identifier))
}

func issueIdentityKey(issue connector.Issue) string {
	if id := strings.TrimSpace(issue.ID); id != "" {
		return "id:" + id
	}
	if identifier := normalizedIssueIdentifier(issue.Identifier); identifier != "" {
		return "identifier:" + identifier
	}
	return ""
}

func doneStateName(terminalStates []string) string {
	for _, state := range terminalStates {
		if normalizeState(state) == "done" {
			return "Done"
		}
	}
	if len(terminalStates) > 0 {
		return strings.TrimSpace(terminalStates[0])
	}
	return "Done"
}
