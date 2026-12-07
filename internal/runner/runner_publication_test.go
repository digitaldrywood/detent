package runner

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/runner/runworkspace"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/forgeavailability"
	"github.com/digitaldrywood/detent/internal/runtimeoutput"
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
		name                      string
		updates                   []AgentUpdate
		wantErr                   string
		wantPullRequestUpdated    bool
		wantPullRequestHeadPushed bool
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
			name: "successful no-op push does not report a changed head",
			updates: []AgentUpdate{
				{Type: AgentUpdateToolStarted, ItemID: "push", Tool: "commandExecution", Delta: "git push -u origin HEAD"},
				{Type: AgentUpdateToolCompleted, ItemID: "push", Tool: "commandExecution", Status: "completed", Delta: "Everything up-to-date"},
				{Type: AgentUpdateTurnCompleted, Status: "completed"},
			},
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
			prNumber := 1212

			r := &Runner{
				now:    time.Now,
				logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			}
			execution := r.runAgentTurn(
				context.Background(),
				&toolUpdateAgentBackend{updates: tt.updates},
				AgentTurnRequest{},
				RunRequest{Issue: connector.Issue{ID: "issue-1211", Identifier: "digitaldrywood/detent#1211", PRNumber: &prNumber, PRRepository: "digitaldrywood/detent"}},
				workspace.Info{},
				workspace.Issue{},
				config.Agent{},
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
		})
	}
}

func TestAgentRunProgressUsesStreamedCommandErrorInsteadOfCommandPayload(t *testing.T) {
	t.Parallel()

	progress := newAgentRunProgress(runtimeoutput.Policy{}, "", 0)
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

	err := progress.DeliverableError()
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
			progress := newAgentRunProgress(runtimeoutput.Policy{}, "", 0)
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

			err := progress.DeliverableError()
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

	progress := newAgentRunProgress(runtimeoutput.Policy{}, "", 0)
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

	if progress.TurnCount() != 1 {
		t.Fatalf("turnCount() = %d, want 1", progress.TurnCount())
	}
	if progress.SessionID != "thread-root-turn-root" {
		t.Fatalf("sessionID = %q, want root provider session", progress.SessionID)
	}
	if progress.LastEvent != string(AgentUpdateTurnCompleted) || progress.LastMessage != "turn completed" {
		t.Fatalf("child telemetry = event %q message %q, want completed turn activity", progress.LastEvent, progress.LastMessage)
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
			progress := newAgentRunProgress(runtimeoutput.Policy{}, "", 0)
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
