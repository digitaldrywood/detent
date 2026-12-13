package nochange_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/scenariotest"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func runNoChangeCompletion(t *testing.T, factories scenariotest.Constructors) {
	scenariotest.RepositoryRootOnce.Do(func() { scenariotest.NativeChangeFixtureRoot = os.Getenv("TMPDIR") })
	for _, reported := range []string{"current", "stale", "empty Change already integrated", "restored without verification target"} {
		t.Run(reported, func(t *testing.T) {
			t.Parallel()
			h := scenariotest.NewPlannerHub(t, "In Review", []tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}}, {Name: "In Progress", Dispatchable: true, Transitions: []string{"In Review", "Done", "Todo"}}, {Name: "In Review", Transitions: []string{"In Progress", "Done"}}, {Name: "Done", Terminal: true, Transitions: []string{"Todo"}}}, factories)
			issue := h.CreateInProgress(t, "Verify existing behavior")
			h.Claim(t, issue.ID)
			e := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution)
			e.SetRepository(scenariotest.NativeChangeRepository)
			base := scenariotest.NativeChangeFixtureHead("b")
			e.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) {
				return tracker.AttemptDiffRequest{BaseSHA: base, HeadSHA: base}, true
			})
			if err := e.Start(t.Context(), tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
				t.Fatal(err)
			}
			if err := e.Checkpoint(t.Context(), tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "clean", HeadSHA: base, ExternalEffect: "none", EffectState: "none"}); err != nil {
				t.Fatal(err)
			}
			sha := base
			if reported == "stale" {
				sha = strings.Repeat("a", 40)
			}
			if reported == "empty Change already integrated" {
				item := tracker.NativeWorkItemID(issue.ID)
				change, err := h.Admin.CreateChange(t.Context(), item, tracker.CreateChange{Mutation: api.NativeMutationKey(), Title: "Already integrated behavior"})
				if err != nil {
					t.Fatal(err)
				}
				capture := scenariotest.NativeChangeSourceFixture(t.Context(), t, scenariotest.NativeChangeFixtureHead("a"), scenariotest.NativeChangeFixtureHead("c"))
				capture.Source.DiffSHA256 = tracker.ChangeSourceDigest(nil)
				version := h.PublishCaptured(t, item, change.ID, scenariotest.NativeChangeFixtureHead("c"), &capture)
				if version.Source == nil || version.Source.DiffSHA256 != tracker.ChangeSourceDigest(nil) {
					t.Fatal("fixture must have an empty published source delta")
				}
				if err := e.RecordSourceValidation(t.Context(), gate.CommandResult{Command: "true", HeadSHA: base, TreeSHA: strings.Repeat("d", 40)}); err != nil {
					t.Fatal(err)
				}
			}
			message := "```detent-status\nschema: 1\nstatus: complete\nfields:\n  completion_kind: no_change_needed\n  completion_verified_sha: " + sha + "\n  completion_evidence: Target regression passed\n```"
			if err := e.PrepareFinish(t.Context(), "succeeded", message, nil); err != nil {
				t.Fatal(err)
			}
			for _, read := range []struct {
				name string
				read func(context.Context) (runner.NativeValidation, error)
			}{{"review", e.ReviewVersion}, {"validator", e.ValidatorVersion}, {"security_audit", e.SecurityAuditVersion}} {
				input, err := read.read(t.Context())
				if err != nil || input.Version == nil || input.Version.BaseSHA != base || input.Version.HeadSHA != base || input.Diff == nil || len(input.Diff.Files) != 0 {
					t.Fatalf("%s did not receive current-base evidence: %+v, %v", read.name, input, err)
				}
			}
			change := e.NativeChange()
			if change == nil || change.Changed || change.ChangeID != "" || change.VersionID != "" || change.Landing != nil || change.Reviewed {
				t.Fatalf("unreviewed no-change report created a deliverable or approval: %+v", change)
			}
			input, err := e.ReviewVersion(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if reported == "empty Change already integrated" {
				result := gate.ValidatorResult{VersionID: input.Version.ID, Repository: input.Version.Repository, BaseSHA: base, HeadSHA: base, Verdict: gate.ValidatorVerdictPass, Score: 1, SessionID: 41, Submitted: true, Summary: "Acceptance criteria hold on the current base"}
				if err := e.RecordReview(t.Context(), result); err != nil {
					t.Fatal(err)
				}
				result.SessionID = 42
				if err := e.RecordValidator(t.Context(), result); err != nil {
					t.Fatal(err)
				}
				if !e.NativeChange().NoChangeAccepted(gate.Config{Run: "true", AutomatedReview: gate.AutomatedReviewRequired, Validator: gate.ValidatorConfig{Enabled: true}}) {
					t.Fatal("approved empty Change did not complete through no-change acceptance")
				}
				return
			}
			result := gate.ValidatorResult{VersionID: input.Version.ID, Repository: input.Version.Repository, BaseSHA: base, HeadSHA: base, Verdict: gate.ValidatorVerdictRework, SessionID: 42, Submitted: true, Summary: "Acceptance regression is missing"}
			if err := e.RecordReview(t.Context(), result); err != nil {
				t.Fatal(err)
			}
			if got := e.NativeChange(); got.ImplementationReview == nil || got.ImplementationReview.Summary != result.Summary || got.Reviewed {
				t.Fatalf("rejection feedback was lost: %+v", got)
			}
			if reported == "restored without verification target" {
				e.RetainCompletion()
				change, err := e.SourceReview(t.Context())
				if err != nil || change.VersionError == "" || change.ImplementationReview != nil || change.Validator != nil || change.SecurityAudit != nil {
					t.Fatalf("restored completion did not request fresh source verification: %+v, %v", change, err)
				}
				if err := e.PrepareSourceIteration(t.Context(), tracker.NativeChangeReference{HeadSHA: base}); err != nil {
					t.Fatal(err)
				}
				if !e.OwnsWork() {
					t.Fatal("source iteration discarded explicit handoff ownership")
				}
				return
			}
			if _, err := e.SourceReview(t.Context()); !errors.Is(err, runner.ErrValidatorInfrastructure) {
				t.Fatalf("unavailable source verification was not instance-owned: %v", err)
			}
			if err := e.PrepareSourceIteration(t.Context(), tracker.NativeChangeReference{HeadSHA: base}); err != nil {
				t.Fatal(err)
			}
			if e.OwnsWork() {
				t.Fatal("source iteration retained an abandoned prepared publisher")
			}
		})
	}
}

