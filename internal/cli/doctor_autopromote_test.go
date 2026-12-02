package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
)

func TestCheckDoctorAutoPromote(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 12, 12, 0, 0, 0, time.UTC)
	oldActivity := now.Add(-20 * time.Minute)
	prNumber := 42
	waitingIssue := doctorAutoPromoteIssue("issue-ci", &connector.PullRequest{
		Number:           41,
		URL:              "https://github.test/pull/41",
		State:            "OPEN",
		CIStatus:         "fail",
		CodexReviewState: "COMMENTED",
	})
	missingReviewIssue := doctorAutoPromoteIssue("issue-review", &connector.PullRequest{
		Number:   43,
		URL:      "https://github.test/pull/43",
		State:    "OPEN",
		CIStatus: "success",
	})
	conflictingIssue := doctorAutoPromoteIssue("issue-conflicting", &connector.PullRequest{
		Number:         45,
		URL:            "https://github.test/pull/45",
		State:          "OPEN",
		MergeableState: "dirty",
	})
	linkedWithoutMetadata := doctorAutoPromoteIssue("issue-missing-pr", nil)
	linkedWithoutMetadata.PRNumber = &prNumber
	readyIssue := doctorAutoPromoteIssue("issue-ready", &connector.PullRequest{
		Number:                 44,
		URL:                    "https://github.test/pull/44",
		State:                  "OPEN",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldActivity,
	})
	mergedWithoutReview := doctorAutoPromoteIssue("issue-merged-missing-review", &connector.PullRequest{
		Number: 46,
		URL:    "https://github.test/pull/46",
		State:  "MERGED",
	})
	mergedWithReview := doctorAutoPromoteIssue("issue-merged-reviewed", &connector.PullRequest{
		Number:           47,
		URL:              "https://github.test/pull/47",
		State:            "MERGED",
		CodexReviewState: "COMMENTED",
	})

	tests := []struct {
		name        string
		cfg         workflowconfig.Config
		connector   *fakeDoctorAutoPromoteConnector
		want        doctorStatus
		wantDetails []string
	}{
		{
			name:        "disabled",
			cfg:         validDoctorWorkflow("/repo"),
			want:        doctorOK,
			wantDetails: []string{"review-flow=review-gate", "auto_promote.enabled=false"},
		},
		{
			name: "human review observed state is not required",
			cfg: func() workflowconfig.Config {
				cfg := validDoctorAutoPromoteWorkflow()
				cfg.Tracker.ObservedStates = []string{"Blocked"}
				return cfg
			}(),
			connector:   &fakeDoctorAutoPromoteConnector{},
			want:        doctorOK,
			wantDetails: []string{"sampled 0 Human Review candidate"},
		},
		{
			name: "missing merging active state",
			cfg: func() workflowconfig.Config {
				cfg := validDoctorAutoPromoteWorkflow()
				cfg.Tracker.ActiveStates = []string{"Todo", "In Progress", "Rework"}
				return cfg
			}(),
			want:        doctorFail,
			wantDetails: []string{"tracker.active_states", "Merging"},
		},
		{
			name: "status option verification fails",
			cfg:  validDoctorAutoPromoteWorkflow(),
			connector: &fakeDoctorAutoPromoteConnector{
				verifyErr: errors.New("github status option not found: Human Review maps to Reviewing"),
			},
			want:        doctorFail,
			wantDetails: []string{"status option", "Human Review", "Reviewing"},
		},
		{
			name: "linked pr missing metadata fails",
			cfg:  validDoctorAutoPromoteWorkflow(),
			connector: &fakeDoctorAutoPromoteConnector{
				issues: []connector.Issue{linkedWithoutMetadata},
			},
			want:        doctorFail,
			wantDetails: []string{"missing_pull_request", "linked PR #42", "issue-missing-pr"},
		},
		{
			name: "expected waiting reasons pass with counts",
			cfg:  validDoctorAutoPromoteWorkflow(),
			connector: &fakeDoctorAutoPromoteConnector{
				issues: []connector.Issue{waitingIssue, missingReviewIssue},
			},
			want:        doctorOK,
			wantDetails: []string{"automated_review_missing=1", "ci_not_green=1"},
		},
		{
			name: "conflicting pull request reports merge conflict reason",
			cfg:  validDoctorAutoPromoteWorkflow(),
			connector: &fakeDoctorAutoPromoteConnector{
				issues: []connector.Issue{conflictingIssue},
			},
			want:        doctorOK,
			wantDetails: []string{"merge_conflicts=1", "issue-conflicting", "PR #45", "mergeable=dirty", "reason=merge_conflicts"},
		},
		{
			name: "ready candidate passes with count",
			cfg:  validDoctorAutoPromoteWorkflow(),
			connector: &fakeDoctorAutoPromoteConnector{
				issues: []connector.Issue{readyIssue},
			},
			want:        doctorOK,
			wantDetails: []string{"ready=1"},
		},
		{
			name: "dead automated review producer warns",
			cfg:  validDoctorAutoPromoteWorkflow(),
			connector: &fakeDoctorAutoPromoteConnector{
				mergedIssues: []connector.Issue{mergedWithoutReview},
			},
			want:        doctorWarn,
			wantDetails: []string{"recent merged PR automated reviews=0/1", "producer appears inactive"},
		},
		{
			name: "working automated review producer passes",
			cfg:  validDoctorAutoPromoteWorkflow(),
			connector: &fakeDoctorAutoPromoteConnector{
				mergedIssues: []connector.Issue{mergedWithReview},
			},
			want:        doctorOK,
			wantDetails: []string{"recent merged PR automated reviews=1/1"},
		},
		{
			name: "project state count discrepancy fails",
			cfg:  validDoctorAutoPromoteWorkflow(),
			connector: &fakeDoctorAutoPromoteConnector{
				scan: &connector.IssueStateScan{
					Issues:           []connector.Issue{},
					BoardCounts:      map[string]int{"Human Review": 2},
					EnumeratedCounts: map[string]int{"Human Review": 0},
					ItemsFetched:     1002,
					TotalItems:       1002,
				},
			},
			want:        doctorFail,
			wantDetails: []string{"ProjectV2 items fetched=1002 total=1002", "Human Review counts board=2 enumerated=0", "disagree"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			deps := doctorDeps{}
			if tt.connector != nil {
				deps.autoPromoteConnector = func(workflowconfig.Config) (doctorAutoPromoteConnector, error) {
					return tt.connector, nil
				}
			}
			got := checkDoctorAutoPromote(context.Background(), "alpha", tt.cfg, deps, now)
			if got.Status != tt.want {
				t.Fatalf("Status = %s, want %s: %#v", got.Status, tt.want, got)
			}
			for _, want := range tt.wantDetails {
				if !strings.Contains(got.Detail, want) {
					t.Fatalf("Detail = %q, want containing %q", got.Detail, want)
				}
			}
		})
	}
}

