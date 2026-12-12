package changesource_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/scenariotest"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/testsupport"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func runNativeReworkRecoversReviewedSourceAcrossMachines(t *testing.T, factories scenariotest.Constructors) {
	scenariotest.RepositoryRootOnce.Do(func() { scenariotest.NativeChangeFixtureRoot = os.Getenv("TMPDIR") })
	newNativeChangeHubWithStates := func(t *testing.T, review string, states []tracker.NativeState, details *scenariotest.ArchivedRunDetails, maintenance time.Duration) *scenariotest.NativeChangeHub {
		fixedNow := time.Now().UTC().Truncate(time.Second)
		if maintenance == 0 {
			maintenance = time.Hour
		}
		return scenariotest.NewNativeChangeHubConfigured(t, review, states, true, false, hubserver.Config{InitialAdminToken: []byte(scenariotest.NativeChangeAdminToken), Clock: func() time.Time { return fixedNow }, RunDetails: details, WebhookMaintenanceInterval: maintenance}, factories)
	}
	t.Setenv("TMPDIR", t.TempDir())
	scenariotest.IsolateNativeChangeGit(t)
	for _, test := range []struct {
		name               string
		sourceFailure      string
		sourceAvailability string
		sourceState        string
		sourceUnknown      bool
		checkpointOnly     bool
		updatePolicy       bool
		republish          bool
		transferDirty      bool
		transfer           bool
		transferCode       bool
		workerOwnership    bool
		planning           bool
		absorbedConflict   bool
		restartIntent      string
		landing            bool
	}{
		{name: "same policy"},
		{name: "intact retained bytes reach provider", sourceFailure: "intact"},
		{name: "corrupt retained bytes", sourceFailure: "corrupt"},
		{name: "missing retained bytes", sourceFailure: "missing"},
		{name: "unknown missing local source", sourceFailure: "local", sourceAvailability: "missing", sourceState: "dirty", sourceUnknown: true, checkpointOnly: true},
		{name: "missing local source", sourceFailure: "local", sourceAvailability: "missing", sourceState: "dirty", checkpointOnly: true},
		{name: "inaccessible local source", sourceFailure: "local", sourceAvailability: "inaccessible", sourceState: "dirty", checkpointOnly: true},
		{name: "corrupt retained and missing local source", sourceFailure: "corrupt", sourceAvailability: "missing"},
		{name: "restart unfinished Rework", restartIntent: "unfinished"},
		{name: "restart stale completion Rework", restartIntent: "stale", updatePolicy: true},
		{name: "restart resolved conflict Rework", restartIntent: "resolved", absorbedConflict: true, updatePolicy: true},
		{name: "conflict resolution absorbed by target advances the Change head", absorbedConflict: true, updatePolicy: true},
		{name: "planning enabled Rework restores missing published head before provider", planning: true},
		{name: "retained source waits for writer cleanup before replacement", workerOwnership: true},
		{name: "updated policy", updatePolicy: true},
		{name: "operator republished same tree", republish: true},
		{name: "operator republished same tree with policy update", republish: true, updatePolicy: true},
		{name: "version-bound transfer restores selected source", republish: true, transfer: true},
		{name: "same-runner transfer restores source and preserves dirty custody", republish: true, transferDirty: true, transfer: true},
		{name: "code-lane transfer restores source and preserves dirty custody", republish: true, transferDirty: true, transfer: true, transferCode: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			updatePolicy := test.updatePolicy
			states := []tracker.NativeState{
				{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}},
				{Name: "In Progress", Dispatchable: true, Transitions: []string{"In Review", "Done"}},
				{Name: "In Review", Transitions: []string{"Rework", "In Progress"}},
				{Name: "Rework", Dispatchable: true, Transitions: []string{"In Review", "Done"}},
				{Name: "Done", Terminal: true},
			}
			if test.restartIntent != "" {
				states[1].Transitions = append(states[1].Transitions, "Rework", "Merging")
				states[2].Transitions = append(states[2].Transitions, "Merging")
				states[3].Transitions = append(states[3].Transitions, "Merging")
				states = append(states, tracker.NativeState{Name: "Merging", Dispatchable: true, Transitions: []string{"Rework", "Done"}})
			}
			details := &scenariotest.ArchivedRunDetails{}
			var maintenance time.Duration
			if test.sourceUnknown {
				maintenance = 10 * time.Millisecond
			}
			h := newNativeChangeHubWithStates(t, "In Review", states, details, maintenance)
			previousPolicy := h.Descriptor.ID
			h.Descriptor.Gates.Validator = true
			plan := gate.PlanConfig{Enabled: test.planning, Review: gate.PlanReviewAutomated}
			if test.planning {
				h.Descriptor.Gates.PlanEnabled, h.Descriptor.Gates.PlanReview = true, plan.Review
			}
			h.Descriptor = h.Descriptor.WithID()
			if _, err := h.Admin.ApproveProjectPolicy(t.Context(), policy.Change{ExpectedID: previousPolicy, Policy: h.Descriptor}); err != nil {
				t.Fatal(err)
			}
			issue := h.CreateInProgress(t, "Recover the reviewed code on another Mac")
			item := tracker.NativeWorkItemID(issue.ID)
			sourceA := scenariotest.NativeChangeSourceRepo(t)
			scenariotest.NativeChangeGit(t, sourceA, "branch", "-m", "dev")
			remote := filepath.Join(t.TempDir(), "origin.git")
			h.ConfigureCloneURL(remote)
			scenariotest.NativeChangeGit(t, sourceA, "init", "--bare", "-b", "dev", remote)
			scenariotest.NativeChangeGit(t, sourceA, "remote", "add", "origin", scenariotest.NativeChangeRepository)
			scenariotest.NativeChangeGit(t, sourceA, "config", "url."+remote+".insteadOf", scenariotest.NativeChangeRepository)
			scenariotest.NativeChangeGit(t, sourceA, "push", "-u", "origin", "dev")
			head := func(directory string) string {
				data, err := exec.CommandContext(t.Context(), "git", "-C", directory, "rev-parse", "HEAD").Output()
				if err != nil {
					t.Fatal(err)
				}
				return strings.TrimSpace(string(data))
			}
			headTree := func(directory, commit string) string {
				data, err := exec.CommandContext(t.Context(), "git", "-C", directory, "rev-parse", commit+"^{tree}").Output()
				if err != nil {
					t.Fatal(err)
				}
				return strings.TrimSpace(string(data))
			}
			initialBase := head(sourceA)
			if test.sourceFailure != "" {
				first := h.Claim(t, issue.ID)
				owner := h.Scheduler.RunExecution(issue.ID)
				sourceMachine := owner.Recovery().Lease.MachineID
				backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{ProcessSource: scenariotest.EmptyProcessSource, Root: filepath.Join(t.TempDir(), "source-workspaces"), SourceRoot: sourceA, AutoBranch: true})
				if err != nil {
					t.Fatal(err)
				}
				workspaceIssue := workspace.Issue{ProjectID: "local", ID: issue.ID, Identifier: issue.Identifier, BranchName: first.BranchName}
				info, err := backend.Create(t.Context(), workspaceIssue)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(info.Path, "CHANGE.md"), []byte("retained source\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				scenariotest.NativeChangeGit(t, info.Path, "add", "CHANGE.md")
				scenariotest.NativeChangeGit(t, info.Path, "commit", "-m", "retain source")
				sourceHead := head(info.Path)
				capture, err := workspace.CaptureChangeSource(t.Context(), info.Path, initialBase, sourceHead)
				if err != nil {
					t.Fatal(err)
				}
				if test.sourceState == "dirty" {
					if err := os.WriteFile(filepath.Join(info.Path, "PENDING.md"), []byte("retained dirty source\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				local, err := backend.RecoveryState(t.Context(), info, workspaceIssue)
				if err != nil {
					t.Fatal(err)
				}
				if test.sourceState == "dirty" && len(local.TrackedPaths)+len(local.UntrackedPaths) == 0 {
					t.Fatal("dirty source checkpoint has no pending bytes")
				}
				if local.HeadSHA != sourceHead || local.WorkspaceFingerprint == "" {
					t.Fatalf("source checkpoint fixture=%+v", local)
				}
				if err := owner.Start(t.Context(), tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "provider_default"}); err != nil {
					t.Fatal(err)
				}
				checkpoint := tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: sourceHead, WorkspaceDigest: local.WorkspaceFingerprint, ExternalEffect: "none", EffectState: "none"}
				if test.sourceAvailability != "" {
					checkpoint.Availability = test.sourceAvailability
				}
				if test.sourceState != "" {
					checkpoint.WorktreeState = test.sourceState
				}
				if !test.checkpointOnly {
					owner.(runner.DiffExecution).SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) {
						return tracker.AttemptDiffRequest{BaseSHA: initialBase, HeadSHA: sourceHead, Files: []tracker.AttemptDiffFile{{Path: "CHANGE.md", Status: tracker.DiffStatusAdded, Additions: 1, Patch: "@@ -0,0 +1 @@\n+retained source"}}}, true
					})
					owner.(runner.ChangeSourceExecution).SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
						return workspace.CaptureChangeSource(ctx, info.Path, base, head)
					})
				}
				if err := owner.Checkpoint(t.Context(), checkpoint); err != nil {
					t.Fatal(err)
				}
				attempt := owner.(*scenariotest.OwnedExecution).CompletionData()
				var change tracker.ChangeRequest
				var version tracker.ChangeVersion
				if !test.checkpointOnly {
					change, err = h.Admin.CreateChange(t.Context(), item, tracker.CreateChange{Mutation: api.NativeMutationKey(), Title: "Retained source"})
					if err != nil {
						t.Fatal(err)
					}
					publication := api.NativeMutationKey()
					publication.LeaseID, publication.FencingToken = owner.Recovery().Lease.ID, owner.Recovery().Lease.FencingToken
					version, err = h.Native.PublishChangeVersion(t.Context(), item, change.ID, tracker.PublishChangeVersion{Mutation: publication, SourceBundle: capture.Bundle, ChangeVersionInput: tracker.ChangeVersionInput{BaseSHA: initialBase, HeadSHA: sourceHead, MergeBaseSHA: initialBase, Repository: scenariotest.NativeChangeRepository, PolicyID: h.Descriptor.ID, AttemptID: attempt.AttemptID, RunID: attempt.RunID, Source: &capture.Source, Code: tracker.ChangeArtifact{Kind: "code", URI: scenariotest.NativeChangeRepository + "/commit/" + sourceHead, SHA256: policy.Digest([]byte(sourceHead)), Availability: "unverified"}}})
					if err != nil {
						t.Fatal(err)
					}
				}

				if err := owner.Finish(t.Context(), "interrupted"); err != nil {
					t.Fatal(err)
				}
				if err := h.Scheduler.ReleaseClaim(t.Context(), issue.ID, "interrupted"); err != nil {
					t.Fatal(err)
				}
				if err := h.Native.Release(t.Context(), owner.Recovery().Lease, "released"); err != nil {
					t.Fatal(err)
				}
				if test.sourceUnknown {
					if err := h.MarkHistoricalCheckpointSourceUnknown(t.Context(), attempt.AttemptID); err != nil {
						t.Fatal(err)
					}
					testenv.WaitUntil(t, t.Context(), func() error {
						known, err := h.CheckpointSourceKnown(t.Context(), attempt.AttemptID)
						if err == nil && !known {
							err = errors.New("hub has not classified the historical checkpoint source")
						}
						return err
					})
				}
				preserved, err := h.Admin.Recovery(t.Context(), item)
				if err != nil {
					t.Fatal(err)
				}
				if preserved.SourceAttemptID != attempt.AttemptID || len(preserved.Attempts) != 1 || preserved.Attempts[0].Checkpoint == nil || preserved.Attempts[0].Checkpoint.GitRef() || preserved.Attempts[0].Checkpoint.HeadSHA != sourceHead {
					t.Fatalf("loss fixture did not retain exact unpushed source: %+v", preserved)
				}
				var sourceKey string
				var originalSource []byte
				faultSource := func(fault bool) {
					details.Mu.Lock()
					defer details.Mu.Unlock()
					switch {
					case !fault:
						details.Archives[sourceKey] = bytes.Clone(originalSource)
					case test.sourceFailure == "missing":
						delete(details.Archives, sourceKey)
					case test.sourceFailure == "corrupt":
						details.Archives[sourceKey] = []byte{0}
					}
				}
				if !test.checkpointOnly {
					h.Seed(func(writer tenantstore.Writer) error {
						stored, err := writer.Version(t.Context(), change.ID, version.ID)
						sourceKey = stored.SourceObjectKey
						return err
					})
					details.Mu.Lock()
					originalSource = bytes.Clone(details.Archives[sourceKey])
					details.Mu.Unlock()
					if len(originalSource) == 0 || sourceKey == "" {
						t.Fatal("selected source bundle was not stored")
					}
					faultSource(true)
					t.Cleanup(func() { faultSource(false) })
				}

				expectedSite := "recover published Change source"
				if test.checkpointOnly {
					expectedSite = "checkpoint_unavailable"
				}
				var sameRefusalAttempt string
				if test.sourceAvailability == "" {
					h.Claim(t, issue.ID)
					sameMachine := h.Scheduler.RunExecution(issue.ID)
					sameRecovery := sameMachine.Recovery()
					if sameRecovery.Lease.MachineID != sourceMachine || sameRecovery.SourceAttemptID != attempt.AttemptID || sameRecovery.Lease.ID == owner.Recovery().Lease.ID || sameRecovery.Lease.FencingToken <= owner.Recovery().Lease.FencingToken {
						t.Fatalf("source recapture lost renewed fenced authority: %+v", sameRecovery)
					}
					recaptureCalls := 0
					sourceExecution := sameMachine.(runner.ChangeSourceExecution)
					sourceExecution.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
						recaptureCalls++
						if base != initialBase || head != sourceHead {
							return tracker.ChangeSourceCapture{}, errors.New("recapture requested another immutable source")
						}
						return workspace.CaptureChangeSource(ctx, info.Path, base, head)
					})
					recaptured, err := sourceExecution.RecoverChangeSource(t.Context())
					wantRecaptures := 1
					if test.sourceFailure == "intact" {
						wantRecaptures = 0
					}
					if err != nil || recaptureCalls != wantRecaptures || recaptured.Version.ID != version.ID || recaptured.Version.BaseSHA != initialBase || recaptured.Version.HeadSHA != sourceHead || recaptured.Version.Source == nil || recaptured.Version.Source.DiffSHA256 != capture.Source.DiffSHA256 || recaptured.Version.Source.Validate(initialBase, sourceHead, recaptured.Bundle) != nil {
						t.Fatalf("source runner did not restore exact immutable source: version=%+v recaptures=%d want=%d error=%v", recaptured.Version, recaptureCalls, wantRecaptures, err)
					}
					if err := h.Scheduler.ReleaseClaim(t.Context(), issue.ID, "source recapture verified"); err != nil {
						t.Fatal(err)
					}
					if err := h.Native.Release(t.Context(), sameRecovery.Lease, "released"); !api.ClaimLost(err) {
						t.Fatalf("source recapture release left its lease active: %v", err)
					}
					afterRecapture, err := h.Admin.Recovery(t.Context(), item)
					if err != nil || !reflect.DeepEqual(afterRecapture.Attempts, preserved.Attempts) || !reflect.DeepEqual(afterRecapture.Change, preserved.Change) || !reflect.DeepEqual(afterRecapture.ChangeDetail, preserved.ChangeDetail) {
						t.Fatalf("source recapture changed immutable Hub evidence: before=%+v after=%+v error=%v", preserved, afterRecapture, err)
					}
					details.Mu.Lock()
					remaining, presentAfter := details.Archives[sourceKey]
					matches := bytes.Equal(remaining, originalSource)
					damaged := bytes.Equal(remaining, []byte{0})
					details.Mu.Unlock()
					if test.sourceFailure == "missing" && presentAfter || test.sourceFailure == "corrupt" && (!presentAfter || !damaged) || test.sourceFailure == "intact" && (!presentAfter || !matches) {
						t.Fatal("same-runner recovery replaced the source object fault")
					}
				} else {
					if !test.checkpointOnly {
						_, _ = h.Admin.ChangeSource(t.Context(), item, change.ID, version.ID)
					}
					sourceIdentity, err := h.Native.Transport().RunnerIdentity(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					requireClaimSourceRefusal(t, h, issue.ID, sourceIdentity.RunnerID, "Checkpoint "+attempt.AttemptID+" on source runner "+string(sourceMachine)+" is ")
					data, err := os.ReadFile(filepath.Join(info.Path, "CHANGE.md"))
					if err != nil || string(data) != "retained source\n" {
						t.Fatalf("source refusal lost original committed bytes: content=%q error=%v", data, err)
					}
					if test.sourceState == "dirty" {
						data, err := os.ReadFile(filepath.Join(info.Path, "PENDING.md"))
						if err != nil || string(data) != "retained dirty source\n" {
							t.Fatalf("source refusal lost pending bytes: content=%q error=%v", data, err)
						}
					}
				}

				h.Native = h.OtherWorker(t)
				h.Connector.Worker, err = scenariotest.NewNativeConnector(h.Native)
				if err != nil {
					t.Fatal(err)
				}
				identity, err := h.Native.Transport().RunnerIdentity(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				machine := scenariotest.FixtureSchedulerMachine(h.Scheduler)
				machine.ID = identity.MachineID
				h.Scheduler, err = scenariotest.NewTestScheduler(h.Native.Transport(), scenariotest.SchedulerConfig{OrganizationID: h.Organization, NativeProjects: map[string]tracker.ProjectID{"local": h.Project}, Machine: machine, HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, Now: h.Clock})
				if err != nil {
					t.Fatal(err)
				}
				if test.sourceFailure != "intact" {
					refusal := "Change " + change.ID + " version " + version.ID + " has no verified Hub source; recapture the exact head on source runner " + string(sourceMachine)
					if test.sourceAvailability != "" {
						refusal = "Checkpoint " + attempt.AttemptID + " on source runner " + string(sourceMachine) + " is "
					}
					requireClaimSourceRefusal(t, h, issue.ID, identity.RunnerID, refusal)
					if test.checkpointOnly {
						after, err := h.Admin.Recovery(t.Context(), item)
						if err != nil || !reflect.DeepEqual(after.Attempts, preserved.Attempts) || !reflect.DeepEqual(after.Change, preserved.Change) || !reflect.DeepEqual(after.ChangeDetail, preserved.ChangeDetail) {
							t.Fatalf("source refusal changed retained evidence: before=%+v after=%+v error=%v", preserved, after, err)
						}
						return
					}
					faultSource(false)
				}
				candidate := h.Claim(t, issue.ID)
				faultSource(test.sourceFailure != "intact")
				execution := h.Scheduler.RunExecution(issue.ID)
				if execution.Recovery().Lease.MachineID == sourceMachine || execution.Recovery().SourceAttemptID != attempt.AttemptID {
					t.Fatalf("destination claim lost source/machine identity: %+v", execution.Recovery())
				}
				sourceB := filepath.Join(t.TempDir(), "destination")
				scenariotest.NativeChangeGit(t, sourceA, "clone", "--no-local", remote, sourceB)
				scenariotest.NativeChangeGit(t, sourceB, "remote", "set-url", "origin", scenariotest.NativeChangeRepository)
				scenariotest.NativeChangeGit(t, sourceB, "config", "url."+remote+".insteadOf", scenariotest.NativeChangeRepository)
				if _, err := exec.CommandContext(t.Context(), "git", "-C", sourceB, "cat-file", "-e", sourceHead+"^{commit}").Output(); err == nil {
					t.Fatal("destination already has unpushed source")
				}
				destination, err := workspace.NewLocalGit(workspace.LocalGitOptions{ProcessSource: scenariotest.EmptyProcessSource, Root: filepath.Join(t.TempDir(), "destination-workspaces"), SourceRoot: sourceB, AutoBranch: true})
				if err != nil {
					t.Fatal(err)
				}
				provider := &scenariotest.CommittingAgent{Staged: true, Validator: "pass", Complete: true}
				provider.DuringTurn = func() {
					data, err := os.ReadFile(filepath.Join(provider.Workspace, "CHANGE.md"))
					if err != nil || string(data) != "retained source\n" {
						t.Errorf("intact source did not reach provider: content=%q error=%v", data, err)
					}
					output, err := exec.CommandContext(t.Context(), "git", "-C", provider.Workspace, "rev-parse", "HEAD").Output()
					if got := strings.TrimSpace(string(output)); err != nil || got != sourceHead {
						t.Errorf("provider source head=%s want=%s error=%v", got, sourceHead, err)
					}
				}
				agent, err := runner.NewRunner(runner.Dependencies{ProcessSource: scenariotest.EmptyProcessSource, Store: api.NewRunnerSessions(h.Native), ProjectID: "local", Workflow: config.Workflow{Config: config.Config{Gate: gate.Config{Run: "test -f CHANGE.md", Validator: gate.ValidatorConfig{Enabled: true}}}, Prompt: "Complete the issue"}, Workspace: destination, AgentBackend: provider, FinalizationContext: scenariotest.TestDeadlineFinalizationContext(t)})
				if err != nil {
					t.Fatal(err)
				}
				request := runner.RunRequest{Execution: execution, ProjectID: "local", Issue: candidate, Mode: runner.RunModeImplement}
				intact := test.sourceFailure == "intact"
				target := "In Progress"
				if intact {
					target = "Done"
				}
				result, _, runErr := scenariotest.RunNativeCompletionBackend(t, h, &scenariotest.NativeCompletionRunner{Runner: agent, Completed: make(chan scenariotest.NativeCompletionRun, 1), Landed: make(chan scenariotest.NativeCompletionRun, 1), ExpectSourceRefusal: !intact, ExpectedRecoverySite: expectedSite, AfterSourceRefusal: func() { faultSource(false) }, Gate: gate.Config{Run: "test -f CHANGE.md", Validator: gate.ValidatorConfig{Enabled: true}}}, request, target)
				if intact {
					if runErr != nil || !result.TurnStarted || provider.Calls == 0 || provider.WritableCalls == 0 {
						t.Fatalf("intact bundle refused before provider: result=%+v calls=%d writable=%d error=%v", result, provider.Calls, provider.WritableCalls, runErr)
					}
					return
				}
				if !errors.Is(runErr, runner.ErrNativeRecoveryRequired) || !strings.Contains(runErr.Error(), expectedSite) || result.TurnStarted || provider.Calls != 0 || provider.WritableCalls != 0 {
					t.Fatalf("unavailable source started provider: result=%+v calls=%d writable=%d error=%v", result, provider.Calls, provider.WritableCalls, runErr)
				}
				after, err := h.Admin.Recovery(t.Context(), item)
				if err != nil || len(after.Attempts) != 2 || after.Attempts[1].AttemptID == sameRefusalAttempt || after.Attempts[1].MachineID == sourceMachine || after.Attempts[0].AttemptID != attempt.AttemptID || !reflect.DeepEqual(after.Attempts[0], preserved.Attempts[0]) || !reflect.DeepEqual(after.Change, preserved.Change) || !reflect.DeepEqual(after.ChangeDetail, preserved.ChangeDetail) {
					t.Fatalf("source refusal changed retained evidence: before=%+v after=%+v error=%v", preserved, after, err)
				}
				if sameRefusalAttempt != "" {
					evidence, err := h.Admin.RuntimeEvidence(t.Context(), item, sameRefusalAttempt)
					if err != nil || evidence.Attempt == nil || evidence.Attempt.AttemptID != sameRefusalAttempt || evidence.Attempt.MachineID != sourceMachine || evidence.Attempt.TerminalFailure == nil || !strings.Contains(evidence.Attempt.TerminalFailure.Error, expectedSite) {
						t.Fatalf("same-runner refusal attempt was not retained: evidence=%+v error=%v", evidence.Attempt, err)
					}
				}
				return
			}
			expectPendingLanding := false
			run := func(source string, provider *scenariotest.CommittingAgent, candidate connector.Issue, execution runner.Execution, targets ...string) runner.RunResult {
				root := filepath.Join(t.TempDir(), "workspaces")
				backend, err := workspace.NewBackend(workspace.KindLocalGit, workspace.LocalGitOptions{ProcessSource: scenariotest.EmptyProcessSource, Root: root, SourceRoot: source, AutoBranch: true})
				if err != nil {
					t.Fatal(err)
				}
				transferredCode := test.transferCode && execution.Recovery().SourceVersionID != ""
				if (candidate.State == "Rework" || transferredCode) && !updatePolicy {
					info, err := backend.Create(t.Context(), workspace.Issue{ProjectID: "local", ID: candidate.ID, Identifier: candidate.Identifier})
					if err != nil {
						t.Fatal(err)
					}
					scenariotest.NativeChangeGit(t, info.Path, "reset", "--hard", initialBase)
					if test.transferDirty {
						if err := os.WriteFile(filepath.Join(info.Path, "README.md"), []byte("local staged source\n"), 0o600); err != nil {
							t.Fatal(err)
						}
						scenariotest.NativeChangeGit(t, info.Path, "add", "README.md")
						if err := os.WriteFile(filepath.Join(info.Path, "PENDING.md"), []byte("local untracked source\n"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}
				agent, err := runner.NewRunner(runner.Dependencies{ProcessSource: scenariotest.EmptyProcessSource, Store: api.NewRunnerSessions(h.Native), ProjectID: "local", Workflow: config.Workflow{Config: config.Config{Plan: plan, Gate: gate.Config{Run: "test -f CHANGE.md", Validator: gate.ValidatorConfig{Enabled: true}}}, Prompt: "Complete the issue"}, Workspace: backend, AgentBackend: provider, FinalizationContext: scenariotest.TestDeadlineFinalizationContext(t)})
				if err != nil {
					t.Fatal(err)
				}
				request := runner.RunRequest{Execution: execution, ProjectID: "local", Issue: candidate, Mode: runner.RunModeImplement}
				var result runner.RunResult
				if len(targets) == 0 {
					result, err = agent.Run(t.Context(), request)
				} else {
					result, _, err = scenariotest.RunNativeCompletionBackend(t, h, &scenariotest.NativeCompletionRunner{Runner: agent, Completed: make(chan scenariotest.NativeCompletionRun, 1), Landed: make(chan scenariotest.NativeCompletionRun, 1), Gate: gate.Config{Run: "test -f CHANGE.md", Validator: gate.ValidatorConfig{Enabled: true}}, ExpectPendingLanding: expectPendingLanding}, request, targets[0])
				}
				if test.transferDirty && (candidate.State == "Rework" || transferredCode) {
					if _, err := os.Stat(filepath.Join(root, ".detent", "quarantine")); !os.IsNotExist(err) {
						t.Fatalf("unexpected quarantine directory after transfer: err=%v", err)
					}
				}
				if err != nil || len(targets) == 0 && (result.NativeChange == nil || !result.NativeChange.Reviewed) {
					t.Fatalf("runner did not publish newly validated source: %+v, %v", result.NativeChange, err)
				}
				return result
			}
			candidateA := h.Claim(t, issue.ID)
			owner := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution)
			writerStopped := false
			writerActive := errors.New("fixture writer remains active")
			ownerAttempt := owner.CompletionData().AttemptID
			if test.workerOwnership {
				if err := owner.KeepWorker(func(context.Context) error {
					acknowledged, readErr := h.Admin.NativeAttempt(t.Context(), item, ownerAttempt)
					if readErr != nil || acknowledged.Outcome != "succeeded" {
						t.Error("worker cleanup preceded acknowledged completion")
					}
					if !writerStopped {
						return writerActive
					}
					return nil
				}, nil); err != nil {
					t.Fatal(err)
				}
			}
			providerA := &scenariotest.CommittingAgent{Staged: true, Validator: "pass", Complete: true}
			if test.planning {
				providerA.DuringPlan = func(runner.AgentTurnRequest) {}
			}
			first := run(sourceA, providerA, candidateA, h.Scheduler.RunExecution(issue.ID))
			if test.planning && providerA.PlanCalls != 2 {
				t.Fatalf("initial run skipped planning or independent plan review: %d calls", providerA.PlanCalls)
			}
			oldHead := first.NativeChange.HeadSHA
			phases, err := h.Native.ItemPhaseReceipts(t.Context(), item)
			if err != nil || len(phases) == 0 || phases[0].HeadSHA != oldHead || phases[0].TreeSHA != headTree(remote, oldHead) ||
				phases[0].Branch != first.WorkspaceBranch || phases[0].AttemptID != ownerAttempt || phases[0].LeaseID != owner.Claim.Lease.ID ||
				phases[0].FencingToken != owner.Claim.Lease.FencingToken || phases[0].PolicyID != h.Descriptor.ID {
				t.Fatalf("reviewed commit has no source-bound phase receipt: %+v, %v", phases, err)
			}
			readBranch := exec.CommandContext(t.Context(), "git", "rev-parse", "refs/heads/"+phases[0].Branch)
			readBranch.Dir = remote
			branchHead, err := readBranch.Output()
			if err != nil || strings.TrimSpace(string(branchHead)) != oldHead {
				t.Fatalf("reviewed commit is not the pushed phase branch head: %q, %v", branchHead, err)
			}
			old, err := h.Admin.Change(t.Context(), item, first.NativeChange.ChangeID)
			if err != nil || old.Versions[0].Source == nil || len(old.Reviews) != 1 {
				t.Fatalf("reviewed source was not retained: %+v, %v", old, err)
			}
			if test.restartIntent != "" && (old.Change.CurrentLanding() != nil || old.Versions[0].LandingQuality != nil) {
				t.Fatal("unlanded reviewed source acquired landing quality")
			}
			if test.workerOwnership {
				if err := h.Scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err == nil {
					t.Fatal("claim released while its writer remained active")
				}
				_, err := h.Native.Claim(t.Context(), tracker.NativeClaim{PolicyID: h.Descriptor.ID, WorkItemID: item, MachineID: owner.Claim.Lease.MachineID, SessionID: "competing-writer", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}})
				var conflict *scenariotest.APIError
				if !errors.Is(err, api.ErrNoClaimableWork) && (!errors.As(err, &conflict) || conflict.Status != http.StatusConflict || conflict.Code != "lease_conflict") {
					t.Fatalf("competing writer was not fenced: %v", err)
				}
				workerError := owner.CloseWorkers(t.Context())
				evidence, err := h.Admin.RuntimeEvidence(t.Context(), item, "")
				if err != nil || evidence.CurrentLease == nil || evidence.CurrentLease.ID != owner.Claim.Lease.ID || !errors.Is(workerError, writerActive) {
					t.Fatalf("cleanup refusal lost the current execution owner: %+v, %v", evidence.CurrentLease, err)
				}
				var source tracker.NativeSourceRecovery
				if err := h.Admin.Transport().Request(t.Context(), http.MethodGet, h.Admin.Scope()+"/work-items/"+issue.ID+"/source-recovery", nil, &source); err != nil || source.Quiesced || source.VersionID != first.NativeChange.VersionID || source.HeadSHA != oldHead {
					t.Fatalf("active writer lost retained source or became transferable: %+v, %v", source, err)
				}
				writerStopped = true
			}
			h.Complete(t, issue.ID, first.NativeChange)
			if test.workerOwnership {
				var source tracker.NativeSourceRecovery
				if err := h.Admin.Transport().Request(t.Context(), http.MethodGet, h.Admin.Scope()+"/work-items/"+issue.ID+"/source-recovery", nil, &source); err != nil || !source.Quiesced || !source.Available || source.VersionID != first.NativeChange.VersionID || source.HeadSHA != oldHead {
					t.Fatalf("completed writer did not release exact recoverable source: %+v, %v", source, err)
				}
			}
			versionCount := 2
			if test.republish {
				scenariotest.NativeChangeGit(t, providerA.Workspace, "commit", "--amend", "-m", "operator recovers the same tree")
				currentHead := head(providerA.Workspace)
				originalTree := headTree(providerA.Workspace, oldHead)
				currentTree := headTree(providerA.Workspace, currentHead)
				if currentHead == oldHead || originalTree != currentTree {
					t.Fatal("operator republication did not preserve the same tree under a new head")
				}
				capture, err := workspace.CaptureChangeSource(t.Context(), providerA.Workspace, old.Versions[0].BaseSHA, currentHead)
				if err != nil {
					t.Fatal(err)
				}
				input := old.Versions[0].ChangeVersionInput
				input.HeadSHA, input.RunID, input.AttemptID, input.Outcome, input.Validation = currentHead, "", "", "", nil
				input.Code.URI, input.Code.SHA256 = scenariotest.NativeChangeRepository+"/commit/"+currentHead, policy.Digest([]byte(currentHead))
				input.Source = &capture.Source
				if _, err := h.Admin.PublishChangeVersion(t.Context(), item, first.NativeChange.ChangeID, tracker.PublishChangeVersion{Mutation: api.NativeMutationKey(), ExpectedVersionID: first.NativeChange.VersionID, ChangeVersionInput: input, SourceBundle: capture.Bundle}); err != nil {
					t.Fatal(err)
				}
				versionCount++
			}
			if updatePolicy {
				h.Repolicy(t)
			}
			if err := os.WriteFile(filepath.Join(sourceA, "UPSTREAM.md"), []byte("new dev base\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			scenariotest.NativeChangeGit(t, sourceA, "add", "UPSTREAM.md")
			if test.absorbedConflict {
				if err := os.WriteFile(filepath.Join(sourceA, "CHANGE.md"), []byte("integrated\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				scenariotest.NativeChangeGit(t, sourceA, "add", "CHANGE.md")
			}
			scenariotest.NativeChangeGit(t, sourceA, "commit", "-m", "advance dev")
			scenariotest.NativeChangeGit(t, sourceA, "push", "origin", "dev")
			newBase := head(sourceA)
			sourceB := filepath.Join(t.TempDir(), "air")
			scenariotest.NativeChangeGit(t, sourceA, "clone", "--no-local", "--single-branch", "--branch", "dev", remote, sourceB)
			scenariotest.NativeChangeGit(t, sourceB, "remote", "set-url", "origin", scenariotest.NativeChangeRepository)
			scenariotest.NativeChangeGit(t, sourceB, "config", "url."+remote+".insteadOf", scenariotest.NativeChangeRepository)
			scenariotest.NativeChangeGit(t, sourceB, "config", "user.name", "Air")
			scenariotest.NativeChangeGit(t, sourceB, "config", "user.email", "air@example.com")
			if _, err := exec.CommandContext(t.Context(), "git", "-C", sourceB, "cat-file", "-e", oldHead+"^{commit}").Output(); err == nil {
				t.Fatal("second Mac already had the phase commit before recovery")
			}
			current, err := h.Admin.Issue(t.Context(), item)
			if err != nil {
				t.Fatal(err)
			}
			state := "Rework"
			if test.transferCode {
				state = "In Progress"
			}
			if test.landing {
				state = "Merging"
			}
			if _, err := h.Admin.Transition(t.Context(), item, tracker.Transition{Mutation: api.NativeMutationKey(), ExpectedRevision: current.Revision, State: state, Reason: "user_requested"}); err != nil {
				t.Fatal(err)
			}
			wantReviews := 2
			if state == "Rework" && !updatePolicy && !test.republish && !test.absorbedConflict {
				if _, err := h.Admin.ReviewChange(t.Context(), item, first.NativeChange.ChangeID, first.NativeChange.VersionID, tracker.ReviewChange{Mutation: api.NativeMutationKey(), Decision: "changes_requested", Body: "Refresh against dev"}); err != nil {
					t.Fatal(err)
				}
				wantReviews++
			}
			if test.landing {
				candidates := h.CandidatesIn(t, "Merging")
				if len(candidates) != 1 || candidates[0].ID != issue.ID {
					t.Fatalf("pending landing candidate=%+v", candidates)
				}
				if _, err := h.Scheduler.AdoptClaim(t.Context(), candidates[0], h.Clock()); err != nil {
					t.Fatal(err)
				}
				provider := &scenariotest.CommittingAgent{Validator: "pass", Complete: true}
				expectPendingLanding = true
				run(sourceA, provider, candidates[0], h.Scheduler.RunExecution(issue.ID), "Merging")
				expectPendingLanding = false
				if provider.WritableCalls != 0 || head(remote) != newBase {
					t.Fatalf("initial conflict dispatched provider or changed target: calls=%d target=%s", provider.WritableCalls, head(remote))
				}
			}
			if test.restartIntent != "" {
				path, err := api.NativeAttemptDiffPath(ownerAttempt)
				if err != nil {
					t.Fatal(err)
				}
				var stored tracker.AttemptDiff
				if err := h.Admin.Transport().Request(t.Context(), http.MethodGet, h.Admin.Scope()+path, nil, &stored); err != nil {
					t.Fatal(err)
				}
				if stored.AttemptID != ownerAttempt || stored.HeadSHA != oldHead || stored.Producer.LeaseID != owner.Claim.Lease.ID || stored.Producer.FencingToken != owner.Claim.Lease.FencingToken || stored.Generation.Source != tracker.DiffSourceAttempt || stored.Generation.Seq <= 0 {
					t.Fatalf("stored diff lost source/producer/generation identity: %+v", stored)
				}
				h.Restart()
				admin, err := scenariotest.CreateTestClient(t, scenariotest.FixtureClient(h.Admin.Transport()).Config, factories)
				if err != nil {
					t.Fatal(err)
				}
				h.Admin, err = admin.Native(h.Organization, h.Project)
				if err != nil {
					t.Fatal(err)
				}
				var restored tracker.AttemptDiff
				if err := h.Admin.Transport().Request(t.Context(), http.MethodGet, h.Admin.Scope()+path, nil, &restored); err != nil || !reflect.DeepEqual(restored, stored) {
					t.Fatalf("restart lost stored diff/producer/generation: before=%+v after=%+v error=%v", stored, restored, err)
				}
				attempt, err := h.Admin.NativeAttempt(t.Context(), item, ownerAttempt)
				if err != nil || attempt.Checkpoint == nil || attempt.Checkpoint.HeadSHA != oldHead || attempt.LeaseID != owner.Claim.Lease.ID || attempt.FencingToken != owner.Claim.Lease.FencingToken {
					t.Fatalf("restart lost source checkpoint authority: %+v, %v", attempt, err)
				}
				if test.landing && test.restartIntent == "resolved" {
					if err := os.WriteFile(filepath.Join(sourceA, "CHANGE.md"), []byte("changed\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					scenariotest.NativeChangeGit(t, sourceA, "add", "CHANGE.md")
					scenariotest.NativeChangeGit(t, sourceA, "commit", "-m", "incorporate reviewed intent")
					scenariotest.NativeChangeGit(t, sourceA, "push", "origin", "dev")
					newBase = head(sourceA)
				}
			}
			h.Native = h.OtherWorker(t)
			h.Connector.Worker, err = scenariotest.NewNativeConnector(h.Native)
			if err != nil {
				t.Fatal(err)
			}
			identity, err := h.Native.Transport().RunnerIdentity(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			machine := scenariotest.FixtureSchedulerMachine(h.Scheduler)
			machine.ID = identity.MachineID
			h.Scheduler, err = scenariotest.NewTestScheduler(h.Native.Transport(), scenariotest.SchedulerConfig{OrganizationID: h.Organization, NativeProjects: map[string]tracker.ProjectID{"local": h.Project}, Machine: machine, HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, Now: h.Clock})
			if err != nil {
				t.Fatal(err)
			}
			candidates, err := h.Scheduler.FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{Policy: h.Descriptor, ProjectID: "local", WorkflowStates: []string{state}})
			if err != nil || len(candidates) != 1 {
				t.Fatalf("second Mac did not claim Rework: %+v, %v", candidates, err)
			}
			if _, err := h.Scheduler.AdoptClaim(t.Context(), candidates[0], time.Now()); err != nil {
				t.Fatal(err)
			}
			recovered, err := h.Scheduler.RunExecution(issue.ID).(runner.ChangeSourceExecution).RecoverChangeSource(t.Context())
			if err != nil || slices.Contains(recovered.PreviousHeads, oldHead) != test.republish {
				t.Fatalf("superseded source provenance=%v: %v", recovered.PreviousHeads, err)
			}
			if test.name == "same policy" {
				client := scenariotest.FixtureClient(h.Native.Transport())
				next := client.Requests.Load()
				client.Requests.Store(scenariotest.ExecutionRoundTrip(func(request *http.Request) (*http.Response, error) {
					if request.Method == http.MethodGet && strings.HasSuffix(request.URL.Path, "/versions/"+first.NativeChange.VersionID+"/source") {
						return nil, errors.New("phase recovery must fetch the reviewed commit from Git")
					}
					return next.RoundTrip(request)
				}))
				t.Cleanup(func() { client.Requests.Store(next) })
			}
			if test.transfer {
				execution := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution)
				execution.Claim.Recovery.SourceVersionID = recovered.Version.ID
				execution.Claim.Recovery.SourceAttempt().MachineID = execution.Claim.Lease.MachineID
				execution = scenariotest.ReplaceSourceRecovery(t, h, execution, execution.Claim.Recovery, factories)
				recovered, err = execution.RecoverChangeSource(t.Context())
				if err != nil || !recovered.Transferred || recovered.Version.ID != execution.Claim.Recovery.SourceVersionID {
					t.Fatalf("transfer lost exact source selection: %+v, %v", recovered.Version, err)
				}
			}
			providerB := &scenariotest.CommittingAgent{Validator: "pass", Complete: true}
			if test.planning {
				providerB.DuringPlan = func(request runner.AgentTurnRequest) {
					data, err := os.ReadFile(filepath.Join(request.Workspace, "CHANGE.md"))
					if err != nil || string(data) != "changed\n" {
						t.Fatalf("plan turn started without recovered source: %q, %v", data, err)
					}
				}
			}
			resumeVerified, resumedTurns := 0, 0
			if test.restartIntent == "unfinished" {
				providerB.Complete, providerB.InProgress = false, true
			}
			if test.restartIntent != "" && test.restartIntent != "resolved" && !test.landing {
				providerB.Validator = "fail"
			}
			if test.restartIntent == "stale" && !test.landing {
				originalWorkspace := ""
				providerB.OnVerifyResume = func(process runner.AgentProcessRequest, resume runner.AgentResume) error {
					if resume.ThreadID != "thread-native" || resume.SessionID != "" || originalWorkspace == "" || process.Workspace != originalWorkspace {
						return errors.New("stale completion repair lost its implementation session or workspace")
					}
					resumeVerified++
					return nil
				}
				providerB.DuringValidation = func(runner.AgentTurnRequest) {
					providerB.Complete, providerB.InProgress = false, true
				}
				providerB.DuringLiveTurn = func(request runner.AgentTurnRequest, _ runner.AgentUpdateHandler) {
					if providerB.WritableCalls == 1 {
						if request.Workspace == "" || originalWorkspace != "" {
							t.Fatal("first writable request lost its original workspace")
						}
						originalWorkspace = request.Workspace
					} else {
						if request.Resume.ThreadID != "thread-native" || request.Resume.SessionID != "" || originalWorkspace == "" || request.Workspace != originalWorkspace || !strings.Contains(request.Prompt, "Checked acceptance") {
							t.Fatalf("current validator refusal lost resumed repair identity/findings: %+v", request.Resume)
						}
						resumedTurns++
					}
				}
			}
			mergedBase := false
			providerB.DuringTurn = func() {
				role := runner.RoleRework
				if test.landing {
					role = runner.RoleMerge
				}
				if identity := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution).CompletionData().Identity; !test.transferCode && (identity == nil || identity.Role != role) {
					t.Errorf("provider identity = %+v, want role=%s", identity, role)
					return
				}
				expectedFiles := map[string]string{"CHANGE.md": "changed\n"}
				if test.transferDirty && !mergedBase {
					status, err := exec.CommandContext(t.Context(), "git", "-C", providerB.Workspace, "status", "--porcelain").Output()
					if err != nil || len(status) != 0 {
						t.Errorf("transfer resumed local dirty bytes: %q, %v", status, err)
						return
					}
				}
				if test.transferCode {
					if got := head(providerB.Workspace); got != recovered.Version.HeadSHA {
						t.Errorf("code transfer started at %s, want selected head %s", got, recovered.Version.HeadSHA)
						return
					}
				} else if !mergedBase {
					mergedBase = true
					scenariotest.NativeChangeGit(t, providerB.Workspace, "fetch", "origin", "dev")
					mergeErr := exec.CommandContext(t.Context(), "git", "-C", providerB.Workspace, "-c", "user.name=Air", "-c", "user.email=air@example.com", "-c", "commit.gpgsign=false", "merge", "--no-edit", "origin/dev").Run()
					if test.absorbedConflict {
						conflicts, err := exec.CommandContext(t.Context(), "git", "-C", providerB.Workspace, "diff", "--name-only", "--diff-filter=U").Output()
						if mergeErr == nil || err != nil || strings.TrimSpace(string(conflicts)) != "CHANGE.md" {
							t.Errorf("expected a real source conflict: mergeErr=%v conflicts=%q err=%v", mergeErr, conflicts, err)
							return
						}
						resolution := "integrated\n"
						if test.restartIntent == "resolved" && !test.landing {
							resolution += "resolved deliverable\n"
						}
						if err := os.WriteFile(filepath.Join(providerB.Workspace, "CHANGE.md"), []byte(resolution), 0o600); err != nil {
							t.Error(err)
							return
						}
						scenariotest.NativeChangeGit(t, providerB.Workspace, "add", "CHANGE.md")
						scenariotest.NativeChangeGit(t, providerB.Workspace, "-c", "user.name=Air", "-c", "user.email=air@example.com", "-c", "commit.gpgsign=false", "commit", "--no-edit")
						expectedFiles["CHANGE.md"] = resolution
					} else if mergeErr != nil {
						t.Errorf("merge origin/dev failed: %v", mergeErr)
						return
					}
					expectedFiles["UPSTREAM.md"] = "new dev base\n"
				} else {
					expectedFiles["UPSTREAM.md"] = "new dev base\n"
					if test.absorbedConflict {
						resolution := "integrated\n"
						if test.restartIntent == "resolved" && !test.landing {
							resolution += "resolved deliverable\n"
						}
						expectedFiles["CHANGE.md"] = resolution
					}
				}
				for name, expected := range expectedFiles {
					data, err := os.ReadFile(filepath.Join(providerB.Workspace, name))
					if err != nil || string(data) != expected {
						t.Errorf("second Mac started without recovered/refreshed source: %s = %q, %v", name, data, err)
						return
					}
				}
			}
			if test.restartIntent != "" {
				if data := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution).CompletionData(); data.Sequence != 0 || data.Identity != nil {
					t.Fatalf("fresh restored scheduler inherited old execution: %+v", data)
				}
				lease := h.Scheduler.RunExecution(issue.ID).Recovery().Lease
				if lease.ID == owner.Claim.Lease.ID || lease.FencingToken == owner.Claim.Lease.FencingToken || lease.MachineID == owner.Claim.Lease.MachineID {
					t.Fatalf("fresh scheduler reused previous execution authority: %+v", lease)
				}
				if recovered.Version.ID != old.Change.CurrentVersion || recovered.Version.Source == nil || recovered.Version.Source.DiffSHA256 != old.Versions[0].Source.DiffSHA256 {
					t.Fatalf("fresh recovery lost selected source: %+v", recovered.Version)
				}
				target := "Rework"
				if test.restartIntent == "resolved" {
					target = "Done"
				}
				second := run(sourceB, providerB, candidates[0], h.Scheduler.RunExecution(issue.ID), target)
				detail, err := h.Admin.Change(t.Context(), item, first.NativeChange.ChangeID)
				if err != nil {
					t.Fatal(err)
				}
				original, current := old.Versions[0], detail.Versions[0]
				original.Landing, current.Landing = nil, nil
				original.LandingQuality, current.LandingQuality = nil, nil
				if !reflect.DeepEqual(current, original) || !reflect.DeepEqual(detail.Reviews[0], old.Reviews[0]) {
					t.Fatalf("restart changed original source/review: %+v, %v", detail, err)
				}
				if test.restartIntent != "resolved" {
					if detail.Change.CurrentLanding() != nil || h.State(t, issue.ID) != "Rework" || head(remote) != newBase {
						t.Fatalf("unfinished/stale completion manufactured acceptance: change=%+v result=%+v", detail.Change, second)
					}
					recovery, err := h.Admin.Recovery(t.Context(), item)
					if err != nil || recovery.Change == nil || recovery.ChangeDetail == nil || recovery.Change.ChangeID != detail.Change.ID || recovery.Change.VersionID != detail.Change.CurrentVersion || recovery.ChangeDetail.Change.CurrentVersion != detail.Change.CurrentVersion {
						t.Fatalf("retry lost current source authority: %+v, %v", recovery, err)
					}
					for _, attempt := range recovery.Attempts {
						if attempt.Runtime != nil && attempt.Runtime.Completion != nil && attempt.Runtime.Completion.AcceptanceRecorded {
							t.Fatalf("unaccepted source recorded acceptance: %+v", attempt)
						}
					}
					if test.restartIntent == "stale" && !test.landing && (resumeVerified != 1 || resumedTurns != 1 || providerB.WritableCalls != 2 || providerB.Validator != "fail") {
						t.Fatalf("stale completion did not resume unfinished repair under current validator refusal: verified=%d resumed=%d writable=%d verdict=%s", resumeVerified, resumedTurns, providerB.WritableCalls, providerB.Validator)
					}
					candidates := h.CandidatesIn(t, "Rework")
					if len(candidates) != 1 || candidates[0].ID != issue.ID {
						t.Fatalf("unaccepted source lost its next recovery candidate: %+v", candidates)
					}
					if _, err := h.Scheduler.AdoptClaim(t.Context(), candidates[0], h.Clock()); err != nil {
						t.Fatal(err)
					}
					source, err := h.Scheduler.RunExecution(issue.ID).(runner.ChangeSourceExecution).RecoverChangeSource(t.Context())
					if err != nil || source.Version.ID != recovery.Change.VersionID || source.Version.HeadSHA != recovery.Change.HeadSHA || source.Version.Source == nil || source.Version.Source.Validate(source.Version.BaseSHA, source.Version.HeadSHA, source.Bundle) != nil {
						t.Fatalf("current retry source cannot be authenticated and restored: %+v, %v", source.Version, err)
					}
					if err := h.Scheduler.ReleaseClaim(t.Context(), issue.ID, "verified recovery source"); err != nil {
						t.Fatal(err)
					}
					return
				}
				if test.landing {
					landing := second.NativeLanding
					if landing == nil && second.NativeChange != nil {
						landing = second.NativeChange.Landing
					}
					version := detail.Versions[0]
					if len(detail.Versions) != len(old.Versions) || version.ID != old.Change.CurrentVersion || version.HeadSHA != oldHead || version.PolicyID != h.Descriptor.ID || providerB.WritableCalls != 0 || landing == nil || !landing.Landed || landing.VersionID != version.ID || landing.HeadSHA != version.HeadSHA || landing.Gate == nil || landing.Gate.ExitCode != 0 || head(remote) != landing.MergeSHA || detail.Change.CurrentLanding() == nil || !reflect.DeepEqual(version.LandingQuality, detail.Change.CurrentLanding().Quality) {
						t.Fatalf("cleared conflict bypassed current reviewed source/gate/landing authority: version=%+v landing=%+v writable=%d", version, landing, providerB.WritableCalls)
					}
					return
				}
				if second.NativeChange == nil || second.NativeChange.VersionID == old.Change.CurrentVersion || !second.NativeChange.Reviewed || second.NativeChange.Files == 0 {
					t.Fatalf("resolved source has no new reviewed version: %+v", second.NativeChange)
				}
				version := detail.Versions[len(detail.Versions)-1]
				review := detail.Reviews[len(detail.Reviews)-1]
				if version.ID != second.NativeChange.VersionID || version.HeadSHA != second.NativeChange.HeadSHA || version.PolicyID != h.Descriptor.ID || version.Source == nil || version.Source.DiffSHA256 == tracker.ChangeSourceDigest(nil) || review.VersionID != version.ID || review.Decision != "approved" {
					t.Fatalf("resolved source lost current-head/policy review: version=%+v review=%+v", version, review)
				}
				path, err := api.NativeAttemptDiffPath(version.AttemptID)
				if err != nil {
					t.Fatal(err)
				}
				var finalDiff tracker.AttemptDiff
				if err := h.Admin.Transport().Request(t.Context(), http.MethodGet, h.Admin.Scope()+path, nil, &finalDiff); err != nil {
					t.Fatal(err)
				}
				attempt, err := h.Admin.NativeAttempt(t.Context(), item, version.AttemptID)
				if err != nil || attempt.AttemptID != version.AttemptID || attempt.RunID != version.RunID || attempt.PolicyID != version.PolicyID || attempt.Status != "succeeded" || attempt.Outcome != "succeeded" || attempt.Sequence <= 0 || finalDiff.AttemptID != version.AttemptID || finalDiff.BaseSHA != version.BaseSHA || finalDiff.HeadSHA != version.HeadSHA || finalDiff.Generation.Source != tracker.DiffSourceAttempt || finalDiff.Generation.Seq != attempt.Sequence || finalDiff.Producer.Kind != tracker.DiffSourceAttempt || finalDiff.Producer.ID != version.AttemptID || finalDiff.Producer.LeaseID != attempt.LeaseID || finalDiff.Producer.FencingToken != attempt.FencingToken || attempt.Checkpoint == nil || attempt.Checkpoint.HeadSHA != version.HeadSHA {
					t.Fatalf("resolved source lost final diff/checkpoint/producer authority: diff=%+v attempt=%+v error=%v", finalDiff, attempt, err)
				}
				if providerB.WritableCalls != 1 {
					t.Fatalf("in-claim landing dispatched another coding turn: %d", providerB.WritableCalls)
				}
				landing := second.NativeLanding
				if landing == nil && second.NativeChange != nil {
					landing = second.NativeChange.Landing
				}
				if landing == nil || !landing.Landed || landing.VersionID != version.ID || landing.HeadSHA != version.HeadSHA || head(remote) != landing.MergeSHA {
					t.Fatalf("resolved conflict has no matching verified landing: %+v", landing)
				}
				settled, err := h.Admin.Change(t.Context(), item, first.NativeChange.ChangeID)
				if err != nil {
					t.Fatal(err)
				}
				canonical := settled.Change.CurrentLanding()
				if canonical == nil || canonical.Quality == nil || canonical.VersionID != version.ID || canonical.HeadSHA != version.HeadSHA || canonical.MergeSHA != landing.MergeSHA {
					t.Fatalf("resolved landing lost canonical quality/source: %+v", canonical)
				}
				latestIssue, err := h.Admin.Issue(t.Context(), item)
				if err != nil || canonical.Quality.IssueBody != latestIssue.Body {
					t.Fatalf("landing quality did not freeze the canonical issue body: %+v, %v", canonical.Quality, err)
				}
				body := latestIssue.Body + "\nLater issue context.\n"
				updated, err := h.Admin.UpdateIssue(t.Context(), item, tracker.UpdateIssue{Mutation: api.NativeMutationKey(), ExpectedRevision: latestIssue.Revision, Body: &body})
				if err != nil || updated.Body != body || updated.Body == canonical.Quality.IssueBody {
					t.Fatalf("later issue update did not change current context: %+v, %v", updated, err)
				}
				selected, err := h.Admin.Change(t.Context(), item, first.NativeChange.ChangeID)
				if err != nil {
					t.Fatal(err)
				}
				recovery, err := h.Admin.Recovery(t.Context(), item)
				if err != nil {
					t.Fatal(err)
				}
				for _, read := range []struct {
					name   string
					detail *tracker.ChangeDetail
				}{{"selected", &selected}, {"recovery current", recovery.ChangeDetail}} {
					if read.detail == nil || read.detail.Change.ID != settled.Change.ID || read.detail.Change.CurrentVersion != version.ID || !reflect.DeepEqual(read.detail.Change.CurrentLanding(), canonical) {
						t.Fatalf("%s read changed canonical frozen landing: %+v", read.name, read.detail)
					}
					matched := false
					for _, seen := range read.detail.Versions {
						if seen.ID == version.ID {
							matched = true
							if seen.ChangeID != settled.Change.ID || seen.HeadSHA != version.HeadSHA || !reflect.DeepEqual(seen.LandingQuality, canonical.Quality) {
								t.Fatalf("%s read lost matching frozen quality: %+v", read.name, seen)
							}
						} else if seen.ID == old.Versions[0].ID && seen.LandingQuality != nil {
							t.Fatalf("%s read projected landing quality onto unlanded prior source: %+v", read.name, seen)
						}
					}
					if !matched {
						t.Fatalf("%s read omitted the landed version", read.name)
					}
				}
				return
			}
			second := run(sourceB, providerB, candidates[0], h.Scheduler.RunExecution(issue.ID))
			if test.absorbedConflict {
				if second.NativeChange.HeadSHA == newBase || second.NativeChange.Files != 0 || headTree(providerB.Workspace, second.NativeChange.HeadSHA) != headTree(sourceA, newBase) {
					t.Fatalf("absorbed resolution must retain a reviewable head with the target tree: %+v", second.NativeChange)
				}
			}
			expectedBase := newBase
			if test.transferCode {
				expectedBase = initialBase
			}
			if second.NativeChange.HeadSHA == oldHead || second.NativeChange.BaseSHA != expectedBase || providerB.Calls-providerB.PlanCalls != 2 {
				t.Fatalf("rework reused old head or validation: %+v, prior head=%s expected base=%s calls=%d", second.NativeChange, oldHead, expectedBase, providerB.Calls)
			}
			expectedAncestor := oldHead
			if test.republish {
				expectedAncestor = recovered.Version.HeadSHA
			}
			scenariotest.NativeChangeGit(t, remote, "merge-base", "--is-ancestor", expectedAncestor, second.NativeChange.HeadSHA)
			detail, err := h.Admin.Change(context.Background(), item, first.NativeChange.ChangeID)
			if err != nil || len(detail.Versions) != versionCount || len(detail.Reviews) != wantReviews || detail.Versions[versionCount-1].PolicyID != h.Descriptor.ID || detail.Reviews[len(detail.Reviews)-1].VersionID != second.NativeChange.VersionID || detail.Versions[0].ID != old.Versions[0].ID {
				t.Fatalf("new source did not get current-policy review: %+v, %v", detail, err)
			}
			if test.absorbedConflict {
				h.Complete(t, issue.ID, second.NativeChange)
				current, err := h.Admin.Issue(t.Context(), item)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := h.Admin.Transition(t.Context(), item, tracker.Transition{Mutation: api.NativeMutationKey(), ExpectedRevision: current.Revision, State: "In Progress", Reason: "user_requested"}); err != nil {
					t.Fatal(err)
				}
				h.Claim(t, issue.ID)
				retried, err := h.Scheduler.RunExecution(issue.ID).(runner.ChangeSourceExecution).RecoverChangeSource(t.Context())
				if err != nil || retried.Version.ID != second.NativeChange.VersionID || retried.Version.HeadSHA != second.NativeChange.HeadSHA {
					t.Fatalf("retry recovered stale Change source: %+v, %v", retried.Version, err)
				}
			}
		})
	}
}

func runNativeSourceResumesWithoutPreviousRuntime(t *testing.T, factories scenariotest.Constructors) {
	scenariotest.RepositoryRootOnce.Do(func() { scenariotest.NativeChangeFixtureRoot = os.Getenv("TMPDIR") })
	newNativeChangeHub := func(t *testing.T, memory ...bool) *scenariotest.NativeChangeHub {
		return scenariotest.NewScenarioHub(t, factories, memory...)
	}
	t.Parallel()
	for _, tc := range []struct {
		name          string
		loseWorkspace bool
	}{
		{name: "fresh runner"},
		{name: "fresh runner without previous workspace", loseWorkspace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newNativeChangeHub(t, true)
			issue := h.CreateInProgress(t, "Resume published source")
			h.Claim(t, issue.ID)
			firstMachine := h.Scheduler.RunExecution(issue.ID).Recovery().Lease.MachineID
			firstWorkspace := scenariotest.NativeChangeSourceRepo(t)
			head := func(path string) string {
				data, err := exec.CommandContext(t.Context(), "git", "-C", path, "rev-parse", "HEAD").Output()
				if err != nil {
					t.Fatal(err)
				}
				return strings.TrimSpace(string(data))
			}
			base := head(firstWorkspace)
			remote := filepath.Join(t.TempDir(), "origin.git")
			h.ConfigureCloneURL(remote)
			scenariotest.NativeChangeGit(t, firstWorkspace, "init", "--bare", "-b", "main", remote)
			scenariotest.NativeChangeGit(t, firstWorkspace, "remote", "add", "origin", scenariotest.NativeChangeRepository)
			scenariotest.NativeChangeGit(t, firstWorkspace, "config", "url."+remote+".insteadOf", scenariotest.NativeChangeRepository)
			scenariotest.NativeChangeGit(t, firstWorkspace, "push", "-u", "origin", "main")
			if err := os.WriteFile(filepath.Join(firstWorkspace, "CHANGE.md"), []byte("published work\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			scenariotest.NativeChangeGit(t, firstWorkspace, "add", "CHANGE.md")
			scenariotest.NativeChangeGit(t, firstWorkspace, "commit", "-m", "retain work")
			exactHead := head(firstWorkspace)
			capture, err := workspace.CaptureChangeSource(t.Context(), firstWorkspace, base, exactHead)
			if err != nil {
				t.Fatal(err)
			}
			item := tracker.NativeWorkItemID(issue.ID)
			change, err := h.Admin.CreateChange(t.Context(), item, tracker.CreateChange{Mutation: api.NativeMutationKey(), Title: issue.Title})
			if err != nil {
				t.Fatal(err)
			}
			version, err := h.Admin.PublishChangeVersion(t.Context(), item, change.ID, tracker.PublishChangeVersion{Mutation: api.NativeMutationKey(), SourceBundle: capture.Bundle, ChangeVersionInput: tracker.ChangeVersionInput{
				BaseSHA: base, HeadSHA: exactHead, MergeBaseSHA: base, Repository: scenariotest.NativeChangeRepository, PolicyID: h.Descriptor.ID, Source: &capture.Source,
				Code: tracker.ChangeArtifact{Kind: "code", URI: scenariotest.NativeChangeRepository + "/commit/" + exactHead, SHA256: policy.Digest([]byte(exactHead)), Availability: "unverified"},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := h.Scheduler.ReleaseClaim(t.Context(), issue.ID, "checkpointed"); err != nil {
				t.Fatal(err)
			}
			h.Restart()
			if tc.loseWorkspace {
				if err := os.Rename(firstWorkspace, firstWorkspace+"-unavailable"); err != nil {
					t.Fatal(err)
				}
			}
			h.Native = h.OtherWorker(t)
			h.Connector.Worker, err = scenariotest.NewNativeConnector(h.Native)
			if err != nil {
				t.Fatal(err)
			}
			identity, err := h.Native.Transport().RunnerIdentity(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			machine := scenariotest.FixtureSchedulerMachine(h.Scheduler)
			machine.ID = identity.MachineID
			h.Scheduler, err = scenariotest.NewTestScheduler(h.Native.Transport(), scenariotest.SchedulerConfig{OrganizationID: h.Organization, NativeProjects: map[string]tracker.ProjectID{"local": h.Project}, Machine: machine, HeartbeatInterval: h.Scheduler.HeartbeatInterval(), LeaseTTL: h.Scheduler.LeaseDuration()})
			if err != nil {
				t.Fatal(err)
			}
			h.Claim(t, issue.ID)
			execution := h.Scheduler.RunExecution(issue.ID)
			if data := execution.(*scenariotest.OwnedExecution).CompletionData(); data.Sequence != 0 || data.Identity != nil {
				t.Fatalf("fresh runner inherited prior execution authority: %+v", data)
			}
			if execution.Recovery().Lease.MachineID == firstMachine {
				t.Fatal("second runner reused the first machine identity")
			}
			recovered, err := execution.(runner.ChangeSourceExecution).RecoverChangeSource(t.Context())
			if err != nil || recovered.Version.ID != version.ID || recovered.Version.HeadSHA != exactHead {
				t.Fatalf("fresh runner lost published source: %+v, %v", recovered.Version, err)
			}
			secondSource := filepath.Join(t.TempDir(), "source")
			scenariotest.NativeChangeGit(t, remote, "clone", "--no-local", remote, secondSource)
			scenariotest.NativeChangeGit(t, secondSource, "remote", "set-url", "origin", scenariotest.NativeChangeRepository)
			scenariotest.NativeChangeGit(t, secondSource, "config", "url."+remote+".insteadOf", scenariotest.NativeChangeRepository)
			if _, err := exec.CommandContext(t.Context(), "git", "-C", secondSource, "cat-file", "-e", exactHead+"^{commit}").Output(); err == nil {
				t.Fatal("fresh checkout already contains unpublished work")
			}
			backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{ProcessSource: scenariotest.EmptyProcessSource, Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: secondSource, AutoBranch: true})
			if err != nil {
				t.Fatal(err)
			}
			info, err := backend.Create(t.Context(), workspace.Issue{ProjectID: "local", ID: issue.ID, Identifier: issue.Identifier, Source: &recovered})
			if err != nil || head(info.Path) != exactHead {
				t.Fatalf("fresh workspace did not restore the published head: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(info.Path, "CHANGE.md"))
			if err != nil || string(data) != "published work\n" {
				t.Fatalf("fresh workspace lost published bytes: %q, %v", data, err)
			}
			if tc.loseWorkspace {
				if _, err := os.Stat(firstWorkspace); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("recovery recreated old runner state: %v", err)
				}
			}
		})
	}
}

func requireClaimSourceRefusal(t *testing.T, h *scenariotest.NativeChangeHub, issueID, runnerID, reason string) {
	testsupport.RequireClaimSourceRefusal(t, h.Candidates(t), h.Admin, issueID, runnerID, reason)
}