type noChangeEvidenceAgent struct{ scenariotest.CommittingAgent }

func (a *noChangeEvidenceAgent) RunTurn(ctx context.Context, request runner.AgentTurnRequest, update runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return a.RunTurnWithTools(ctx, request, nil, nil, update)
}

func (a *noChangeEvidenceAgent) RunTurnWithTools(ctx context.Context, request runner.AgentTurnRequest, tools []runner.AgentTool, handler runner.AgentToolHandler, update runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	if strings.Contains(request.Prompt, "Detent's independent security auditor") {
		a.Calls++
		if request.Workspace == a.Workspace || request.Resume.ThreadID != "" {
			return runner.AgentTurnResult{}, errors.New("audit reused implementation workspace or session")
		}
		if err := update(runner.AgentUpdate{Type: runner.AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 1 << 30, GroupID: 1 << 30, StartedAt: time.Now()}}); err != nil {
			return runner.AgentTurnResult{}, err
		}
		if err := update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: `{"verdict":"pass","summary":"No security changes; inspected current base evidence","findings":[]}`}); err != nil {
			return runner.AgentTurnResult{}, err
		}
		return runner.AgentTurnResult{ThreadID: "thread-audit", TurnID: "audit-turn", AuthenticationMode: "api_key"}, nil
	}
	return a.CommittingAgent.RunTurnWithTools(ctx, request, tools, handler, update)
}

