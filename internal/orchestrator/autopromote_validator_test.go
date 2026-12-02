package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	githubconnector "github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/gate"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/store"
)

func TestTickAutoPromoteRunsValidatorStage(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 14, 10, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 10 * time.Minute,
			Gate: gate.Config{
				Kind: gate.KindCommand,
				Validator: gate.ValidatorConfig{
					Enabled:  true,
					MinScore: 0.8,
					BlockOn:  []string{"p1"},
				},
			},
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	issue := autoPromoteTickIssue("issue-validator", []string{"enhancement"}, &connector.PullRequest{
		Number:                 522,
		URL:                    "https://github.test/digitaldrywood/detent/pull/522",
		BranchName:             "detent/digitaldrywood_detent_522",
		HeadSHA:                "head-validator",
		State:                  "OPEN",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
	})
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	validator := &autoPromoteTickValidator{
		result: gate.ValidatorResult{
			Submitted: true,
			Verdict:   gate.ValidatorVerdictPass,
			Score:     0.91,
			Summary:   "Acceptance criteria pass.",
		},
	}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		validator: validator,
		logger:    slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}

	state := newState(cfg)
	orch.tick(context.Background(), &state, now)

	waitForValidatorRequests(t, validator, 1)
	waitForValidatorResult(t, orch, issue)
	if got := tracker.updates; len(got) != 0 {
		t.Fatalf("updates after scheduling validator = %#v, want none", got)
	}
	requests := validator.Requests()
	if requests[0].Issue.ID != "issue-validator" {
		t.Fatalf("validator issue = %#v, want issue-validator", requests[0].Issue)
	}

	mergingSlot := dispatchTestIssue("issue-validator-merging-slot", "Merging")
	state.Running[mergingSlot.ID] = Running{Issue: mergingSlot}
	orch.tick(context.Background(), &state, now.Add(time.Second))

	if got, want := tracker.updates, []autoPromoteTickUpdate{{issueID: "issue-validator", state: "Merging"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("updates = %#v, want %#v", got, want)
	}
	if len(tracker.prComments) != 1 {
		t.Fatalf("pull request comments = %#v, want validator result comment", tracker.prComments)
	}
	for _, fragment := range []string{"Validator verdict: pass", "score: 0.91", "Acceptance criteria pass."} {
		if !strings.Contains(tracker.prComments[0].body, fragment) {
			t.Fatalf("pull request comment %q missing %q", tracker.prComments[0].body, fragment)
		}
	}
}

func TestValidatorStageTracksHeadBeforeAndDuringReview(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		finalHead   string
		finalBase   string
		finalPR     int
		wantVerdict string
		probeError  bool
		degraded    bool
		workerError bool
	}{
		{name: "stable head", finalHead: "B", wantVerdict: gate.ValidatorVerdictPass},
		{name: "head changes during evaluation", finalHead: "C"},
		{name: "base changes during evaluation", finalHead: "B", finalBase: "new-base"},
		{name: "PR changes during evaluation", finalHead: "B", finalPR: 3032},
		{name: "final head unavailable", finalHead: "B", probeError: true},
		{name: "final head degraded", finalHead: "B", degraded: true},
		{name: "workspace infrastructure failure", finalHead: "B", workerError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			issue := autoPromoteTickIssue("issue-head-race", nil, &connector.PullRequest{Number: 3031, HeadSHA: "A", State: "OPEN"})
			current := cloneIssue(issue)
			current.PullRequest.HeadSHA = "B"
			tracker := &autoPromoteTickMergeConnector{autoPromoteTickConnector: &autoPromoteTickConnector{}, hydratedIssues: []connector.Issue{current}}
			validator := newBlockingAutoPromoteValidatorRunner()
			if tt.workerError {
				validator.err = fmt.Errorf("%w: fetch failed", runpkg.ErrValidatorInfrastructure)
			}
			cfg := autoPromoteValidatorTestConfig()
			orch := &Orchestrator{cfg: cfg, connector: tracker, validator: validator}
			state := newState(cfg)
			orch.startValidatorStage(t.Context(), &state, issue, time.Now())
			select {
			case req := <-validator.started:
				if got := req.Issue.PullRequest.HeadSHA; got != "B" {
					t.Fatalf("seeded head = %s, want B", got)
				}
			case <-t.Context().Done():
				t.Fatal("validator did not start")
			}
			current.PullRequest.HeadSHA = tt.finalHead
			current.PullRequest.BaseSHA = tt.finalBase
			if tt.finalPR != 0 {
				current.PullRequest.Number = tt.finalPR
			}
			if tt.degraded {
				current.PullRequest.HydrationDegradedReason = connector.PullRequestHydrationReasonStaleCachedPullData
			}
			tracker.hydratedIssues = []connector.Issue{current}
			if tt.probeError {
				tracker.hydrateErr = errors.New("temporary PR read failure")
			}
			validator.Release()
			orch.validatorWG.Wait()
			validatedIssue := cloneIssue(issue)
			validatedIssue.PullRequest.HeadSHA = "B"
			result, _, ok := orch.validatorStageResult(t.Context(), validatedIssue)
			if tt.probeError || tt.degraded || tt.workerError || tt.wantVerdict == "" {
				if ok {
					t.Fatalf("unverified head cached verdict: %#v", result)
				}
				return
			}
			if !ok || result.Verdict != tt.wantVerdict {
				t.Fatalf("verdict = %#v, want %s", result, tt.wantVerdict)
			}
		})
	}
}

