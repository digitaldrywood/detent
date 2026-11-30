package scenariotest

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
	"github.com/digitaldrywood/detent/internal/hubclient/internal/scenariotest/gitrepo"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/testsupport"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnersession"
	sessionmodel "github.com/digitaldrywood/detent/internal/runnersession/model"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

const reviewFixturePID = 4242

func reapReviewFixtureProcess(ctx context.Context, identity procgroup.Identity, grace time.Duration) (procgroup.TerminationOutcome, error) {
	if identity.PID != 0 && (identity.PID != reviewFixturePID || identity.GroupID != reviewFixturePID) {
		return procgroup.Terminate(ctx, identity, grace)
	}
	return procgroup.TerminationOutcomeAlreadyExited, nil
}

type recoveringReviewAgent struct {
	committingAgent
	failStage          string
	available          atomic.Bool
	failureCommitted   atomic.Bool
	retryRelease       sync.Once
	retryReleased      chan struct{}
	sourceCalls        atomic.Int32
	sourceWorkspace    atomic.Pointer[string]
	validatorWorkspace atomic.Pointer[string]
	securityCalls      atomic.Int32
	securityPrompt     atomic.Pointer[string]
	validatorCalls     atomic.Int32
	malformed          bool
	securityVerdict    string
}

func (a *recoveringReviewAgent) RunTurn(ctx context.Context, request runner.AgentTurnRequest, update runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	if handled, err := testsupport.ReplyToRoundVerdict(request, update); handled {
		return runner.AgentTurnResult{}, err
	}
	stage := ""
	switch {
	case strings.Contains(request.Prompt, "independent Detent implementation reviewer"):
		stage = "source"
		a.sourceCalls.Add(1)
		a.sourceWorkspace.Store(&request.Workspace)
	case strings.Contains(request.Prompt, "Detent validator-agent"):
		stage = "validator"
		a.validatorCalls.Add(1)
		a.validatorWorkspace.Store(&request.Workspace)
	case request.ReadOnly:
		stage = "security"
		a.securityCalls.Add(1)
		a.securityPrompt.Store(&request.Prompt)
	}
	if stage == a.failStage && !a.available.Load() {
		if a.failureCommitted.CompareAndSwap(false, true) {
			return runner.AgentTurnResult{}, errors.New("temporary provider startup failure")
		}
		select {
		case <-a.retryReleased:
		case <-ctx.Done():
			return runner.AgentTurnResult{}, context.Cause(ctx)
		}
	}
	if stage == "validator" && a.malformed {
		if err := update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: "invalid validator decision"}); err != nil {
			return runner.AgentTurnResult{}, err
		}
		return runner.AgentTurnResult{ThreadID: "validator-thread", TurnID: "validator-turn"}, nil
	}
	if stage == "security" {
		if err := acknowledgeReviewFixtureProcess(ctx, update); err != nil {
			return runner.AgentTurnResult{}, err
		}
		output := `{"verdict":"pass","summary":"Reviewed immutable source","findings":[]}`
		if a.securityVerdict == "rework" {
			output = `{"verdict":"fail","summary":"Authorization bypass","findings":[{"id":"auth","severity":"p1","certainty":"confirmed","body":"Authorization bypass","path":"source.go"}]}`
		}
		if err := update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: output}); err != nil {
			return runner.AgentTurnResult{}, err
		}
		return runner.AgentTurnResult{ThreadID: "security-thread", TurnID: "security-turn", AuthenticationMode: "api_key"}, nil
	}
	return a.committingAgent.RunTurn(ctx, request, update)
}

func acknowledgeReviewFixtureProcess(ctx context.Context, update runner.AgentUpdateHandler) error {
	if workspace.AttemptWorkspaceFromContext(ctx).Key() == "" {
		return update(runner.AgentUpdate{Type: runner.AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: reviewFixturePID, GroupID: reviewFixturePID, StartedAt: time.Now()}})
	}
	cmd := exec.CommandContext(ctx, "git", "hash-object", "--stdin")
	procgroup.Configure(ctx, cmd)
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := procgroup.Start(cmd); err != nil {
		return errors.Join(err, input.Close())
	}
	identity, err := procgroup.Inspect(cmd)
	if err == nil {
		err = update(runner.AgentUpdate{Type: runner.AgentUpdateProcessStarted, WorkerProcess: identity})
	}
	return errors.Join(err, input.Close(), procgroup.Wait(cmd))
}

func (a *recoveringReviewAgent) releaseRetry() {
	a.retryRelease.Do(func() {
		a.available.Store(true)
		close(a.retryReleased)
	})
}