func runNoChangeRequiredGates(t *testing.T, factories scenariotest.Constructors) {
	const reviewAdvances = 2
	scenariotest.RepositoryRootOnce.Do(func() { scenariotest.NativeChangeFixtureRoot = os.Getenv("TMPDIR") })
	scenariotest.IsolateNativeChangeGit(t)
	for _, test := range []struct {
		name                string
		audit               bool
		ssh                 bool
		advance             bool
		advanceDuringReview bool
		rewriteDuringReview bool
		restart             bool
		advanceAfterRun     bool
		rewriteAfterRun     bool
	}{
		{name: "review and validation"},
		{name: "base advances during implementation", advance: true},
		{name: "base advances cleanly during review", advanceDuringReview: true},
		{name: "base rewritten during review", rewriteDuringReview: true},
		{name: "security audit", audit: true},
		{name: "SSH security audit", audit: true, ssh: true},
		{name: "restart deferred completion", audit: true, restart: true},
		{name: "SSH base advances cleanly after exit", ssh: true, advanceAfterRun: true},
		{name: "base advances cleanly during restart", restart: true, advanceAfterRun: true},
		{name: "SSH base rewritten after exit", ssh: true, rewriteAfterRun: true},
		{name: "base rewritten during restart", restart: true, rewriteAfterRun: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := scenariotest.NewPlannerHub(t, "In Review", []tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}}, {Name: "In Progress", Dispatchable: true, Transitions: []string{"In Review", "Done", "Todo"}}, {Name: "In Review", Transitions: []string{"In Progress", "Done"}}, {Name: "Done", Terminal: true, Transitions: []string{"Todo"}}}, factories)
			gateCfg := gate.Config{Run: "git status --porcelain", SecurityAudit: gate.SecurityAuditConfig{Enabled: test.audit}, AutomatedReview: gate.AutomatedReviewRequired, Validator: gate.ValidatorConfig{Enabled: true}}
			workflow := config.Workflow{Config: config.Default(), Prompt: "Complete the issue"}
			if test.advanceDuringReview || test.rewriteDuringReview {
				workflow.Config.Agent.MaxRetryBackoffMS = 1
			}
			workflow.Config.Gate = gateCfg
			workflow.Config.Tracker.Kind, workflow.Config.Tracker.Repository = config.TrackerHubNative, scenariotest.NativeChangeRepository
			next, err := config.ResolvePolicy(workflow)
			if err != nil {
				t.Fatal(err)
			}
			workflow.Config.Policy = next
			if _, err := h.Admin.ApproveProjectPolicy(t.Context(), policy.Change{ExpectedID: h.Descriptor.ID, Policy: next}); err != nil {
				t.Fatal(err)
			}
			h.Descriptor = next
			issue := h.CreateInProgress(t, "Complete the requested work")
			candidate := h.Claim(t, issue.ID)
			execution := h.Scheduler.RunExecution(issue.ID)
			source := scenariotest.NativeChangeSourceRepo(t)
			baseOutput, err := exec.CommandContext(t.Context(), "git", "-C", source, "rev-parse", "HEAD").Output()
			if err != nil {
				t.Fatal(err)
			}
			base := strings.TrimSpace(string(baseOutput))
			remote := filepath.Join(t.TempDir(), "origin.git")
			h.ConfigureCloneURL(remote)
			scenariotest.NativeChangeGit(t, source, "init", "--bare", "-b", "main", remote)
			scenariotest.NativeChangeGit(t, source, "remote", "add", "origin", scenariotest.NativeChangeRepository)
			scenariotest.NativeChangeGit(t, source, "config", "url."+remote+".insteadOf", scenariotest.NativeChangeRepository)
			scenariotest.NativeChangeGit(t, source, "push", "-u", "origin", "main")
			gitConfig := filepath.Join(t.TempDir(), "gitconfig")
			t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
			scenariotest.NativeChangeGit(t, source, "config", "--global", "url."+remote+".insteadOf", scenariotest.NativeChangeRepository)
			backend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{ProcessSource: scenariotest.EmptyProcessSource, Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true})
			if err != nil {
				t.Fatal(err)
			}
			sessions := api.NewRunnerSessions(h.Native)
			message := "```detent-status\nschema: 1\nstatus: no_change_needed\nfields:\n  completion_verified_sha: " + strings.Repeat("a", 40) + "\n  completion_evidence: Inspect README.md and run git status --porcelain on current base\n```"
			provider := &noChangeEvidenceAgent{CommittingAgent: scenariotest.CommittingAgent{FinalMessage: message, Validator: "pass"}}
			if test.rewriteDuringReview {
				provider.OnVerifyResume = func(req runner.AgentProcessRequest, resume runner.AgentResume) error {
					if resume.ThreadID != "thread-native" {
						return errors.New("no-change correction did not resume the original implementation session")
					}
					scenariotest.NativeChangeGit(t, req.Workspace, "fetch", "origin", "main")
					scenariotest.NativeChangeGit(t, req.Workspace, "reset", "--hard", "FETCH_HEAD")
					return nil
				}
			}
			verifiedBase := base
			if test.advance || test.advanceDuringReview || test.rewriteDuringReview {
				remaining := 1
				if test.advanceDuringReview || test.rewriteDuringReview {
					remaining = reviewAdvances
				}
				mutate := func() {
					if remaining == 0 {
						return
					}
					remaining--
					if err := os.WriteFile(filepath.Join(source, "LATEST.md"), []byte(base+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					scenariotest.NativeChangeGit(t, source, "add", "LATEST.md")
					if test.rewriteDuringReview {
						scenariotest.NativeChangeGit(t, source, "commit", "--amend", "-m", "rewrite current base")
						scenariotest.NativeChangeGit(t, source, "push", "--force", "origin", "main")
					} else {
						scenariotest.NativeChangeGit(t, source, "commit", "-m", "advance current base")
						scenariotest.NativeChangeGit(t, source, "push", "origin", "main")
					}
					output, err := exec.CommandContext(t.Context(), "git", "-C", source, "rev-parse", "HEAD").Output()
					if err != nil {
						t.Fatal(err)
					}
					base = strings.TrimSpace(string(output))
					if test.advance || test.rewriteDuringReview {
						verifiedBase = base
					}
				}
				if test.advance {
					provider.DuringTurn = mutate
				} else {
					provider.DuringValidation = func(runner.AgentTurnRequest) { mutate() }
				}
			}

			agent, err := runner.NewRunner(runner.Dependencies{ProcessSource: scenariotest.EmptyProcessSource, Store: sessions, ProjectID: "local", Workflow: workflow, Workspace: backend, AgentBackend: provider, ReapWorkspaceProcesses: func(context.Context, string, time.Duration) (int, error) { return 0, nil }})
			if err != nil {
				t.Fatal(err)
			}
			runExecution := execution
			closePeers := func() {}
			if test.ssh {
				runExecution, closePeers = scenariotest.NativeSSHExecution(t, t.Context(), execution, t.TempDir())
				defer closePeers()
			}
			result, err := agent.Run(t.Context(), runner.RunRequest{Execution: runExecution, ProjectID: "local", Issue: candidate, Mode: runner.RunModeImplement, DeferExecutionFinish: test.restart || test.advanceDuringReview || test.rewriteDuringReview})
			if err != nil {
				t.Fatal(err)
			}
			owner := execution.(*scenariotest.OwnedExecution)
			change := result.NativeChange
			wantCalls := 3 + boolCount(test.audit)
			if test.rewriteDuringReview {
				wantCalls *= reviewAdvances + 1
			}
			if change == nil || !change.NoChangeAccepted(gateCfg) || change.HeadSHA != verifiedBase || change.ChangeID != "" || change.VersionID != "" || change.Landing != nil || provider.Calls != wantCalls {
				t.Fatalf("no-change gates did not accept current base without publication: change=%+v calls=%d wantCalls=%d", change, provider.Calls, wantCalls)
			}
			if owner.CompletionSnapshot().WorktreeHead != verifiedBase {
				t.Fatalf("no-change completion created a commit instead of verifying base: head=%s base=%s", owner.CompletionSnapshot().WorktreeHead, verifiedBase)
			}
			seen := map[int64]bool{}
			for _, result := range []*gate.ValidatorResult{change.ImplementationReview, change.Validator} {
				if result == nil || result.SessionID == 0 || seen[result.SessionID] || !strings.Contains(result.Repository, "example") {
					t.Fatalf("review session was not independent: %+v", result)
				}
				seen[result.SessionID] = true
			}
			if test.audit && (change.SecurityAudit == nil || seen[change.SecurityAudit.SessionID]) {
				t.Fatalf("audit did not have an independent session: %+v", change.SecurityAudit)
			}
			if len(owner.CompletionData().Steps) < 4 {
				t.Fatalf("gate receipts were not retained: %+v", owner.CompletionData().Steps)
			}
			current, err := h.Native.CurrentChange(t.Context(), tracker.NativeWorkItemID(issue.ID))
			if err != nil || current.Change.ID != "" {
				t.Fatalf("no-change run published a Change: %+v, %v", current, err)
			}
			closePeers()
			if !test.ssh && !test.restart && !test.advanceDuringReview && !test.rewriteDuringReview {
				return
			}
			if test.restart {
				client := owner.Claim.Source.NativeClient().Transport()
				transport := scenariotest.FixtureClient(client).Requests.Load()
				transitionAttempts := 0
				scenariotest.FixtureClient(client).Requests.Store(scenariotest.ExecutionRoundTrip(func(request *http.Request) (*http.Response, error) {
					if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/workflow") {
						transitionAttempts++
						return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("completion unavailable")), Request: request}, nil
					}
					return transport.RoundTrip(request)
				}))
				if err := h.Connector.UpdateIssueState(t.Context(), issue.ID, "Done"); err == nil || transitionAttempts == 0 {
					t.Fatalf("completion transition was not deferred: requests=%d error=%v", transitionAttempts, err)
				}
				scenariotest.FixtureClient(client).Requests.Store(transport)
				owner.RetainCompletion()
				saved := owner.CompletionState()
				h.Scheduler, err = scenariotest.NewTestScheduler(h.Native.Transport(), scenariotest.SchedulerConfig{OrganizationID: h.Organization, NativeProjects: map[string]tracker.ProjectID{"local": h.Project}, Machine: scenariotest.FixtureSchedulerMachine(h.Scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, LeaseHold: h.LeaseHold})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := h.Scheduler.RestoreCompletion(t.Context(), orchestrator.SchedulingRequest{ProjectID: "local", Policy: h.Descriptor, Repository: scenariotest.NativeChangeRepository}, candidate, saved); err != nil {
					t.Fatal(err)
				}
				owner = h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution)
			}
			if test.advanceAfterRun || test.rewriteAfterRun {
				if test.rewriteAfterRun {
					if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("changed verification input after worker exit\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					scenariotest.NativeChangeGit(t, source, "add", "README.md")
					scenariotest.NativeChangeGit(t, source, "commit", "--amend", "-m", "rewrite after worker exit")
					scenariotest.NativeChangeGit(t, source, "push", "--force", "origin", "main")
				} else {
					if err := os.WriteFile(filepath.Join(source, "OTHER.md"), []byte("unrelated advance after worker exit\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					scenariotest.NativeChangeGit(t, source, "add", "OTHER.md")
					scenariotest.NativeChangeGit(t, source, "commit", "-m", "advance after worker exit")
					scenariotest.NativeChangeGit(t, source, "push", "origin", "main")
				}
			}
			verified, err := owner.SourceReview(t.Context())
			if err != nil {
				t.Fatalf("completion could not verify source after worker exit or restart: %v", err)
			}
			if test.rewriteAfterRun {
				if verified.NoChangeAccepted(gateCfg) || !strings.Contains(verified.VersionError, "base advanced") {
					t.Fatalf("completion accepted a rewritten base: %+v", verified)
				}
				return
			}
			if !verified.NoChangeAccepted(gateCfg) {
				t.Fatalf("completion lost accepted gate receipts: %+v", verified)
			}
			item := tracker.NativeWorkItemID(issue.ID)
			verdict, err := h.Native.LatestRoundVerdict(t.Context(), item)
			if err != nil {
				t.Fatal(err)
			}
			if verdict != nil {
				t.Fatalf("no-change verdict was published before authoritative acceptance: %+v, %v", verdict, err)
			}
			if test.restart {
				if err := h.Connector.UpdateIssueState(t.Context(), issue.ID, "Done"); err != nil {
					t.Fatal(err)
				}
				at := time.Now().UTC()
				if err := owner.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{Phase: "completed", HeartbeatAt: at, Completion: &tracker.NativeCompletionObservation{AcceptanceRecorded: true, ObservedAt: at}}); err != nil {
					t.Fatal(err)
				}
				if err := h.Scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
					t.Fatal(err)
				}
				if err := owner.Validate(t.Context()); !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
					t.Fatalf("restored completion retained execution authority: %v", err)
				}
				if state := h.State(t, issue.ID); state != "Done" || provider.Calls != 3+boolCount(test.audit) {
					t.Fatalf("restored completion did not finish without another worker turn: state=%s calls=%d", state, provider.Calls)
				}
			} else {
				scenariotest.RunNativeCompletionBackend(t, h, &scenariotest.NativeCompletionRunner{Runner: agent, Prepared: &result, Gate: gateCfg, Completed: make(chan scenariotest.NativeCompletionRun, 1)}, runner.RunRequest{Execution: owner, ProjectID: "local", Issue: candidate, Mode: runner.RunModeImplement}, "Done")
			}
			verdict, err = h.Native.LatestRoundVerdict(t.Context(), item)
			if err != nil || verdict == nil || verdict.Action != progresscheck.RoundDone || verdict.Disposition != progresscheck.NoChangeDisposition || verdict.HeadSHA != verifiedBase || verdict.AttemptID != owner.CompletionData().AttemptID || verdict.LeaseID != owner.Recovery().Lease.ID {
				t.Fatalf("no-change completion has no verified verdict for the original claim: %+v, %v", verdict, err)
			}
		})
	}
}

func boolCount(value bool) int {
	if value {
		return 1
	}
	return 0
}
