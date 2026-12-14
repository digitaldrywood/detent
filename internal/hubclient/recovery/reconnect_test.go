package recovery_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubclient/changecreation"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/scenariotest"
	"github.com/digitaldrywood/detent/internal/hubclient/recovery"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func runNativeRunnerReconnectsRetainedAttempt(t *testing.T, factories scenariotest.Constructors) {
	scenariotest.RepositoryRootOnce.Do(func() { scenariotest.NativeChangeFixtureRoot = os.Getenv("TMPDIR") })
	newTestClient := func(t testing.TB, config scenariotest.Config) (*scenariotest.Client, error) {
		return scenariotest.CreateTestClient(t, config, factories)
	}
	schedulerFixturesValue := func(scheduler *scenariotest.Scheduler) scenariotest.SchedulerConfig {
		value, ok := scenariotest.SchedulerFixtures.Load(scheduler)
		if !ok {
			t.Fatal("fixture lost recovery scheduler")
		}
		return value.(*scenariotest.SchedulerFixture).Config
	}
	t.Parallel()
	for _, test := range []struct {
		name                string
		outcome             string
		effort              string
		observedIdentity    bool
		incompatibleArchive bool
		legacy              bool
		hiddenDependency    bool
		hold                bool
		loseRelease         bool
		released            bool
		missingLaunch       bool
		staleLaunch         bool
		missingProcessProof bool
		stopCheckFails      bool
		replacement         bool
		exportPins          bool
	}{
		{name: "running"},
		{name: "released source after restart", released: true},
		{name: "released incompatible archive after restart", released: true, incompatibleArchive: true},
		{name: "released source preserves newer claim", released: true, replacement: true},
		{name: "released interrupted source after restart", released: true, outcome: "interrupted", exportPins: true},
		{name: "released interrupted source with configured effort", released: true, outcome: "interrupted", effort: "high"},
		{name: "released interrupted source with observed identity", released: true, outcome: "interrupted", observedIdentity: true, replacement: true},
		{name: "released held source after restart", released: true, hold: true},
		{name: "released source without worker proof", released: true, missingLaunch: true},
		{name: "released source without cleanup owner", released: true, missingProcessProof: true},
		{name: "released source cleanup failure keeps heartbeat", released: true, stopCheckFails: true},
		{name: "released source with stale worker identity", released: true, staleLaunch: true},
		{name: "interrupted", outcome: "interrupted"},
		{name: "legacy Hub running", legacy: true},
		{name: "legacy Hub interrupted", outcome: "interrupted", legacy: true},
		{name: "hidden dependency", hiddenDependency: true},
		{name: "operator hold", hold: true},
		{name: "hold release response lost", hiddenDependency: true, loseRelease: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := scenariotest.NewNativeChangeHubConfigured(t, "In Review", []tracker.NativeState{
				{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}},
				{Name: "In Progress", Dispatchable: true, Transitions: []string{"In Review", "Done", "Todo", "Blocked"}},
				{Name: "Blocked", Transitions: []string{"In Progress"}},
				{Name: "In Review", Transitions: []string{"In Progress", "Done"}},
				{Name: "Done", Terminal: true, Transitions: []string{"Todo"}},
			}, true, true, hubserver.Config{InitialAdminToken: []byte(scenariotest.NativeChangeAdminToken)}, factories)
			scenariotest.FixtureClient(h.Admin.Transport()).BaseURL.Scheme = "https"
			issue := h.CreateInProgress(t, "Retained execution")
			path := filepath.Join(t.TempDir(), "private", "identity.json")
			identityURL := *scenariotest.FixtureClient(h.Admin.Transport()).BaseURL
			identityURL.Scheme = "https"
			file, err := runnerauth.Initialize(path, identityURL.String())
			if err != nil {
				t.Fatal(err)
			}
			enrollment, err := h.Admin.Transport().CreateRunnerEnrollment(t.Context(), h.Organization, runnerauth.EnrollmentRequest{
				Binding: file.Identity.Binding, ProjectIDs: []tracker.ProjectID{h.Project},
				Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate}, TTLSeconds: 60,
			})
			if err != nil {
				t.Fatal(err)
			}
			redemption := runnerauth.Redemption{Binding: file.Identity.Binding, Credential: file.Credential, Hostname: "retained", DisplayName: "Retained", Capacity: 1, Version: "test", OS: "darwin", Architecture: "arm64", BackendIsolation: isolation.Report{"codex": {isolation.Sandbox, isolation.NativeTrusted}}}
			var identity runnerauth.Identity
			if err := scenariotest.FixtureRunnerRequest(t, h.Admin.Transport(), enrollment.Token, http.MethodPost, "/api/v2/organizations/"+string(h.Organization)+"/runner-enrollments/redeem", redemption, &identity); err != nil {
				t.Fatal(err)
			}
			file.Identity = identity
			if err := runnerauth.Save(path, file); err != nil {
				t.Fatal(err)
			}
			var providersStopped atomic.Bool
			var survivingDescendant atomic.Bool
			var scratchRoot, configuredRoot string
			if test.exportPins {
				scratchRoot = t.TempDir()
				configuredRoot = scratchRoot
			}
			newScheduler := func() *scenariotest.Scheduler {
				t.Helper()
				var held atomic.Bool
				httpClient := *scenariotest.FixtureClient(h.Admin.Transport()).HTTPClient
				transport := httpClient.Transport
				httpClient.Transport = scenariotest.ExecutionRoundTrip(func(request *http.Request) (*http.Response, error) {
					if test.incompatibleArchive && request.Method == http.MethodGet && strings.Contains(request.URL.Path, "/attempts/") && request.URL.Query().Get("view") != "cleanup" {
						return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"code":"archive_incompatible","message":"archive section incompatible"}`))}, nil
					}
					if request.URL.Query().Get("view") == "recovery" && !held.Load() {
						t.Error("restart recovery ran without a scheduler hold")
					}
					return transport.RoundTrip(request)
				})
				client, err := newTestClient(t, scenariotest.Config{URL: file.HubURL, IdentityFile: path, HTTPClient: &httpClient})
				if err != nil {
					t.Fatal(err)
				}
				scheduler, err := scenariotest.NewTestScheduler(client, scenariotest.SchedulerConfig{OrganizationID: h.Organization, NativeProjects: map[string]tracker.ProjectID{"local": h.Project}, Machine: scenariotest.Machine{ID: identity.MachineID, Hostname: redemption.Hostname, Capacity: 1, Version: "test", BackendIsolation: redemption.BackendIsolation}, HeartbeatInterval: 30 * time.Second, LeaseTTL: 10 * time.Minute, LeaseHold: func(context.Context) (func(), error) {
					held.Store(true)
					return func() { held.Store(false) }, nil
				}})
				if err != nil {
					t.Fatal(err)
				}
				if !test.missingProcessProof {
					config := schedulerFixturesValue(scheduler)
					config.ReleasedStopped = func(context.Context, tracker.NativeWorkItemID, tracker.NativeAttempt) (bool, error) {
						if test.stopCheckFails && providersStopped.Load() {
							return false, errors.New("provider stop check failed")
						}
						return providersStopped.Load(), nil
					}
					if test.exportPins {
						config.HubProcessReceipts = true
						config.RetireReleasedScratch = func(ctx context.Context, owner workspace.AttemptWorkspace, launchRoot string) (bool, error) {
							if launchRoot != scratchRoot || configuredRoot == scratchRoot {
								return false, errors.New("reconciliation did not receive the launch root after reconfiguration")
							}
							ctx = workspace.WithProcessSource(ctx, func(context.Context, string) ([]int, error) {
								if survivingDescendant.Load() {
									return []int{os.Getpid() + 1}, nil
								}
								return nil, nil
							})
							return owner.RetireReleasedScratch(ctx, launchRoot)
						}
					}
					scheduler, err = scenariotest.NewTestScheduler(client, config)
					if err != nil {
						t.Fatal(err)
					}
				}
				return scheduler
			}
			otherScheduler := h.Scheduler
			h.Scheduler = newScheduler()
			h.Claim(t, issue.ID)
			execution := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution)
			executionIdentity := tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test", ReasoningEffort: test.effort}
			if err := execution.Start(t.Context(), executionIdentity); err != nil {
				t.Fatal(err)
			}
			var launch *tracker.NativeWorkerLaunch
			var stopWriter func()
			var export, otherExport string
			var releaseScratch func()
			var cache *toolcache.Managed
			var cacheTime time.Time
			if test.released {
				cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "git", "hash-object", "--stdin")
				var ready io.ReadCloser
				if test.exportPins {
					owner := execution.Lifecycle.(runner.AttemptWorkerExecution).AttemptWorkspace()
					scratch, release, err := owner.AcquireScratch(t.Context(), scratchRoot)
					if err != nil {
						t.Fatal(err)
					}
					releaseScratch = release
					t.Cleanup(releaseScratch)
					otherOwner := owner
					otherOwner.Attempt = "attempt_" + strings.Repeat("f", 32)
					otherScratch, err := otherOwner.PrepareScratch(scratchRoot)
					if err != nil {
						t.Fatal(err)
					}
					cacheRoot := t.TempDir()
					cache, err = toolcache.NewManaged(t.Context(), cacheRoot, filepath.Join(scratchRoot, "cache-owner"))
					if err != nil {
						t.Fatal(err)
					}
					cacheTime = time.Now()
					export = putRecoveryExport(t, cacheRoot, scratch, "interrupted export", cacheTime)
					otherExport = putRecoveryExport(t, cacheRoot, otherScratch, "another build", cacheTime.Add(4*time.Hour))
					cmd = exec.CommandContext(t.Context(), "sh", "-c", `test "$(cat "$1")" = 'interrupted export' && printf 'ready\n' && exec git hash-object --stdin`, "consumer", export)
					procgroup.SetTempDir(cmd, scratch)
					ready, err = cmd.StdoutPipe()
					if err != nil {
						t.Fatal(err)
					}
				}
				procgroup.Configure(t.Context(), cmd)
				input, err := cmd.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				stopped := false
				stopWriter = func() {
					if stopped {
						return
					}
					stopped = true
					if test.exportPins {
						if err := cmd.Process.Kill(); err != nil {
							t.Error(err)
						}
						if err := cmd.Wait(); err == nil {
							t.Error("interrupted export consumer exited successfully")
						}
						return
					}
					if err := input.Close(); err != nil {
						t.Fatal(err)
					}
					if err := cmd.Wait(); err != nil {
						t.Fatal(err)
					}
				}
				t.Cleanup(stopWriter)
				if ready != nil {
					if line, err := bufio.NewReader(ready).ReadString('\n'); line != "ready\n" || err != nil {
						t.Fatalf("consumer could not read export after producer exit: %q %v", line, err)
					}
				}
				worker, err := procgroup.Inspect(cmd)
				if err != nil {
					t.Fatal(err)
				}
				if !test.missingLaunch {
					if test.staleLaunch {
						worker.StartedAt = worker.StartedAt.Add(-time.Hour)
					}
					launch = &tracker.NativeWorkerLaunch{PID: worker.PID, GroupID: worker.GroupID, ProcessStart: worker.StartedAt, PolicyID: h.Descriptor.ID, ExecutionVersion: "test", ControlVersion: "test", ExecutionCommit: strings.Repeat("a", 40), ExecutionSHA256: strings.Repeat("b", 64), Protocol: 6, SelectedAt: time.Now()}
					if test.exportPins {
						launch.ScratchRoot = configuredRoot
					}
				}
			}
			observation := tracker.NativeRuntimeObservation{WorkerLaunch: launch, LocalAttemptID: 41, Generation: 1, HeartbeatAt: time.Now(), Phase: "implementation"}
			if test.observedIdentity {
				observation.Identity = agentidentity.RuntimeUpdate("resolved-model", "openai", "medium", "", time.Now())
			}
			if err := execution.ObserveRuntime(t.Context(), observation); err != nil {
				t.Fatal(err)
			}
			checkpoint := tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "dirty", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", WorkspaceDigest: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", ExternalEffect: "none", EffectState: "none"}

			var retained tracker.ChangeDetail
			if test.released {
				execution.SetRepository(scenariotest.NativeChangeRepository)
				diff, _ := scenariotest.NativeChangeDiff(scenariotest.NativeChangeFixtureHead("b"), "README.md")(t.Context())
				execution.SetDiffSource(scenariotest.NativeChangeDiff(diff.HeadSHA, "README.md"))
				checkpoint.HeadSHA = diff.HeadSHA
				checkpoint.WorktreeState = "clean"
				execution.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
					return scenariotest.NativeChangeSourceFixture(ctx, t, base, head), nil
				})
				if err := execution.Checkpoint(t.Context(), checkpoint); err != nil {
					t.Fatal(err)
				}
				change, err := changecreation.Open(t.Context(), execution.Claim.Source.NativeClient(), changecreation.Input{Item: execution.Claim.Lease.WorkItemID, AttemptID: execution.CompletionData().AttemptID, Title: execution.Claim.Recovery.Issue.Title, Lease: execution.Claim.Lease, Diff: diff})
				if err != nil {
					t.Fatal(err)
				}
				captured := scenariotest.NativeChangeSourceFixture(t.Context(), t, diff.BaseSHA, diff.HeadSHA)
				data := execution.CompletionData()
				published, err := execution.Claim.Source.NativeClient().PublishChangeVersion(t.Context(), execution.Claim.Lease.WorkItemID, change, tracker.PublishChangeVersion{
					Mutation:     tracker.Mutation{IdempotencyKey: "seed-version-" + data.AttemptID, LeaseID: execution.Claim.Lease.ID, FencingToken: execution.Claim.Lease.FencingToken},
					SourceBundle: captured.Bundle,
					ChangeVersionInput: tracker.ChangeVersionInput{
						BaseSHA: diff.BaseSHA, HeadSHA: diff.HeadSHA, MergeBaseSHA: diff.BaseSHA, Repository: scenariotest.NativeChangeRepository,
						Code:      tracker.ChangeArtifact{Kind: "code", URI: scenariotest.NativeChangeRepository + "/commit/" + diff.HeadSHA, SHA256: policy.Digest([]byte(diff.HeadSHA)), Availability: "unverified"},
						Artifacts: []tracker.ChangeArtifact{}, RunID: data.RunID, AttemptID: data.AttemptID, PolicyID: data.PolicyID, Source: &captured.Source,
					},
				})
				version := published.ID
				if err != nil {
					t.Fatal(err)
				}
				checkpoint.Change = &tracker.NativeChangeReference{ChangeID: change, VersionID: version, HeadSHA: diff.HeadSHA}
				retained, err = h.Admin.Change(t.Context(), tracker.NativeWorkItemID(issue.ID), change)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := execution.Checkpoint(t.Context(), checkpoint); err != nil {
				t.Fatal(err)
			}
			if test.outcome != "" {
				if err := execution.Finish(t.Context(), test.outcome); err != nil {
					t.Fatal(err)
				}
			}
			original := execution.Claim.Lease
			sequence := execution.CompletionData().Sequence
			if test.released {
				if err := execution.Claim.Source.NativeClient().Release(t.Context(), original, "cancelled"); err != nil {
					t.Fatal(err)
				}
				h.Scheduler = newScheduler()
				h.Claim(t, issue.ID)
				newer := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution)
				if err := newer.Start(t.Context(), executionIdentity); err != nil {
					t.Fatal(err)
				}
				if err := newer.Finish(t.Context(), "failed"); err != nil {
					t.Fatal(err)
				}
				if err := h.Scheduler.ReleaseClaim(t.Context(), issue.ID, "orchestrator_release"); err != nil {
					t.Fatal(err)
				}
			} else if err := h.Scheduler.ReleaseClaim(t.Context(), issue.ID, "orchestrator_release"); err != nil {
				t.Fatal(err)
			}
			if !test.released {
				candidates, err := otherScheduler.FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{Policy: h.Descriptor, ProjectID: "local", WorkflowStates: []string{"Todo", "In Progress"}})
				if err != nil || len(candidates) != 0 {
					t.Fatalf("foreign claim = %+v, %v", candidates, err)
				}
			}
			current, err := h.Admin.Issue(t.Context(), tracker.NativeWorkItemID(issue.ID))
			if err != nil {
				t.Fatal(err)
			}
			if test.hold {
				current, err = h.Admin.Transition(t.Context(), current.WorkItemID, tracker.Transition{Mutation: api.NativeMutationKey(), ExpectedRevision: current.Revision, State: "Blocked", Reason: "user_requested"})
				if err != nil {
					t.Fatal(err)
				}
			}
			if test.hiddenDependency {
				var private tracker.NativeProject
				if err := h.Admin.Transport().Request(t.Context(), http.MethodPost, "/api/v2/organizations/"+string(h.Organization)+"/projects", map[string]any{"name": "Private prerequisites", "grant_access": true, "idempotency_key": "private-project", "states": []tracker.NativeState{{Name: "Backlog"}}}, &private); err != nil {
					t.Fatal(err)
				}
				privateClient, err := h.Admin.Transport().Native(h.Organization, private.ID)
				if err != nil {
					t.Fatal(err)
				}
				blocker, err := privateClient.CreateIssue(t.Context(), tracker.CreateIssue{Mutation: api.NativeMutationKey(), Title: "Private prerequisite", State: "Backlog"})
				if err != nil {
					t.Fatal(err)
				}
				current, err = h.Admin.Dependency(t.Context(), current.WorkItemID, tracker.DependencyMutation{Mutation: api.NativeMutationKey(), ExpectedRevision: current.Revision, RelatedWorkItemID: blocker.WorkItemID, Operation: "add"})
				if err != nil {
					t.Fatal(err)
				}
				projected, err := execution.Claim.Source.NativeClient().Issue(t.Context(), current.WorkItemID)
				if err != nil || projected.DependencyReady || !slices.Contains(projected.OmittedFields, "dependency_ready") || len(projected.Blockers) != 0 || len(projected.Dependencies) != 0 {
					t.Fatalf("hidden blocker projection = %+v, %v", projected, err)
				}
			}

			if test.released {
				var replacement tracker.NativeLease
				var successor *scenariotest.OwnedExecution
				if test.replacement {
					h.Claim(t, issue.ID)
					successor = h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution)
					if err := successor.Start(t.Context(), executionIdentity); err != nil {
						t.Fatal(err)
					}
					replacement = successor.Claim.Lease
					if replacement.FencingToken <= original.FencingToken {
						t.Fatalf("replacement claim = %+v", replacement)
					}
				}
				unrelated := h.CreateInProgress(t, "Independent execution")
				before, err := h.Admin.Recovery(t.Context(), current.WorkItemID)
				wantReleasedOutcome := test.outcome
				if wantReleasedOutcome == "" {
					wantReleasedOutcome = "cancelled"
				}
				if err != nil || len(before.Attempts) != 2 || before.Attempts[0].Outcome != wantReleasedOutcome {
					t.Fatalf("before restart = %+v, %v", before.Attempts, err)
				}
				h.Scheduler = newScheduler()
				if err := h.Scheduler.Heartbeat(t.Context()); err != nil {
					t.Fatal(err)
				}
				live, err := h.Admin.Recovery(t.Context(), current.WorkItemID)
				if err != nil || live.Attempts[0].Outcome != wantReleasedOutcome || live.Attempts[0].Sequence != before.Attempts[0].Sequence {
					t.Fatalf("live writer acknowledged: %+v, %v", live.Attempts, err)
				}
				if test.staleLaunch {
					return
				}
				if test.exportPins {
					if _, err := os.Stat(export); err != nil {
						t.Fatalf("restart removed a live consumer's export: %v", err)
					}
				}
				stopWriter()
				if test.exportPins {
					configuredRoot = t.TempDir()
				}
				h.Scheduler = newScheduler()
				if err := h.Scheduler.Heartbeat(t.Context()); err != nil {
					t.Fatal(err)
				}

				uncertain, err := h.Admin.Recovery(t.Context(), current.WorkItemID)
				if err != nil || uncertain.Attempts[0].Outcome != wantReleasedOutcome || uncertain.Attempts[0].Sequence != before.Attempts[0].Sequence {
					t.Fatalf("unresolved provider writer acknowledged: %+v, %v", uncertain.Attempts, err)
				}
				providersStopped.Store(true)
				if test.exportPins {
					for _, owner := range []string{"scratch lease", "surviving consumer"} {
						h.Scheduler = newScheduler()
						if err := h.Scheduler.Heartbeat(t.Context()); err != nil {
							t.Fatal(err)
						}
						active, err := h.Admin.Recovery(t.Context(), current.WorkItemID)
						if err != nil || len(active.Attempts) != 2 || active.Attempts[0].CleanupAcknowledgedAt != nil {
							t.Fatalf("%s allowed cleanup acknowledgment: %v", owner, err)
						}
						if _, err := os.Stat(export); err != nil {
							t.Fatalf("%s lost its export: %v", owner, err)
						}
						releaseScratch()
						survivingDescendant.Store(true)
					}
					survivingDescendant.Store(false)
				}
				h.Scheduler = newScheduler()
				if err := h.Scheduler.CheckProjectPolicyWithSource(t.Context(), "local", scenariotest.NativeChangeRepository, h.Descriptor, nil); err != nil {
					t.Fatal(err)
				}
				after, err := h.Admin.Recovery(t.Context(), current.WorkItemID)
				want := "cancelled"
				cleanupExpected := true
				if test.missingLaunch || test.missingProcessProof || test.stopCheckFails || runtime.GOOS == "windows" || runtime.GOOS == "plan9" || runtime.GOOS == "js" || runtime.GOOS == "wasip1" {
					want = wantReleasedOutcome
					cleanupExpected = false
				}
				if err != nil || len(after.Attempts) != 2 || after.Attempts[0].Outcome != want || !reflect.DeepEqual(after.Attempts[0].Checkpoint, before.Attempts[0].Checkpoint) || !reflect.DeepEqual(after.Attempts[1].NativeRunData, before.Attempts[1].NativeRunData) || after.Issue.Revision != current.Revision || after.Issue.State != current.State {
					t.Fatalf("released restart reconciliation = %+v, %v", after, err)
				}
				wantSequence := before.Attempts[0].Sequence
				if cleanupExpected {
					if test.exportPins {
						if _, err := os.Stat(export); !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("released attempt retained the interrupted export: %v", err)
						}
						if data, err := os.ReadFile(otherExport); err != nil || string(data) != "another build" {
							t.Fatalf("recovery disturbed another consumer: %q %v", data, err)
						}
						policy := toolcache.Policy{MaxBytes: 1}.WithReclaimBytes(int64(len("interrupted export")))
						if report, err := cache.Maintain(t.Context(), policy, cacheTime); err != nil || report.SizeEvictedBytes != int64(len("interrupted export")) {
							t.Fatalf("pressure trim of released export: %+v %v", report, err)
						}
					}
					wantSequence++
				}
				if after.Attempts[0].Sequence != wantSequence || (after.Attempts[0].CleanupAcknowledgedAt != nil) != cleanupExpected {
					t.Fatalf("cleanup acknowledgment sequence=%d want=%d acknowledged=%v", after.Attempts[0].Sequence, wantSequence, after.Attempts[0].CleanupAcknowledgedAt)
				}
				if cleanupExpected {
					if err := api.CancelNativeReleasedAttempt(t.Context(), execution.Claim.Source.NativeClient(), current.WorkItemID, before.Attempts[0]); err != nil {
						t.Fatalf("duplicate termination acknowledgment: %v", err)
					}
					h.Scheduler = newScheduler()
					if err := h.Scheduler.Heartbeat(t.Context()); err != nil {
						t.Fatal(err)
					}
					released := h.Scheduler.Transport().ReleasedExecutions(identity.RunnerID)
					for _, reference := range released {
						if reference.AttemptID == after.Attempts[0].AttemptID {
							t.Fatal("completed cleanup remained eligible on the next poll")
						}
					}
				}

				detail, err := h.Admin.Change(t.Context(), current.WorkItemID, retained.Change.ID)
				if err != nil || !reflect.DeepEqual(detail.Versions, retained.Versions) || !reflect.DeepEqual(detail.Reviews, retained.Reviews) || !reflect.DeepEqual(detail.Checks, retained.Checks) || detail.Change.CurrentVersion != retained.Change.CurrentVersion {
					t.Fatalf("reconciliation changed immutable source or audit evidence: %+v, %v", detail, err)
				}

				if test.replacement {
					runtime, err := h.Admin.RuntimeEvidence(t.Context(), current.WorkItemID, "")
					if err != nil || runtime.CurrentLease == nil || runtime.CurrentLease.ID != replacement.ID || runtime.CurrentLease.FencingToken != replacement.FencingToken {
						t.Fatalf("acknowledgement changed newer authority: %+v, %v", runtime.CurrentLease, err)
					}
					if err := successor.Finish(t.Context(), "failed"); err != nil {
						t.Fatalf("successor lost completion authority: %v", err)
					}
					if err := execution.Claim.Source.NativeClient().Release(t.Context(), replacement, "released"); err != nil {
						t.Fatal(err)
					}
				}
				var independent *scenariotest.OwnedExecution
				candidates, err := h.Scheduler.FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{
					Policy: h.Descriptor, ProjectID: "local", WorkflowStates: []string{"Todo", "In Progress"},
					CandidateReady: func(_ context.Context, candidate connector.Issue) bool { return candidate.ID == unrelated.ID },
				})
				if err != nil {
					t.Fatal(err)
				}
				for _, candidate := range candidates {
					if candidate.ID != unrelated.ID {
						continue
					}
					if _, err := h.Scheduler.AdoptClaim(t.Context(), candidate, time.Now()); err != nil {
						t.Fatal(err)
					}
					independent = h.Scheduler.RunExecution(unrelated.ID).(*scenariotest.OwnedExecution)
				}
				if independent == nil {
					t.Fatal("released reconciliation prevented unrelated dispatch")
				}
				if err := independent.Start(t.Context(), executionIdentity); err != nil {
					t.Fatal(err)
				}
				if err := independent.Finish(t.Context(), "failed"); err != nil {
					t.Fatal(err)
				}
				if err := h.Scheduler.ReleaseClaim(t.Context(), unrelated.ID, "orchestrator_release"); err != nil {
					t.Fatal(err)
				}

				var source tracker.NativeSourceRecovery
				if err := h.Admin.Transport().Request(t.Context(), http.MethodGet, h.Admin.Scope()+"/work-items/"+issue.ID+"/source-recovery", nil, &source); err != nil || source.Quiesced != (want == "cancelled" && cleanupExpected) || source.HeadSHA != checkpoint.HeadSHA || source.VersionID != checkpoint.Change.VersionID {
					t.Fatalf("retained source recovery = %+v, %v", source, err)
				}
				staleCheckpoint := checkpoint
				staleCheckpoint.HeadSHA = strings.Repeat("c", 40)
				if err := execution.Checkpoint(t.Context(), staleCheckpoint); err == nil {
					t.Fatal("released writer mutated its checkpoint")
				}
				h.Scheduler = newScheduler()
				if err := h.Scheduler.Heartbeat(t.Context()); err != nil {
					t.Fatal(err)
				}
				replay, err := h.Admin.Recovery(t.Context(), current.WorkItemID)
				if err != nil || replay.Attempts[0].Sequence != after.Attempts[0].Sequence {
					t.Fatalf("replay duplicated acknowledgement: %+v, %v", replay.Attempts, err)
				}

				if want == "cancelled" && !test.hold {
					candidates, err := h.Scheduler.FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{
						Policy: h.Descriptor, ProjectID: "local", WorkflowStates: []string{"Todo", "In Progress"},
						CandidateReady: func(_ context.Context, candidate connector.Issue) bool { return candidate.ID == issue.ID },
					})
					if err != nil || len(candidates) != 1 || candidates[0].ID != issue.ID {
						t.Fatalf("retained source was not claimable: candidates=%+v error=%v", candidates, err)
					}
					if _, err := h.Scheduler.AdoptClaim(t.Context(), candidates[0], h.Clock()); err != nil {
						t.Fatal(err)
					}
					resumed := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution)
					recovered := resumed.Recovery().SourceAttempt()
					if recovered == nil || recovered.AttemptID != execution.CompletionData().AttemptID || recovered.Checkpoint.Change.VersionID != retained.Change.CurrentVersion || resumed.Claim.Lease.FencingToken <= original.FencingToken {
						t.Fatalf("ordinary claim lost retained source: %+v", recovered)
					}
					if err := resumed.Validate(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				return
			}
			var dropped atomic.Bool
			baseTransport := scenariotest.FixtureClient(h.Admin.Transport()).Requests.Load()
			scenariotest.FixtureClient(h.Admin.Transport()).Requests.Store(scenariotest.ExecutionRoundTrip(func(request *http.Request) (*http.Response, error) {
				if (test.hold || test.hiddenDependency) && strings.HasSuffix(request.URL.Path, "/events") {
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"code":"unavailable"}`)), Request: request}, nil
				}
				response, err := baseTransport.RoundTrip(request)
				if err != nil {
					return response, err
				}
				if test.loseRelease && strings.HasSuffix(request.URL.Path, "/release") && dropped.CompareAndSwap(false, true) {
					response.Body.Close()
					return nil, errors.New("release response lost after commit")
				}
				if test.legacy && request.Method == http.MethodGet && strings.Contains(request.URL.Path, "/work-items/") && !strings.Contains(request.URL.RawQuery, "recovery") {
					var fields map[string]json.RawMessage
					if err := json.NewDecoder(response.Body).Decode(&fields); err != nil {
						return nil, err
					}
					response.Body.Close()
					delete(fields, "dispatchable")
					delete(fields, "scheduling_eligible")
					raw, err := json.Marshal(fields)
					if err != nil {
						return nil, err
					}
					response.Body = io.NopCloser(strings.NewReader(string(raw)))
				}
				return response, nil
			}))
			h.Scheduler = newScheduler()
			if test.hold || test.hiddenDependency {
				candidates, err := h.Scheduler.FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{Policy: h.Descriptor, ProjectID: "local"})
				if test.loseRelease {
					if err == nil || !dropped.Load() {
						t.Fatalf("release response loss = %v, dropped=%v", err, dropped.Load())
					}
				} else if err != nil || len(candidates) != 0 {
					t.Fatalf("held recovery candidates=%+v, %v", candidates, err)
				}
				recovery, err := h.Admin.Recovery(t.Context(), current.WorkItemID)
				if err != nil || len(recovery.Attempts) != 1 {
					t.Fatalf("recovery=%+v, %v", recovery, err)
				}
				attempt := recovery.Attempts[0]
				if recovery.Issue.State != current.State || recovery.Issue.Revision != current.Revision || attempt.ClaimReleasedAt == nil || attempt.Outcome != "cancelled" || attempt.Status != "cancelled" || attempt.TerminalFailure == nil || attempt.TerminalFailure.ErrorClass != "lease_released" || !strings.HasSuffix(attempt.TerminalFailure.Error, "release reason: cancelled") {
					t.Fatalf("rejected recovery: state=%s revision=%d status=%s outcome=%s released=%v", recovery.Issue.State, recovery.Issue.Revision, attempt.Status, attempt.Outcome, attempt.ClaimReleasedAt)
				}
				candidates, err = newScheduler().FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{Policy: h.Descriptor, ProjectID: "local"})
				if err != nil || len(candidates) != 0 {
					t.Fatalf("repeated recovery=%+v, %v", candidates, err)
				}
				return
			}
			h.Claim(t, issue.ID)
			resumed := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution)
			if !scenariotest.SameCompletionLease(resumed.Claim.Lease, original) || resumed.CompletionData().Sequence != sequence || resumed.CompletionSnapshot().WorktreeState != "dirty" || resumed.CompletionSnapshot().WorktreeHead != checkpoint.HeadSHA {
				t.Fatalf("reconnect replaced authority or checkpoint: lease=%s original=%s sequence=%d want=%d", resumed.Claim.Lease.ID, original.ID, resumed.CompletionData().Sequence, sequence)
			}
			retainedAttempt, found := recovery.ActiveAttempt(resumed.Recovery().Attempts, original)
			if !found || retainedAttempt.AttemptID != resumed.CompletionData().AttemptID || retainedAttempt.LocalAttemptID != observation.LocalAttemptID {
				t.Fatalf("reconnect lost retained local attempt identity: attempt=%+v found=%t", retainedAttempt, found)
			}
			if err := resumed.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{LocalAttemptID: retainedAttempt.LocalAttemptID, Generation: 2, HeartbeatAt: time.Now(), Phase: "implementation"}); err != nil {
				t.Fatal(err)
			}
			if err := resumed.Start(t.Context(), executionIdentity); err != nil {
				t.Fatal(err)
			}
			if err := resumed.Checkpoint(t.Context(), checkpoint); err != nil {
				t.Fatal(err)
			}
			currentRecovery, err := h.Admin.Recovery(t.Context(), current.WorkItemID)
			if err != nil {
				t.Fatal(err)
			}
			observed, found := recovery.ActiveAttempt(currentRecovery.Attempts, original)
			if !found || observed.AttemptID != retainedAttempt.AttemptID || observed.LocalAttemptID != observation.LocalAttemptID || observed.Runtime == nil || observed.Runtime.LocalAttemptID != observation.LocalAttemptID || observed.Runtime.Generation != 2 {
				t.Fatalf("reconnected generation changed retained identity: attempt=%+v found=%t", observed, found)
			}
			if err := resumed.Claim.Source.UpdateIssueState(t.Context(), issue.ID, "In Review"); err != nil {
				t.Fatalf("reconnected actor transition: %v", err)
			}
			if err := resumed.Finish(t.Context(), "failed"); err != nil {
				t.Fatal(err)
			}
			if err := h.Scheduler.ReleaseClaim(t.Context(), issue.ID, "orchestrator_release"); err != nil {
				t.Fatal(err)
			}
			if _, err := resumed.Claim.Source.NativeClient().Renew(t.Context(), original, 600); !api.NativeLeaseLost(err) {
				t.Fatalf("finished execution retained lease: %v", err)
			}
		})
	}
}

