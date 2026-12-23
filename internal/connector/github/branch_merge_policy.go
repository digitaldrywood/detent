package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

type BranchMergePolicy struct {
	RequiredStatusChecks   []string
	RulesUnavailableOnPlan bool
	Branch                 string
	MergeQueue             bool
	Strict                 bool
	AdmissionLimit         int
}

func (c *Connector) RepositoryBranchMergePolicy(ctx context.Context, repository, branch string) (BranchMergePolicy, error) {
	repo, ok := pullRequestRepoFromName(repository)
	if !ok {
		return BranchMergePolicy{}, fmt.Errorf("invalid GitHub repository %q", repository)
	}
	base := "/repos/" + repo.Owner + "/" + repo.Name
	if branch == "" {
		var info struct {
			DefaultBranch string `json:"default_branch"`
		}
		if err := c.client.REST(ctx, http.MethodGet, base, nil, &info); err != nil {
			return BranchMergePolicy{}, err
		}
		branch = strings.TrimSpace(info.DefaultBranch)
	}
	if branch == "" {
		return BranchMergePolicy{}, errors.New("github repository has no default branch")
	}
	policy := BranchMergePolicy{Branch: branch}
	for page := 1; ; page++ {
		var rules []struct {
			Type       string `json:"type"`
			Parameters struct {
				RequiredStatusChecks []struct {
					Context string `json:"context"`
				} `json:"required_status_checks"`
				Strict     bool `json:"strict_required_status_checks_policy"`
				MaxEntries int  `json:"max_entries_to_build"`
			} `json:"parameters"`
		}
		path := fmt.Sprintf("%s/rules/branches/%s?per_page=100&page=%d", base, url.PathEscape(branch), page)
		if err := c.client.REST(ctx, http.MethodGet, path, nil, &rules); err != nil {
			if errors.Is(err, errBranchRulesUnavailableOnPlan) {
				return BranchMergePolicy{Branch: branch, RulesUnavailableOnPlan: true}, nil
			}
			return BranchMergePolicy{}, fmt.Errorf("read branch rules: %w", err)
		}
		for _, rule := range rules {
			switch rule.Type {
			case "merge_queue":
				policy.MergeQueue = true
				policy.AdmissionLimit = rule.Parameters.MaxEntries
			case "required_status_checks":
				policy.Strict = policy.Strict || rule.Parameters.Strict
				for _, check := range rule.Parameters.RequiredStatusChecks {
					policy.RequiredStatusChecks = append(policy.RequiredStatusChecks, check.Context)
				}
			}
		}
		if len(rules) < 100 {
			break
		}
	}
	var checks struct {
		Strict   bool     `json:"strict"`
		Contexts []string `json:"contexts"`
		Checks   []struct {
			Context string `json:"context"`
		} `json:"checks"`
	}
	path := "/repos/" + repository + "/branches/" + url.PathEscape(policy.Branch) + "/protection/required_status_checks"
	if err := c.client.REST(ctx, http.MethodGet, path, nil, &checks); err != nil && !errors.Is(err, ErrNotFound) {
		return policy, fmt.Errorf("read strict branch protection: %w", err)
	}
	policy.Strict = policy.Strict || checks.Strict
	policy.RequiredStatusChecks = append(policy.RequiredStatusChecks, checks.Contexts...)
	for _, check := range checks.Checks {
		policy.RequiredStatusChecks = append(policy.RequiredStatusChecks, check.Context)
	}
	policy.RequiredStatusChecks = normalizeRequiredStatusChecks(policy.RequiredStatusChecks)
	return policy, nil
}

func (c *Connector) RepositoryStrictMergePolicy(ctx context.Context, repository string) (BranchMergePolicy, error) {
	return c.RepositoryBranchMergePolicy(ctx, repository, "")
}

func normalizeRequiredStatusChecks(checks []string) []string {
	if checks == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(checks))
	normalized := make([]string, 0, len(checks))
	for _, raw := range checks {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		normalized = append(normalized, name)
	}
	return normalized
}

// The plan response is endpoint-specific: other 403s retain their normal
// authentication and rate-limit handling.
var errBranchRulesUnavailableOnPlan = errors.New("branch rules unavailable on this plan")

func branchRulesRepository(method, path string) string {
	if method != http.MethodGet {
		return ""
	}
	parts := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 6)
	if len(parts) != 6 || parts[0] != "repos" || parts[3] != "rules" || parts[4] != "branches" {
		return ""
	}
	return strings.ToLower(parts[1] + "/" + parts[2])
}

func branchRulesUnavailableOnPlan(status int, raw []byte) bool {
	if status != http.StatusForbidden {
		return false
	}
	var body struct {
		Message string `json:"message"`
	}
	return json.Unmarshal(raw, &body) == nil && body.Message == "Upgrade to GitHub Pro or make this repository public to enable this feature."
}

// Keep informational deduplication across connector recreation on workflow reload.
// Successful probes clear the entry so a later plan change is reported again.
var unavailableBranchRules sync.Map

func (c *Client) recordBranchRulesAvailability(ctx context.Context, repository string, unavailable bool) {
	key := c.restEndpoint + "/" + repository
	if !unavailable {
		unavailableBranchRules.Delete(key)
		return
	}
	if _, loaded := unavailableBranchRules.LoadOrStore(key, http.StatusForbidden); !loaded {
		c.logger.InfoContext(ctx, "github branch rules not available on this plan", "repository", repository, "status", http.StatusForbidden)
	}
}
