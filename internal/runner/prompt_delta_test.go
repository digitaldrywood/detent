package runner

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestRunnerFollowupPrompt(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		resume   bool
		changed  bool
		wantFull bool
	}{
		{"same thread", true, false, false},
		{"changed issue context", true, true, false},
		{"fresh thread", false, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			backend := &fakeCodexClient{result: AgentTurnResult{ThreadID: "thread-2661", SessionID: "session-2661"}}
			full := strings.Repeat("Standing workflow instructions.\n", 2000)
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
				Workflow:     config.Workflow{Prompt: full + "\n{{ issue.description }}"},
				Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Key: "2661", Branch: "detent/2661"}},
				AgentBackend: backend,
				Store:        &fakeSessionStore{sessionID: 2661},
			})
			if err != nil {
				t.Fatal(err)
			}
			req := RunRequest{Issue: connector.Issue{ID: "2661", Identifier: "digitaldrywood/detent#2661", Title: "Prompt delta", Description: "Original handoff"}}
			if _, err := runner.Run(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(backend.request.Prompt, full) {
				t.Fatal("initial prompt lost workflow")
			}
			if tt.resume {
				req.RetryMode = RetryModeResume
				req.ResumeState = store.AgentResumeState{ProviderThreadID: "thread-2661", ProviderSessionID: "session-2661"}
			}
			if tt.changed {
				req.Issue.Description = "New handoff text"
			}
			if _, err := runner.Run(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			got := backend.request.Prompt
			if strings.Contains(got, full) != tt.wantFull {
				t.Fatalf("full prompt present = %v, want %v", strings.Contains(got, full), tt.wantFull)
			}
			if !tt.wantFull && len(got) >= 4096 {
				t.Fatalf("follow-up has %d bytes", len(got))
			}
			if tt.changed && !strings.Contains(got, "New handoff text") {
				t.Fatalf("missing changed context: %s", got)
			}
			if tt.resume {
				req.Issue.Description = "New handoff text\nAdditional comment"
				if _, err := runner.Run(context.Background(), req); err != nil {
					t.Fatal(err)
				}
				got = backend.request.Prompt
				if len(got) >= 4096 || !strings.Contains(got, "Additional comment") || !strings.Contains(got, "after all earlier updates") {
					t.Fatalf("third turn prompt = %q", got)
				}
			}
		})
	}
}

func TestFollowupPromptUnknownHistory(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		previous AgentResume
		resume   AgentResume
		wantFull bool
	}{
		{"unknown thread", AgentResume{}, AgentResume{ThreadID: "new"}, true},
		{"different thread", AgentResume{ThreadID: "old"}, AgentResume{ThreadID: "new"}, true},
		{"session backend", AgentResume{SessionID: "same"}, AgentResume{SessionID: "same"}, false},
		{"thread with new turn session", AgentResume{ThreadID: "same", SessionID: "turn1"}, AgentResume{ThreadID: "same", SessionID: "turn2"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &Runner{promptHistory: map[string]sessionPrompt{"issue": {resume: tt.previous, text: "full prompt"}}}
			got := r.followupPrompt("issue", tt.resume, "full prompt")
			if (got == "full prompt") != tt.wantFull {
				t.Fatalf("prompt = %q", got)
			}
		})
	}
}

func TestNativeOrphanHandoffPreservesPlanOnly(t *testing.T) {
	t.Parallel()
	for _, planOnly := range []bool{false, true} {
		t.Run(strconv.FormatBool(planOnly), func(t *testing.T) {
			backend := &fakeCodexClient{}
			run, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
				Workflow:     config.Workflow{Config: config.Config{Tracker: config.Tracker{Kind: config.TrackerHubNative}, Agent: config.Agent{Followups: config.Followups{Enabled: true}}}, Prompt: "Implement the issue"},
				Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Key: "wi_example", Branch: "detent/wi_example"}},
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}
			mode, role := RunModeImplement, RoleCode
			if planOnly {
				mode, role = RunModePlan, RolePlan
			}
			request := RunRequest{
				Issue: connector.Issue{ID: "wi_example", Identifier: "prj_example#1", State: "In Progress", ModelOverride: "gpt-5.6-codex", Metadata: map[string]string{"hub_profile": "native", "hub_project_id": "prj_example"}},
				Mode:  mode, WorkAttemptID: 12, Generation: 2, RetryMode: RetryModeResume,
				ResumeState: store.AgentResumeState{DetentSessionID: 11, ProviderThreadID: "original-thread", RequestedModel: "gpt-5.6-codex", AgentBackendID: "codex", AgentBackendKind: "codex", AgentRole: role, Orphaned: true},
			}
			request.Execution = prepareOrphanResumeExecution(t, run, request.ResumeState)
			_, err = run.Run(t.Context(), request)

			if err != nil {
				t.Fatal(err)
			}
			prompt := backend.request.Prompt
			if !strings.Contains(prompt, "## Native completion contract") {
				t.Fatal("native orphan lost current completion ownership")
			}
			if !strings.HasPrefix(prompt, orphanRestartInstruction) || strings.Contains(prompt, repositoryHandoffContract) || strings.Contains(prompt, "## Blocked handoff") {
				t.Error("native orphan inherited the GitHub Workpad handoff")
			}
			if !strings.Contains(prompt, "## Completion handoff") || !strings.Contains(prompt, `completion_work_attempt_id: "12"`) {
				t.Error("native orphan lost the current attempt completion fields")
			}
			if strings.Contains(prompt, "## Out-of-scope discoveries") != !planOnly {
				t.Error("resumed plan-only permission differs for out-of-scope discoveries")
			}
		})
	}
}