func putRecoveryExport(t *testing.T, root, scratch, contents string, now time.Time) string {
	t.Helper()
	body := []byte(contents)
	output := sha256.Sum256(body)
	var input, result bytes.Buffer
	encoder := json.NewEncoder(&input)
	if err := encoder.Encode(map[string]any{"ID": 1, "Command": "put", "ActionID": output[:], "OutputID": output[:], "BodySize": len(body)}); err != nil {
		t.Fatal(err)
	}
	if err := encoder.Encode(body); err != nil {
		t.Fatal(err)
	}
	if err := toolcache.RunProgram(root, scratch, &input, &result); err != nil {
		t.Fatal(err)
	}
	var response struct{ DiskPath string }
	decoder := json.NewDecoder(&result)
	for range 2 {
		if err := decoder.Decode(&response); err != nil {
			t.Fatal(err)
		}
	}
	cacheFile := filepath.Join(root, fmt.Sprintf("%02x", output[0]), fmt.Sprintf("%x-d", output))
	info, err := os.Stat(cacheFile)
	if err != nil {
		t.Fatal(err)
	}
	if pin, err := os.Stat(response.DiskPath); err != nil || os.SameFile(info, pin) != (runtime.GOOS != "darwin") {
		t.Fatalf("unexpected export pin storage: %v", err)
	}
	at := now.Add(-4 * time.Hour)
	if err := os.Chtimes(cacheFile, at, at); err != nil {
		t.Fatal(err)
	}
	return response.DiskPath
}
