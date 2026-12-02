package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/runner/runworkspace"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/compute"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/forgeavailability"
	"github.com/digitaldrywood/detent/internal/runtimeoutput"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestArtifactProgressEvidenceRequiresBothSnapshots(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		initial workspaceArtifactEvidenceObservation
		current workspaceArtifactEvidenceObservation
		want    ArtifactProgressEvidence
	}{
		{
			name:    "changed output",
			initial: workspaceArtifactEvidenceObservation{supported: true, observed: true, evidence: workspace.ArtifactEvidence{Available: true, Files: 1, Fingerprint: "before"}},
			current: workspaceArtifactEvidenceObservation{supported: true, observed: true, evidence: workspace.ArtifactEvidence{Available: true, Files: 2, Fingerprint: "after"}},
			want:    ArtifactProgressEvidence{Available: true, InitialFiles: 1, CurrentFiles: 2, InitialFingerprint: "before", CurrentFingerprint: "after"},
		},
		{
			name:    "final read failed",
			initial: workspaceArtifactEvidenceObservation{supported: true, observed: true, evidence: workspace.ArtifactEvidence{Available: true, Files: 1, Fingerprint: "before"}},
			current: workspaceArtifactEvidenceObservation{supported: true, err: "permission denied"},
			want:    ArtifactProgressEvidence{InitialFiles: 1, InitialFingerprint: "before", Warning: "final artifact output evidence: permission denied"},
		},
		{
			name:    "output root unavailable",
			initial: workspaceArtifactEvidenceObservation{supported: true},
			current: workspaceArtifactEvidenceObservation{supported: true},
			want:    ArtifactProgressEvidence{Warning: "artifact output root is not configured"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := artifactProgressEvidence(tt.initial, tt.current); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("artifactProgressEvidence() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestRunAgentTurnFailsForUnrecoveredDeliverableCommandError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                        string
		updates                     []AgentUpdate
		wantErr                     string
		wantPullRequestUpdated      bool
		wantPullRequestHeadPushed   bool
		wantCITriggerLabelReapplied bool
		ciTriggerRepository         string
	}{
		{
			name: "push rejected by GitHub rate limit",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push", Tool: "commandExecution", Delta: "git push -u origin HEAD"},
				{Type: AgentUpdateToolCompleted, ItemID: "push", Tool: "commandExecution", Status: "failed", Delta: "remote: API rate limit exceeded; HTTP 403"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
			wantErr: "API rate limit exceeded",
		},
		{
			name: "pull request creation rejected",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "pr", Tool: "commandExecution", Delta: "gh pr create --title fix --body-file /tmp/body"},
				{Type: AgentUpdateToolCompleted, ItemID: "pr", Tool: "commandExecution", Status: "failed", Delta: "HTTP 403: API rate limit exceeded"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
			wantErr: "API rate limit exceeded",
		},
		{
			name: "successful pull request creation records delivery",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "pr", Tool: "commandExecution", Delta: "gh pr create --title fix --body-file /tmp/body"},
				{Type: AgentUpdateToolCompleted, ItemID: "pr", Tool: "commandExecution", Status: "completed", Delta: "https://github.test/digitaldrywood/detent/pull/1212"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
			wantPullRequestUpdated: true,
		},
		{
			name: "later successful push clears failure",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push-1", Tool: "commandExecution", Delta: "git push -u origin HEAD"},
				{Type: AgentUpdateToolCompleted, ItemID: "push-1", Tool: "commandExecution", Status: "failed", Delta: "HTTP 403: transient failure"},
				{Type: AgentUpdateToolStarted, ItemID: "push-2", Tool: "commandExecution", Delta: "git push -u origin HEAD"},
				{Type: AgentUpdateToolCompleted, ItemID: "push-2", Tool: "commandExecution", Status: "completed", Delta: "branch pushed"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
			wantPullRequestHeadPushed: true,
		},
		{
			name: "streamed no-op push does not change head",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push", Tool: "commandExecution", Delta: "git push origin HEAD"},
				{Type: AgentUpdateToolOutput, ItemID: "push", Tool: "commandExecution", Delta: "Everything up-to-date"},
				{Type: AgentUpdateToolCompleted, ItemID: "push", Tool: "commandExecution", Status: "completed"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
		},
		{
			name: "streamed no-op combined push does not change head",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push", Tool: "commandExecution", Delta: "git push origin HEAD && detent hub ci-trigger-label --repository digitaldrywood/detent --pull-request 1212 --label ci:ready"},
				{Type: AgentUpdateToolOutput, ItemID: "push", Tool: "commandExecution", Delta: "Everything up-to-date"},
				{Type: AgentUpdateToolCompleted, ItemID: "push", Tool: "commandExecution", Status: "completed", Delta: "label reapplied"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
		},
		{
			name: "CI trigger label after latest push records delivery",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push", Tool: "commandExecution", Delta: "git push -u origin HEAD"},
				{Type: AgentUpdateToolCompleted, ItemID: "push", Tool: "commandExecution", Status: "completed", Delta: "branch pushed"},
				{Type: AgentUpdateToolStarted, ItemID: "relabel", Tool: "commandExecution", Delta: "detent hub ci-trigger-label --repository digitaldrywood/detent --pull-request 1212 --label-base64 Y2k6cmVhZHk"},
				{Type: AgentUpdateToolCompleted, ItemID: "relabel", Tool: "commandExecution", Status: "completed", Delta: "label reapplied"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
			wantPullRequestHeadPushed:   true,
			wantCITriggerLabelReapplied: true,
		},
		{
			name: "CI trigger label for another pull request is not accepted",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push", Tool: "commandExecution", Delta: "git push -u origin HEAD"},
				{Type: AgentUpdateToolCompleted, ItemID: "push", Tool: "commandExecution", Status: "completed", Delta: "branch pushed"},
				{Type: AgentUpdateToolStarted, ItemID: "relabel", Tool: "commandExecution", Delta: "detent hub ci-trigger-label --repository digitaldrywood/detent --pull-request 9999 --label ci:ready"},
				{Type: AgentUpdateToolCompleted, ItemID: "relabel", Tool: "commandExecution", Status: "completed", Delta: "label reapplied"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
			wantPullRequestHeadPushed: true,
		},
		{
			name: "CI trigger label for another repository is not accepted",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push", Tool: "commandExecution", Delta: "git push -u origin HEAD"},
				{Type: AgentUpdateToolCompleted, ItemID: "push", Tool: "commandExecution", Status: "completed", Delta: "branch pushed"},
				{Type: AgentUpdateToolStarted, ItemID: "relabel", Tool: "commandExecution", Delta: "detent hub ci-trigger-label --repository digitaldrywood/another --pull-request 1212 --label ci:ready"},
				{Type: AgentUpdateToolCompleted, ItemID: "relabel", Tool: "commandExecution", Status: "completed", Delta: "label reapplied"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
			wantPullRequestHeadPushed: true,
		},
		{
			name: "combined push and CI trigger label records both deliveries",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push-relabel", Tool: "commandExecution", Delta: "git push -u origin HEAD && detent hub ci-trigger-label --repository digitaldrywood/detent --pull-request 1212 --label ci:ready"},
				{Type: AgentUpdateToolCompleted, ItemID: "push-relabel", Tool: "commandExecution", Status: "completed", Delta: "branch pushed and label reapplied"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
			wantPullRequestHeadPushed:   true,
			wantCITriggerLabelReapplied: true,
		},
		{
			name: "repository push substring does not invalidate combined delivery order",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push-relabel", Tool: "commandExecution", Delta: "git push -u origin HEAD && detent hub ci-trigger-label --repository acme/push-service --pull-request 1212 --label ci:ready"},
				{Type: AgentUpdateToolCompleted, ItemID: "push-relabel", Tool: "commandExecution", Status: "completed", Delta: "branch pushed and label reapplied"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
			wantPullRequestHeadPushed:   true,
			wantCITriggerLabelReapplied: true,
			ciTriggerRepository:         "acme/push-service",
		},
		{
			name: "push after label in combined command requires fresh reapplication",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push-relabel-push", Tool: "commandExecution", Delta: "git push -u origin HEAD && detent hub ci-trigger-label --repository digitaldrywood/detent --pull-request 1212 --label ci:ready && git push origin HEAD"},
				{Type: AgentUpdateToolCompleted, ItemID: "push-relabel-push", Tool: "commandExecution", Status: "completed", Delta: "first branch updated; label reapplied; Everything up-to-date"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
			wantPullRequestHeadPushed: true,
		},
		{
			name: "successful no-op push does not report a changed head",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push", Tool: "commandExecution", Delta: "git push -u origin HEAD"},
				{Type: AgentUpdateToolCompleted, ItemID: "push", Tool: "commandExecution", Status: "completed", Delta: "Everything up-to-date"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
		},
		{
			name: "combined push and CI trigger failure remains deliverable error",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push-relabel", Tool: "commandExecution", Delta: "git push -u origin HEAD && detent hub ci-trigger-label --repository digitaldrywood/detent --pull-request 1212 --label ci:ready"},
				{Type: AgentUpdateToolCompleted, ItemID: "push-relabel", Tool: "commandExecution", Status: "failed", Delta: "remote: push rejected"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
			wantErr: "push rejected",
		},
		{
			name: "combined label failure requires target ref evidence",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push-relabel", Tool: "commandExecution", Delta: "git push -u origin HEAD && detent hub ci-trigger-label --repository digitaldrywood/detent --pull-request 1212 --label ci:ready"},
				{Type: AgentUpdateToolCompleted, ItemID: "push-relabel", Tool: "commandExecution", Status: "failed", Delta: "branch pushed; ci-trigger-label: HTTP 500"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
			wantErr: "HTTP 500",
		},
		{
			name: "later non-gate label requires configured label reapplication",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push", Tool: "commandExecution", Delta: "git push -u origin HEAD"},
				{Type: AgentUpdateToolCompleted, ItemID: "push", Tool: "commandExecution", Status: "completed", Delta: "branch pushed"},
				{Type: AgentUpdateToolStarted, ItemID: "ready", Tool: "commandExecution", Delta: "detent hub ci-trigger-label --repository digitaldrywood/detent --pull-request 1212 --label ci:ready"},
				{Type: AgentUpdateToolCompleted, ItemID: "ready", Tool: "commandExecution", Status: "completed", Delta: "ready label reapplied"},
				{Type: AgentUpdateToolStarted, ItemID: "race", Tool: "commandExecution", Delta: "detent hub ci-trigger-label --repository digitaldrywood/detent --pull-request 1212 --label ci:race"},
				{Type: AgentUpdateToolCompleted, ItemID: "race", Tool: "commandExecution", Status: "completed", Delta: "race label reapplied"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
			wantPullRequestHeadPushed: true,
		},
		{
			name: "push after CI trigger label requires fresh reapplication",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push-1", Tool: "commandExecution", Delta: "git push -u origin HEAD"},
				{Type: AgentUpdateToolCompleted, ItemID: "push-1", Tool: "commandExecution", Status: "completed", Delta: "branch pushed"},
				{Type: AgentUpdateToolStarted, ItemID: "relabel", Tool: "commandExecution", Delta: "detent hub ci-trigger-label --repository digitaldrywood/detent --pull-request 1212 --label ci:ready"},
				{Type: AgentUpdateToolCompleted, ItemID: "relabel", Tool: "commandExecution", Status: "completed", Delta: "label reapplied"},
				{Type: AgentUpdateToolStarted, ItemID: "push-2", Tool: "commandExecution", Delta: "git push -u origin HEAD"},
				{Type: AgentUpdateToolCompleted, ItemID: "push-2", Tool: "commandExecution", Status: "completed", Delta: "branch pushed again"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
			wantPullRequestHeadPushed: true,
		},
		{
			name: "unrelated failed test command does not fail delivery",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "test", Tool: "commandExecution", Delta: "go test ./..."},
				{Type: AgentUpdateToolCompleted, ItemID: "test", Tool: "commandExecution", Status: "failed", Delta: "test failed"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ciTriggerRepository := tt.ciTriggerRepository
			if ciTriggerRepository == "" {
				ciTriggerRepository = "digitaldrywood/detent"
			}
			prNumber := 1212

			r := &Runner{
				now:    time.Now,
				logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			}
			execution := r.runAgentTurn(
				context.Background(),
				&toolUpdateAgentBackend{updates: tt.updates},
				AgentTurnRequest{},
				RunRequest{Issue: connector.Issue{ID: "issue-1211", Identifier: "digitaldrywood/detent#1211", PRNumber: &prNumber, PRRepository: ciTriggerRepository}},
				workspace.Info{},
				workspace.Issue{},
				config.Agent{},
				"ci:ready",
				nil,
				time.Now(),
				0,
				agentidentity.Identity{},
				nil,
				0,
				"",
				"",
			)

			if tt.wantErr == "" {
				if execution.err != nil || execution.result.FinalState != FinalStateCompleted {
					t.Fatalf("execution = state %q error %v, want completed", execution.result.FinalState, execution.err)
				}
			} else {
				if execution.err == nil || !strings.Contains(execution.err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want containing %q", execution.err, tt.wantErr)
				}
				if execution.result.FinalState != FinalStateFailed {
					t.Fatalf("FinalState = %q, want %q", execution.result.FinalState, FinalStateFailed)
				}
			}
			if execution.result.PullRequestUpdated != tt.wantPullRequestUpdated {
				t.Fatalf("PullRequestUpdated = %v, want %v", execution.result.PullRequestUpdated, tt.wantPullRequestUpdated)
			}
			if execution.result.PullRequestHeadPushed != tt.wantPullRequestHeadPushed {
				t.Fatalf("PullRequestHeadPushed = %v, want %v", execution.result.PullRequestHeadPushed, tt.wantPullRequestHeadPushed)
			}
			if execution.result.CITriggerLabelReapplied != tt.wantCITriggerLabelReapplied {
				t.Fatalf("CITriggerLabelReapplied = %v, want %v", execution.result.CITriggerLabelReapplied, tt.wantCITriggerLabelReapplied)
			}
		})
	}
}

func TestAgentRunProgressUsesStreamedCommandErrorInsteadOfCommandPayload(t *testing.T) {
	t.Parallel()

	progress := newAgentRunProgress(runtimeoutput.Policy{}, "", "", 0, "", 0)
	command := "git push origin HEAD\n" + strings.Repeat("workspace instructions must not be logged ", 300)
	progress.apply(AgentUpdate{
		Type:   AgentUpdateToolStarted,
		ItemID: "push",
		Tool:   "commandExecution",
		Delta:  command,
	}, time.Now())
	progress.apply(AgentUpdate{
		Type:   AgentUpdateToolOutput,
		ItemID: "push",
		Delta:  "To get started with GitHub CLI, run: gh auth login; alternatively populate GH_TOKEN",
	}, time.Now())
	progress.apply(AgentUpdate{
		Type:   AgentUpdateToolCompleted,
		ItemID: "push",
		Tool:   "commandExecution",
		Status: "failed",
		Delta:  command,
	}, time.Now())

	err := progress.deliverableError()
	if err == nil || !strings.Contains(err.Error(), "gh auth login") || !strings.Contains(err.Error(), "GH_TOKEN") {
		t.Fatalf("deliverable error = %v, want streamed GitHub authentication stderr", err)
	}
	if strings.Contains(err.Error(), "workspace instructions must not be logged") {
		t.Fatalf("deliverable error leaked command payload: %v", err)
	}
}

func TestAgentRunProgressClassifiesPullRequestApprovalDecline(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		reason             string
		wantInfrastructure bool
	}{
		{name: "tool policy configuration", reason: "tool_not_allowlisted", wantInfrastructure: true},
		{name: "invalid worker arguments", reason: "invalid_tool_arguments"},
		{name: "worker repository mismatch", reason: "repository_mismatch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			progress := newAgentRunProgress(runtimeoutput.Policy{}, "", "", 0, "", 0)
			eventAt := time.Now()
			progress.apply(AgentUpdate{
				Type:   AgentUpdateToolStarted,
				ItemID: "create-pr",
				Tool:   "codex_apps/github.create_pull_request",
				Delta:  `{"repository_full_name":"digitaldrywood/detent"}`,
			}, eventAt)
			progress.apply(AgentUpdate{
				Type:   AgentUpdateMCPElicitation,
				ItemID: "create-pr",
				Tool:   "codex_apps/github.create_pull_request",
				Status: "decline",
				Delta:  "server=codex_apps tool=github.create_pull_request repository=digitaldrywood/detent reason=" + tt.reason,
			}, eventAt.Add(time.Second))
			progress.apply(AgentUpdate{
				Type:                AgentUpdateToolCompleted,
				ItemID:              "create-pr",
				Tool:                "codex_apps/github.create_pull_request",
				Status:              "failed",
				BackendErrorMessage: "tool call denied",
			}, eventAt.Add(2*time.Second))

			err := progress.deliverableError()
			if got := IsDeliverableConfigurationError(err); got != tt.wantInfrastructure {
				t.Fatalf("IsDeliverableConfigurationError(%v) = %v, want %v", err, got, tt.wantInfrastructure)
			}
			var deliverableErr *DeliverableCommandError
			if !errors.As(err, &deliverableErr) || deliverableErr == nil {
				t.Fatalf("deliverable error = %#v, want structured pull-request failure", err)
			}
			if deliverableErr.ApprovalDenied != tt.wantInfrastructure {
				t.Fatalf("ApprovalDenied = %v, want %v", deliverableErr.ApprovalDenied, tt.wantInfrastructure)
			}
			classified := classifyForgeDeliverableError(err, "github.com", false)
			_, typed := forgeavailability.As(classified)
			if typed != tt.wantInfrastructure {
				t.Fatalf("classifyForgeDeliverableError() typed = %v, want %v; error = %v", typed, tt.wantInfrastructure, classified)
			}
		})
	}
}

func TestAgentRunProgressExcludesAuxiliaryTurnsFromRootAccounting(t *testing.T) {
	t.Parallel()

	progress := newAgentRunProgress(runtimeoutput.Policy{}, "", "", 0, "", 0)
	eventAt := time.Now()
	progress.apply(AgentUpdate{
		Type:     AgentUpdateTurnStarted,
		ThreadID: "thread-root",
		TurnID:   "turn-root",
	}, eventAt)
	progress.apply(AgentUpdate{
		Type:          AgentUpdateTurnCompleted,
		ThreadID:      "thread-child",
		TurnID:        "turn-child",
		AuxiliaryTurn: true,
		Status:        "completed",
	}, eventAt.Add(time.Second))

	if progress.turnCount() != 1 {
		t.Fatalf("turnCount() = %d, want 1", progress.turnCount())
	}
	if progress.sessionID != "thread-root-turn-root" {
		t.Fatalf("sessionID = %q, want root provider session", progress.sessionID)
	}
	if progress.lastEvent != string(AgentUpdateTurnCompleted) || progress.lastMessage != "turn completed" {
		t.Fatalf("child telemetry = event %q message %q, want completed turn activity", progress.lastEvent, progress.lastMessage)
	}
}

func TestRunnerSkipsAuxiliaryTurnProviderIdentityPersistence(t *testing.T) {
	t.Parallel()

	sessionStore := &fakeSessionStore{}
	runner := &Runner{store: sessionStore}
	runner.persistSessionProviderIdentity(t.Context(), 2059, AgentUpdate{
		ThreadID:          "thread-child",
		TurnID:            "turn-child",
		AuxiliaryTurn:     true,
		ProviderSessionID: "thread-child-turn-child",
	})
	if len(sessionStore.providerUpdates) != 0 {
		t.Fatalf("provider updates = %#v, want child identity excluded", sessionStore.providerUpdates)
	}
}

func TestCommandAfterLastGitPush(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		command string
		want    string
	}{
		{name: "bare push", command: "git push origin HEAD"},
		{name: "later assertion", command: "git push origin HEAD && test remote = local", want: "test remote = local"},
		{name: "quoted separator", command: `printf '%s' 'before; still before' && git push origin HEAD`},
		{name: "multiple later commands", command: "git push origin HEAD\nprintf verified\nexit 19", want: "printf verified && exit 19"},
		{name: "last push controls", command: "git push origin HEAD && printf first && git push origin HEAD && false", want: "false"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := commandAfterLastGitPush(tt.command); got != tt.want {
				t.Fatalf("commandAfterLastGitPush() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRunAgentTurnCapturesTargetRefAtFailedCommandCompletion(t *testing.T) {
	t.Parallel()

	exitCode := 19
	command := "git push origin HEAD && exit 19"
	observerCalls := 0
	runner := &Runner{
		now:    time.Now,
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	execution := runner.runAgentTurn(
		t.Context(),
		&toolUpdateAgentBackend{updates: []AgentUpdate{
			{Type: AgentUpdateToolStarted, ItemID: "push-item", Tool: "commandExecution", Command: command, Delta: command},
			{Type: AgentUpdateToolCompleted, ItemID: "push-item", Tool: "commandExecution", Command: command, Status: "failed", ExitCode: &exitCode, Delta: "later assertion failed"},
			{Type: AgentUpdateTurnCompleted, Status: "completed"},
		}},
		AgentTurnRequest{},
		RunRequest{Issue: connector.Issue{ID: "issue-2029", Identifier: "digitaldrywood/detent#2029"}},
		workspace.Info{},
		workspace.Issue{},
		config.Agent{},
		"",
		func(context.Context) *DeliverableTargetRefEvidence {
			observerCalls++
			return &DeliverableTargetRefEvidence{
				Remote:                     "origin",
				Ref:                        "refs/heads/detent/published",
				PostCommandLocalHeadSHA:    "new-head",
				PostCommandRemoteHeadSHA:   "new-head",
				PostCommandRemoteRefExists: true,
				InitialObserved:            true,
				PostCommandObserved:        true,
				AdvancedToLocalHead:        true,
			}
		},
		time.Now(),
		0,
		agentidentity.Identity{},
		nil,
		0,
		"",
		"",
	)

	if observerCalls != 1 {
		t.Fatalf("target ref observer calls = %d, want 1", observerCalls)
	}
	var deliverableErr *DeliverableCommandError
	if !errors.As(execution.err, &deliverableErr) || deliverableErr.TargetRef == nil || !deliverableErr.TargetRef.AdvancedToLocalHead {
		t.Fatalf("deliverable error target evidence = %#v", execution.err)
	}
	if len(execution.result.DeliverableCommands) != 1 || execution.result.DeliverableCommands[0].TargetRef == nil || !execution.result.DeliverableCommands[0].TargetRef.AdvancedToLocalHead {
		t.Fatalf("run result command evidence = %#v", execution.result.DeliverableCommands)
	}
}

func TestDeliverableCommandEvidenceSummarizesCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		command string
		want    string
	}{
		{
			name:    "authenticated push URL",
			command: "git push https://user:secret@example.com/acme/repository.git HEAD",
			want:    "git push",
		},
		{
			name:    "compound command",
			command: "TOKEN=secret gh auth status && git push origin HEAD && test $TOKEN = secret",
			want:    "<redacted> && git push && <redacted>",
		},
		{
			name:    "non-push command",
			command: "gh pr create --body secret",
			want:    "<redacted>",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			exitCode := 1
			evidence := deliverableCommandEvidenceFromError(&DeliverableCommandError{
				OperationClass: "push",
				Operation:      "git push",
				Command:        tt.command,
				ExitCode:       &exitCode,
			})
			if len(evidence) != 1 {
				t.Fatalf("evidence count = %d, want 1", len(evidence))
			}
			if got := evidence[0].Command; got != tt.want {
				t.Fatalf("Command = %q, want %q", got, tt.want)
			}
			if strings.Contains(evidence[0].Command, "secret") {
				t.Fatalf("Command = %q, contains secret", evidence[0].Command)
			}
		})
	}
}

func TestReconcileFailedPushPublicationFromExactRemoteHead(t *testing.T) {
	t.Parallel()

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("resolve git: %v", err)
	}
	tests := []struct {
		name                string
		prepublish          bool
		publishAfterFailure bool
		wrapperFailure      bool
		laterFailure        bool
		laterLocalChange    bool
		wantPublished       bool
		wantErrorClass      string
		wantOutcome         string
		wantExitCode        int
		wantAdvancedToLocal bool
	}{
		{
			name:                "published bare push clears failed item",
			publishAfterFailure: true,
			wrapperFailure:      true,
			wantPublished:       true,
			wantOutcome:         "published",
			wantExitCode:        23,
			wantAdvancedToLocal: true,
		},
		{
			name:                "published compound push retains later failure",
			laterFailure:        true,
			wantPublished:       true,
			wantErrorClass:      "post_push",
			wantOutcome:         "published_post_push_failed",
			wantExitCode:        19,
			wantAdvancedToLocal: true,
		},
		{
			name:           "preexisting exact head does not prove advancement",
			prepublish:     true,
			wrapperFailure: true,
			wantErrorClass: "push",
			wantOutcome:    "failed",
			wantExitCode:   23,
		},
		{
			name:                "post-command remote does not match final local head",
			publishAfterFailure: true,
			wrapperFailure:      true,
			laterLocalChange:    true,
			wantErrorClass:      "push",
			wantOutcome:         "failed",
			wantExitCode:        23,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fixtureRoot := t.TempDir()
			remote := filepath.Join(fixtureRoot, "remote.git")
			runRunnerGit(t, fixtureRoot, "init", "--bare", remote)
			source := filepath.Join(fixtureRoot, "source")
			if err := os.MkdirAll(source, 0o700); err != nil {
				t.Fatalf("create source: %v", err)
			}
			runRunnerGit(t, source, "init", "-b", "main")
			runRunnerGit(t, source, "config", "user.name", "Test User")
			runRunnerGit(t, source, "config", "user.email", "test@example.com")
			if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("source\n"), 0o600); err != nil {
				t.Fatalf("write source: %v", err)
			}
			runRunnerGit(t, source, "add", "README.md")
			runRunnerGit(t, source, "commit", "-m", "test: initialize source")
			runRunnerGit(t, source, "remote", "add", "origin", remote)
			runRunnerGit(t, source, "push", "-u", "origin", "main")
			runRunnerGit(t, remote, "symbolic-ref", "HEAD", "refs/heads/main")

			workspacePath := filepath.Join(fixtureRoot, "workspace")
			runRunnerGit(t, fixtureRoot, "clone", remote, workspacePath)
			runRunnerGit(t, workspacePath, "config", "user.name", "Test User")
			runRunnerGit(t, workspacePath, "config", "user.email", "test@example.com")
			branch := "detent/failed-push-" + strings.ReplaceAll(tt.name, " ", "-")
			runRunnerGit(t, workspacePath, "checkout", "-b", branch)
			if err := os.WriteFile(filepath.Join(workspacePath, "delivered.txt"), []byte(tt.name+"\n"), 0o600); err != nil {
				t.Fatalf("write delivered work: %v", err)
			}
			runRunnerGit(t, workspacePath, "add", "delivered.txt")
			runRunnerGit(t, workspacePath, "commit", "-m", "test: add delivered work")
			pushRef := "HEAD:refs/heads/" + branch
			if tt.prepublish {
				runRunnerGit(t, workspacePath, "push", "origin", pushRef)
			}

			workspaceBackend, err := workspace.NewLocalGit(workspace.LocalGitOptions{ProcessSource: emptyProcessSource,
				Root: fixtureRoot, SourceRoot: source, AutoBranch: true,
			})
			if err != nil {
				t.Fatalf("NewLocalGit() error = %v", err)
			}
			info := workspace.Info{Path: workspacePath, Branch: branch}
			baseSHA := strings.TrimSpace(runRunnerGit(t, workspacePath, "rev-parse", "origin/main"))
			workspaceIssue := workspace.Issue{ID: "issue-2029", Identifier: "digitaldrywood/detent#2029", BranchName: branch, BaseRef: baseSHA}
			runner := &Runner{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			initial := runner.observeWorkspaceDeliverableState(workspaceBackend, t.Context(), info, workspaceIssue, "initial")

			wrapperDir := filepath.Join(t.TempDir(), "bin")
			if err := os.MkdirAll(wrapperDir, 0o700); err != nil {
				t.Fatalf("create wrapper directory: %v", err)
			}
			wrapperPath := filepath.Join(wrapperDir, "git")
			wrapper := `#!/bin/sh
if [ "$#" -eq 3 ] && [ "$1" = "push" ] && [ "$2" = "origin" ] && [ "$3" = "$DETENT_TEST_PUSH_REF" ]; then
	if [ "$DETENT_TEST_PUSH_WRAPPER_FAIL" = "1" ]; then
		printf '%s\n' 'detent injected postcondition failure' >&2
		exit 23
	fi
	exec "$DETENT_REAL_GIT" "$@"
fi
exec "$DETENT_REAL_GIT" "$@"
`
			if runtime.GOOS == "windows" {
				wrapperPath = filepath.Join(wrapperDir, "git.cmd")
				wrapper = `@echo off
if "%DETENT_TEST_PUSH_WRAPPER_FAIL%"=="1" (
	>&2 echo detent injected postcondition failure
	exit /b 23
)
"%DETENT_REAL_GIT%" %*
exit /b %errorlevel%
`
			}
			if err := os.WriteFile(wrapperPath, []byte(wrapper), 0o600); err != nil {
				t.Fatalf("write git wrapper: %v", err)
			}

			command := "git push origin " + pushRef
			wrapperCommand := wrapperPath
			actualCommand := `sh "$DETENT_TEST_GIT" push origin ` + pushRef
			if tt.laterFailure {
				command += " && printf '%s\\n' 'later assertion failed' >&2 && exit 19"
				actualCommand += " && printf '%s\\n' 'later assertion failed' >&2 && exit 19"
			}
			commandCtx, cancelCommand := context.WithCancel(testenv.WaitContext(t, t.Context()))
			defer cancelCommand()
			var cmd *exec.Cmd
			if runtime.GOOS == "windows" {
				wrapperCommand, err = filepath.Rel(workspacePath, wrapperPath)
				if err != nil {
					t.Fatalf("resolve relative git wrapper path: %v", err)
				}
				actualCommand = `call %DETENT_TEST_GIT% push origin ` + pushRef
				if tt.laterFailure {
					actualCommand += " && echo later assertion failed 1>&2 && exit /b 19"
				}
				cmd = exec.CommandContext(commandCtx, "cmd.exe", "/d", "/s", "/c", actualCommand)
			} else {
				cmd = exec.CommandContext(commandCtx, "sh", "-c", actualCommand)
			}
			cmd.Dir = workspacePath
			wrapperFailure := "0"
			if tt.wrapperFailure {
				wrapperFailure = "1"
			}
			cmd.Env = append(os.Environ(),
				"PATH="+wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"DETENT_REAL_GIT="+realGit,
				"DETENT_TEST_GIT="+wrapperCommand,
				"DETENT_TEST_PUSH_REF="+pushRef,
				"DETENT_TEST_PUSH_WRAPPER_FAIL="+wrapperFailure,
			)
			output, commandErr := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(commandErr, &exitErr) {
				t.Fatalf("command error = %v, want ExitError; output=%s", commandErr, output)
			}
			exitCode := exitErr.ExitCode()
			if exitCode != tt.wantExitCode {
				t.Fatalf("exit code = %d, want %d; output=%s", exitCode, tt.wantExitCode, output)
			}
			if tt.wrapperFailure && !strings.Contains(string(output), "detent injected postcondition failure") {
				t.Fatalf("command output = %q, want fault injection marker", output)
			}
			if tt.publishAfterFailure {
				remoteRef := "refs/heads/" + branch
				if got := strings.TrimSpace(runRunnerGit(t, workspacePath, "ls-remote", "--heads", "origin", remoteRef)); got != "" {
					t.Fatalf("failed push created remote ref %q: %s", remoteRef, got)
				}
				runRunnerGit(t, workspacePath, "push", "origin", pushRef)
			}
			deliverableErr := &DeliverableCommandError{
				OperationClass: "push",
				Operation:      "git push",
				Arguments:      "git push",
				ItemID:         "push-item",
				Command:        command,
				Status:         "failed",
				ExitCode:       &exitCode,
				Message:        strings.TrimSpace(string(output)),
			}
			postCommand := runner.observeWorkspaceDeliverableState(workspaceBackend, t.Context(), info, workspaceIssue, "post_command")
			deliverableErr.TargetRef = deliverableTargetRefEvidence(branch, initial, postCommand)
			if tt.laterLocalChange {
				if err := os.WriteFile(filepath.Join(workspacePath, "later-local.txt"), []byte("later local head\n"), 0o600); err != nil {
					t.Fatalf("write later local work: %v", err)
				}
				runRunnerGit(t, workspacePath, "add", "later-local.txt")
				runRunnerGit(t, workspacePath, "commit", "-m", "test: advance final local head")
			}
			execution := agentTurnExecution{
				err: deliverableErr,
				result: RunResult{
					FinalState:          FinalStateFailed,
					DeliverableCommands: deliverableCommandEvidenceFromError(deliverableErr),
				},
			}
			got := runner.reconcileFailedPushPublication(
				t.Context(), workspaceBackend, info, workspaceIssue, initial, execution,
				RunRequest{Issue: connector.Issue{ID: workspaceIssue.ID, Identifier: workspaceIssue.Identifier}, WorkAttemptID: 2029},
			)

			if got.result.PullRequestHeadPushed != tt.wantPublished {
				t.Fatalf("PullRequestHeadPushed = %v, want %v", got.result.PullRequestHeadPushed, tt.wantPublished)
			}
			var gotDeliverableErr *DeliverableCommandError
			if tt.wantErrorClass == "" {
				if got.err != nil {
					t.Fatalf("reconciled error = %v, want nil", got.err)
				}
			} else if !errors.As(got.err, &gotDeliverableErr) || gotDeliverableErr.OperationClass != tt.wantErrorClass {
				t.Fatalf("reconciled error = %#v, want class %q", got.err, tt.wantErrorClass)
			}
			if len(got.result.DeliverableCommands) != 1 {
				t.Fatalf("DeliverableCommands = %#v, want one", got.result.DeliverableCommands)
			}
			evidence := got.result.DeliverableCommands[0]
			wantCommand := "git push"
			if tt.laterFailure {
				wantCommand += " && <redacted> && <redacted>"
			}
			if evidence.Command != wantCommand || evidence.ExitCode == nil || *evidence.ExitCode != tt.wantExitCode || evidence.Outcome != tt.wantOutcome {
				t.Fatalf("command evidence = %#v, want command %q exit %d outcome %q", evidence, wantCommand, tt.wantExitCode, tt.wantOutcome)
			}
			if evidence.TargetRef == nil || evidence.TargetRef.AdvancedToLocalHead != tt.wantAdvancedToLocal {
				t.Fatalf("target ref evidence = %#v, want advanced=%v", evidence.TargetRef, tt.wantAdvancedToLocal)
			}
			if tt.wantPublished && evidence.TargetRef.PostCommandRemoteHeadSHA != evidence.TargetRef.PostCommandLocalHeadSHA {
				t.Fatalf("post-command heads = remote %q local %q, want exact match", evidence.TargetRef.PostCommandRemoteHeadSHA, evidence.TargetRef.PostCommandLocalHeadSHA)
			}
		})
	}
}

func TestRunnerRunRecoversPushedPullRequestDeliverable(t *testing.T) {
	t.Parallel()

	const branch = "detent/acme_widgets_18"
	const arguments = `{"base":"main","body":"Fixes #18","head":"detent/acme_widgets_18","repository_full_name":"acme/widgets","title":"fix(runner): recover delivery"}`
	tests := []struct {
		name                   string
		recoveryUpdates        []AgentUpdate
		recoveryErr            error
		wantErr                bool
		wantInterrupted        error
		wantPullRequestUpdated bool
		wantFailureCalls       int
	}{
		{
			name: "retry creates pull request",
			recoveryUpdates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "lookup", Tool: "codex_apps/github.search_issues", Delta: `{"query":"repo:acme/widgets is:pr is:open head:detent/acme_widgets_18"}`},
				{Type: AgentUpdateToolCompleted, ItemID: "lookup", Tool: "codex_apps/github.search_issues", Status: "completed", Delta: `{"issues":[]}`},
				{Type: AgentUpdateToolStarted, ItemID: "create", Tool: "codex_apps/github.create_pull_request", Delta: arguments},
				{Type: AgentUpdateToolCompleted, ItemID: "create", Tool: "codex_apps/github.create_pull_request", Status: "completed", Delta: `{"url":"https://github.test/acme/widgets/pull/18"}`},
				{Type: AgentUpdateTurnCompleted, TurnID: "turn-2", Status: "completed"},
			},
			wantPullRequestUpdated: true,
		},
		{
			name: "retry adopts existing pull request",
			recoveryUpdates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "lookup", Tool: "codex_apps/github.search_issues", Delta: `{"query":"repo:acme/widgets is:pr is:open head:detent/acme_widgets_18"}`},
				{Type: AgentUpdateToolCompleted, ItemID: "lookup", Tool: "codex_apps/github.search_issues", Status: "completed", Delta: `{"issues":[{"head_ref_name":"detent/acme_widgets_18","url":"https://github.test/acme/widgets/pull/17"}]}`},
				{Type: AgentUpdateTurnCompleted, TurnID: "turn-2", Status: "completed"},
			},
			wantPullRequestUpdated: true,
		},
		{
			name: "retry interruption remains retryable",
			recoveryUpdates: []AgentUpdate{
				{Type: AgentUpdateTurnStarted, ThreadID: "thread-1", TurnID: "turn-2"},
			},
			recoveryErr:     context.Canceled,
			wantInterrupted: context.Canceled,
		},
		{
			name: "unrecoverable retry surfaces pushed branch",
			recoveryUpdates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "lookup", Tool: "codex_apps/github.search_issues", Delta: `{"query":"repo:acme/widgets is:pr is:open head:detent/acme_widgets_18"}`},
				{Type: AgentUpdateToolCompleted, ItemID: "lookup", Tool: "codex_apps/github.search_issues", Status: "completed", Delta: `{"issues":[]}`},
				{Type: AgentUpdateToolStarted, ItemID: "create", Tool: "codex_apps/github.create_pull_request", Delta: arguments},
				{Type: AgentUpdateToolCompleted, ItemID: "create", Tool: "codex_apps/github.create_pull_request", Status: "failed", BackendErrorMessage: "HTTP 503: unavailable", BackendErrorBody: `{"status":503,"message":"unavailable"}`},
				{Type: AgentUpdateTurnCompleted, TurnID: "turn-2", Status: "completed"},
			},
			wantErr:          true,
			wantFailureCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workspaceBackend := &fakeDeliverableWorkspaceBackend{
				fakeWorkspaceBackend: &fakeWorkspaceBackend{
					info: workspace.Info{Path: t.TempDir(), Branch: branch},
					recoveryStates: []workspace.RecoveryState{
						{HeadSHA: "dispatch-head"},
						{HeadSHA: "current-head"},
					},
				},
				deliverableState: workspace.DeliverableState{CommitsAhead: 1, RemoteBranchExists: true},
			}
			backend := &deliverableRecoveryAgentBackend{turns: [][]AgentUpdate{
				{
					{Type: AgentUpdateToolStarted, ItemID: "push", Tool: "commandExecution", Delta: "git push -u origin HEAD"},
					{Type: AgentUpdateToolCompleted, ItemID: "push", Tool: "commandExecution", Status: "completed", Delta: "branch pushed"},
					{Type: AgentUpdateToolStarted, ItemID: "create", Tool: "codex_apps/github.create_pull_request", Delta: arguments},
					{Type: AgentUpdateToolCompleted, ItemID: "create", Tool: "codex_apps/github.create_pull_request", Status: "failed", BackendErrorMessage: "HTTP 502: upstream unavailable", BackendErrorBody: `{"status":502,"message":"upstream unavailable"}`},
					{Type: AgentUpdateTurnCompleted, TurnID: "turn-1", Status: "completed"},
				},
				tt.recoveryUpdates,
			}, errors: []error{nil, tt.recoveryErr}}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
				Workflow:     config.Workflow{Config: config.Config{}, Prompt: "Work on {{ issue.identifier }}"},
				Workspace:    workspaceBackend,
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			runner.startCompute = func(compute.Rates) func() *compute.Usage {
				return func() *compute.Usage {
					return &compute.Usage{CPUSeconds: 1, AvgMemoryBytes: 1e9, WallSeconds: 2, ComputeUSD: .001}
				}
			}
			result, runErr := runner.Run(t.Context(), RunRequest{Issue: connector.Issue{
				ID: "issue-18", Identifier: "acme/widgets#18", Title: "Recover delivery", State: "In Progress",
				BranchName: branch, PRRepository: "acme/widgets",
			}})
			if result.Compute == nil || result.Compute.CPUSeconds != 2 || result.Compute.WallSeconds != 4 || result.Compute.ComputeUSD != .002 {
				t.Fatalf("recovery compute = %+v, want both turns", result.Compute)
			}
			if tt.wantInterrupted != nil {
				var recoveryErr *DeliverableRecoveryError
				if !errors.Is(runErr, tt.wantInterrupted) || errors.As(runErr, &recoveryErr) || result.FinalState == FinalStateNeedsHumanAttention {
					t.Fatalf("Run() interruption = state %q error %T %v, want preserved %v", result.FinalState, runErr, runErr, tt.wantInterrupted)
				}
			} else if tt.wantErr {
				var recoveryErr *DeliverableRecoveryError
				if !errors.As(runErr, &recoveryErr) {
					t.Fatalf("Run() error = %T %v, want DeliverableRecoveryError", runErr, runErr)
				}
				if recoveryErr.Branch != branch || !strings.Contains(runErr.Error(), branch) || result.FinalState != FinalStateNeedsHumanAttention {
					t.Fatalf("recovery error/result = %#v/%#v, want branch %q and needs-human state", recoveryErr, result, branch)
				}
				if result.DiffStats.HeadSHA != "current-head" {
					t.Fatalf("DiffStats.HeadSHA = %q, want fresh current head", result.DiffStats.HeadSHA)
				}
				if !result.DiffStats.DeliveryStateChecked || result.DiffStats.CommitsAhead != 1 || !result.DiffStats.RemoteBranchExists {
					t.Fatalf("DiffStats delivery state = %#v, want checked pushed commit", result.DiffStats)
				}
				for _, want := range []string{"codex_apps/github.create_pull_request", "status=failed", arguments, "HTTP 503: unavailable", `{"status":503,"message":"unavailable"}`} {
					if !strings.Contains(runErr.Error(), want) {
						t.Fatalf("recovery error missing %q: %v", want, runErr)
					}
				}
				if strings.Contains(runErr.Error(), ": null") {
					t.Fatalf("recovery error contains terminal null detail: %v", runErr)
				}
			} else if runErr != nil || result.FinalState != FinalStateCompleted {
				t.Fatalf("Run() = state %q error %v, want completed", result.FinalState, runErr)
			}
			if result.PullRequestUpdated != tt.wantPullRequestUpdated || !result.PullRequestHeadPushed {
				t.Fatalf("delivery result = updated %v pushed %v, want updated %v pushed true", result.PullRequestUpdated, result.PullRequestHeadPushed, tt.wantPullRequestUpdated)
			}
			if len(backend.requests) != 2 {
				t.Fatalf("RunTurn requests = %d, want implementation and one deliverable retry", len(backend.requests))
			}
			if backend.failureCalls != tt.wantFailureCalls {
				t.Fatalf("failure decision calls = %d, want %d", backend.failureCalls, tt.wantFailureCalls)
			}
			recoveryRequest := backend.requests[1]
			if recoveryRequest.Resume.ThreadID != "thread-1" || recoveryRequest.Resume.SessionID != "session-1" {
				t.Fatalf("recovery resume = %#v, want first turn identity", recoveryRequest.Resume)
			}
			for _, want := range []string{branch, arguments, "existing open pull request", "Do not edit"} {
				if !strings.Contains(recoveryRequest.Prompt, want) {
					t.Fatalf("recovery prompt missing %q:\n%s", want, recoveryRequest.Prompt)
				}
			}
		})
	}
}

func TestRunnerDeliverableRecoveryCountsTurnsAcrossSessionBrake(t *testing.T) {
	t.Parallel()

	const branch = "detent/acme_widgets_18"
	const arguments = `{"head":"detent/acme_widgets_18","repository_full_name":"acme/widgets"}`
	backend := &deliverableRecoveryAgentBackend{turns: [][]AgentUpdate{
		{
			{Type: AgentUpdateToolStarted, ItemID: "push", Tool: "commandExecution", Delta: "git push origin HEAD"},
			{Type: AgentUpdateToolCompleted, ItemID: "push", Tool: "commandExecution", Status: "completed", Delta: "branch pushed"},
			{Type: AgentUpdateToolStarted, ItemID: "create", Tool: "codex_apps/github.create_pull_request", Delta: arguments},
			{Type: AgentUpdateToolCompleted, ItemID: "create", Tool: "codex_apps/github.create_pull_request", Status: "failed", BackendErrorMessage: "HTTP 502"},
			{Type: AgentUpdateTurnCompleted, ThreadID: "thread-1", TurnID: "turn-1", Status: "completed"},
		},
		{{Type: AgentUpdateTurnStarted, ThreadID: "thread-1", TurnID: "turn-2"}},
	}}
	probe := &activityCheckpointProbe{SessionStore: &fakeSessionStore{sessionID: 7}, started: make(chan struct{}), release: make(chan struct{}), profiles: make(chan store.WorkflowPhaseEvent, 8)}
	close(probe.release)
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow:     config.Workflow{Config: config.Config{Agent: config.Agent{MaxTurns: 1}}, Prompt: "Work"},
		Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Branch: branch}},
		AgentBackend: backend,
		Store:        probe,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	result, runErr := runner.Run(t.Context(), RunRequest{Issue: connector.Issue{
		ID: "issue-18", Identifier: "acme/widgets#18", BranchName: branch, PRRepository: "acme/widgets",
	}})
	var brake *SessionBrakeError
	var recoveryErr *DeliverableRecoveryError
	if !errors.Is(runErr, ErrSessionTurnLimitExceeded) || !errors.As(runErr, &brake) || errors.As(runErr, &recoveryErr) {
		t.Fatalf("Run() error = %T %v, want preserved session brake", runErr, runErr)
	}
	if brake.Turns != 2 || brake.MaxTurns != 1 || result.FinalState != FinalStateTurnLimitExceeded {
		t.Fatalf("session brake/result = %#v/%#v, want turn 2 beyond limit 1", brake, result)
	}
	if len(backend.requests) != 2 {
		t.Fatalf("RunTurn requests = %d, want initial and interrupted recovery", len(backend.requests))
	}
	var receipt workflowmetrics.ActivityProfile
	for len(probe.profiles) > 0 {
		if err := json.Unmarshal([]byte((<-probe.profiles).MetadataJSON), &receipt); err != nil {
			t.Fatal(err)
		}
	}
	if len(receipt.Spans) != 2 || receipt.Summary == nil || receipt.FinishedAt.IsZero() {
		t.Fatalf("recovery replaced earlier activity: %+v", receipt)
	}
}

func TestPullRequestLookupAdoptsExactHead(t *testing.T) {
	t.Parallel()

	const branch = "detent/acme_widgets_18"
	tests := []struct {
		name string
		body string
		want bool
	}{
		{name: "exact head", body: `{"issues":[{"head_ref_name":"detent/acme_widgets_18","url":"https://github.test/acme/widgets/pull/18"}]}`, want: true},
		{name: "nested exact head", body: `{"pull_requests":[{"url":"https://github.test/acme/widgets/pull/18","head":{"ref":"detent/acme_widgets_18"}}]}`, want: true},
		{name: "unrelated head", body: `{"issues":[{"head_ref_name":"detent/acme_widgets_17","url":"https://github.test/acme/widgets/pull/17"}]}`},
		{name: "url without head", body: `{"issues":[{"url":"https://github.test/acme/widgets/pull/18","pull_request":{}}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := pullRequestLookupAdopts(AgentUpdate{Delta: tt.body}, branch)
			if got != tt.want {
				t.Fatalf("pullRequestLookupAdopts() = %v, want %v for %s", got, tt.want, tt.body)
			}
		})
	}
}

func TestDeliverableCommandErrorNeverReportsNullDetail(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  *DeliverableCommandError
		want []string
	}{
		{
			name: "structured response",
			err: &DeliverableCommandError{
				Operation: "codex_apps/github.create_pull_request", Arguments: `{"head":"detent/acme_widgets_18"}`,
				Status: "failed", Message: "HTTP 502: unavailable", Body: `{"status":502}`,
			},
			want: []string{"status=failed", `arguments={"head":"detent/acme_widgets_18"}`, "HTTP 502: unavailable", `response={"status":502}`},
		},
		{
			name: "null payload",
			err: &DeliverableCommandError{
				Operation: "codex_apps/github.create_pull_request", Arguments: "null", Status: "failed", Message: "null", Body: "null",
			},
			want: []string{"status=failed"},
		},
		{
			name: "no detail",
			err:  &DeliverableCommandError{Operation: "codex_apps/github.create_pull_request"},
			want: []string{"detail=no error detail returned"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := tt.err.Error()
			for _, want := range tt.want {
				if !strings.Contains(got, want) {
					t.Fatalf("Error() = %q, want containing %q", got, want)
				}
			}
			if strings.Contains(got, "null") {
				t.Fatalf("Error() = %q, want no null detail", got)
			}
		})
	}
}

func TestRecoverablePullRequestDeliverableRequiresOnlyPullRequestFailure(t *testing.T) {
	t.Parallel()

	pullRequestErr := &DeliverableCommandError{OperationClass: "pull_request", Operation: "codex_apps/github.create_pull_request"}
	pushErr := &DeliverableCommandError{OperationClass: "push", Operation: "git push"}
	tests := []struct {
		name   string
		err    error
		pushed bool
		want   bool
	}{
		{name: "only pull request failed after push", err: pullRequestErr, pushed: true, want: true},
		{name: "branch was not pushed", err: pullRequestErr, pushed: false},
		{name: "push also failed", err: errors.Join(pullRequestErr, pushErr), pushed: true},
		{name: "unrelated turn error also occurred", err: errors.Join(pullRequestErr, errors.New("agent transport failed")), pushed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, got := recoverablePullRequestDeliverable(agentTurnExecution{
				result: RunResult{PullRequestHeadPushed: tt.pushed},
				err:    tt.err,
			})
			if got != tt.want {
				t.Fatalf("recoverablePullRequestDeliverable() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAgentRunProgressRetainsLastCommand(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		updates []AgentUpdate
		want    string
	}{
		{name: "no command", updates: []AgentUpdate{{Type: AgentUpdateMessageDelta, Delta: "go test ./..."}}},
		{name: "latest command survives messages", updates: []AgentUpdate{
			{Type: AgentUpdateToolStarted, Command: "go build ./..."},
			{Type: AgentUpdateToolStarted, Command: "go test ./..."},
			{Type: AgentUpdateMessageDelta, Delta: "waiting for tests"},
			{Type: AgentUpdateTokenUsage},
			{Type: AgentUpdateToolStarted, Tool: "read_file"},
		}, want: "go test ./..."},
		{name: "bounded command", updates: []AgentUpdate{{Type: AgentUpdateToolStarted, Command: strings.Repeat("x", 8192)}}, want: runtimeoutput.Truncate(strings.Repeat("x", 8192), 2048).Value},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			progress := newAgentRunProgress(runtimeoutput.Policy{}, "", "", 0, "", 0)
			for _, update := range tt.updates {
				progress.apply(update, time.Now())
			}
			var usage UsageUpdate
			runner := &Runner{}
			err := runner.publishRunUpdate(t.Context(), RunRequest{Admission: &AdmissionRequest{}, OnUsageUpdate: func(update UsageUpdate) error { usage = update; return nil }}, workspace.Info{}, workspace.Issue{}, progress, RunResult{}, time.Now(), time.Now(), 1, false, false)
			if err != nil {
				t.Fatal(err)
			}
			if usage.LastCommand != tt.want {
				t.Fatalf("last command = %q, want %q", usage.LastCommand, tt.want)
			}
		})
	}
}

func TestWorkspaceIssuePullRequestComparison(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"OPEN", "CLOSED", "MERGED", " closed "} {
		t.Run(state, func(t *testing.T) {
			got := runworkspace.Issue("project", connector.Issue{PullRequest: &connector.PullRequest{
				State: state, HeadSHA: "old-head", BaseSHA: "old-base", BaseRef: "main",
			}})
			if state == "OPEN" {
				if got.PullRequestHeadSHA != "old-head" || got.BaseRef != "old-base" || got.ProgressBaseRef != "main" {
					t.Fatalf("open PR comparison = %+v", got)
				}
			} else if got.PullRequestHeadSHA != "" || got.BaseRef != "" || got.ProgressBaseRef != "" {
				t.Fatalf("terminal PR must use default base only: %+v", got)
			}
			wantLanded := ""
			if got.LandedHeadSHA != wantLanded {
				t.Fatalf("landed head = %q, want %q", got.LandedHeadSHA, wantLanded)
			}
		})
	}
}