func TestCheckDoctorAutoPromoteWarnsOnInvalidWorkpadStatus(t *testing.T) {
	t.Parallel()

	cfg := validDoctorAutoPromoteWorkflow()
	issue := doctorAutoPromoteIssue("issue-invalid-status", &connector.PullRequest{
		Number:         981,
		URL:            "https://github.test/pull/981",
		State:          "OPEN",
		HeadSHA:        "head-invalid",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	issue.Comments = []connector.IssueComment{{
		URL:  "https://github.test/digitaldrywood/detent/issues/981#issuecomment-1",
		Body: "## Codex Workpad\n\n```detent-status\nschema: 1\nstatus: human-review\nblockers: []\nhuman_action: null\n```",
	}}

	got := checkDoctorAutoPromote(context.Background(), "alpha", cfg, doctorDeps{
		autoPromoteConnector: func(workflowconfig.Config) (doctorAutoPromoteConnector, error) {
			return &fakeDoctorAutoPromoteConnector{issues: []connector.Issue{issue}}, nil
		},
	}, time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC))

	if got.Status != doctorWarn {
		t.Fatalf("Status = %s, want %s: %#v", got.Status, doctorWarn, got)
	}
	for _, want := range []string{
		`workpad_status_invalid=status "human-review"`,
		"workpad_comment_url=https://github.test/digitaldrywood/detent/issues/981#issuecomment-1",
		"one of in_progress, blocked, or complete",
	} {
		if !strings.Contains(got.Detail, want) && !strings.Contains(got.Hint, want) {
			t.Fatalf("check missing %q:\nDetail: %s\nHint: %s", want, got.Detail, got.Hint)
		}
	}
	if len(got.AutoPromoteCandidates) != 1 || !strings.Contains(got.AutoPromoteCandidates[0].WorkpadStatusInvalid, `"human-review"`) {
		t.Fatalf("AutoPromoteCandidates = %#v, want invalid status diagnostic", got.AutoPromoteCandidates)
	}
}

func TestCheckDoctorAutoPromoteCandidateDiagnostics(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 12, 12, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)

	tests := []struct {
		name  string
		issue connector.Issue
		want  doctorAutoPromoteCandidateDiagnostic
	}{
		{
			name: "missing review",
			issue: doctorAutoPromoteIssue("issue-missing-review", &connector.PullRequest{
				Number:   403,
				URL:      "https://github.test/pull/403",
				State:    "OPEN",
				HeadSHA:  "head-missing-review",
				CIStatus: "success",
			}),
			want: doctorAutoPromoteCandidateDiagnostic{
				IssueID:         "issue-missing-review",
				IssueIdentifier: "digitaldrywood/detent#399",
				PRNumber:        403,
				PRURL:           "https://github.test/pull/403",
				PRHeadSHA:       "head-missing-review",
				Reason:          "automated_review_missing",
			},
		},
		{
			name: "stale review",
			issue: doctorAutoPromoteIssue("issue-stale-review", &connector.PullRequest{
				Number:                       411,
				URL:                          "https://github.test/pull/411",
				State:                        "OPEN",
				HeadSHA:                      "head-current",
				CIStatus:                     "success",
				LatestCodexReviewState:       "COMMENTED",
				LatestCodexReviewCommitSHA:   "head-previous",
				LatestCodexReviewSubmittedAt: &oldReview,
			}),
			want: doctorAutoPromoteCandidateDiagnostic{
				IssueID:                      "issue-stale-review",
				IssueIdentifier:              "digitaldrywood/detent#399",
				PRNumber:                     411,
				PRURL:                        "https://github.test/pull/411",
				PRHeadSHA:                    "head-current",
				LatestCodexReviewState:       "COMMENTED",
				LatestCodexReviewCommitSHA:   "head-previous",
				LatestCodexReviewSubmittedAt: &oldReview,
				Reason:                       "stale_automated_review",
			},
		},
		{
			name: "ready current head review",
			issue: doctorAutoPromoteIssue("issue-ready-review", &connector.PullRequest{
				Number:                       398,
				URL:                          "https://github.test/pull/398",
				State:                        "OPEN",
				HeadSHA:                      "head-ready",
				CIStatus:                     "success",
				CodexReviewState:             "COMMENTED",
				CodexReviewSource:            connector.PullRequestReviewSourceSummaryComment,
				CodexReviewSubmittedAt:       &oldReview,
				LatestCodexReviewState:       "COMMENTED",
				LatestCodexReviewCommitSHA:   "head-ready",
				LatestCodexReviewSubmittedAt: &oldReview,
			}),
			want: doctorAutoPromoteCandidateDiagnostic{
				IssueID:                      "issue-ready-review",
				IssueIdentifier:              "digitaldrywood/detent#399",
				PRNumber:                     398,
				PRURL:                        "https://github.test/pull/398",
				PRHeadSHA:                    "head-ready",
				CodexReviewSource:            connector.PullRequestReviewSourceSummaryComment,
				LatestCodexReviewState:       "COMMENTED",
				LatestCodexReviewCommitSHA:   "head-ready",
				LatestCodexReviewSubmittedAt: &oldReview,
				Reason:                       "ready",
			},
		},
		{
			name: "merge conflict",
			issue: doctorAutoPromoteIssue("issue-conflicting", &connector.PullRequest{
				Number:         614,
				URL:            "https://github.test/pull/614",
				State:          "OPEN",
				HeadSHA:        "head-conflicting",
				MergeableState: "dirty",
			}),
			want: doctorAutoPromoteCandidateDiagnostic{
				IssueID:          "issue-conflicting",
				IssueIdentifier:  "digitaldrywood/detent#399",
				PRNumber:         614,
				PRURL:            "https://github.test/pull/614",
				PRHeadSHA:        "head-conflicting",
				PRMergeableState: "dirty",
				Reason:           "merge_conflicts",
			},
		},
		{
			name: "clean green workpad blocker",
			issue: func() connector.Issue {
				issue := doctorAutoPromoteIssue("issue-workpad-blocker", &connector.PullRequest{
					Number:         1480,
					URL:            "https://github.test/pull/1480",
					State:          "OPEN",
					HeadSHA:        "head-workpad",
					MergeableState: "clean",
					CIStatus:       "success",
				})
				issue.Comments = []connector.IssueComment{{
					Body: "## Codex Workpad\n\n```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: Owner approval is still required.\n```",
				}}
				return issue
			}(),
			want: doctorAutoPromoteCandidateDiagnostic{
				IssueID:             "issue-workpad-blocker",
				IssueIdentifier:     "digitaldrywood/detent#399",
				PRNumber:            1480,
				PRURL:               "https://github.test/pull/1480",
				PRHeadSHA:           "head-workpad",
				PRMergeableState:    "clean",
				Reason:              "workpad_blocker",
				WorkpadBlocker:      "Owner approval is still required.",
				WorkpadSignalSource: "structured",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := checkDoctorAutoPromote(context.Background(), "alpha", validDoctorAutoPromoteWorkflow(), doctorDeps{
				autoPromoteConnector: func(workflowconfig.Config) (doctorAutoPromoteConnector, error) {
					return &fakeDoctorAutoPromoteConnector{issues: []connector.Issue{tt.issue}}, nil
				},
			}, now)
			if got.Status != doctorOK {
				t.Fatalf("Status = %s, want %s: %#v", got.Status, doctorOK, got)
			}
			if len(got.AutoPromoteCandidates) != 1 {
				t.Fatalf("AutoPromoteCandidates len = %d, want 1: %#v", len(got.AutoPromoteCandidates), got.AutoPromoteCandidates)
			}
			if got.AutoPromoteCandidates[0] != tt.want {
				t.Fatalf("AutoPromoteCandidates[0] = %#v, want %#v", got.AutoPromoteCandidates[0], tt.want)
			}
			for _, want := range []string{tt.want.IssueID, tt.want.PRHeadSHA, tt.want.Reason} {
				if !strings.Contains(got.Detail, want) {
					t.Fatalf("Detail = %q, want containing %q", got.Detail, want)
				}
			}
			if tt.want.WorkpadBlocker != "" && !strings.Contains(got.Detail, tt.want.WorkpadBlocker) {
				t.Fatalf("Detail = %q, want containing WorkpadBlocker %q", got.Detail, tt.want.WorkpadBlocker)
			}
			if tt.want.CodexReviewSource != "" && !strings.Contains(got.Detail, "review_source="+tt.want.CodexReviewSource) {
				t.Fatalf("Detail = %q, want review source %q", got.Detail, tt.want.CodexReviewSource)
			}
		})
	}
}