func TestTickAutoPromoteStartsValidatorBeforeAutomatedReview(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 13, 10, 0, 0, 0, time.UTC)
	cfg := autoPromoteValidatorTestConfig()
	issue := autoPromoteTickIssue("issue-validator-no-review", []string{"bug"}, &connector.PullRequest{
		Number:     1298,
		URL:        "https://github.test/digitaldrywood/detent/pull/1298",
		BranchName: "detent/digitaldrywood_detent_1298",
		HeadSHA:    "head-validator-no-review",
		State:      "OPEN",
		CIStatus:   "success",
	})
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	validator := &autoPromoteTickValidator{
		result: gate.ValidatorResult{
			Submitted: true,
			Verdict:   gate.ValidatorVerdictPass,
			Score:     0.95,
		},
	}
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		validator: validator,
		logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	state := newState(cfg)

	orch.tick(t.Context(), &state, now)

	waitForValidatorRequests(t, validator, 1)
	if got := state.AutoPromoteDecisions[issue.ID].Reason; got != AutoPromoteReasonValidatorMissing {
		t.Fatalf("auto-promote reason = %q, want %q", got, AutoPromoteReasonValidatorMissing)
	}
}

func TestTickAutoPromoteValidatorUnavailableRoutesRework(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	memo := &validatorMemoFixture{}
	now := time.Date(2026, 7, 13, 10, 30, 0, 0, time.UTC)
	cfg := autoPromoteValidatorTestConfig()
	issue := autoPromoteTickIssue("issue-validator-unavailable", []string{"bug"}, &connector.PullRequest{
		Number:     1299,
		URL:        "https://github.test/digitaldrywood/detent/pull/1299",
		BranchName: "detent/digitaldrywood_detent_1299",
		HeadSHA:    "head-validator-unavailable",
		State:      "OPEN",
		CIStatus:   "success",
	})
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:           cfg,
		connector:     tracker,
		validatorMemo: memo,
		logger:        slog.New(slog.NewTextHandler(&logs, nil)),
		now:           func() time.Time { return now },
	}
	state := newState(cfg)

	orch.tick(ctx, &state, now)
	waitForValidatorResult(t, orch, issue)
	verdict := waitForPersistedValidatorFailure(t, memo, store.ValidatorVerdictKey{
		ProjectID: "detent",
		IssueID:   issue.ID,
		HeadSHA:   issue.PullRequest.HeadSHA,
	}, gate.DefaultValidatorMaxAttempts)
	if verdict.Summary != "validator review production could not start: validator runner unavailable" {
		t.Fatalf("validator summary = %q", verdict.Summary)
	}

	orch.tick(ctx, &state, now.Add(time.Second))
	if got, want := tracker.updates, []autoPromoteTickUpdate{{issueID: issue.ID, state: "Rework"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("updates = %#v, want %#v", got, want)
	}
	for _, fragment := range []string{"validator stage unavailable", "issue_id=issue-validator-unavailable", "pull_request=1299"} {
		if !strings.Contains(logs.String(), fragment) {
			t.Fatalf("logs missing %q:\n%s", fragment, logs.String())
		}
	}
}

func TestValidatorVerdictRejectsDifferentPRProvenance(t *testing.T) {
	t.Parallel()
	issue := connector.Issue{ID: "issue-docs", Identifier: "digitaldrywood/pyroapex-mobile#153",
		PullRequest: &connector.PullRequest{Number: 155, BaseSHA: "base-docs", HeadSHA: "head-docs"}}
	identity := validatorStageIdentityForIssue(issue)
	for _, tt := range []struct {
		name   string
		repo   string
		pr     int64
		base   string
		head   string
		digest string
		want   bool
	}{
		{name: "other PR", repo: "digitaldrywood/pyroapex-mobile", pr: 156, base: "base-docs", head: "head-docs", digest: "digest-workflow"},
		{name: "other base", repo: "digitaldrywood/pyroapex-mobile", pr: 155, base: "base-workflow", head: "head-docs", digest: "digest-workflow"},
		{name: "old head", repo: "digitaldrywood/pyroapex-mobile", pr: 155, base: "base-docs", head: "old-head", digest: "digest-docs"},
		{name: "missing digest", repo: "digitaldrywood/pyroapex-mobile", pr: 155, base: "base-docs", head: "head-docs"},
		{name: "exact PR", repo: "digitaldrywood/pyroapex-mobile", pr: 155, base: "base-docs", head: "head-docs", digest: "digest-docs", want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			memo := &validatorMemoFixture{}
			at := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
			if err := memo.RecordValidatorVerdict(t.Context(), store.ValidatorVerdict{
				ProjectID: "detent", IssueID: issue.ID, HeadSHA: tt.head, Repository: tt.repo, ContextDigest: identity.ContextDigest,
				PRNumber: &tt.pr, BaseSHA: tt.base, DiffDigest: tt.digest, DiffFiles: []string{"AGENTS.md", "README.md"},
				Submitted: true, Verdict: gate.ValidatorVerdictRework, RecordedAt: at,
			}); err != nil {
				t.Fatal(err)
			}
			o := &Orchestrator{cfg: Config{Project: scheduler.ProjectCandidate{ID: "detent"}}, validatorMemo: memo}
			_, ok := o.loadValidatorVerdict(t.Context(), issue, identity)
			if ok != tt.want {
				t.Fatalf("loaded wrong-PR verdict = %t, want %t", ok, tt.want)
			}
		})
	}
}