func (a *recoveringReviewAgent) RunTurnWithTools(ctx context.Context, request runner.AgentTurnRequest, _ []runner.AgentTool, _ runner.AgentToolHandler, update runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return a.RunTurn(ctx, request, update)
}

type legacyReviewSessions struct {
	*api.RunnerSessions
	complete func(context.Context, int64, *sessionmodel.Finalization) error
}

func (s *legacyReviewSessions) ReconcileSessionFinalization(ctx context.Context, id int64, value *sessionmodel.Finalization) error {
	return s.complete(ctx, id, value)
}

type reviewRecoveryRunner struct {
	*runner.Runner
}

func (r reviewRecoveryRunner) Run(ctx context.Context, req runner.RunRequest) (runner.RunResult, error) {
	if owner, ok := Underlying(req.Execution).(runner.AttemptWorkerExecution); ok {
		req.AttemptWorkspace = owner.AttemptWorkspace()
		if execution, ok := req.Execution.(*ownedExecution); ok && execution.CompletionData().Sequence == 0 {
			at := time.Now().UTC().Truncate(time.Microsecond)
			worker := tracker.NativeAttemptWorker{PID: reviewFixturePID, PGID: reviewFixturePID, StartedAt: at, StartKey: req.AttemptWorkspace.Attempt}
			launch := &tracker.NativeWorkerLaunch{
				PID: reviewFixturePID, GroupID: reviewFixturePID, ProcessStart: at, SelectedAt: at,
				PolicyID: req.Execution.Recovery().Lease.PolicyID, Protocol: 6,
				ExecutionVersion: "test", ControlVersion: "test", ExecutionCommit: strings.Repeat("a", 40), ExecutionSHA256: strings.Repeat("b", 64),
			}
			registered, err := owner.RegisterAttemptWorker(ctx, worker, tracker.NativeRuntimeObservation{Phase: "implementation", HeartbeatAt: at, WorkerLaunch: launch})
			if err != nil {
				return runner.RunResult{}, err
			}
			if !registered {
				return runner.RunResult{}, errors.New("review fixture worker registration refused")
			}
		}
	}
	return r.Runner.Run(ctx, req)
}

