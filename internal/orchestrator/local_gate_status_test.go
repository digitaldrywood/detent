package orchestrator

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
)

type localGateStatusConnector struct {
	connector.Connector
	posted   []string
	postErr  error
	hydrated int
	hydrate  func(connector.Issue) connector.Issue
}

func (c *localGateStatusConnector) PostCommitStatus(_ context.Context, repository, sha, statusContext, _ string) error {
	if c.postErr != nil {
		return c.postErr
	}
	c.posted = append(c.posted, repository+"@"+sha+"="+statusContext)
	return nil
}

func (c *localGateStatusConnector) HydratePullRequest(_ context.Context, issue connector.Issue) (connector.Issue, error) {
	c.hydrated++
	if c.hydrate != nil {
		return c.hydrate(issue), nil
	}
	issue.Title = "refreshed"
	return issue, nil
}

func TestPostValidatedGateStatusOnlyForTheValidatedHead(t *testing.T) {
	t.Parallel()

	head := strings.Repeat("a", 40)
	other := strings.Repeat("b", 40)
	tests := []struct {
		name          string
		localStatus   string
		validatedHead string
		validatedRun  string
		prHead        string
		prChecks      []connector.PullRequestCheck
		prRequired    []connector.PullRequestCheck
		postErr       error
		wantPosted    []string
		wantRefreshed bool
		wantErr       bool
	}{
		{name: "missing owned required status", localStatus: "local-gate", validatedHead: head, prHead: head, prRequired: []connector.PullRequestCheck{{Name: "local-gate", Status: "missing", Conclusion: "missing"}}, wantPosted: []string{"example/repo@" + head + "=local-gate"}, wantRefreshed: true},
		{name: "validated current head", localStatus: "local-gate", validatedHead: head, prHead: head, wantPosted: []string{"example/repo@" + head + "=local-gate"}, wantRefreshed: true},
		{name: "head changed after validation", localStatus: "local-gate", validatedHead: head, prHead: other},
		{name: "gate not run by Detent", localStatus: "local-gate", validatedHead: "", prHead: head},
		{name: "no local status configured", localStatus: "", validatedHead: head, prHead: head},
		{name: "gate command changed after validation", localStatus: "local-gate", validatedHead: head, validatedRun: "make lint", prHead: head},
		{name: "success already on the head", localStatus: "local-gate", validatedHead: head, prHead: head, prChecks: []connector.PullRequestCheck{{Name: "local-gate", Status: "success", Conclusion: "success"}}},
		{name: "pending status on the head", localStatus: "local-gate", validatedHead: head, prHead: head, prChecks: []connector.PullRequestCheck{{Name: "local-gate", Status: "pending", Conclusion: "pending"}}, wantPosted: []string{"example/repo@" + head + "=local-gate"}, wantRefreshed: true},
		{name: "post fails", localStatus: "local-gate", validatedHead: head, prHead: head, postErr: errors.New("forbidden"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fake := &localGateStatusConnector{postErr: tt.postErr}
			cfg := Config{}
			cfg.AutoPromote.Gate = gate.Config{Kind: gate.KindCommand, Run: "make check-fast", LocalStatus: tt.localStatus}
			orch := &Orchestrator{cfg: cfg, connector: fake, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			issue := connector.Issue{ID: "1", Identifier: "example/repo#7", PRRepository: "example/repo", PullRequest: &connector.PullRequest{Number: 7, HeadSHA: tt.prHead, Checks: tt.prChecks, RequiredCheckFailures: tt.prRequired}}

			if tt.prRequired != nil {
				if missing := mergeWorkerMissingRequiredChecks(issue, tt.localStatus); len(missing) != 0 {
					t.Fatalf("owned context entered missing-check accounting: %v", missing)
				}
				if mergeWorkerMissingRequiredChecksPropagating(issue, 1, tt.localStatus) {
					t.Fatal("owned context waited for external propagation")
				}
				if pending := mergeWorkerCurrentHeadCIPendingChecks(issue, tt.localStatus); len(pending) != 0 {
					t.Fatalf("owned context entered current-head CI wait: %v", pending)
				}
			}
			event := runpkg.Completion{Result: runpkg.RunResult{GateValidatedHead: tt.validatedHead, GateValidatedRun: tt.validatedRun}}
			if tt.validatedRun == "" && tt.validatedHead != "" {
				event.Result.GateValidatedRun = "make check-fast"
			}

			got, err := orch.postValidatedGateStatus(context.Background(), fake, event, issue)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if strings.Join(fake.posted, ",") != strings.Join(tt.wantPosted, ",") {
				t.Fatalf("posted = %v, want %v", fake.posted, tt.wantPosted)
			}
			if refreshed := got.Title == "refreshed"; refreshed != tt.wantRefreshed || (fake.hydrated == 1) != tt.wantRefreshed {
				t.Fatalf("refreshed = %v (hydrations %d), want %v", refreshed, fake.hydrated, tt.wantRefreshed)
			}
		})
	}
}

func TestRevisionBoundMergeSkipsGateStatusWhenTargetChanges(t *testing.T) {
	t.Parallel()

	head := strings.Repeat("a", 40)
	now := time.Date(2026, 12, 4, 4, 0, 0, 0, time.UTC)
	baseIssue := func() connector.Issue {
		return connector.Issue{
			ID:           "issue-1",
			Identifier:   "example/repo#7",
			State:        "Merging",
			PRRepository: "example/repo",
			PullRequest: &connector.PullRequest{
				Number:         7,
				HeadSHA:        head,
				BaseRepository: "example/repo",
				BaseRef:        "develop",
				State:          "open",
				MergeableState: "clean",
			},
		}
	}

	tests := []struct {
		name        string
		mutate      func(*connector.Issue)
		wantHandled bool
		wantPosted  []string
		wantCIWait  bool
	}{
		{
			name: "relinked repository with same head",
			mutate: func(issue *connector.Issue) {
				issue.PRRepository = "other/repo"
				issue.PullRequest.BaseRepository = "other/repo"
			},
			wantHandled: true,
			wantCIWait:  true,
		},
		{
			name: "relinked pull request number with same head",
			mutate: func(issue *connector.Issue) {
				issue.PullRequest.Number = 8
			},
			wantHandled: true,
			wantCIWait:  true,
		},
		{
			name: "retargeted base repository with same head",
			mutate: func(issue *connector.Issue) {
				issue.PullRequest.BaseRepository = "other/repo"
			},
			wantHandled: true,
			wantCIWait:  true,
		},
		{
			name: "retargeted base ref with same head",
			mutate: func(issue *connector.Issue) {
				issue.PullRequest.BaseRef = "release"
			},
			wantHandled: true,
			wantCIWait:  true,
		},
		{
			name: "relinked repository after leaving merging",
			mutate: func(issue *connector.Issue) {
				issue.State = "Rework"
				issue.PRRepository = "other/repo"
				issue.PullRequest.BaseRepository = "other/repo"
			},
			wantHandled: false,
		},
		{
			name:        "matching merge target posts local gate status",
			wantHandled: true,
			wantPosted:  []string{"example/repo@" + head + "=local-gate"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			original := baseIssue()
			refreshed := baseIssue()
			if tt.mutate != nil {
				tt.mutate(&refreshed)
			}
			fake := &localGateStatusConnector{
				Connector: &backendCapacityTestConnector{},
				hydrate: func(connector.Issue) connector.Issue {
					return cloneIssue(refreshed)
				},
			}
			cfg := normalizeConfig(Config{
				ActiveStates:   []string{"Todo", "In Progress", "Merging", "Rework"},
				TerminalStates: []string{"Done"},
				AutoPromote: AutoPromoteConfig{
					Gate: gate.Config{Kind: gate.KindCommand, Run: "make check-fast", LocalStatus: "local-gate"},
				},
			})
			orch := &Orchestrator{
				cfg:       cfg,
				connector: fake,
				logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
				now:       func() time.Time { return now },
			}
			state := newState(cfg)
			running := Running{
				Issue:        cloneIssue(original),
				Mode:         runpkg.RunModeMerge,
				mergeControl: true,
				StartedAt:    now.Add(-time.Minute),
			}
			state.Running[original.ID] = running
			event := runpkg.Completion{
				IssueID:     original.ID,
				CompletedAt: now,
				Request:     runpkg.RunRequest{Issue: cloneIssue(original), Mode: runpkg.RunModeMerge},
				Result: runpkg.RunResult{
					Output:            runpkg.RunOutputMergeFastPathClean,
					GateValidatedHead: head,
					GateValidatedRun:  "make check-fast",
				},
			}

			handled := orch.completeProgrammaticMergeWorkerResult(t.Context(), &state, event, running, cloneIssue(original))
			if handled != tt.wantHandled {
				t.Fatalf("handled = %t, want %t", handled, tt.wantHandled)
			}
			if strings.Join(fake.posted, ",") != strings.Join(tt.wantPosted, ",") {
				t.Fatalf("posted = %v, want %v", fake.posted, tt.wantPosted)
			}
			retry, hasRetry := state.Retry[original.ID]
			if tt.wantCIWait && (!hasRetry || retry.Wait.Kind != retryWaitCurrentHeadCI) {
				t.Fatalf("retry = %+v (present=%t), want current-head CI wait", retry, hasRetry)
			}
		})
	}
}
