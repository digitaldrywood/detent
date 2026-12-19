package githubimport

import (
	"context"
	"net/url"
	"slices"

	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) ReadNativeGitHubTimings(ctx context.Context, scope hubscope.NativeScope, item string, query url.Values) (tracker.NativeGitHubTimingEvidence, error) {
	for key, values := range query {
		if key != "native_attempt_id" && key != "runner_id" || len(values) != 1 {
			return tracker.NativeGitHubTimingEvidence{}, hubapi.NativePublicInvalid("Unsupported GitHub timing selector")
		}
	}
	attempt, runner := query.Get("native_attempt_id"), query.Get("runner_id")
	if !hubapi.ValidID(attempt, "attempt") || !hubapi.ValidID(runner, "runner") {
		return tracker.NativeGitHubTimingEvidence{}, hubapi.NativePublicInvalid("Select a native attempt and registered runner")
	}
	if scope.Credential.Runner.RunnerID != "" && scope.Credential.Runner.RunnerID != runner {
		return tracker.NativeGitHubTimingEvidence{}, hubapi.NativeNotFound()
	}
	evidence, err := s.deps.WorkItems.ReadNativeRuntime(ctx, scope, item, attempt)
	if err != nil {
		return tracker.NativeGitHubTimingEvidence{}, err
	}
	data, ok := evidence.GitHubTimings(attempt, runner)
	if !ok {
		return tracker.NativeGitHubTimingEvidence{}, hubapi.NativeNotFound()
	}
	return data, nil
}

func ValidateNativeGitHubScope(scope *tracker.NativeGitHubScope) error {
	if scope == nil {
		return nil
	}
	if scope.Scope != "native_landing" || scope.StartedAt.IsZero() || scope.ObservedAt.Before(scope.StartedAt) {
		return hubapi.NativePublicInvalid("Invalid bounded GitHub scope observation")
	}
	if scope.CountsDropped < 0 {
		scope.CountsDropped = 0
	}
	if scope.TimingsDropped < 0 {
		scope.TimingsDropped = 0
	}
	if scope.WallElapsedNS != nil && *scope.WallElapsedNS < 0 {
		scope.WallElapsedNS = nil
	}
	scope.SubStepElapsedNS = nil
	scope.Coverage = "selected_client_completed_attempts; sub_steps_subprocesses_other_clients_unavailable"
	scope.ElapsedSemantics = "http_sums_can_exceed_wall; token_resolution_inclusive_can_contain_installation_http"
	scope.BuildCoverage = "unavailable"
	scope.HTTPBoundary, scope.TimingUnit = "do_body_close", "nanoseconds"
	validKey := func(key tracker.NativeGitHubKey) bool {
		return key.Stage == "merging" && slices.Contains([]string{"prepare", "land"}, key.Step) &&
			slices.Contains([]string{"search", "label issues", "repository issues", "issue comments", "issue field values", "issue dependencies", "issue reads", "pull requests", "reviews", "mutations", "workflow runs", "check run annotations", "check runs", "commit statuses", "other", "graphql", "app installation tokens"}, key.EndpointFamily) &&
			slices.Contains([]string{"200", "304", "429", "error", "fanout-deferred", "reserve-refused"}, key.Outcome)
	}
	counts := make([]tracker.NativeGitHubCount, 0, min(len(scope.RESTCounts), tracker.NativeGitHubAggregateLimit))
	for _, count := range scope.RESTCounts {
		if !validKey(count.NativeGitHubKey) || count.EndpointFamily == "graphql" || count.Count <= 0 || len(counts) >= tracker.NativeGitHubAggregateLimit {
			scope.CountsDropped++
			continue
		}
		counts = append(counts, count)
	}
	if len(counts) == 0 {
		counts = nil
	}
	scope.RESTCounts = counts
	timings := make([]tracker.NativeGitHubTiming, 0, min(len(scope.Timings), tracker.NativeGitHubAggregateLimit))
	for _, timing := range scope.Timings {
		protocol := "rest"
		if timing.EndpointFamily == "graphql" {
			protocol = "graphql"
		}
		purposeValid := protocol == "rest" && timing.QueryPurpose == "" || protocol == "graphql" && slices.Contains([]string{"fetch_issues_by_status_label", "fetch_repository_issues", "hydrate_issue", "hydrate_issue_comments", "hydrate_issue_dependencies", "hydrate_issue_fields", "hydrate_pull_request", "hydrate_pull_request_reviews", "hydrate_pull_request_checks", "hydrate_pull_request_statuses", "search_issue_metadata", "mutate_github_state", "workflow_runs", "check_run_annotations", "other", "graphql", "authenticate", "candidate_issues", "observed_status", "running_states", "epic_children", "issue_parents", "pull_requests", "pull_request_review_threads", "blocked_reasons", "issue_lookup", "project_item", "project_metadata", "assignees", "create_comment", "close_issue", "set_assignee", "remove_assignees", "update_project_field", "remove_project_item", "add_project_item", "merge_queue", "enqueue_pull_request", "dequeue_pull_request", "rate_limit_probe", "lane_signal_status", "onboarding_issue_discovery", "linked_issue_intake"}, timing.QueryPurpose)
		validDuration := timing.TimedCount == 0 && timing.ElapsedSumNS == nil && timing.ElapsedMaxNS == nil ||
			timing.TimedCount > 0 && timing.ElapsedSumNS != nil && timing.ElapsedMaxNS != nil && *timing.ElapsedSumNS >= 0 && *timing.ElapsedMaxNS >= 0 && *timing.ElapsedMaxNS <= *timing.ElapsedSumNS
		if !validKey(timing.NativeGitHubKey) || timing.Protocol != protocol || !slices.Contains([]string{"http_transport", "token_resolution_inclusive"}, timing.Boundary) || !purposeValid || timing.AttemptCount <= 0 || timing.TimedCount < 0 || timing.TimedCount > timing.AttemptCount || timing.FirstObservedAt.IsZero() || timing.LastObservedAt.Before(timing.FirstObservedAt) || timing.FirstObservedAt.Before(scope.StartedAt) || timing.LastObservedAt.After(scope.ObservedAt) || !validDuration || len(timings) >= tracker.NativeGitHubAggregateLimit {
			scope.TimingsDropped++
			continue
		}
		timings = append(timings, timing)
	}
	if len(timings) == 0 {
		timings = nil
	}
	scope.Timings = timings
	return nil
}
