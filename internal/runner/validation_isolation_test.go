package runner

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type policyCapturingValidationWorkspace struct {
	completedExecutionWorkspace
	observedPolicy isolation.Policy
	observedPinned bool
}

func (w *policyCapturingValidationWorkspace) RunReviewCommand(ctx context.Context, info workspace.Info, issue workspace.Issue, command string) (gate.CommandResult, error) {
	w.observedPolicy, w.observedPinned = isolation.FromContext(ctx)
	return w.completedExecutionWorkspace.RunReviewCommand(ctx, info, issue, command)
}

func (*policyCapturingValidationWorkspace) VerifyReviewTree(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}

func TestRunnerValidationIsolationPolicyHonorsWorkflowAllowLocalBinding(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name              string
		issuePolicy       *isolation.Policy
		allowLocalBinding *bool
		wantPinned        bool
		wantTier          string
		wantLocalBinding  bool
	}{
		{
			name:             "sandbox lease without workflow grant denies local binding",
			issuePolicy:      &isolation.Policy{Tier: isolation.Sandbox, HostServices: []string{"unix:/tmp/example.sock"}},
			wantPinned:       true,
			wantTier:         isolation.Sandbox,
			wantLocalBinding: false,
		},
		{
			name:              "sandbox lease with workflow allow_local_binding=false denies local binding",
			issuePolicy:       &isolation.Policy{Tier: isolation.Sandbox},
			allowLocalBinding: new(false),
			wantPinned:        true,
			wantTier:          isolation.Sandbox,
			wantLocalBinding:  false,
		},
		{
			name:              "sandbox lease with workflow allow_local_binding=true enables local binding",
			issuePolicy:       &isolation.Policy{Tier: isolation.Sandbox, HostServices: []string{"unix:/tmp/example.sock"}},
			allowLocalBinding: new(true),
			wantPinned:        true,
			wantTier:          isolation.Sandbox,
			wantLocalBinding:  true,
		},
		{
			name:              "native-trusted lease stays untouched even when workflow grants local binding",
			issuePolicy:       &isolation.Policy{Tier: isolation.NativeTrusted},
			allowLocalBinding: new(true),
			wantPinned:        true,
			wantTier:          isolation.NativeTrusted,
			wantLocalBinding:  false,
		},
		{
			name:              "no lease policy leaves context unpinned",
			allowLocalBinding: new(true),
			wantPinned:        false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			workflow := config.Workflow{
				Config: config.Config{
					Gate: gate.Config{
						Run:       "go test ./...",
						Validator: gate.ValidatorConfig{Enabled: true},
					},
					Worker: config.Worker{AllowLocalBinding: test.allowLocalBinding},
					Agents: config.Agents{
						Backends: []config.AgentBackend{{ID: "codex", Kind: "codex", Protocol: "app-server", Command: "codex app-server"}},
						Routes: []config.AgentRoute{
							{Name: "code", Role: RoleCode, Backend: "codex", Model: "example-model"},
							{Name: "validator", Role: RoleValidator, Backend: "codex", Model: "example-model"},
						},
					},
				},
				Prompt: "Review",
			}

			t.Run("run finalization validation", func(t *testing.T) {
				t.Parallel()
				ws := &policyCapturingValidationWorkspace{
					completedExecutionWorkspace: completedExecutionWorkspace{
						retainedExecutionWorkspace: retainedExecutionWorkspace{
							fakeWorkspaceBackend: &fakeWorkspaceBackend{
								info:           workspace.Info{Path: t.TempDir(), Branch: "detent/example"},
								diffStat:       workspace.DiffStat{Files: 1},
								recoveryStates: []workspace.RecoveryState{{HeadSHA: "head-sha", WorkspaceFingerprint: "digest"}},
							},
						},
						finalizationBase: "base-sha",
					},
				}
				message := "done\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
				agent := &fakeCodexClient{
					updates: []AgentUpdate{
						{Type: AgentUpdateMessageDelta, Delta: message},
						{Type: AgentUpdateTurnCompleted, Status: "completed"},
					},
				}
				r, err := NewRunner(Dependencies{
					ProcessSource: emptyProcessSource,
					Workflow:      workflow,
					Workspace:     ws,
					AgentBackend:  agent,
				})
				if err != nil {
					t.Fatal(err)
				}
				exec := &finalizingTestExecution{}
				_, err = r.Run(t.Context(), RunRequest{
					Execution: exec,
					Issue:     connector.Issue{ID: "wi_example", Identifier: "prj_example#1", IsolationPolicy: test.issuePolicy},
					Mode:      RunModeImplement,
				})
				if err != nil {
					t.Fatalf("Runner.Run() error = %v", err)
				}
				if ws.validationCalls != 1 {
					t.Fatalf("validationCalls = %d, want 1", ws.validationCalls)
				}
				if ws.observedPinned != test.wantPinned || ws.observedPolicy.Tier != test.wantTier || ws.observedPolicy.AllowLocalBinding != test.wantLocalBinding {
					t.Fatalf("finalization validation policy = (%+v, %t), want (tier=%q allow_local_binding=%t, pinned=%t)", ws.observedPolicy, ws.observedPinned, test.wantTier, test.wantLocalBinding, test.wantPinned)
				}
			})

			t.Run("validator command execution", func(t *testing.T) {
				t.Parallel()
				ws := &policyCapturingValidationWorkspace{
					completedExecutionWorkspace: completedExecutionWorkspace{
						retainedExecutionWorkspace: retainedExecutionWorkspace{
							fakeWorkspaceBackend: &fakeWorkspaceBackend{
								info:           workspace.Info{Path: t.TempDir(), Branch: "detent/example"},
								recoveryStates: []workspace.RecoveryState{{HeadSHA: "head-sha"}},
							},
						},
					},
				}
				input, err := (&attachmentValidatorExecution{}).ValidatorVersion(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				input.Version.HeadSHA = "head-sha"
				input.Diff.HeadSHA = "head-sha"
				backend := &diagnosticCommandBackend{
					t:     t,
					calls: []AgentToolCall{{Name: "detent_run_validation", Arguments: json.RawMessage(`{"command":"go test ./..."}`)}},
				}
				r, err := NewRunner(Dependencies{
					ProcessSource: emptyProcessSource,
					Workflow:      workflow,
					Workspace:     ws,
					AgentBackend:  backend,
				})
				if err != nil {
					t.Fatal(err)
				}
				_, err = r.Validate(t.Context(), ValidatorRequest{
					Issue: connector.Issue{
						ID:              "wi_example",
						Identifier:      "prj_example#1",
						Description:     "## Acceptance criteria\n- Document the source contract.\n",
						IsolationPolicy: test.issuePolicy,
					},
					NativeVersion:  input.Version,
					Diff:           input.Diff,
					retainedReview: &retainedReviewWorkspace{backend: ws, info: ws.info},
				})
				if err != nil {
					t.Fatalf("Runner.Validate() error = %v", err)
				}
				if ws.validationCalls == 0 {
					t.Fatal("expected validator to invoke RunReviewCommand")
				}
				if ws.observedPinned != test.wantPinned || ws.observedPolicy.Tier != test.wantTier || ws.observedPolicy.AllowLocalBinding != test.wantLocalBinding {
					t.Fatalf("validator command policy = (%+v, %t), want (tier=%q allow_local_binding=%t, pinned=%t)", ws.observedPolicy, ws.observedPinned, test.wantTier, test.wantLocalBinding, test.wantPinned)
				}
			})
		})
	}
}