func TestWriteDoctorJSONReportIncludesAutoPromoteCandidateDiagnostics(t *testing.T) {
	t.Parallel()

	reviewedAt := time.Date(2026, 6, 12, 11, 40, 0, 0, time.UTC)
	report := doctorReport{Checks: []doctorCheck{{
		Name:   "Project alpha auto-promote",
		Status: doctorOK,
		Detail: "sampled 1 Human Review candidate",
		AutoPromoteCandidates: []doctorAutoPromoteCandidateDiagnostic{{
			IssueID:                      "issue-stale-review",
			IssueIdentifier:              "digitaldrywood/detent#399",
			PRNumber:                     411,
			PRURL:                        "https://github.test/pull/411",
			PRHeadSHA:                    "head-current",
			LatestCodexReviewState:       "COMMENTED",
			LatestCodexReviewCommitSHA:   "head-previous",
			LatestCodexReviewSubmittedAt: &reviewedAt,
			Reason:                       "stale_automated_review",
		}},
	}}}

	var output bytes.Buffer
	if err := json.NewEncoder(&output).Encode(newDoctorOutputReport(report)); err != nil {
		t.Fatalf("Encode() error = %v", err)
	}

	var got struct {
		Checks []struct {
			AutoPromoteCandidates []doctorAutoPromoteCandidateDiagnostic `json:"auto_promote_candidates"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("json.Unmarshal() error = %v\n%s", err, output.String())
	}
	if len(got.Checks) != 1 || len(got.Checks[0].AutoPromoteCandidates) != 1 {
		t.Fatalf("decoded candidates = %#v, want one candidate", got)
	}
	if got.Checks[0].AutoPromoteCandidates[0].Reason != "stale_automated_review" {
		t.Fatalf("Reason = %q, want stale_automated_review", got.Checks[0].AutoPromoteCandidates[0].Reason)
	}
}

func TestCheckDoctorLabelStatusDriftReportsUntrackedAndTerminalIssues(t *testing.T) {
	t.Parallel()

	cfg := validDoctorWorkflow("/repo")
	cfg.Tracker.Kind = workflowconfig.TrackerGitHub
	cfg.Tracker.GitHubStatusSource = workflowconfig.GitHubStatusSourceLabel
	cfg.Tracker.Repository = "digitaldrywood/detent"
	cfg.Tracker.StatusLabelPrefix = "detent:"
	fake := &fakeDoctorAutoPromoteConnector{
		drift: connector.StatusDrift{
			UntrackedOpen: []connector.Issue{{
				ID:         "I_771",
				Identifier: "digitaldrywood/detent#771",
				Title:      "Untracked issue",
				URL:        "https://github.com/digitaldrywood/detent/issues/771",
				Labels:     []string{"bug"},
			}},
			OpenTerminal: []connector.Issue{{
				ID:         "I_583",
				Identifier: "digitaldrywood/detent#583",
				Title:      "Done but open",
				State:      "Done",
				URL:        "https://github.com/digitaldrywood/detent/issues/583",
				Labels:     []string{"detent:done"},
			}},
			ClosedActive: []connector.Issue{{
				ID:         "I_584",
				Identifier: "digitaldrywood/detent#584",
				Title:      "Closed but active",
				State:      "In Progress",
				Closed:     true,
				URL:        "https://github.com/digitaldrywood/detent/issues/584",
				Labels:     []string{"detent:in-progress"},
			}},
		},
	}

	got := checkDoctorLabelStatusDrift(context.Background(), "alpha", cfg, doctorDeps{
		autoPromoteConnector: func(workflowconfig.Config) (doctorAutoPromoteConnector, error) {
			return fake, nil
		},
	})

	if got.Status != doctorWarn {
		t.Fatalf("Status = %s, want %s: %#v", got.Status, doctorWarn, got)
	}
	for _, want := range []string{
		"1 open issue(s) without configured status label",
		"digitaldrywood/detent#771",
		"https://github.com/digitaldrywood/detent/issues/771",
		"1 open issue(s) with terminal status label",
		"digitaldrywood/detent#583",
		"https://github.com/digitaldrywood/detent/issues/583",
		"1 closed issue(s) with active status label",
		"digitaldrywood/detent#584",
		"https://github.com/digitaldrywood/detent/issues/584",
	} {
		if !strings.Contains(got.Detail, want) {
			t.Fatalf("Detail = %q, want containing %q", got.Detail, want)
		}
	}
	if len(got.UntrackedIssues) != 1 || got.UntrackedIssues[0].IssueIdentifier != "digitaldrywood/detent#771" {
		t.Fatalf("UntrackedIssues = %#v, want #771 diagnostic", got.UntrackedIssues)
	}
	if len(got.OpenTerminalIssues) != 1 || got.OpenTerminalIssues[0].State != "Done" {
		t.Fatalf("OpenTerminalIssues = %#v, want Done diagnostic", got.OpenTerminalIssues)
	}
	if len(got.ClosedActiveIssues) != 1 || got.ClosedActiveIssues[0].State != "In Progress" {
		t.Fatalf("ClosedActiveIssues = %#v, want In Progress diagnostic", got.ClosedActiveIssues)
	}
}