func TestValidatorFailedMemoRejectsDifferentPRProvenance(t *testing.T) {
	t.Parallel()
	issue := connector.Issue{ID: "issue-failed-memo", Identifier: "digitaldrywood/detent#153",
		PullRequest: &connector.PullRequest{Number: 155, BaseSHA: "base-docs", HeadSHA: "head-docs"}}
	identity := validatorStageIdentityForIssue(issue)
	for _, tt := range []struct {
		name string
		repo string
		pr   int64
		base string
		want bool
	}{
		{name: "other repository", repo: "other/repo", pr: 155, base: "base-docs"},
		{name: "other PR", repo: "digitaldrywood/detent", pr: 156, base: "base-docs"},
		{name: "other base", repo: "digitaldrywood/detent", pr: 155, base: "base-other"},
		{name: "exact PR", repo: "digitaldrywood/detent", pr: 155, base: "base-docs", want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			memo := &validatorMemoFixture{}
			if err := memo.RecordValidatorVerdict(t.Context(), store.ValidatorVerdict{
				ProjectID: "detent", IssueID: issue.ID, HeadSHA: identity.HeadSHA,
				Repository: tt.repo, PRNumber: &tt.pr, BaseSHA: tt.base, ContextDigest: identity.ContextDigest,
				Verdict: gate.ValidatorVerdictError, FailureAttempts: gate.DefaultValidatorMaxAttempts,
				RecordedAt: time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC),
			}); err != nil {
				t.Fatal(err)
			}
			o := &Orchestrator{cfg: Config{Project: scheduler.ProjectCandidate{ID: "detent"}}, validatorMemo: memo}
			_, ok := o.loadValidatorVerdict(t.Context(), issue, identity)
			if ok != tt.want {
				t.Fatalf("loaded failed memo = %t, want %t", ok, tt.want)
			}
		})
	}
}