func RunReviewRecovery(t *testing.T, factories Constructors) {
	repositoryRootOnce.Do(func() { nativeChangeFixtureRoot = os.Getenv("TMPDIR") })
	t.Parallel()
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
			clock, advanceToReplacement := scenariohooks.ReviewRecoveryClock(test.stopped)
			h := newNativeChangeHubConfigured(t, "In Review", []tracker.NativeState{
				{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress"}},
				{Name: "In Progress", Dispatchable: true, Transitions: []string{"In Review", "Blocked", "Merging", "Rework"}},
				{Name: "In Review", Transitions: []string{"In Progress"}},
				{Name: "Blocked", Transitions: []string{"Todo"}},
				{Name: "Merging", Dispatchable: true, Transitions: []string{"Done", "In Review"}},
				{Name: "Done", Terminal: true},
				{Name: "Rework", Dispatchable: true, Transitions: []string{"In Progress", "Merging"}},
			}, true, false, hubserver.Config{InitialAdminToken: []byte(nativeChangeAdminToken), Conversation: &hubserver.ConversationConfig{Enabled: true}, Clock: clock}, factories)
			fixtureConfigureScheduler(t, h, func(cfg *SchedulerConfig) {
				cfg.Machine.Capacity = 8
			})
			gateCommand := "true"
			gateMarker := filepath.Join(t.TempDir(), "source-gate")
			if test.hostHandoff || test.name == "healthy" {
				gateCommand = "printf gate >> '" + strings.ReplaceAll(gateMarker, "'", "'\"'\"'") + "'"
			}
			previous := h.descriptor.ID
			h.descriptor.Gates.AutomatedReview = gate.AutomatedReviewRequired
			h.descriptor.Gates.Validator = true
			h.descriptor.Gates.SecurityAudit = true
			h.descriptor = h.descriptor.WithID()
			if _, err := h.admin.ApproveProjectPolicy(t.Context(), policy.Change{ExpectedID: previous, Policy: h.descriptor}); err != nil {
				t.Fatal(err)
			}
			issue := h.createInProgress(t, "Recover configured source reviews")
			current, err := h.admin.Issue(t.Context(), tracker.NativeWorkItemID(issue.ID))
			if err != nil {
				t.Fatal(err)
			}
			body := current.Body + issueContractTestSections
			if _, err := h.admin.UpdateIssue(t.Context(), current.WorkItemID, tracker.UpdateIssue{Mutation: api.NativeMutationKey(), ExpectedRevision: current.Revision, Body: &body}); err != nil {
				t.Fatal(err)
			}
			confirmIssueContract(t, h.admin, issue.ID)
			source := nativeChangeSourceRepo(t)
			remote := filepath.Join(nativeChangeTempDir(t), "origin.git")
			h.configureCloneURL(remote)
			nativeChangeGit(t, source, "init", "--bare", "-b", "main", remote)
			nativeChangeGit(t, source, "remote", "add", "origin", remote)
			testenv.UseGitHubFixtureRemote(t, source, remote, nativeChangeRepository)
			nativeChangeGit(t, source, "push", "-u", "origin", "main")
			backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{ProcessSource: emptyProcessSource, Root: filepath.Join(nativeChangeTempDir(t), "workspaces"), SourceRoot: source, AutoBranch: true})
			if err != nil {
				t.Fatal(err)
			}
			provider, completions := &recoveringReviewAgent{committingAgent: committingAgent{staged: true, complete: true, validator: "pass"}, failStage: test.stage, malformed: test.malformed, retryReleased: make(chan struct{})}, scenariohooks.NewGatedScheduler(t, h.scheduler)
			const injectedGateRefusals = 2
			var gateReceiptPosts, acceptedGateReceiptPosts atomic.Int32
			if test.name == "healthy" {
				transport := fixtureClient(h.native.Transport()).requests.Load()
				fixtureClient(h.native.Transport()).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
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
			var committedFinalizationRevision atomic.Int64
			var reconciledPublication atomic.Int32
			var pendingFinalization atomic.Pointer[tracker.NativeStepReceipt]
			var pendingAttempt atomic.Pointer[tracker.NativeRunData]
			var probingFinalization atomic.Bool
			var rejectedEarlyPublication atomic.Bool
			var legacyProbes atomic.Int32
			var legacyComplete atomic.Bool
			if test.finalizationFault != "" || test.legacySourceFinalization {
				provider.failStage = "finalization"
				transport := fixtureClient(h.native.Transport()).requests.Load()
				fixtureClient(h.native.Transport()).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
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
						if leaseReplaced.Load() && mutation.SessionID == finalizationSession.Load() && mutation.Finalization != nil {
							replacedSessionWrites.Add(1)
						}
						stage := test.stage == "validator" && provider.validatorCalls.Load() > 0 || test.stage == "source" && provider.sourceCalls.Load() > 0 && provider.validatorCalls.Load() == 0
						operation := test.finalizationFault == "finish" && mutation.Finish != nil || test.finalizationFault == "usage" && mutation.Usage != nil
						if mutation.Finalization != nil && stage && operation && finalizationFaulted.CompareAndSwap(false, true) {
							finalizationSession.Store(mutation.SessionID)
							if !test.committedFinalization {
								return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"code":"unavailable"}`)), Request: request}, nil
							}
							receipt, attempt := pendingFinalization.Load(), pendingAttempt.Load()
							if mutation.Finish == nil || mutation.Usage == nil || mutation.Phase == nil || receipt == nil || receipt.Validator == nil || receipt.Validator.SessionID != mutation.SessionID || attempt == nil {
								return nil, errors.New("atomic finalization probe missing inputs or matching review receipt")
							}
							probingFinalization.Store(true)
							_, probeErr := h.native.ReviewChange(request.Context(), tracker.NativeWorkItemID(issue.ID), receipt.Change.ChangeID, receipt.Validator.VersionID, tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: attempt.AttemptID + ":early-finalization-review", LeaseID: attempt.LeaseID, FencingToken: attempt.FencingToken}, ExpectedVersionID: receipt.Validator.VersionID, Decision: "approved", Body: "Verified review result", ImplementationReview: receipt.Validator})
							probingFinalization.Store(false)
							if refusal, ok := errors.AsType[*api.APIError](probeErr); !ok || refusal.Code != "stale_fencing_token" {
								t.Errorf("Hub did not reject review of an unfinished session: %v", probeErr)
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
							var committed runnersession.Snapshot
							if err := errors.Join(json.NewDecoder(response.Body).Decode(&committed), response.Body.Close()); err != nil {
								return nil, err
							}
							if committed.ID != mutation.SessionID || committed.Revision != mutation.ExpectedRevision+1 || committed.Finalization == nil || !committed.Finalization.Input.Equal(*mutation.Finalization) || !committed.Finalization.Finished || !committed.Finalization.UsageRecorded || !committed.Finalization.PhaseRecorded {
								return nil, errors.New("session finalization did not commit before the acknowledgment was lost")
							}
							committedFinalizationRevision.Store(committed.Revision)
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
							if err := h.native.Transport().Request(request.Context(), http.MethodGet, h.native.Scope()+"/runner-sessions/"+strconv.FormatInt(result.SessionID, 10), nil, &snapshot); err != nil {
								return nil, err
							}
							if test.legacySourceFinalization {
								if snapshot.Finalization != nil {
									t.Error("legacy session acquired a finalization envelope")
								}
								if err := api.NewRunnerSessions(h.native).ReconcileSessionFinalization(request.Context(), result.SessionID, nil); err != nil {
									return nil, err
								}
							} else if snapshot.Finalization == nil || !snapshot.Finalization.Finished || !snapshot.Finalization.UsageRecorded || !snapshot.Finalization.PhaseRecorded {
								t.Error("review publication preceded reconciled durable session finalization")
							}
							if test.committedFinalization {
								revision := committedFinalizationRevision.Load()
								if revision <= 0 || snapshot.Revision < revision || snapshot.Revision-revision >= runnersession.HistoryLimit {
									return nil, errors.New("committed finalization revision is unavailable for verification")
								}
								for next := revision + 1; next <= snapshot.Revision; next++ {
									var entry runnersession.Mutation
									path := h.native.Scope() + "/runner-sessions/" + strconv.FormatInt(result.SessionID, 10) + "/history/" + strconv.FormatInt(next, 10)
									if err := h.native.Transport().Request(request.Context(), http.MethodGet, path, nil, &entry); err != nil {
										return nil, err
									}
									if entry.Finalization != nil {
										t.Errorf("reconciliation duplicated finalization at session revision %d", next)
									}
								}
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
				provider.failStage = "publication"
				transport := fixtureClient(h.native.Transport()).requests.Load()
				fixtureClient(h.native.Transport()).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
					if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/reviews") && !provider.available.Load() {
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
				if err := os.WriteFile(filepath.Join(info.Path, "PRESERVED.md"), []byte("published source\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				nativeChangeGit(t, info.Path, "add", "PRESERVED.md")
				nativeChangeGit(t, info.Path, "commit", "-m", "published source")
				head := readHead()
				capture, err := workspace.CaptureChangeSource(t.Context(), info.Path, base, head)
				if err != nil {
					t.Fatal(err)
				}
				change, err := h.admin.CreateChange(t.Context(), current.WorkItemID, tracker.CreateChange{Mutation: api.NativeMutationKey(), Title: issue.Title})
				if err != nil {
					t.Fatal(err)
				}
				previousVersion = h.publishCaptured(t, current.WorkItemID, change.ID, head, &capture, "", base)
				detail, err := h.admin.CurrentChange(t.Context(), current.WorkItemID)
				if err != nil || detail.Summary.Status != "needs_evidence" || len(detail.Reviews) != 0 {
					t.Fatalf("old version unexpectedly reviewed: %+v, %v", detail, err)
				}
				currentIssue, err := h.admin.Issue(t.Context(), current.WorkItemID)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := h.admin.Transition(t.Context(), current.WorkItemID, tracker.Transition{Mutation: api.NativeMutationKey(), ExpectedRevision: currentIssue.Revision, State: "Rework", Reason: "user_requested"}); err != nil {
					t.Fatal(err)
				}
				provider.finalMessage = "Source complete; published review is pending.\n```detent-status\nschema: 1\nstatus: blocked\nreason_code: host_publication_pending\nblockers:\n  - ref: instance:tool\n    reason: Published version needs host review\nhuman_action: null\n```"
			}
			if test.stage == "" {
				provider.releaseRetry()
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
					provider.sourceVerdict = test.verdict
				case "security":
					provider.securityVerdict = test.verdict
				default:
					provider.validator = test.verdict
				}
			}

			sessions := api.NewRunnerSessions(h.native)
			var sessionStore runner.SessionStore = sessions
			if test.legacySourceFinalization {
				probe := func(ctx context.Context, step string) error {
					receipt, attempt := pendingFinalization.Load(), pendingAttempt.Load()
					if receipt == nil || receipt.Validator == nil || attempt == nil {
						return errors.New("legacy probe has no verified review receipt")
					}
					probingFinalization.Store(true)
					_, err := h.native.ReviewChange(ctx, tracker.NativeWorkItemID(issue.ID), receipt.Change.ChangeID, receipt.Validator.VersionID, tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: attempt.AttemptID + ":legacy-finalization-" + step, LeaseID: attempt.LeaseID, FencingToken: attempt.FencingToken}, ExpectedVersionID: receipt.Validator.VersionID, Decision: "approved", Body: "Verified review result", ImplementationReview: receipt.Validator})
					probingFinalization.Store(false)
					if err == nil || !strings.Contains(err.Error(), "session finalization is incomplete") {
						t.Errorf("Hub accepted legacy publication before %s bookkeeping was complete: %v", step, err)
					} else {
						legacyProbes.Add(1)
					}
					return nil
				}
				sessionStore = &legacyReviewSessions{RunnerSessions: sessions, complete: func(ctx context.Context, id int64, value *sessionmodel.Finalization) error {
					if provider.sourceCalls.Load() == 0 || provider.validatorCalls.Load() != 0 {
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
			agent, err := runner.NewRunner(runner.Dependencies{ProcessSource: emptyProcessSource, ReapWorkerProcess: reapReviewFixtureProcess, Logger: logger, Store: sessionStore, ProjectID: "local", Workspace: backend, AgentBackend: provider, Workflow: config.Workflow{Config: config.Config{Policy: h.descriptor, Tracker: config.Tracker{Kind: config.TrackerHubNative}, Gate: gate.Config{Run: gateCommand, AutomatedReview: gate.AutomatedReviewRequired, SecurityAudit: gate.SecurityAuditConfig{Enabled: true}, Validator: gate.ValidatorConfig{Enabled: true}}}, Prompt: "Complete the issue"}, FinalizationContext: func(ctx context.Context, _ time.Duration, _ error) (context.Context, context.CancelFunc) {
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
			cfg := orchestrator.Config{Project: scheduler.ProjectCandidate{ID: "local"}, Policy: h.descriptor, PollInterval: 20 * time.Millisecond, OverloadRetryDelay: 250 * time.Millisecond, MaxRetryBackoff: 500 * time.Millisecond, MaxConcurrentAgents: 1, ActiveStates: []string{"Todo", "In Progress"}, ObservedStates: []string{"Blocked", "In Review", "Merging", "Rework"}, TerminalStates: []string{"Done"}, AutoPromote: orchestrator.AutoPromoteConfig{HumanReview: new(false)}}
			if test.hostHandoff || test.refusal == "source" {
				cfg.ActiveStates = append(cfg.ActiveStates, "Rework")
			}
			reviewRunner := reviewRecoveryRunner{agent}
			dependencies := orchestrator.Dependencies{Connector: h.connector, Scheduling: completions, Runner: reviewRunner, Logger: logger}
			if test.stopped {
				cfg.PollInterval = 0
				dependencies.Now = sync.OnceValue(clock)
			}
			if test.expiredHeartbeat || test.refusal == "source" {
				cfg.OverloadRetryDelay, cfg.MaxRetryBackoff = time.Millisecond, time.Millisecond
				dependencies.Runner = scenariohooks.NewReviewDispatch(reviewRunner)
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
				h.connector.afterCurrentReview, waitHeartbeat = scenariohooks.BeforeReviewDispatch(t, orch, h.scheduler, SetSchedulerNow)
			}
			stopOrchestrator := start(orch)
			publishedSource := func() *runner.NativeChange { return scenariohooks.PublishedVersion(t, h.admin, current.WorkItemID) }
			freshScheduler := func() *Scheduler {
				t.Helper()
				restored, err := newTestScheduler(h.native.Transport(), SchedulerConfig{OrganizationID: h.organization, NativeProjects: map[string]tracker.ProjectID{"local": h.project}, Machine: fixtureSchedulerMachine(h.scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second})
				if err != nil {
					t.Fatal(err)
				}
				return restored
			}
			deadline, stop := context.WithCancel(testenv.WaitContext(t, t.Context()))
			defer stop()
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			if handoff, ok := dependencies.Runner.(*scenariohooks.ReviewDispatch); ok {
				if waitHeartbeat != nil {
					waitHeartbeat()
				}
				req := handoff.Next(t, deadline)
				provider.releaseRetry()
				if test.refusal == "source" {
					change := publishedSource()
					capture := gitrepo.ReplacementSource(t, source, change.BaseSHA)
					replacement := h.publishCaptured(t, current.WorkItemID, change.ChangeID, capture.Source.HeadSHA, &capture, change.VersionID, change.BaseSHA)
					handoff.CheckReplacement(t, deadline, req, h.admin, replacement)
					return
				}
				handoff.CheckRestored(t, req, freshScheduler(), h.admin, SetSchedulerNow)
				if provider.writableCalls != 1 {
					t.Fatal("review dispatched another writable turn")
				}
				return
			}
			if test.stopped {
				scenariohooks.WaitForDeferredReview(t, orch, issue.ID)
			}
			deferred := false
			var implementingBefore []string
			var issueReadConflict atomic.Bool
			if test.hostHandoff {
				client := fixtureClient(h.admin.Transport())
				transport := client.requests.Load()
				itemPath := h.admin.Scope() + "/work-items/" + issue.ID
				client.requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
					if request.Method == http.MethodGet && request.URL.Path == itemPath && issueReadConflict.CompareAndSwap(false, true) {
						return &http.Response{
							StatusCode: http.StatusConflict,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`{"code":"revision_conflict"}`)),
							Request:    request,
						}, nil
					}
					return transport.RoundTrip(request)
				}))
			}
			for {
				state, err := orch.State(deadline)
				if err != nil {
					t.Fatalf("observe recovery: deferred=%v source=%d security=%d validator=%d error=%v", deferred, provider.sourceCalls.Load(), provider.securityCalls.Load(), provider.validatorCalls.Load(), err)
				}
				failureReached := true
				switch test.stage {
				case "source":
					failureReached = provider.sourceCalls.Load() > 0
				case "security":
					failureReached = provider.securityCalls.Load() > 0
				case "validator":
					failureReached = provider.validatorCalls.Load() > 0
				}
				if test.publicationField != "" {
					failureReached = publicationRefusals.Load() > 0
				}
				if state.Retry[issue.ID].CompletionDeferred && (deferred || failureReached) {
					if !deferred && test.publicationField != "" {
						owner := h.scheduler.RunExecution(issue.ID).(*ownedExecution)
						outcome := owner.CompletionSnapshot().PreparedOutcome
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
						detail, err := h.admin.CurrentChange(deadline, current.WorkItemID)
						if err != nil || len(detail.Versions) != 1 || len(detail.Reviews) != 0 || detail.Summary.Status == "reviewed" {
							t.Fatalf("rejected audit changed published source or became accepted: %+v, %v", detail, err)
						}
						rejectedVersion = detail.Versions[0]
					}
					if !deferred && test.stopped {
						owner := completions.Hold().RunExecution(issue.ID).(*ownedExecution)
						change := publishedSource()
						if err := owner.KeepWorker(func(context.Context) error { return nil }, nil); err != nil {
							t.Fatal(err)
						}
						if err := owner.Finish(t.Context(), "interrupted"); err != nil {
							t.Fatal(err)
						}
						if err := h.native.Release(t.Context(), owner.claim.lease, "cancelled"); err != nil {
							t.Fatal(err)
						}
						var sourceRecovery tracker.NativeSourceRecovery
						if err := h.admin.Transport().Request(t.Context(), "GET", h.admin.Scope()+"/work-items/"+issue.ID+"/source-recovery", nil, &sourceRecovery); err != nil || sourceRecovery.Quiesced {
							t.Fatalf("interrupted writer became quiescent before cleanup: %+v, %v", sourceRecovery, err)
						}
						if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "cancelled"); err != nil {
							t.Fatal(err)
						}
						if err := h.admin.Transport().Request(t.Context(), "GET", h.admin.Scope()+"/work-items/"+issue.ID+"/source-recovery", nil, &sourceRecovery); err != nil || !sourceRecovery.Quiesced || sourceRecovery.VersionID != change.VersionID || sourceRecovery.HeadSHA != change.HeadSHA {
							t.Fatalf("confirmed worker cleanup lost recoverable source: %+v, %v", sourceRecovery, err)
						}
						completions.Release(stopOrchestrator)
						provider.releaseRetry()
						advanceToReplacement()
						leaseReplaced.Store(true)
						candidate := h.claim(t, issue.ID)
						replacement := h.scheduler.RunExecution(issue.ID).(*ownedExecution)
						result, err := agent.Run(t.Context(), runner.RunRequest{Execution: replacement, Issue: candidate, Mode: runner.RunModeImplement})
						if err != nil || result.NativeChange == nil || !result.NativeChange.Reviewed || result.TurnStarted || provider.writableCalls != 1 {
							t.Fatalf("stopped source did not resume configured review: result=%+v writable=%d error=%v", result, provider.writableCalls, err)
						}
						h.complete(t, issue.ID, result.NativeChange)
						detail, err := h.admin.Change(t.Context(), current.WorkItemID, change.ChangeID)
						if err != nil || len(detail.Versions) != 1 || detail.Versions[0].ID != change.VersionID || detail.Versions[0].HeadSHA != change.HeadSHA || len(detail.Reviews) != 3 || detail.Summary.Status != "reviewed" || provider.securityCalls.Load() != 1 || provider.sourceCalls.Load() != 1 || provider.validatorCalls.Load() != 2 {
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
						owner := h.scheduler.RunExecution(issue.ID).(*ownedExecution)
						change := publishedSource()
						if err := h.native.Release(t.Context(), owner.claim.lease, "released"); err != nil {
							t.Fatal(err)
						}
						stopOrchestrator()
						provider.releaseRetry()
						result, err := agent.Run(t.Context(), runner.RunRequest{Execution: owner, DeferExecutionFinish: true, Issue: state.Retry[issue.ID].Issue, Mode: runner.RunModeImplement, NativeReviewContinuation: &runner.NativeReviewContinuation{Source: tracker.NativeChangeReference{ChangeID: change.ChangeID, VersionID: change.VersionID, HeadSHA: change.HeadSHA}, FinalMessage: owner.CompletionSnapshot().PreparedMessage}})
						if err == nil || !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) && !errors.Is(err, runner.ErrNativeRecoveryRequired) || provider.writableCalls != 1 || provider.sourceCalls.Load() != 1 || result.TurnStarted {
							t.Fatalf("obsolete owner resumed: result=%+v error=%v", result, err)
						}
						detail, err := h.admin.Change(t.Context(), current.WorkItemID, change.ChangeID)
						if err != nil {
							t.Fatal(err)
						}
						if len(detail.Reviews) != 1 || detail.Reviews[0].SecurityAudit == nil || detail.Summary.Status == "reviewed" {
							t.Fatalf("obsolete owner published evidence: %+v", detail.Reviews)
						}
						return
					}
					if !deferred && test.name == "source" {
						owner := h.scheduler.RunExecution(issue.ID).(*ownedExecution)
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
							var saved nativeCompletionState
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
							request := orchestrator.SchedulingRequest{ProjectID: "local", Policy: h.descriptor}
							if field == "project" {
								request.ProjectID = "other"
							}
							if _, err := h.scheduler.RestoreCompletion(t.Context(), request, state.Retry[issue.ID].Issue, encoded); !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
								t.Fatalf("changed %s authority admitted: %v", field, err)
							}
						}
						stopOrchestrator()
						nativeChangeGit(t, provider.workspace, "reset", "--hard", change.BaseSHA)
						for _, content := range []string{"staged source\n", "unstaged source\n"} {
							if err := os.WriteFile(filepath.Join(provider.workspace, "README.md"), []byte(content), 0o600); err != nil {
								t.Fatal(err)
							}
							if content == "staged source\n" {
								nativeChangeGit(t, provider.workspace, "add", "README.md")
							}
						}
						if err := os.WriteFile(filepath.Join(provider.workspace, "untracked.txt"), []byte("untracked source\n"), 0o600); err != nil {
							t.Fatal(err)
						}
						implementingBefore = gitrepo.ImplementingState(t, provider.workspace)
						if strings.TrimSpace(implementingBefore[0]) != change.BaseSHA || change.BaseSHA == change.HeadSHA || implementingBefore[2] == "" || implementingBefore[3] == "" {
							t.Fatal("fixture lacks dirty implementing A and distinct retained B")
						}
					}
					if !deferred && test.restore {
						stopOrchestrator()
						h.scheduler = freshScheduler()
						dependencies.Scheduling = h.scheduler
						orch, err = orchestrator.New(cfg, dependencies)
						if err != nil {
							t.Fatal(err)
						}
						stopOrchestrator = start(orch)
					}
					deferred = true
					provider.releaseRetry()
				}
				current, err := h.admin.Issue(deadline, current.WorkItemID)
				if err != nil {
					if conflict, ok := errors.AsType[*api.APIError](err); ok && conflict.Status == http.StatusConflict && conflict.Code == "revision_conflict" {
						select {
						case <-ticker.C:
							continue
						case <-deadline.Done():
						}
					}
					t.Fatalf("read recovery: deferred=%v source=%d security=%d validator=%d error=%v", deferred, provider.sourceCalls.Load(), provider.securityCalls.Load(), provider.validatorCalls.Load(), err)
				}
				if test.name == "healthy" && current.State == "Rework" {
					t.Fatalf("completed work went to Rework after %d gate receipt posts", gateReceiptPosts.Load())
				}
				if test.verdict == "rework" && current.State == "Rework" {
					detail, err := h.admin.CurrentChange(deadline, current.WorkItemID)
					if err != nil {
						t.Fatal(err)
					}
					finding := false
					for _, review := range detail.Reviews {
						finding = finding || review.Decision == "changes_requested"
					}
					if !deferred || provider.writableCalls != 1 || detail.Summary.Status == "reviewed" || !finding {
						t.Fatalf("genuine finding lost: %+v writable=%d", detail.Summary, provider.writableCalls)
					}
					return
				}
				if test.malformed && deferred && provider.available.Load() && provider.validatorCalls.Load() >= 2 && len(state.Running) == 0 && state.Retry[issue.ID].CompletionDeferred {
					detail, err := h.admin.CurrentChange(deadline, current.WorkItemID)
					if err != nil {
						t.Fatal(err)
					}
					if detail.Summary.Status == "reviewed" || len(detail.Reviews) != 2 || provider.writableCalls != 1 {
						t.Fatalf("malformed acceptance approved: %+v", detail)
					}
					return
				}
				if current.State == "Merging" {
					detail, err := h.admin.CurrentChange(deadline, current.WorkItemID)
					if err != nil {
						t.Fatal(err)
					}
					wantVersions := 1
					if test.hostHandoff {
						wantVersions++
					}
					if deferred != (test.stage != "") || len(detail.Versions) != wantVersions || len(detail.Reviews) != 3 || detail.Summary.Status != "reviewed" || provider.writableCalls != 1 {
						t.Fatalf("invalid recovery: deferred=%v versions=%d reviews=%+v writable=%d", deferred, len(detail.Versions), detail.Reviews, provider.writableCalls)
					}
					version := detail.Versions[len(detail.Versions)-1]
					if implementingBefore != nil {
						implementingPath := provider.workspace
						if _, err := os.Stat(filepath.Join(implementingPath, "untracked.txt")); errors.Is(err, os.ErrNotExist) {
							preserved, err := filepath.Glob(filepath.Join(filepath.Dir(implementingPath), ".detent", "quarantine", filepath.Base(implementingPath)+"-*"))
							if err != nil || len(preserved) != 1 {
								t.Fatalf("deferred completion did not retain the dirty implementing worktree: paths=%v error=%v", preserved, err)
							}
							implementingPath = preserved[0]
						}
						for i, after := range gitrepo.ImplementingState(t, implementingPath) {
							if after != implementingBefore[i] {
								t.Fatalf("deferred completion changed implementing source: before=%q after=%q", implementingBefore[i], after)
							}
						}
						for _, path := range []*string{provider.sourceWorkspace.Load(), provider.validatorWorkspace.Load()} {
							if path == nil || *path == implementingPath || strings.TrimSpace(gitrepo.GitOutput(t, *path, "rev-parse", "HEAD")) != version.HeadSHA || gitrepo.GitOutput(t, *path, "status", "--porcelain") != "" {
								t.Fatal("deferred completion did not review clean retained B separately from implementing A")
							}
						}
						t.Logf("normal deferred completion preserved dirty A=%s and reviewed retained version=%s B=%s tree=%s without another implementing turn", strings.TrimSpace(implementingBefore[0]), version.ID, version.HeadSHA, version.Validation.TreeSHA)
					}
					if test.publicationField != "" && (version.ID != rejectedVersion.ID || version.BaseSHA != rejectedVersion.BaseSHA || version.HeadSHA != rejectedVersion.HeadSHA || detail.Reviews[0].SecurityAudit == nil || detail.Reviews[0].SecurityAudit.Run.ReviewerVersion != securityaudit.ReviewerVersion || detail.Reviews[0].SecurityAudit.Run.ReviewerDigest != securityaudit.ReviewerDigest()) {
						t.Fatal("reviewer continuation replaced source or accepted outdated audit evidence")
					}
					if test.hostHandoff {
						if !issueReadConflict.Load() {
							t.Fatal("handoff did not exercise the concurrent issue read")
						}
						if detail.Versions[0].ID != previousVersion.ID || version.HeadSHA == previousVersion.HeadSHA || version.Validation == nil || version.Validation.HeadSHA != version.HeadSHA || version.Validation.TreeSHA == "" || version.Source == nil || version.Source.HeadSHA != version.HeadSHA {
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
						receipts, err := h.admin.ItemPhaseReceipts(deadline, current.WorkItemID)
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
					calls := map[string]int32{"source": provider.sourceCalls.Load(), "security": provider.securityCalls.Load(), "validator": provider.validatorCalls.Load()}
					for stage, count := range calls {
						want := int32(1)
						if stage == test.stage && test.publicationField == "" && test.finalizationFault == "" {
							want++
						}
						if count != want {
							t.Fatalf("%s calls=%d, want %d", stage, count, want)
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
					t.Fatalf("review did not recover: deferred=%v source=%d security=%d validator=%d state=%s", deferred, provider.sourceCalls.Load(), provider.securityCalls.Load(), provider.validatorCalls.Load(), current.State)
				case <-ticker.C:
				}
			}
		})
	}
}

type ReviewAgent = recoveringReviewAgent

func NewReviewAgent() *ReviewAgent {
	return &recoveringReviewAgent{committingAgent: committingAgent{staged: true, complete: true, validator: "pass"}, failStage: "unused", retryReleased: make(chan struct{})}
}
func (a *recoveringReviewAgent) SecurityCalls() int32    { return a.securityCalls.Load() }
func (a *recoveringReviewAgent) SecurityPrompt() *string { return a.securityPrompt.Load() }
