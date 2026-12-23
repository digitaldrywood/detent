package github

import (
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
)

type checkRunContextResult struct {
	Run     restCheckRun
	Pending bool
	Settled bool
}

func normalizedCheckRunStatus(checkRun restCheckRun) string {
	status := strings.ToLower(strings.TrimSpace(checkRun.Status))
	conclusion := strings.ToLower(strings.TrimSpace(checkRun.Conclusion))
	if status != "" && status != "completed" && conclusion != "" && checkRun.CompletedAt != nil {
		return "completed"
	}
	return status
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func requiredStatusCheckFailures(checkRuns []restCheckRun, statuses []restCommitStatus, required []string) []connector.PullRequestCheck {
	required = normalizeRequiredStatusChecks(required)
	if len(required) == 0 {
		return nil
	}

	checkRunsByName := make(map[string]checkRunContextResult, len(checkRuns))
	for _, group := range groupedCheckRuns(checkRuns) {
		name := strings.TrimSpace(group[0].Name)
		if name == "" {
			continue
		}
		checkRunsByName[name] = selectCheckRunContext(group)
	}
	statusesByContext := latestCommitStatusesByContext(statuses)

	failures := make([]connector.PullRequestCheck, 0, len(required))
	for _, name := range required {
		if result, ok := checkRunsByName[name]; ok {
			if result.Pending || result.Settled {
				if failure, failed := requiredCheckRunFailure(name, result.Run); failed {
					failures = append(failures, failure)
				}
				continue
			}
			failures = append(failures, connector.PullRequestCheck{
				Name:   name,
				Status: "pending",
			})
			continue
		}
		if status, ok := statusesByContext[name]; ok {
			if failure, failed := requiredCommitStatusFailure(name, status); failed {
				failures = append(failures, failure)
			}
			continue
		}
		failures = append(failures, connector.PullRequestCheck{
			Name:       name,
			Status:     "missing",
			Conclusion: "missing",
		})
	}
	if len(failures) == 0 {
		return nil
	}
	return failures
}

func requiredCheckRunFailure(name string, checkRun restCheckRun) (connector.PullRequestCheck, bool) {
	status := normalizedCheckRunStatus(checkRun)
	conclusion := strings.ToLower(strings.TrimSpace(checkRun.Conclusion))
	if ignoredCheckRunConclusion(conclusion) {
		return connector.PullRequestCheck{}, false
	}
	if status != "" && status != "completed" {
		return connector.PullRequestCheck{
			ID:            checkRun.ID,
			WorkflowRunID: checkRunWorkflowRunID(checkRun),
			Name:          name,
			Status:        status,
			Conclusion:    conclusion,
			DetailsURL:    firstNonBlank(checkRun.DetailsURL, checkRun.HTMLURL),
		}, true
	}
	if conclusion == "success" {
		return connector.PullRequestCheck{}, false
	}
	if conclusion == "" {
		conclusion = "missing"
	}
	return connector.PullRequestCheck{
		ID:            checkRun.ID,
		WorkflowRunID: checkRunWorkflowRunID(checkRun),
		Name:          name,
		Status:        firstNonBlank(status, "completed"),
		Conclusion:    conclusion,
		DetailsURL:    firstNonBlank(checkRun.DetailsURL, checkRun.HTMLURL),
	}, true
}

func requiredCommitStatusFailure(name string, status restCommitStatus) (connector.PullRequestCheck, bool) {
	state := strings.ToLower(strings.TrimSpace(status.State))
	if state == "success" {
		return connector.PullRequestCheck{}, false
	}
	if state == "" {
		state = "pending"
	}
	return connector.PullRequestCheck{
		Name:       name,
		Status:     state,
		Conclusion: state,
	}, true
}

func requiredStatusCheckPending(status string, conclusion string) bool {
	switch conclusion {
	case "missing", "":
		return true
	}
	switch status {
	case "missing", "pending", "queued", "waiting", "in_progress", "in progress", "requested", "expected":
		return true
	default:
		return false
	}
}

func groupedCheckRuns(checkRuns []restCheckRun) [][]restCheckRun {
	groups := make([][]restCheckRun, 0, len(checkRuns))
	groupIndexes := make(map[string]int, len(checkRuns))
	for _, checkRun := range checkRuns {
		name := strings.TrimSpace(checkRun.Name)
		if name == "" {
			groups = append(groups, []restCheckRun{checkRun})
			continue
		}
		index, ok := groupIndexes[name]
		if !ok {
			groupIndexes[name] = len(groups)
			groups = append(groups, []restCheckRun{checkRun})
			continue
		}
		groups[index] = append(groups[index], checkRun)
	}
	return groups
}

func selectCheckRunContext(checkRuns []restCheckRun) checkRunContextResult {
	if len(checkRuns) == 0 {
		return checkRunContextResult{}
	}
	latest := latestCheckRun(checkRuns)
	status := normalizedCheckRunStatus(latest)
	conclusion := strings.ToLower(strings.TrimSpace(latest.Conclusion))
	if (status != "" && status != "completed") || conclusion == "" {
		return checkRunContextResult{Run: latest, Pending: true}
	}
	if ignoredCheckRunConclusion(conclusion) {
		return checkRunContextResult{}
	}
	return checkRunContextResult{Run: latest, Settled: true}
}

func latestCheckRun(checkRuns []restCheckRun) restCheckRun {
	if len(checkRuns) == 0 {
		return restCheckRun{}
	}
	latest := checkRuns[0]
	for _, checkRun := range checkRuns[1:] {
		if restCheckRunAfter(checkRun, latest) {
			latest = checkRun
		}
	}
	return latest
}

func ignoredCheckRunConclusion(conclusion string) bool {
	switch strings.ToLower(strings.TrimSpace(conclusion)) {
	case "cancelled", "canceled", "skipped":
		return true
	default:
		return false
	}
}

func restCheckRunAfter(left restCheckRun, right restCheckRun) bool {
	leftAt := checkRunOrderTime(left)
	rightAt := checkRunOrderTime(right)
	switch {
	case leftAt != nil && rightAt != nil && !leftAt.Equal(*rightAt):
		return leftAt.After(*rightAt)
	case leftAt != nil && rightAt == nil:
		return true
	case leftAt == nil && rightAt != nil:
		return false
	default:
		return left.ID > right.ID
	}
}

func checkRunOrderTime(checkRun restCheckRun) *time.Time {
	for _, at := range []*time.Time{checkRun.CreatedAt, checkRun.StartedAt, checkRun.CompletedAt} {
		if at != nil {
			return at
		}
	}
	return nil
}

func latestCommitStatusesByContext(statuses []restCommitStatus) map[string]restCommitStatus {
	latestByContext := map[string]restCommitStatus{}
	for index, status := range statuses {
		context := strings.TrimSpace(status.Context)
		if context == "" {
			context = strconv.Itoa(index)
		}
		previous, ok := latestByContext[context]
		if !ok || restCommitStatusAfter(status, previous) {
			latestByContext[context] = status
		}
	}
	return latestByContext
}

func restCommitStatusAfter(left restCommitStatus, right restCommitStatus) bool {
	if left.CreatedAt == nil {
		return false
	}
	if right.CreatedAt == nil {
		return true
	}
	return left.CreatedAt.After(*right.CreatedAt)
}
