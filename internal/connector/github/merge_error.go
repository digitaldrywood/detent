package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/digitaldrywood/detent/internal/connector"
)

func ClassifyPullRequestMergeError(method, path string, err error) error {
	return classifyPullRequestMergeError(method, path, err, "base branch was modified")
}

func classifyPullRequestMergeError(method, path string, err error, prefixes ...string) error {
	if err == nil || errors.Is(err, ErrRateLimited) || method != http.MethodPut {
		return err
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) != 6 || parts[0] != "repos" || parts[1] == "" || parts[2] == "" || parts[3] != "pulls" || parts[5] != "merge" {
		return err
	}
	number, parseErr := strconv.Atoi(parts[4])
	if parseErr != nil || number <= 0 || strconv.Itoa(number) != parts[4] {
		return err
	}
	var status *StatusError
	if !errors.As(err, &status) || status.StatusCode != http.StatusMethodNotAllowed {
		return err
	}
	var response struct {
		Message string `json:"message"`
	}
	if decodeErr := json.Unmarshal([]byte(status.Body), &response); decodeErr != nil {
		return err
	}
	message := strings.ToLower(strings.TrimSpace(response.Message))
	for _, prefix := range prefixes {
		if strings.HasPrefix(message, prefix) {
			return fmt.Errorf("%s %s: %w: %w", method, path, connector.ErrPullRequestBaseOutOfDate, err)
		}
	}
	return err
}