func TestValidatorProvenanceFailureStaysRetryable(t *testing.T) {
	t.Parallel()
	issue := connector.Issue{ID: "issue-220", Identifier: "digitaldrywood/pyroapex-mobile#218",
		PullRequest: &connector.PullRequest{Number: 220, BaseSHA: "base-220", HeadSHA: "head-220"}}
	cfg := autoPromoteValidatorTestConfig()
	cfg.AutoPromote.Gate.Validator.MaxAttempts = 1
	now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	o := &Orchestrator{cfg: cfg, validator: &autoPromoteTickValidator{err: connector.NewRetryableError("validator PR file list differs from patch")},
		validatorRuns: map[string]Running{}, validatorResults: map[string]validatorStageResult{}, validatorFailures: map[string]validatorStageFailure{},
		now: func() time.Time { return now }, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	state := newState(cfg)
	o.startValidatorStage(t.Context(), &state, issue, now)
	o.validatorWG.Wait()
	if _, _, ready := o.validatorStageResult(t.Context(), issue); ready {
		t.Fatal("provenance failure became a routable validator verdict")
	}
	failure, ok := o.validatorFailures[validatorStageIdentityForIssue(issue).Key]
	if !ok || failure.NextRetryAt.IsZero() {
		t.Fatalf("retryable provenance failure = %#v, present=%t", failure, ok)
	}
}

func TestValidatorDiffFetchFailureUsesInstancePath(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		err       error
		retryable bool
	}{
		{name: "401", err: &githubconnector.StatusError{StatusCode: http.StatusUnauthorized, Err: githubconnector.ErrAuthenticationFailed}},
		{name: "403", err: &githubconnector.StatusError{StatusCode: http.StatusForbidden, Err: githubconnector.ErrAuthenticationFailed}},
		{name: "404", err: &githubconnector.StatusError{StatusCode: http.StatusNotFound, Err: githubconnector.ErrNotFound}},
		{name: "500", err: &githubconnector.StatusError{StatusCode: http.StatusInternalServerError, Err: githubconnector.ErrTransient}, retryable: true},
		{name: "timeout", err: fmt.Errorf("%w: %w", githubconnector.ErrTransient, context.DeadlineExceeded), retryable: true},
		{name: "rate limit", err: &githubconnector.StatusError{StatusCode: http.StatusTooManyRequests, Err: githubconnector.ErrRateLimited}, retryable: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			issue := connector.Issue{ID: "issue-diff-fetch", Identifier: "digitaldrywood/detent#3150",
				PullRequest: &connector.PullRequest{Number: 3151, BaseSHA: "base", HeadSHA: "head"}}
			memo := &validatorMemoFixture{}
			cfg := autoPromoteValidatorTestConfig()
			cfg.AutoPromote.Gate.Validator.MaxAttempts = 1
			validator := &autoPromoteTickValidator{}
			var logs strings.Builder
			orch := &Orchestrator{cfg: cfg, connector: &validatorDiffFailureConnector{autoPromoteTickConnector: &autoPromoteTickConnector{}, err: tt.err}, validator: validator,
				validatorMemo: memo, logger: slog.New(slog.NewTextHandler(&logs, nil))}
			state := newState(cfg)
			orch.startValidatorStage(t.Context(), &state, issue, time.Now())
			orch.validatorWG.Wait()
			if got := len(validator.Requests()); got != 0 {
				t.Fatalf("validator requests = %d, want none after diff fetch failure", got)
			}
			if result, _, ready := orch.validatorStageResult(t.Context(), issue); ready {
				t.Fatalf("diff fetch failure became a validator verdict: %#v", result)
			}
			identity := validatorStageIdentityForIssue(issue)
			_, hasRetry := orch.validatorFailures[identity.Key]
			if hasRetry != tt.retryable {
				t.Fatalf("issue-local validator retry = %t, want %t", hasRetry, tt.retryable)
			}
			verdict, memoErr := memo.ValidatorVerdict(t.Context(), store.ValidatorVerdictKey{ProjectID: "detent", IssueID: issue.ID, HeadSHA: identity.HeadSHA})
			if tt.retryable {
				if memoErr != nil || verdict.NextRetryAt == nil {
					t.Fatalf("transient fetch failure memo = %#v, error = %v, want retry deadline", verdict, memoErr)
				}
				if strings.Contains(logs.String(), "validator infrastructure failure") {
					t.Fatalf("transient fetch failure used instance failure path: %s", logs.String())
				}
			} else {
				if !errors.Is(memoErr, store.ErrNotFound) {
					t.Fatalf("permanent fetch failure persisted validator memo = %#v, error = %v", verdict, memoErr)
				}
				if !strings.Contains(logs.String(), "validator infrastructure failure") {
					t.Fatalf("permanent fetch failure did not use instance failure path: %s", logs.String())
				}
			}
		})
	}
}

