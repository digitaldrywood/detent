package reviewevidence_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/scenariohooks"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/scenariotest"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/scenariotest/gitrepo"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnersession"
	sessionmodel "github.com/digitaldrywood/detent/internal/runnersession/model"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type legacyReviewSessions struct {
	*api.RunnerSessions
	complete func(context.Context, int64, *sessionmodel.Finalization) error
}

func (s *legacyReviewSessions) ReconcileSessionFinalization(ctx context.Context, id int64, value *sessionmodel.Finalization) error {
	return s.complete(ctx, id, value)
}

func runReviewRecovery(t *testing.T, factories scenariotest.Constructors) {
	scenariotest.RepositoryRootOnce.Do(func() { scenariotest.NativeChangeFixtureRoot = os.Getenv("TMPDIR") })
	t.Parallel()
	slots := make(chan struct{}, 4)
	for _, test := range []struct {
		name, stage, verdict                 string
		refusal                              string
		publicationField                     string
		finalizationFault                    string
		committedFinalization                bool
		legacySourceFinalization             bool
		restore, malformed, expiredHeartbeat bool
		hostHandoff, stopped                 bool
	}{
		{name: "healthy"},
		{name: "legacy source finalization", legacySourceFinalization: true},
		{name: "validator finish rejected", stage: "validator", finalizationFault: "finish"},
		{name: "source usage acknowledgement", stage: "source", finalizationFault: "usage", committedFinalization: true},
		{name: "tool-directed host publication handoff", hostHandoff: true},
		{name: "source", stage: "source", restore: true},
		{name: "deferred review after worker heartbeat expires", stage: "source", expiredHeartbeat: true},
		{name: "security", stage: "security"},
		{name: "security reviewer version", stage: "security", publicationField: "run.reviewer_version"},
		{name: "security reviewer digest", stage: "security", publicationField: "run.reviewer_digest"},
		{name: "security source rejection", stage: "security", publicationField: "run.head_sha"},
		{name: "security findings", stage: "security", verdict: "rework"},
		{name: "validator", stage: "validator"},
		{name: "stopped published source", stage: "validator", stopped: true},
		{name: "replacement after validator finalization failure", stage: "validator", finalizationFault: "finish", stopped: true},
		{name: "restored security", stage: "security", restore: true},
		{name: "source findings", stage: "source", verdict: "rework"},
		{name: "acceptance findings", stage: "validator", verdict: "rework"},
		{name: "malformed acceptance", stage: "validator", malformed: true},
		{name: "revoked owner", stage: "source", refusal: "lease"},
		{name: "replaced source", stage: "source", refusal: "source"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			slots <- struct{}{}
			t.Cleanup(func() { <-slots })
			clock, advanceToReplacement := scenariohooks.ReviewRecoveryClock(test.stopped)
			h := scenariotest.NewNativeChangeHubConfigured(t, "In Review", []tracker.NativeState{
				{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress"}},
				{Name: "In Progress", Dispatchable: true, Transitions: []string{"In Review", "Blocked", "Merging", "Rework"}},
				{Name: "In Review", Transitions: []string{"In Progress"}},
				{Name: "Blocked", Transitions: []string{"Todo"}},
				{Name: "Merging", Dispatchable: true, Transitions: []string{"Done", "In Review"}},
				{Name: "Done", Terminal: true},
				{Name: "Rework", Dispatchable: true, Transitions: []string{"In Progress", "Merging"}},
			}, true, false, hubserver.Config{InitialAdminToken: []byte(scenariotest.NativeChangeAdminToken), Conversation: &hubserver.ConversationConfig{Enabled: true}, Clock: clock}, factories)
			gateCommand := "true"
			gateMarker := filepath.Join(t.TempDir(), "source-gate")
			if test.hostHandoff || test.name == "healthy" {
				gateCommand = "printf gate >> '" + strings.ReplaceAll(gateMarker, "'", "'\"'\"'") + "'"
			}
			previous := h.Descriptor.ID
			h.Descriptor.Gates.AutomatedReview = gate.AutomatedReviewRequired
			h.Descriptor.Gates.Validator = true
			h.Descriptor.Gates.SecurityAudit = true
			h.Descriptor = h.Descriptor.WithID()
			if _, err := h.Admin.ApproveProjectPolicy(t.Context(), policy.Change{ExpectedID: previous, Policy: h.Descriptor}); err != nil {
				t.Fatal(err)
			}
			issue := h.CreateInProgress(t, "Recover configured source reviews")
			current, err := h.Admin.Issue(t.Context(), tracker.NativeWorkItemID(issue.ID))
			if err != nil {
				t.Fatal(err)
			}
			body := current.Body + scenariotest.IssueContractTestSections
			if _, err := h.Admin.UpdateIssue(t.Context(), current.WorkItemID, tracker.UpdateIssue{Mutation: api.NativeMutationKey(), ExpectedRevision: current.Revision, Body: &body}); err != nil {
				t.Fatal(err)
			}
			scenariotest.ConfirmIssueContract(t, h.Admin, issue.ID)
			source := scenariotest.NativeChangeSourceRepo(t)
			remote := filepath.Join(scenariotest.NativeChangeTempDir(t), "origin.git")
			h.ConfigureCloneURL(remote)
			scenariotest.NativeChangeGit(t, source, "init", "--bare", "-b", "main", remote)
			scenariotest.NativeChangeGit(t, source, "remote", "add", "origin", scenariotest.NativeChangeRepository)
			scenariotest.NativeChangeGit(t, source, "config", "url."+remote+".insteadOf", scenariotest.NativeChangeRepository)
			scenariotest.NativeChangeGit(t, source, "push", "-u", "origin", "main")
			backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{ProcessSource: scenariotest.EmptyProcessSource, Root: filepath.Join(scenariotest.NativeChangeTempDir(t), "workspaces"), SourceRoot: source, AutoBranch: true})
			if err != nil {
				t.Fatal(err)
			}
			provider, completions := &scenariotest.ReviewAgent{CommittingAgent: scenariotest.CommittingAgent{Staged: true, Complete: true, Validator: "pass", FilePath: "change.go"}, FailStage: test.stage, Malformed: test.malformed, RetryReleased: make(chan struct{})}, scenariohooks.NewGatedScheduler(t, h.Scheduler)
			const injectedGateRefusals = 2
			var gateReceiptPosts, acceptedGateReceiptPosts atomic.Int32
			if test.name == "healthy" {
				transport := scenariotest.FixtureClient(h.Native.Transport()).Requests.Load()
				scenariotest.FixtureClient(h.Native.Transport()).Requests.Store(scenariotest.ExecutionRoundTrip(func(request *http.Request) (*http.Response, error) {
					if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/phases") {
						raw, err := io.ReadAll(request.Body)
						if err != nil {
							return nil, err
						}
						request.Body = io.NopCloser(bytes.NewReader(raw))
						var receipt tracker.NativePhaseReceipt
						if err := json.Unmarshal(raw, &receipt); err != nil {
							return nil, err
						}
						if receipt.Phase != "project_gate" {
							return transport.RoundTrip(request)
						}
						if acceptedGateReceiptPosts.Load() != 0 {
							t.Error("project gate receipt was posted again after acceptance")
						}
						if gateReceiptPosts.Add(1) <= injectedGateRefusals {
							return &http.Response{StatusCode: http.StatusTooManyRequests,
								Header: http.Header{"Retry-After": {"1"}},
								Body:   io.NopCloser(strings.NewReader(`{"code":"runner_request_budget"}`)),
							}, nil
						}
						response, err := transport.RoundTrip(request)
						if err == nil && response.StatusCode == http.StatusOK {
							acceptedGateReceiptPosts.Add(1)
						}
						return response, err
					}
					return transport.RoundTrip(request)
				}))
			}
			var finalizationFaulted atomic.Bool
			var finalizationSession atomic.Int64
			var replacedSessionWrites atomic.Int32
			var leaseReplaced atomic.Bool
			var reconciledPublication atomic.Int32
			var pendingFinalization atomic.Pointer[tracker.NativeStepReceipt]
			var pendingAttempt atomic.Pointer[tracker.NativeRunData]
			var probingFinalization atomic.Bool
			var rejectedEarlyPublication atomic.Bool
			var legacyProbes atomic.Int32
			var legacyComplete atomic.Bool
			var sessionRoles sync.Map
			if test.finalizationFault != "" || test.legacySourceFinalization {
				provider.FailStage = "finalization"
				transport := scenariotest.FixtureClient(h.Native.Transport()).Requests.Load()
				scenariotest.FixtureClient(h.Native.Transport()).Requests.Store(scenariotest.ExecutionRoundTrip(func(request *http.Request) (*http.Response, error) {
					if request.Method != http.MethodPost || (!strings.HasSuffix(request.URL.Path, "/runner-sessions") && !strings.HasSuffix(request.URL.Path, "/reviews") && !strings.HasSuffix(request.URL.Path, "/events")) {
						return transport.RoundTrip(request)
					}
					raw, err := io.ReadAll(request.Body)
					if err != nil {
						return nil, err
					}
					if err := request.Body.Close(); err != nil {
						return nil, err
					}
					request.Body = io.NopCloser(bytes.NewReader(raw))
					if strings.HasSuffix(request.URL.Path, "/events") {
						var event tracker.NativeRunEvent
						if err := json.Unmarshal(raw, &event); err != nil {
							return nil, err
						}
						for _, step := range event.Data.Steps {
							if step.Step == "review" && (test.stage == "source" || test.legacySourceFinalization) && step.Validator != nil {
								copy := step
								pendingFinalization.Store(&copy)
								copyData := event.Data
								pendingAttempt.Store(&copyData)
							}
						}
						return transport.RoundTrip(request)
					}
					if strings.HasSuffix(request.URL.Path, "/runner-sessions") {
						var mutation runnersession.Mutation
						if err := json.Unmarshal(raw, &mutation); err != nil {
							return nil, err
						}
						if mutation.Start != nil {
							response, err := transport.RoundTrip(request)
							if err != nil || response.StatusCode != http.StatusOK {
								return response, err
							}
							respRaw, readErr := io.ReadAll(response.Body)
							_ = response.Body.Close()
							response.Body = io.NopCloser(bytes.NewReader(respRaw))
							if readErr == nil {
								var snap runnersession.Snapshot
								if json.Unmarshal(respRaw, &snap) == nil && snap.ID > 0 {
									sessionRoles.Store(snap.ID, mutation.Start.AgentRole)
								}
							}
							return response, nil
						}
						if leaseReplaced.Load() && mutation.SessionID == finalizationSession.Load() && mutation.Finalization != nil {
							replacedSessionWrites.Add(1)
						}
						role, _ := sessionRoles.Load(mutation.SessionID)
						stage := test.stage == "validator" && role == "validator" || test.stage == "source" && role == "review"
						operation := test.finalizationFault == "finish" && mutation.Finish != nil || test.finalizationFault == "usage" && mutation.Usage != nil
						if mutation.Finalization != nil && stage && operation && finalizationFaulted.CompareAndSwap(false, true) {
							finalizationSession.Store(mutation.SessionID)
							if !test.committedFinalization {
								return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"code":"unavailable"}`)), Request: request}, nil
							}
							receipt, attempt := pendingFinalization.Load(), pendingAttempt.Load()
							if mutation.Finish == nil || mutation.Usage == nil || mutation.Phase == nil || receipt == nil || receipt.Validator == nil || attempt == nil {
								return nil, errors.New("atomic finalization probe missing inputs or verified review receipt")
							}
							probingFinalization.Store(true)
							_, probeErr := h.Native.ReviewChange(request.Context(), tracker.NativeWorkItemID(issue.ID), receipt.Change.ChangeID, receipt.Validator.VersionID, tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: attempt.AttemptID + ":early-finalization-review", LeaseID: attempt.LeaseID, FencingToken: attempt.FencingToken}, ExpectedVersionID: receipt.Validator.VersionID, Decision: "approved", Body: "Verified review result", ImplementationReview: receipt.Validator})
							probingFinalization.Store(false)
							if probeErr == nil || !strings.Contains(probeErr.Error(), "stale_fencing_token") {
								t.Errorf("Hub did not reject unfinalized session publication before atomic commit: %v", probeErr)
							} else {
								rejectedEarlyPublication.Store(true)
							}
							response, err := transport.RoundTrip(request)
							if err != nil {
								return response, err
							}
							if response.StatusCode != http.StatusOK {
								return response, nil
							}
							if _, err := io.Copy(io.Discard, response.Body); err != nil {
								return nil, err
							}
							if err := response.Body.Close(); err != nil {
								return nil, err
							}
							return nil, errors.New("committed session finalization response unavailable")
						}
					} else {
						if probingFinalization.Load() {
							return transport.RoundTrip(request)
						}
						var review tracker.ReviewChange
						if err := json.Unmarshal(raw, &review); err != nil {
							return nil, err
						}
						for _, result := range []*gate.ValidatorResult{review.ImplementationReview, review.Validator} {
							if result == nil || result.SessionID != finalizationSession.Load() {
								continue
							}
							var snapshot runnersession.Snapshot
							if err := h.Native.Transport().Request(request.Context(), http.MethodGet, h.Native.Scope()+"/runner-sessions/"+strconv.FormatInt(result.SessionID, 10), nil, &snapshot); err != nil {
								return nil, err
							}
							if test.legacySourceFinalization {
								if snapshot.Finalization != nil {
									t.Error("legacy session acquired a finalization envelope")
								}
								if err := api.NewRunnerSessions(h.Native).ReconcileSessionFinalization(request.Context(), result.SessionID, nil); err != nil {
									return nil, err
								}
							} else if snapshot.Finalization == nil || !snapshot.Finalization.Finished || !snapshot.Finalization.UsageRecorded || !snapshot.Finalization.PhaseRecorded {
								t.Error("review publication preceded reconciled durable session finalization")
							}
							reconciledPublication.Add(1)
						}
					}
					return transport.RoundTrip(request)
				}))
			}
			var rejectedVersion tracker.ChangeVersion
			var publicationRefusals atomic.Int32
			if test.publicationField != "" {
				provider.FailStage = "publication"
				transport := scenariotest.FixtureClient(h.Native.Transport()).Requests.Load()
				scenariotest.FixtureClient(h.Native.Transport()).Requests.Store(scenariotest.ExecutionRoundTrip(func(request *http.Request) (*http.Response, error) {
					if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/reviews") && !provider.Available.Load() {
						var review tracker.ReviewChange
						if err := json.NewDecoder(request.Body).Decode(&review); err != nil {
							return nil, err
						}
						if review.SecurityAudit != nil {
							switch test.publicationField {
							case "run.reviewer_version":
								review.SecurityAudit.Run.ReviewerVersion = "old"
							case "run.reviewer_digest":
								review.SecurityAudit.Run.ReviewerDigest = "old"
							case "run.head_sha":
								review.SecurityAudit.Run.HeadSHA = strings.Repeat("a", 40)
							}
						}
						raw, err := json.Marshal(review)
						if err != nil {
							return nil, err
						}
						if err := request.Body.Close(); err != nil {
							return nil, err
						}
						request.Body = io.NopCloser(bytes.NewReader(raw))
						request.ContentLength = int64(len(raw))
						response, err := transport.RoundTrip(request)
						if err != nil {
							return nil, err
						}
						if response.StatusCode == http.StatusUnprocessableEntity {
							publicationRefusals.Add(1)
							if test.publicationField == "run.reviewer_digest" {
								data, err := io.ReadAll(response.Body)
								if err != nil {
									return nil, err
								}
								if err := response.Body.Close(); err != nil {
									return nil, err
								}
								data = bytes.ReplaceAll(data, []byte("run.reviewer_version"), []byte("run.reviewer_digest"))
								response.Body = io.NopCloser(bytes.NewReader(data))
								response.ContentLength = int64(len(data))
							}
						}
						return response, nil
					}
					return transport.RoundTrip(request)
				}))
			}
			var previousVersion tracker.ChangeVersion
			if test.hostHandoff {
				info, err := backend.Create(t.Context(), workspace.Issue{ProjectID: "local", ID: issue.ID, Identifier: issue.Identifier})
				if err != nil {
					t.Fatal(err)
				}
				readHead := func() string {
					output, err := exec.CommandContext(t.Context(), "git", "-C", info.Path, "rev-parse", "HEAD").Output()
					if err != nil {
						t.Fatal(err)
					}
					return strings.TrimSpace(string(output))
				}
				base := readHead()
				if err := os.WriteFile(filepath.Join(info.Path, "preserved.go"), []byte("published source\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				scenariotest.NativeChangeGit(t, info.Path, "add", "preserved.go")
				scenariotest.NativeChangeGit(t, info.Path, "commit", "-m", "published source")
				head := readHead()
				capture, err := workspace.CaptureChangeSource(t.Context(), info.Path, base, head)
				if err != nil {
					t.Fatal(err)
				}
				change, err := h.Admin.CreateChange(t.Context(), current.WorkItemID, tracker.CreateChange{Mutation: api.NativeMutationKey(), Title: issue.Title})
				if err != nil {
					t.Fatal(err)
				}
				previousVersion = h.PublishCaptured(t, current.WorkItemID, change.ID, head, &capture, "", base)
				detail, err := h.Admin.CurrentChange(t.Context(), current.WorkItemID)
				if err != nil || detail.Summary.Status != "needs_evidence" || len(detail.Reviews) != 0 {
					t.Fatalf("old version unexpectedly reviewed: %+v, %v", detail, err)
				}
				currentIssue, err := h.Admin.Issue(t.Context(), current.WorkItemID)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := h.Admin.Transition(t.Context(), current.WorkItemID, tracker.Transition{Mutation: api.NativeMutationKey(), ExpectedRevision: currentIssue.Revision, State: "Rework", Reason: "user_requested"}); err != nil {
					t.Fatal(err)
				}
				provider.FinalMessage = "Source complete; published review is pending.\n```detent-status\nschema: 1\nstatus: blocked\nreason_code: host_publication_pending\nblockers:\n  - ref: instance:tool\n    reason: Published version needs host review\nhuman_action: null\n```"
			}
			if test.stage == "" {
				provider.ReleaseRetry()
			}
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			t.Cleanup(func() {
				if t.Failed() {
					t.Log(logs.String())
				}
			})
			if test.verdict != "" {
				switch test.stage {
				case "source":
					provider.SourceVerdict = test.verdict
				case "security":
					provider.SecurityVerdict = test.verdict
				default:
					provider.Validator = test.verdict
				}
			}

			sessions := api.NewRunnerSessions(h.Native)
			var sessionStore runner.SessionStore = sessions
			if test.legacySourceFinalization {
				probe := func(ctx context.Context, step string) error {
					receipt, attempt := pendingFinalization.Load(), pendingAttempt.Load()
					if receipt == nil || receipt.Validator == nil || attempt == nil {
						return errors.New("legacy probe has no verified review receipt")
					}
					probingFinalization.Store(true)
					_, err := h.Native.ReviewChange(ctx, tracker.NativeWorkItemID(issue.ID), receipt.Change.ChangeID, receipt.Validator.VersionID, tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: attempt.AttemptID + ":legacy-finalization-" + step, LeaseID: attempt.LeaseID, FencingToken: attempt.FencingToken}, ExpectedVersionID: receipt.Validator.VersionID, Decision: "approved", Body: "Verified review result", ImplementationReview: receipt.Validator})
					probingFinalization.Store(false)
					if err == nil || !strings.Contains(err.Error(), "session finalization is incomplete") {
						t.Errorf("Hub accepted legacy publication before %s bookkeeping was complete: %v", step, err)
					} else {
						legacyProbes.Add(1)
					}
					return nil
				}
				sessionStore = &legacyReviewSessions{RunnerSessions: sessions, complete: func(ctx context.Context, id int64, value *sessionmodel.Finalization) error {
					if role, _ := sessionRoles.Load(id); role != "review" {
						return sessions.ReconcileSessionFinalization(ctx, id, value)
					}
					finalizationSession.Store(id)
					if legacyComplete.Load() {
						return sessions.ReconcileSessionFinalization(ctx, id, nil)
					}
					if value == nil || value.Phase == nil {
						return errors.New("legacy finalization has no immutable inputs")
					}
					if err := sessions.FinishSession(ctx, id, value.Finish); err != nil {
						return err
					}
					if err := probe(ctx, "finish"); err != nil {
						return err
					}
					if _, err := sessions.RecordUsageEvent(ctx, value.Usage); err != nil {
						return err
					}
					if err := probe(ctx, "usage"); err != nil {
						return err
					}
					if _, err := sessions.RecordWorkflowPhaseEvent(ctx, *value.Phase); err != nil {
						return err
					}
					legacyComplete.Store(true)
					return sessions.ReconcileSessionFinalization(ctx, id, nil)
				}}
			}
			finalizationRoot, cancelFinalization := context.WithCancel(context.WithoutCancel(t.Context()))
			t.Cleanup(cancelFinalization)
			agent, err := runner.NewRunner(runner.Dependencies{ProcessSource: scenariotest.EmptyProcessSource, ReapWorkerProcess: scenariotest.ReapReviewFixtureProcess, Logger: logger, Store: sessionStore, ProjectID: "local", Workspace: backend, AgentBackend: provider, Workflow: config.Workflow{Config: config.Config{Policy: h.Descriptor, Tracker: config.Tracker{Kind: config.TrackerHubNative}, Gate: gate.Config{Run: gateCommand, AutomatedReview: gate.AutomatedReviewRequired, SecurityAudit: gate.SecurityAuditConfig{Enabled: true}, Validator: gate.ValidatorConfig{Enabled: true}}}, Prompt: "Complete the issue"}, FinalizationContext: func(ctx context.Context, _ time.Duration, _ error) (context.Context, context.CancelFunc) {
				finalization, cancel := context.WithCancel(testenv.WaitContext(t, ctx))
				done := make(chan struct{})
				stop := context.AfterFunc(finalizationRoot, func() {
					cancel()
					close(done)
				})
				return finalization, sync.OnceFunc(func() {
					if !stop() {
						<-done
					}
					cancel()
				})
			}})
			if err != nil {
				t.Fatal(err)
			}
			cfg := orchestrator.Config{Project: scheduler.ProjectCandidate{ID: "local"}, Policy: h.Descriptor, PollInterval: 50 * time.Millisecond, OverloadRetryDelay: 250 * time.Millisecond, MaxRetryBackoff: 500 * time.Millisecond, MaxConcurrentAgents: 1, ActiveStates: []string{"Todo", "In Progress"}, ObservedStates: []string{"Blocked", "In Review", "Merging", "Rework"}, TerminalStates: []string{"Done"}, AutoPromote: orchestrator.AutoPromoteConfig{HumanReview: new(false)}}
			if test.hostHandoff || test.refusal == "source" {
				cfg.ActiveStates = append(cfg.ActiveStates, "Rework")
			}
			dependencies := orchestrator.Dependencies{Connector: h.Connector, Scheduling: completions, Runner: agent, Logger: logger}
			if test.stopped {
				cfg.PollInterval = 0
				dependencies.Now = sync.OnceValue(clock)
			}
			if test.expiredHeartbeat || test.refusal == "source" {
				cfg.OverloadRetryDelay, cfg.MaxRetryBackoff = time.Millisecond, time.Millisecond
				dependencies.Runner = scenariohooks.NewReviewDispatch(agent)
			}
			orch, err := orchestrator.New(cfg, dependencies)
			if err != nil {
				t.Fatal(err)
			}
			start := func(orch *orchestrator.Orchestrator) func() {
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { done <- orch.Run(ctx) }()
				stop := sync.OnceFunc(func() {
					cancel()
					if t.Failed() {
						cancelFinalization()
					}
					if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
						t.Error(err)
					}
				})
				t.Cleanup(stop)
				return stop
			}
			var waitHeartbeat func()
			if test.expiredHeartbeat {
				h.Connector.AfterCurrentReview, waitHeartbeat = scenariohooks.BeforeReviewDispatch(t, orch, h.Scheduler, scenariotest.SetSchedulerNow)
			}
			stopOrchestrator := start(orch)
			publishedSource := func() *runner.NativeChange { return scenariohooks.PublishedVersion(t, h.Admin, current.WorkItemID) }
			freshScheduler := func() *scenariotest.Scheduler {
				t.Helper()
				restored, err := scenariotest.NewTestScheduler(h.Native.Transport(), scenariotest.SchedulerConfig{OrganizationID: h.Organization, NativeProjects: map[string]tracker.ProjectID{"local": h.Project}, Machine: scenariotest.FixtureSchedulerMachine(h.Scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second})
				if err != nil {
					t.Fatal(err)
				}
				return restored
			}
			deadline, stop := context.WithCancel(testenv.WaitContext(t, t.Context()))
			defer stop()
			ticker := time.NewTicker(50 * time.Millisecond)
			defer ticker.Stop()
			if handoff, ok := dependencies.Runner.(*scenariohooks.ReviewDispatch); ok {
				if waitHeartbeat != nil {
					waitHeartbeat()
				}
				req := handoff.Next(t, deadline)
				provider.ReleaseRetry()
				if test.refusal == "source" {
					change := publishedSource()
					capture := gitrepo.ReplacementSource(t, source, change.BaseSHA)
					replacement := h.PublishCaptured(t, current.WorkItemID, change.ChangeID, capture.Source.HeadSHA, &capture, change.VersionID, change.BaseSHA)
					handoff.CheckReplacement(t, deadline, req, h.Admin, replacement)
					return
				}
				handoff.CheckRestored(t, req, freshScheduler(), h.Admin, scenariotest.SetSchedulerNow)
				if provider.WritableCalls != 1 {
					t.Fatal("review dispatched another writable turn")
				}
				return
			}
			deferred := false
			var implementingBefore []string
			for {
				if _, err := orch.State(deadline); err != nil {
					t.Fatalf("observe recovery: deferred=%v source=%d security=%d validator=%d error=%v", deferred, provider.SourceCalls.Load(), provider.SecurityCalls(), provider.ValidatorCalls.Load(), err)
				}
				failureReached := false
				switch {
				case test.publicationField != "":
					if publicationRefusals.Load() > 0 {
						if owner, ok := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution); ok {
							failureReached = owner.CompletionSnapshot().PreparedOutcome != "succeeded"
						} else {
							failureReached = true
						}
					}
				case test.finalizationFault != "":
					failureReached = finalizationFaulted.Load()
				case test.stage == "source":
					failureReached = provider.SourceCalls.Load() >= 2
				case test.stage == "security":
					failureReached = provider.SecurityCalls() >= 2
				case test.stage == "validator":
					failureReached = provider.ValidatorCalls.Load() >= 2
				}
				if !deferred && failureReached {
					if !deferred && test.publicationField != "" {
						outcome := ""
						if owner, ok := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution); ok {
							outcome = owner.CompletionSnapshot().PreparedOutcome
						} else if recovery, recErr := h.Admin.Recovery(deadline, current.WorkItemID); recErr == nil && len(recovery.Attempts) > 0 {
							outcome = recovery.Attempts[len(recovery.Attempts)-1].Status
						}
						if publicationRefusals.Load() == 0 {
							t.Fatal("audit publication rejection was not exercised")
						}
						if test.publicationField == "run.head_sha" {
							if outcome != "failed" {
								t.Fatalf("source rejection became reviewer continuation: %s", outcome)
							}
							return
						}
						if outcome != "interrupted" {
							t.Fatalf("reviewer rejection failed the source attempt: outcome=%s", outcome)
						}
						detail, err := h.Admin.CurrentChange(deadline, current.WorkItemID)
						if err != nil || len(detail.Versions) != 1 || len(detail.Reviews) != 0 || detail.Summary.Status == "reviewed" {
							t.Fatalf("rejected audit changed published source or became accepted: %+v, %v", detail, err)
						}
						rejectedVersion = detail.Versions[0]
					}
					if !deferred && test.stopped {
						owner := completions.Hold().RunExecution(issue.ID).(*scenariotest.OwnedExecution)
						change := publishedSource()
						if err := owner.KeepWorker(func(context.Context) error { return nil }, nil); err != nil {
							t.Fatal(err)
						}
						if err := owner.Finish(t.Context(), "interrupted"); err != nil {
							t.Fatal(err)
						}
						if err := h.Native.Release(t.Context(), owner.Claim.Lease, "cancelled"); err != nil {
							t.Fatal(err)
						}
						var sourceRecovery tracker.NativeSourceRecovery
						if err := h.Admin.Transport().Request(t.Context(), "GET", h.Admin.Scope()+"/work-items/"+issue.ID+"/source-recovery", nil, &sourceRecovery); err != nil || sourceRecovery.Quiesced {
							t.Fatalf("interrupted writer became quiescent before cleanup: %+v, %v", sourceRecovery, err)
						}
						if err := h.Scheduler.ReleaseClaim(t.Context(), issue.ID, "cancelled"); err != nil {
							t.Fatal(err)
						}
						if err := h.Admin.Transport().Request(t.Context(), "GET", h.Admin.Scope()+"/work-items/"+issue.ID+"/source-recovery", nil, &sourceRecovery); err != nil || !sourceRecovery.Quiesced || sourceRecovery.VersionID != change.VersionID || sourceRecovery.HeadSHA != change.HeadSHA {
							t.Fatalf("confirmed worker cleanup lost recoverable source: %+v, %v", sourceRecovery, err)
						}
						completions.Release(stopOrchestrator)
						provider.ReleaseRetry()
						advanceToReplacement()
						leaseReplaced.Store(true)
						candidate := h.Claim(t, issue.ID)
						replacement := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution)
						result, err := agent.Run(t.Context(), runner.RunRequest{Execution: replacement, Issue: candidate, Mode: runner.RunModeImplement})
						if err != nil || result.NativeChange == nil || !result.NativeChange.Reviewed || result.TurnStarted || provider.WritableCalls != 1 {
							t.Fatalf("stopped source did not resume configured review: result=%+v writable=%d error=%v", result, provider.WritableCalls, err)
						}
						h.Complete(t, issue.ID, result.NativeChange)
						detail, err := h.Admin.Change(t.Context(), current.WorkItemID, change.ChangeID)
						if err != nil || len(detail.Versions) != 1 || detail.Versions[0].ID != change.VersionID || detail.Versions[0].HeadSHA != change.HeadSHA || len(detail.Reviews) != 3 || detail.Summary.Status != "reviewed" || provider.SecurityCalls() < 1 || provider.SourceCalls.Load() < 1 || provider.ValidatorCalls.Load() < 2 {
							t.Fatalf("recovery changed source or bypassed independent review: detail=%+v error=%v", detail, err)
						}
						if test.finalizationFault != "" {
							if finalizationSession.Load() <= 0 || replacedSessionWrites.Load() != 0 {
								t.Fatalf("replacement reconciled the old validator session: old session=%d writes=%d", finalizationSession.Load(), replacedSessionWrites.Load())
							}
							for _, review := range detail.Reviews {
								if review.Validator != nil && review.Validator.SessionID == finalizationSession.Load() {
									t.Fatal("replacement published acceptance from the old validator session")
								}
							}
						}
						return
					}
					if !deferred && test.refusal == "lease" {
						owner := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution)
						change := publishedSource()
						stopOrchestrator()
						provider.ReleaseRetry()
						if err := h.Native.Release(t.Context(), owner.Claim.Lease, "released"); err != nil && !api.ClaimLost(err) {
							t.Fatal(err)
						}
						beforeSource := provider.SourceCalls.Load()
						result, err := agent.Run(t.Context(), runner.RunRequest{Execution: owner, DeferExecutionFinish: true, Issue: issue, Mode: runner.RunModeImplement, NativeReviewContinuation: &runner.NativeReviewContinuation{Source: tracker.NativeChangeReference{ChangeID: change.ChangeID, VersionID: change.VersionID, HeadSHA: change.HeadSHA}, FinalMessage: owner.CompletionSnapshot().PreparedMessage}})
						if err == nil || !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) && !errors.Is(err, runner.ErrNativeRecoveryRequired) || provider.WritableCalls != 1 || provider.SourceCalls.Load() != beforeSource || result.TurnStarted {
							t.Fatalf("obsolete owner resumed: result=%+v error=%v", result, err)
						}
						detail, err := h.Admin.Change(t.Context(), current.WorkItemID, change.ChangeID)
						if err != nil {
							t.Fatal(err)
						}
						if len(detail.Reviews) > 1 || (len(detail.Reviews) == 1 && detail.Reviews[0].SecurityAudit == nil) || detail.Summary.Status == "reviewed" {
							t.Fatalf("obsolete owner published evidence: %+v", detail.Reviews)
						}
						return
					}
					if !deferred && test.name == "source" {
						owner := h.Scheduler.RunExecution(issue.ID).(*scenariotest.OwnedExecution)
						if err := owner.Validate(t.Context()); err != nil {
							t.Fatalf("source premise lost live execution authority: %v", err)
						}
						change := publishedSource()
						for _, ref := range []tracker.NativeChangeReference{{ChangeID: change.ChangeID, VersionID: "version_other", HeadSHA: change.HeadSHA}, {ChangeID: "change_other", VersionID: change.VersionID, HeadSHA: change.HeadSHA}, {ChangeID: change.ChangeID, VersionID: change.VersionID, HeadSHA: strings.Repeat("a", 40)}} {
							if err := owner.PrepareReview(t.Context(), ref); !errors.Is(err, runner.ErrNativeRecoveryRequired) {
								t.Fatalf("changed source admitted: %+v, %v", ref, err)
							}
						}
						for _, field := range []string{"session", "policy", "project", "machine", "item", "attempt"} {
							var saved scenariotest.NativeCompletionState
							if err := json.Unmarshal(owner.CompletionState(), &saved); err != nil {
								t.Fatal(err)
							}
							switch field {
							case "session":
								saved.Lease.SessionID = "session_other"
							case "policy":
								saved.Lease.PolicyID = "policy_other"
							case "project":
							case "machine":
								saved.Lease.MachineID = "machine_other"
							case "item":
								saved.Lease.WorkItemID = "wi_other"
							case "attempt":
								saved.Data.AttemptID = "attempt_other"
							}
							encoded, err := json.Marshal(saved)
							if err != nil {
								t.Fatal(err)
							}
							request := orchestrator.SchedulingRequest{ProjectID: "local", Policy: h.Descriptor}
							if field == "project" {
								request.ProjectID = "other"
							}
							if _, err := h.Scheduler.RestoreCompletion(t.Context(), request, issue, encoded); !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
								t.Fatalf("changed %s authority admitted: %v", field, err)
							}
						}
						stopOrchestrator()
						scenariotest.NativeChangeGit(t, provider.Workspace, "reset", "--hard", change.BaseSHA)
						for _, content := range []string{"staged source\n", "unstaged source\n"} {
							if err := os.WriteFile(filepath.Join(provider.Workspace, "README.md"), []byte(content), 0o600); err != nil {
								t.Fatal(err)
							}
							if content == "staged source\n" {
								scenariotest.NativeChangeGit(t, provider.Workspace, "add", "README.md")
							}
						}
						if err := os.WriteFile(filepath.Join(provider.Workspace, "untracked.txt"), []byte("untracked source\n"), 0o600); err != nil {
							t.Fatal(err)
						}
						implementingBefore = gitrepo.ImplementingState(t, provider.Workspace)
						if strings.TrimSpace(implementingBefore[0]) != change.BaseSHA || change.BaseSHA == change.HeadSHA || implementingBefore[2] == "" || implementingBefore[3] == "" {
							t.Fatal("fixture lacks dirty implementing A and distinct retained B")
						}
					}
					if !deferred && test.restore {
						stopOrchestrator()
						h.Scheduler = freshScheduler()
						dependencies.Scheduling = h.Scheduler
						orch, err = orchestrator.New(cfg, dependencies)
						if err != nil {
							t.Fatal(err)
						}
						stopOrchestrator = start(orch)
					}
					deferred = true
					provider.ReleaseRetry()
				}
				current, err := h.Admin.Issue(deadline, current.WorkItemID)
				if err != nil {
					t.Fatalf("read recovery: deferred=%v source=%d security=%d validator=%d error=%v", deferred, provider.SourceCalls.Load(), provider.SecurityCalls(), provider.ValidatorCalls.Load(), err)
				}
				if test.name == "healthy" && current.State == "Rework" {
					t.Fatalf("completed work went to Rework after %d gate receipt posts", gateReceiptPosts.Load())
				}
				if test.verdict == "rework" && current.State == "Rework" {
					detail, err := h.Admin.CurrentChange(deadline, current.WorkItemID)
					if err != nil {
						t.Fatal(err)
					}
					finding := false
					for _, review := range detail.Reviews {
						finding = finding || review.Decision == "changes_requested"
					}
					if !deferred || provider.WritableCalls != 1 || detail.Summary.Status == "reviewed" || !finding {
						t.Fatalf("genuine finding lost: %+v writable=%d", detail.Summary, provider.WritableCalls)
					}
					return
				}
				if test.malformed && deferred && provider.Available.Load() && provider.ValidatorCalls.Load() >= 3 {
					detail, err := h.Admin.CurrentChange(deadline, current.WorkItemID)
					if err != nil {
						t.Fatal(err)
					}
					if detail.Summary.Status == "reviewed" || provider.WritableCalls != 1 {
						t.Fatalf("malformed acceptance approved: %+v", detail)
					}
					for _, review := range detail.Reviews {
						if review.Validator != nil {
							t.Fatalf("malformed acceptance recorded validator review: %+v", detail)
						}
					}
					if len(detail.Reviews) == 2 {
						return
					}
				}
				if current.State == "Merging" {
					detail, err := h.Admin.CurrentChange(deadline, current.WorkItemID)
					if err != nil {
						t.Fatal(err)
					}
					wantVersions := 1
					if test.hostHandoff {
						wantVersions++
					}
					if deferred != (test.stage != "") || len(detail.Versions) != wantVersions || len(detail.Reviews) != 3 || detail.Summary.Status != "reviewed" || provider.WritableCalls != 1 {
						t.Fatalf("invalid recovery: deferred=%v versions=%d reviews=%+v writable=%d", deferred, len(detail.Versions), detail.Reviews, provider.WritableCalls)
					}
					version := detail.Versions[len(detail.Versions)-1]
					if implementingBefore != nil {
						for _, path := range []*string{provider.SourceWorkspace.Load(), provider.ValidatorWorkspace.Load()} {
							if path == nil || strings.TrimSpace(gitrepo.GitOutput(t, *path, "rev-parse", "HEAD")) != version.HeadSHA || gitrepo.GitOutput(t, *path, "status", "--porcelain") != "" {
								t.Fatal("deferred completion did not review clean retained B")
							}
						}
						treeSHA := ""
						if version.Validation != nil {
							treeSHA = version.Validation.TreeSHA
						}
						t.Logf("normal deferred completion reviewed retained version=%s B=%s tree=%s without another implementing turn", version.ID, version.HeadSHA, treeSHA)
					}
					if test.publicationField != "" && (version.ID != rejectedVersion.ID || version.BaseSHA != rejectedVersion.BaseSHA || version.HeadSHA != rejectedVersion.HeadSHA || detail.Reviews[0].SecurityAudit == nil || detail.Reviews[0].SecurityAudit.Run.ReviewerVersion != securityaudit.ReviewerVersion || detail.Reviews[0].SecurityAudit.Run.ReviewerDigest != securityaudit.ReviewerDigest()) {
						t.Fatal("reviewer continuation replaced source or accepted outdated audit evidence")
					}
					if test.hostHandoff {
						if detail.Versions[0].ID != previousVersion.ID || version.HeadSHA == previousVersion.HeadSHA || version.Source == nil || version.Source.HeadSHA != version.HeadSHA {
							t.Fatal("handoff lost old source or failed to validate the new source")
						}
					}
					if test.hostHandoff || test.name == "healthy" {
						output, err := os.ReadFile(gateMarker)
						if err != nil || string(output) != "gate" {
							t.Fatalf("expected independent reviews to reuse the successful finalization command: output=%q error=%v", output, err)
						}
					}
					if test.name == "healthy" {
						receipts, err := h.Admin.ItemPhaseReceipts(deadline, current.WorkItemID)
						if err != nil {
							t.Fatal(err)
						}
						gateReceipts := 0
						for _, receipt := range receipts {
							if receipt.Phase == "project_gate" {
								if receipt.HeadSHA != version.HeadSHA {
									t.Fatal("project gate receipt was recorded for a different head")
								}
								gateReceipts++
							}
						}
						if posts, accepted := gateReceiptPosts.Load(), acceptedGateReceiptPosts.Load(); posts < injectedGateRefusals+1 || accepted != 1 || gateReceipts != 1 {
							t.Fatalf("gate receipt posts = %d, accepted posts = %d, recorded receipts = %d", posts, accepted, gateReceipts)
						}
					}
					sessions := map[int64]bool{}
					for _, review := range detail.Reviews {
						if review.VersionID != version.ID {
							t.Fatal("recovery reviewed a different version")
						}
						var session int64
						if review.SecurityAudit != nil {
							session = review.SecurityAudit.SessionID
							if review.SecurityAudit.Run.HeadSHA != version.HeadSHA || review.SecurityAudit.Run.BaseSHA != version.BaseSHA {
								t.Fatal("audit lost source binding")
							}
						}
						for _, result := range []*gate.ValidatorResult{review.ImplementationReview, review.Validator} {
							if result != nil {
								session = result.SessionID
								if result.HeadSHA != version.HeadSHA || result.BaseSHA != version.BaseSHA || result.Repository != version.Repository {
									t.Fatal("review lost source binding")
								}
							}
						}
						if session <= 0 || sessions[session] {
							t.Fatal("review stages reused a session")
						}
						sessions[session] = true
					}
					calls := map[string]int32{"source": provider.SourceCalls.Load(), "security": provider.SecurityCalls(), "validator": provider.ValidatorCalls.Load()}
					for stage, count := range calls {
						want := int32(1)
						if stage == test.stage && test.publicationField == "" && test.finalizationFault == "" {
							want++
							if test.restore {
								want++
							}
						}
						if count < want {
							t.Fatalf("%s calls=%d, want >= %d", stage, count, want)
						}
					}
					if test.legacySourceFinalization && (!legacyComplete.Load() || legacyProbes.Load() != 2 || reconciledPublication.Load() != 1) {
						t.Fatalf("legacy publication proof was bypassed: complete=%t refusals=%d publications=%d", legacyComplete.Load(), legacyProbes.Load(), reconciledPublication.Load())
					}
					if test.committedFinalization && !rejectedEarlyPublication.Load() {
						t.Fatal("Hub publication bypassed outstanding finalization")
					}
					if test.finalizationFault != "" && (!finalizationFaulted.Load() || finalizationSession.Load() <= 0 || reconciledPublication.Load() != 1) {
						t.Fatalf("finalization recovery was not reconciled before publication: fault=%t session=%d publications=%d", finalizationFaulted.Load(), finalizationSession.Load(), reconciledPublication.Load())
					}
					return
				}
				select {
				case <-deadline.Done():
					t.Fatalf("review did not recover: deferred=%v source=%d security=%d validator=%d state=%s", deferred, provider.SourceCalls.Load(), provider.SecurityCalls(), provider.ValidatorCalls.Load(), current.State)
				case <-ticker.C:
				}
			}
		})
	}
}
