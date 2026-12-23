package github

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func restIssuePath(ref issueRef) string {
	return "/repos/" + url.PathEscape(ref.Owner) + "/" + url.PathEscape(ref.Name) + "/issues/" + strconv.Itoa(ref.Number)
}

func restIssueCommentsPath(ref issueRef) string {
	return restIssuePath(ref) + "/comments"
}

func restIssueCommentsListPath(ref issueRef) string {
	return restIssueCommentsPath(ref) + "?per_page=100"
}

func fetchRESTList[T any](ctx context.Context, client *Client, path string) ([]T, error) {
	values := []T{}
	for path != "" {
		var page []T
		headers, err := client.rest(ctx, http.MethodGet, path, nil, &page)
		if err != nil {
			return nil, err
		}
		values = append(values, page...)
		path, err = client.nextRESTPage(headers)
		if err != nil {
			return nil, err
		}
	}
	return values, nil
}

func checkRunWorkflowRunID(checkRun restCheckRun) int64 {
	for _, value := range []string{checkRun.DetailsURL, checkRun.HTMLURL} {
		match := actionRunURLPattern.FindStringSubmatch(strings.TrimSpace(value))
		if len(match) != 2 {
			continue
		}
		runID, err := strconv.ParseInt(match[1], 10, 64)
		if err == nil && runID > 0 {
			return runID
		}
	}
	return 0
}

func restTimeString(value *time.Time) *string {
	if value == nil {
		return nil
	}
	formatted := value.UTC().Format(time.RFC3339)
	return &formatted
}

func restCommentID(comment restComment) string {
	if id := strings.TrimSpace(comment.NodeID); id != "" {
		return id
	}
	if comment.ID > 0 {
		return strconv.FormatInt(comment.ID, 10)
	}
	return ""
}

func actorType(value *actor) string {
	if value == nil {
		return ""
	}
	if actorType := strings.TrimSpace(value.Type); actorType != "" {
		return actorType
	}
	return strings.TrimSpace(value.TypeName)
}

func restRepositoryPath(repo string) string {
	owner, name, ok := splitRepositoryName(repo)
	if !ok {
		return "/repos/"
	}
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)
}

func restRepositoryLabelsListPath(repo pullRequestRepo) string {
	values := url.Values{}
	values.Set("per_page", "100")
	return restRepositoryLabelsPath(repo) + "?" + values.Encode()
}

func restRepositoryLabelsPath(repo pullRequestRepo) string {
	return "/repos/" + url.PathEscape(repo.Owner) + "/" + url.PathEscape(repo.Name) + "/labels"
}