func TestValidatorRetryDeadlineSurvivesReloadWithOneMaxAttempt(t *testing.T) {
	t.Parallel()
	issue := connector.Issue{ID: "issue-retry-reload", Identifier: "digitaldrywood/detent#3150",
		PullRequest: &connector.PullRequest{Number: 3151, BaseSHA: "base", HeadSHA: "head"}}
	memo := openValidatorMemoStore(t)
	cfg := autoPromoteValidatorTestConfig()
	cfg.AutoPromote.Gate.Validator.MaxAttempts = 1
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	validator := &autoPromoteTickValidator{err: connector.NewRetryableError("validator PR file list differs from patch")}
	first := &Orchestrator{cfg: cfg, validator: validator, validatorMemo: memo,
		now: func() time.Time { return now }, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	state := newState(cfg)
	first.startValidatorStage(t.Context(), &state, issue, now)
	first.validatorWG.Wait()
	identity := validatorStageIdentityForIssue(issue)
	deadline := first.validatorFailures[identity.Key].NextRetryAt
	if deadline.IsZero() {
		t.Fatal("first retry deadline is zero")
	}
	verdict, err := memo.ValidatorVerdict(t.Context(), store.ValidatorVerdictKey{ProjectID: "detent", IssueID: issue.ID, HeadSHA: identity.HeadSHA})
	if err != nil {
		t.Fatal(err)
	}
	if verdict.FailureAttempts != 0 || verdict.NextRetryAt == nil || !verdict.NextRetryAt.Equal(deadline) {
		t.Fatalf("persisted retry = attempts %d, deadline %v, want 0 and %s", verdict.FailureAttempts, verdict.NextRetryAt, deadline)
	}
	reloaded := &Orchestrator{cfg: cfg, validator: validator, validatorMemo: memo,
		now: func() time.Time { return now.Add(time.Second) }, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if result, _, ready := reloaded.validatorStageResult(t.Context(), issue); ready {
		t.Fatalf("retryable failure became a verdict after reload: %#v", result)
	}
	failure, ok := reloaded.validatorFailures[identity.Key]
	if !ok || !failure.NextRetryAt.Equal(deadline) {
		t.Fatalf("reloaded failure = %#v, present=%t, want deadline %s", failure, ok, deadline)
	}
	reloaded.startValidatorStage(t.Context(), &state, issue, now.Add(time.Second))
	reloaded.validatorWG.Wait()
	if got := len(validator.Requests()); got != 1 {
		t.Fatalf("validator requests before persisted deadline = %d, want 1", got)
	}
}

type validatorDiffFailureConnector struct {
	*autoPromoteTickConnector
	err error
}

func (c *validatorDiffFailureConnector) PullRequestValidationDiff(context.Context, connector.Issue) (connector.ValidationDiff, error) {
	return connector.ValidationDiff{}, c.err
}

func TestTickAutoPromoteUsesPersistedValidatorVerdictAfterRestart(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	memo := openValidatorMemoStore(t)
	now := time.Date(2026, 6, 14, 10, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	cfg := autoPromoteValidatorTestConfig()
	issue := autoPromoteTickIssue("issue-validator-restart", []string{"enhancement"}, &connector.PullRequest{
		Number:                 858,
		URL:                    "https://github.test/digitaldrywood/detent/pull/858",
		BranchName:             "detent/digitaldrywood_detent_858",
		HeadSHA:                "head-validator-restart",
		BaseSHA:                "base-validator-restart",
		State:                  "OPEN",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
	})
	validator := &autoPromoteTickValidator{
		result: gate.ValidatorResult{
			Submitted:  true,
			Verdict:    gate.ValidatorVerdictPass,
			Score:      0.94,
			Summary:    "Stored validator result.",
			Repository: "digitaldrywood/detent", PRNumber: 858, BaseSHA: "base-validator-restart", HeadSHA: "head-validator-restart", DiffDigest: "digest-restart", DiffFiles: []string{"README.md"},
			Findings: []gate.Finding{{
				Severity: "p2",
				Body:     "non-blocking note",
				Path:     "internal/orchestrator/autopromote_tick.go",
				Line:     12,
			}},
		},
	}
	orch := &Orchestrator{
		cfg:           cfg,
		connector:     &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}},
		validator:     validator,
		validatorMemo: memo,
		logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time {
			return now
		},
	}
	state := newState(cfg)
	orch.tick(ctx, &state, now)
	waitForValidatorRequests(t, validator, 1)
	waitForPersistedValidatorVerdict(t, memo, store.ValidatorVerdictKey{
		ProjectID: "detent",
		IssueID:   issue.ID,
		HeadSHA:   "head-validator-restart",
	})

	restartedValidator := &autoPromoteTickValidator{err: errors.New("validator should not dispatch")}
	restartedTracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	restarted := &Orchestrator{
		cfg:           cfg,
		connector:     restartedTracker,
		validator:     restartedValidator,
		validatorMemo: memo,
		logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time {
			return now.Add(time.Minute)
		},
	}
	restartedState := newState(cfg)
	mergingSlot := dispatchTestIssue("issue-validator-restart-merging-slot", "Merging")
	restartedState.Running[mergingSlot.ID] = Running{Issue: mergingSlot}
	restarted.tick(ctx, &restartedState, now.Add(time.Minute))

	if got := restartedValidator.Requests(); len(got) != 0 {
		t.Fatalf("validator requests after restart = %#v, want none", got)
	}
	if got, want := restartedTracker.updates, []autoPromoteTickUpdate{{issueID: issue.ID, state: "Merging"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("updates after restart = %#v, want %#v", got, want)
	}
	if len(restartedTracker.prComments) != 1 {
		t.Fatalf("pull request comments after restart = %#v, want one validator result comment", restartedTracker.prComments)
	}
	for _, fragment := range []string{"Validator verdict: pass", "score: 0.94", "Stored validator result.", "non-blocking note", "reviewed PR: digitaldrywood/detent#858", "diff SHA-256: digest-restart", "reviewed files: README.md"} {
		if !strings.Contains(restartedTracker.prComments[0].body, fragment) {
			t.Fatalf("pull request comment %q missing %q", restartedTracker.prComments[0].body, fragment)
		}
	}
}

func TestTickAutoPromoteValidatorVerdictHeadSHAInvalidatesMemo(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	memo := &validatorMemoFixture{}
	now := time.Date(2026, 6, 14, 10, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	cfg := autoPromoteValidatorTestConfig()
	issue := autoPromoteTickIssue("issue-validator-new-head", []string{"enhancement"}, &connector.PullRequest{
		Number:                 859,
		URL:                    "https://github.test/digitaldrywood/detent/pull/859",
		BranchName:             "detent/digitaldrywood_detent_859",
		HeadSHA:                "head-validator-old",
		State:                  "OPEN",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
	})
	if err := memo.RecordValidatorVerdict(ctx, store.ValidatorVerdict{
		ProjectID:  "detent",
		IssueID:    issue.ID,
		HeadSHA:    "head-validator-old",
		Identifier: issue.Identifier,
		Submitted:  true,
		Verdict:    gate.ValidatorVerdictPass,
		Score:      0.99,
		RecordedAt: now.Add(-time.Minute),
		UpdatedAt:  now.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("RecordValidatorVerdict() error = %v", err)
	}

	fresh := cloneIssue(issue)
	fresh.PullRequest.HeadSHA = "head-validator-new"
	validator := &autoPromoteTickValidator{
		result: gate.ValidatorResult{
			Submitted: true,
			Verdict:   gate.ValidatorVerdictPass,
			Score:     0.91,
		},
	}
	orch := &Orchestrator{
		cfg:           cfg,
		connector:     &autoPromoteTickConnector{stateIssues: []connector.Issue{fresh}},
		validator:     validator,
		validatorMemo: memo,
		logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time {
			return now
		},
	}
	state := newState(cfg)
	orch.tick(ctx, &state, now)

	orch.validatorWG.Wait()
	requests := validator.Requests()
	if len(requests) != 1 {
		t.Fatalf("validator requests = %d, want 1", len(requests))
	}
	if requests[0].Issue.PullRequest == nil || requests[0].Issue.PullRequest.HeadSHA != "head-validator-new" {
		t.Fatalf("validator request head SHA = %#v, want new head", requests[0].Issue.PullRequest)
	}
	waitForValidatorResult(t, orch, fresh)
}

func TestTickAutoPromoteValidatorFailureBackoff(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clock := newAutoPromoteTickClock(time.Date(2026, 6, 14, 10, 0, 0, 0, time.UTC))
	oldReview := clock.Now().Add(-20 * time.Minute)
	cfg := autoPromoteValidatorTestConfig()
	cfg.FailureRetryBaseDelay = 30 * time.Second
	cfg.MaxRetryBackoff = 2 * time.Minute
	issue := autoPromoteTickIssue("issue-validator-backoff", []string{"enhancement"}, &connector.PullRequest{
		Number:                 860,
		URL:                    "https://github.test/digitaldrywood/detent/pull/860",
		BranchName:             "detent/digitaldrywood_detent_860",
		HeadSHA:                "head-validator-backoff",
		State:                  "OPEN",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
	})
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	validator := &autoPromoteTickValidator{err: errors.New("validator unavailable")}
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		validator: validator,
		logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		now:       clock.Now,
	}
	state := newState(cfg)

	orch.tick(ctx, &state, clock.Now())
	waitForValidatorRequests(t, validator, 1)
	failure := waitForValidatorFailure(t, orch, issue, 1)
	if got, want := failure.NextRetryAt, clock.Now().Add(30*time.Second); !got.Equal(want) {
		t.Fatalf("NextRetryAt = %s, want %s", got, want)
	}

	immediate := clock.Now().Add(time.Second)
	clock.Set(immediate)
	orch.tick(ctx, &state, immediate)
	if got := len(validator.Requests()); got != 1 {
		t.Fatalf("validator requests during backoff = %d, want 1", got)
	}

	resumeAt := failure.NextRetryAt
	clock.Set(resumeAt)
	orch.tick(ctx, &state, resumeAt)
	waitForValidatorRequests(t, validator, 2)
}

func TestTickAutoPromoteValidatorFailureExhaustionRoutesRework(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	memo := &validatorMemoFixture{}
	clock := newAutoPromoteTickClock(time.Date(2026, 7, 13, 11, 0, 0, 0, time.UTC))
	cfg := autoPromoteValidatorTestConfig()
	cfg.FailureRetryBaseDelay = time.Second
	cfg.MaxRetryBackoff = time.Second
	issue := autoPromoteTickIssue("issue-validator-exhausted", []string{"bug"}, &connector.PullRequest{
		Number:     1298,
		URL:        "https://github.test/digitaldrywood/detent/pull/1298",
		BranchName: "detent/digitaldrywood_detent_1298",
		BaseSHA:    "base-validator-exhausted",
		HeadSHA:    "head-validator-exhausted",
		State:      "OPEN",
		CIStatus:   "success",
	})
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	validator := &autoPromoteTickValidator{err: errors.New("validator returned no output")}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:           cfg,
		connector:     tracker,
		validator:     validator,
		validatorMemo: memo,
		logger:        slog.New(slog.NewTextHandler(&logs, nil)),
		now:           clock.Now,
	}
	state := newState(cfg)
	key := store.ValidatorVerdictKey{
		ProjectID: "detent",
		IssueID:   issue.ID,
		HeadSHA:   issue.PullRequest.HeadSHA,
	}

	orch.tick(ctx, &state, clock.Now())
	failure := waitForValidatorFailure(t, orch, issue, 1)
	first := waitForPersistedValidatorFailure(t, memo, key, 1)
	if first.Verdict != gate.ValidatorVerdictError || first.Submitted || first.NextRetryAt == nil {
		t.Fatalf("first persisted validator failure = %#v", first)
	}
	if first.Repository != "digitaldrywood/detent" || first.PRNumber == nil || *first.PRNumber != 1298 || first.BaseSHA != issue.PullRequest.BaseSHA {
		t.Fatalf("failed validator memo lacks PR provenance: %#v", first)
	}

	clock.Set(failure.NextRetryAt)
	orch.tick(ctx, &state, clock.Now())
	failure = waitForValidatorFailure(t, orch, issue, 2)
	waitForPersistedValidatorFailure(t, memo, key, 2)

	clock.Set(failure.NextRetryAt)
	orch.tick(ctx, &state, clock.Now())
	orch.validatorWG.Wait()
	waitForValidatorRequests(t, validator, gate.DefaultValidatorMaxAttempts)
	waitForValidatorResult(t, orch, issue)
	exhausted := waitForPersistedValidatorFailure(t, memo, key, gate.DefaultValidatorMaxAttempts)
	if exhausted.NextRetryAt != nil {
		t.Fatalf("exhausted validator retry_at = %s, want nil", exhausted.NextRetryAt)
	}

	clock.Set(clock.Now().Add(time.Second))
	orch.tick(ctx, &state, clock.Now())
	if got, want := tracker.updates, []autoPromoteTickUpdate{{issueID: issue.ID, state: "Rework"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("updates = %#v, want %#v", got, want)
	}
	for _, fragment := range []string{
		"validator stage failed; retry scheduled",
		"validator stage retries exhausted",
		"issue_id=issue-validator-exhausted",
		"pull_request=1298",
		"validator returned no output",
	} {
		if !strings.Contains(logs.String(), fragment) {
			t.Fatalf("logs missing %q:\n%s", fragment, logs.String())
		}
	}
	if len(tracker.prComments) != 1 || !strings.Contains(tracker.prComments[0].body, "Validator verdict: error") {
		t.Fatalf("pull request comments = %#v, want validator error", tracker.prComments)
	}
}

func TestTickAutoPromoteRecordsValidatorReworkHandoff(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 14, 11, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 10 * time.Minute,
			Gate: gate.Config{
				Kind: gate.KindCommand,
				Validator: gate.ValidatorConfig{
					Enabled:  true,
					MinScore: 0.8,
					BlockOn:  []string{"p1"},
				},
			},
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	issue := autoPromoteTickIssue("issue-validator-rework", []string{"enhancement"}, &connector.PullRequest{
		Number:                 856,
		URL:                    "https://github.test/digitaldrywood/detent/pull/856",
		BranchName:             "detent/digitaldrywood_detent_856",
		HeadSHA:                "head-validator-rework",
		State:                  "OPEN",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
	})
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	validator := &autoPromoteTickValidator{
		result: gate.ValidatorResult{
			Submitted: true,
			Verdict:   gate.ValidatorVerdictRework,
			Score:     0.42,
			Summary:   "Missing deterministic rework context.",
			Findings: []gate.Finding{{
				Severity: "p1",
				Body:     "Prior validator finding is absent from rework prompt.",
				Path:     "internal/runner/prompt.go",
				Line:     44,
			}},
		},
	}
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		validator: validator,
		logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	state := newState(cfg)
	orch.tick(context.Background(), &state, now)
	waitForValidatorRequests(t, validator, 1)
	waitForValidatorResult(t, orch, issue)
	orch.tick(context.Background(), &state, now.Add(time.Second))

	if got, want := tracker.updates, []autoPromoteTickUpdate{{issueID: "issue-validator-rework", state: "Rework"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("updates = %#v, want %#v", got, want)
	}
	handoff, ok := state.PriorAttempts[issue.ID]
	if !ok {
		t.Fatalf("PriorAttempts[%q] missing", issue.ID)
	}
	if handoff.Source != "auto_promote" || handoff.Reason != string(AutoPromoteReasonValidatorBlockedSeverity) {
		t.Fatalf("handoff = %#v, want auto_promote validator_blocked_severity", handoff)
	}
	if handoff.Validator.Verdict != gate.ValidatorVerdictRework || handoff.Validator.Score != 0.42 {
		t.Fatalf("handoff validator = %#v", handoff.Validator)
	}
	if len(handoff.Validator.Findings) != 1 || handoff.Validator.Findings[0].Path != "internal/runner/prompt.go" || handoff.Validator.Findings[0].Line != 44 {
		t.Fatalf("handoff findings = %#v", handoff.Validator.Findings)
	}
}

func TestRunDrainsInFlightValidatorStageOnShutdown(t *testing.T) {
	t.Parallel()

	oldReview := time.Now().Add(-20 * time.Minute)
	issue := autoPromoteTickIssue("issue-validator-shutdown", []string{"bug"}, &connector.PullRequest{
		Number:                 826,
		URL:                    "https://github.test/digitaldrywood/detent/pull/826",
		BranchName:             "detent/digitaldrywood_detent_826",
		HeadSHA:                "head-validator-shutdown",
		State:                  "OPEN",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
	})
	runningIssue := dispatchTestIssue("issue-running-shutdown", "Todo")
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue, runningIssue}}
	runner := newBlockingAutoPromoteValidatorRunner()
	t.Cleanup(runner.Release)
	globalGate := scheduler.NewGlobalDispatchGate(scheduler.NewStrictPriority(scheduler.Config{Capacity: 1}))

	orch, err := New(Config{
		PollInterval:        time.Hour,
		MaxConcurrentAgents: 1,
		Project:             scheduler.ProjectCandidate{ID: "alpha"},
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 10 * time.Minute,
			Gate: gate.Config{
				Kind: gate.KindCommand,
				Validator: gate.ValidatorConfig{
					Enabled: true,
				},
			},
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	}, Dependencies{
		Connector:          tracker,
		Runner:             runner,
		GlobalDispatchGate: globalGate,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- orch.Run(runCtx)
	}()

	select {
	case request := <-runner.started:
		if request.Issue.ID != issue.ID {
			t.Fatalf("validator issue ID = %q, want %q", request.Issue.ID, issue.ID)
		}
	case <-t.Context().Done():
		t.Fatal("validator did not start")
	}
	select {
	case request := <-runner.runStarted:
		if request.Issue.ID != runningIssue.ID {
			t.Fatalf("run issue ID = %q, want %q", request.Issue.ID, runningIssue.ID)
		}
	case <-t.Context().Done():
		t.Fatal("worker run did not start")
	}

	cancel()

	select {
	case <-runner.canceled:
	case <-t.Context().Done():
		t.Fatal("validator did not observe shutdown cancellation")
	}
	waitForGlobalDispatchSlot(t, globalGate, "bravo")

	select {
	case err := <-runDone:
		t.Fatalf("Run() returned before validator exited: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	runner.Release()

	select {
	case <-runner.done:
	case <-t.Context().Done():
		t.Fatal("validator did not exit")
	}

	select {
	case err := <-runDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run() error = %v, want context canceled", err)
		}
	case <-t.Context().Done():
		t.Fatal("Run() did not return after validator exited")
	}
}

func TestTickAutoPromoteLoadsValidatorVerdictAfterWorkpadHydration(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	memo := &validatorMemoFixture{}
	now := time.Date(2026, 9, 13, 15, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	cfg := autoPromoteValidatorTestConfig()
	issue := autoPromoteTickIssue("issue-validator-after-workpad", []string{"bug"}, &connector.PullRequest{
		Number:                 2530,
		URL:                    "https://github.test/digitaldrywood/detent/pull/2530",
		BranchName:             "detent/digitaldrywood_detent_2530",
		HeadSHA:                "head-validator-after-workpad",
		BaseSHA:                "base-validator-after-workpad",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
	})
	issue.BlockedBy = []connector.BlockedRef{{Identifier: "digitaldrywood/detent#2529"}}
	// The snapshot already carries the workpad, so the first evaluation is a
	// workpad blocker and the validator stage is only reached after hydration.
	issue.Comments = []connector.IssueComment{{
		Body: "## Codex Workpad\n\n### Blockers\n- Blocked by: #2529\n\n### Validation\n- make check-fast passed.",
	}}
	if err := memo.RecordValidatorVerdict(ctx, store.ValidatorVerdict{
		ProjectID:     "detent",
		IssueID:       issue.ID,
		HeadSHA:       issue.PullRequest.HeadSHA,
		Repository:    "digitaldrywood/detent",
		PRNumber:      new(int64(2530)),
		BaseSHA:       issue.PullRequest.BaseSHA,
		DiffDigest:    "digest-after-workpad",
		ContextDigest: validatorStageIdentityForIssue(issue, cfg.AutoPromote.Gate).ContextDigest,
		DiffFiles:     []string{"README.md"},
		Submitted:     true,
		Verdict:       gate.ValidatorVerdictPass,
		Score:         0.96,
		Summary:       "acceptance satisfied",
		Commented:     true,
		RecordedAt:    now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("RecordValidatorVerdict() error = %v", err)
	}
	state := newState(cfg)
	tracker := &autoPromoteTickConnector{
		stateIssues: []connector.Issue{issue},
		resolvedIssues: []connector.Issue{{
			ID:         "issue-2529",
			Identifier: "digitaldrywood/detent#2529",
			State:      "Done",
		}},
	}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:           cfg,
		connector:     tracker,
		validatorMemo: memo,
		logger:        slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
		now:           func() time.Time { return now },
	}

	result := orch.autoPromoteHumanReviewIssues(ctx, &state, []connector.Issue{issue}, now)

	if got, want := tracker.updates, []autoPromoteTickUpdate{{issueID: issue.ID, state: "Merging"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("updates = %#v, want %#v\nlogs:\n%s", got, want, logs.String())
	}
	if _, ok := result.transitioned[issue.ID]; !ok {
		t.Fatalf("transitioned = %#v, want %s", result.transitioned, issue.ID)
	}
	if strings.Contains(logs.String(), "reason=validator_missing") {
		t.Fatalf("stored verdict was not consulted after workpad hydration:\n%s", logs.String())
	}
}
