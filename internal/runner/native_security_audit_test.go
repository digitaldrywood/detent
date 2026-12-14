package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type nativeSecurityAuditTestExecution struct {
	attachmentValidatorExecution
	mu              sync.Mutex
	audit           *tracker.SecurityAuditReview
	versions        int
	workspace       func() string
	submitErr       error
	publicationErr  error
	cleanWorkspace  bool
	evidence        []ValidationEvidence
	diff            string
	reservation     *providercapacity.Reservation
	observedPhases  []string
	lastObservation tracker.NativeRuntimeObservation
	onObserve       func(tracker.NativeRuntimeObservation)
}

func (e *nativeSecurityAuditTestExecution) ObserveRuntime(_ context.Context, observation tracker.NativeRuntimeObservation) error {
	e.mu.Lock()
	e.lastObservation = observation
	if observation.Phase != "" && (len(e.observedPhases) == 0 || e.observedPhases[len(e.observedPhases)-1] != observation.Phase) {
		e.observedPhases = append(e.observedPhases, observation.Phase)
	}
	onObserve := e.onObserve
	e.mu.Unlock()
	if onObserve != nil {
		onObserve(observation)
	}
	return nil
}

func (e *nativeSecurityAuditTestExecution) latestRuntimeObservation() tracker.NativeRuntimeObservation {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastObservation
}

func (e *nativeSecurityAuditTestExecution) ProviderCapacity() *providercapacity.Reservation {
	return e.reservation
}

type nativeSecurityAuditIsolationBackend struct {
	*fakeCodexClient
	policy isolation.Policy
}

func (b *nativeSecurityAuditIsolationBackend) RunTurn(ctx context.Context, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	policy, ok := isolation.FromContext(ctx)
	if !ok {
		return AgentTurnResult{}, errors.New("runner claim isolation policy is unavailable")
	}
	if err := policy.Validate(); err != nil {
		return AgentTurnResult{}, err
	}
	b.policy = policy
	return b.fakeCodexClient.RunTurn(ctx, req, update)
}

func (e *nativeSecurityAuditTestExecution) SecurityAuditVersion(ctx context.Context) (NativeValidation, error) {
	e.versions++
	input, err := e.ValidatorVersion(ctx)
	if e.diff != "" && input.Diff != nil {
		input.Diff.Patch = e.diff
	}
	return input, err
}

func (e *nativeSecurityAuditTestExecution) RecordSecurityAudit(_ context.Context, review tracker.SecurityAuditReview) error {
	if _, err := os.Stat(e.workspace()); err != nil {
		return errors.New("audit workspace disappeared before submission")
	}
	if e.submitErr != nil {
		if e.cleanWorkspace {
			if err := os.RemoveAll(e.workspace()); err != nil {
				return err
			}
		}
		return e.submitErr
	}
	// Match the Hub admission boundary: local runner configuration is not
	// authority for the native project or work item named by audit evidence.
	if review.Run.ProjectID != string(e.recovery.Issue.ProjectID) || review.Run.IssueID != string(e.recovery.Issue.WorkItemID) {
		return errors.New("security audit identity differs from the work item")
	}
	e.audit = &review
	return nil
}

func (e *nativeSecurityAuditTestExecution) PublishValidationEvidence(_ context.Context, files []ValidationEvidence) error {
	if _, err := os.Stat(e.workspace()); err != nil {
		return errors.New("audit workspace disappeared before publication")
	}
	e.evidence = files
	return e.publicationErr
}

func TestNativeSecurityAuditStage(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                        string
		kind, authentication        string
		disabled, blocking, failed  bool
		landing                     bool
		claimPolicy, ambientPolicy  bool
		nonNative                   bool
		processClockOffset          time.Duration
		rejected, publicationFailed bool
		cleanedWorkspace            bool
		missingProcess              bool
		severity                    string
		localProjectID              string
		large                       bool
	}{
		{name: "source audit uses claimed native project", localProjectID: "example-local-key"},
		{name: "landing audit uses claimed native project", landing: true, localProjectID: "example-local-key"},
		{name: "default native Codex subscription pass", kind: config.AgentBackendCodex, authentication: "chatgpt_subscription"},
		{name: "default native Codex metered pass", kind: config.AgentBackendCodex, authentication: "api_key"},
		{name: "native OS identity clock precedes audit clock", processClockOffset: -2 * time.Second},
		{name: "native OS identity clock follows audit clock", processClockOffset: 2 * time.Second},
		{name: "default native Claude metered pass", kind: config.AgentBackendClaudeCode, authentication: "api_key"},
		{name: "default native Claude subscription pass", kind: config.AgentBackendClaudeCode, authentication: "subscription"},
		{name: "default landing Claude metered pass", kind: config.AgentBackendClaudeCode, authentication: "api_key", landing: true},
		{name: "blocking finding", blocking: true},
		{name: "blocking p2 finding", blocking: true, severity: "p2"},
		{name: "incomplete process identity publishes diagnostics", missingProcess: true, failed: true},
		{name: "Hub rejection publishes diagnostics", rejected: true, failed: true},
		{name: "Hub rejection after worker cleanup publishes diagnostics", rejected: true, cleanedWorkspace: true, failed: true},
		{name: "landing Hub rejection publishes diagnostics", rejected: true, failed: true, landing: true},
		{name: "publication failure retains diagnostics", rejected: true, publicationFailed: true, failed: true},
		{name: "landing publication failure retains diagnostics", rejected: true, publicationFailed: true, failed: true, landing: true},
		{name: "native complete large diff", large: true},
		{name: "landing complete large diff", large: true, landing: true},
		{name: "explicit false", disabled: true},
		{name: "backend failure", failed: true},
		{name: "landing exact integrated identity", landing: true},
		{name: "landing blocking finding", landing: true, blocking: true},
		{name: "landing backend failure", landing: true, failed: true},
		{name: "landing retains member claim isolation", landing: true, claimPolicy: true},
		{name: "landing replaces another member isolation", landing: true, claimPolicy: true, ambientPolicy: true},
		{name: "native audit refuses missing member isolation", landing: true, ambientPolicy: true, failed: true},
		{name: "standalone audit retains ambient isolation", landing: true, ambientPolicy: true, nonNative: true},
		{name: "standalone audit prefers explicit claim isolation", landing: true, claimPolicy: true, ambientPolicy: true, nonNative: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			now := time.Now().UTC()
			kind, authentication := test.kind, test.authentication
			if kind == "" {
				kind = config.AgentBackendCodex
			}
			if authentication == "" {
				authentication = "api_key"
			}
			output := `{"verdict":"pass","summary":"No findings","findings":[]}`
			if test.blocking {
				output = `{"verdict":"fail","summary":"Authorization bypass","findings":[{"id":"auth","certainty":"confirmed","severity":"p1","body":"Missing authorization"}]}`
			}
			if test.severity != "" {
				output = strings.ReplaceAll(output, `"p1"`, `"`+test.severity+`"`)
			}
			backend := &fakeCodexClient{updates: []AgentUpdate{{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 4242, GroupID: 4242, StartedAt: now.Add(time.Second + test.processClockOffset)}}, {Type: AgentUpdateMessageDelta, Delta: output}}}
			if test.missingProcess {
				backend.updates[0].WorkerProcess.PID = 0
			}
			backend.result.AuthenticationMode = authentication
			if test.failed && !test.ambientPolicy && !test.rejected && !test.missingProcess {
				backend.err = errors.New("backend unavailable")
			}
			cfg := config.Default()
			cfg.Tracker.Kind = config.TrackerHubNative
			if test.nonNative {
				cfg.Tracker.Kind = config.TrackerGitHub
			}
			if test.disabled {
				cfg.Gate.SecurityAudit.Enabled = false
			}
			cfg.Gate.AutomatedReview = gate.AutomatedReviewOff
			cfg.Agents.ModelSelection.Enabled = new(false)
			cfg.Agents.Backends = []config.AgentBackend{{ID: "audit", Kind: kind, Protocol: "app-server", Command: "test-audit"}}
			cfg.Agents.Routes = []config.AgentRoute{{Name: "audit", Role: RoleSecurityAudit, Backend: "audit", Model: "audit-model", Default: true}}
			var configuredBackend AgentBackend = backend
			var isolatedBackend *nativeSecurityAuditIsolationBackend
			var chunks *chunkAuditBackend
			if test.large {
				chunks = &chunkAuditBackend{t: t, mode: "pass"}
				configuredBackend = chunks
			}
			if test.claimPolicy || test.ambientPolicy {
				isolatedBackend = &nativeSecurityAuditIsolationBackend{fakeCodexClient: backend}
				configuredBackend = isolatedBackend
			}
			localProjectID := test.localProjectID
			if localProjectID == "" {
				localProjectID = "prj_example"
			}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, ProjectID: localProjectID, Workflow: config.Workflow{Config: cfg}, Workspace: &fakeWorkspaceBackend{}, AgentBackends: map[string]AgentBackend{"audit": configuredBackend}, SecurityAuditRoot: t.TempDir(), Store: &fakeSessionStore{sessionID: 73}, Now: func() time.Time { return now.Add(time.Second) }})
			if err != nil {
				t.Fatal(err)
			}
			execution := &nativeSecurityAuditTestExecution{workspace: func() string {
				if chunks != nil && len(chunks.requests) > 0 {
					return chunks.requests[len(chunks.requests)-1].Workspace
				}
				return backend.request.Workspace
			}}
			execution.recovery.Issue = tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_example", WorkItemID: "wi_example"}}
			if test.rejected {
				execution.submitErr = errors.New("Hub rejected completed audit")
			}
			if test.publicationFailed {
				execution.publicationErr = errors.New("Hub artifact unavailable")
			}
			execution.cleanWorkspace = test.cleanedWorkspace

			patch := "+change"
			if test.large {
				patch = "diff --git a/file.go b/file.go\n@@ -0,0 +1 @@\n" + strings.Repeat("+record\n", 80000)
				execution.diff = patch
			}
			req := RunRequest{Execution: execution, Issue: connector.Issue{ID: "wi_example", Identifier: "prj_example#1"}}
			ctx := t.Context()
			ambient := isolation.Policy{Tier: isolation.NativeTrusted, HostServices: []string{"unix:/tmp/another-member.sock"}, ExtraNetworkDomains: []string{"another-member.example"}}
			if test.ambientPolicy {
				ctx = isolation.WithPolicy(ctx, ambient)
			}
			if test.claimPolicy {
				req.Issue.IsolationPolicy = &isolation.Policy{Tier: isolation.Sandbox, WritableRoots: []string{t.TempDir()}, HostServices: []string{"unix:/tmp/member.sock"}, ExtraNetworkDomains: []string{"member.example"}, AllowLocalBinding: true}
			}
			var approved bool
			if test.landing {
				var review *tracker.SecurityAuditReview
				review, err = runner.auditNativeLanding(ctx, req, NativeLandingTarget{VersionID: "version", Repository: "https://github.com/example-org/example-project"}, workspace.FileDiffs{BaseSHA: "base", HeadSHA: "head", Files: []workspace.FileDiff{{Path: "file.go", Patch: patch}}})
				approved = review != nil && review.Verdict == "pass"
				if err == nil && (review == nil || !review.Landing || review.VersionID != "version" || execution.versions != 0) {
					t.Fatalf("landing audit lost integration identity: %+v", review)
				}
				if err == nil {
					var wantPhases []string
					if test.large {
						for range len(chunks.requests) {
							wantPhases = append(wantPhases, "security_audit", "finalizing")
						}
						wantPhases = append(wantPhases, "merging")
					} else if test.blocking {
						wantPhases = []string{"security_audit", "finalizing"}
					} else {
						wantPhases = []string{"security_audit", "finalizing", "merging"}
					}
					if !reflect.DeepEqual(execution.observedPhases, wantPhases) {
						t.Fatalf("landing audit observed phases = %v, want %v", execution.observedPhases, wantPhases)
					}
				}
			} else {
				approved, err = runner.auditNativeChange(ctx, req)
			}

			if (err != nil) != test.failed {
				t.Fatalf("audit error = %v", err)
			}
			if test.rejected || test.missingProcess {
				if len(execution.evidence) != 1 {
					t.Fatalf("diagnostic evidence = %+v; error=%v", execution.evidence, err)
				}
				var diagnostic struct {
					Run           struct{ ID int64 }
					Output, Error string
				}
				wantFailure := "Hub rejected completed audit"
				if test.missingProcess {
					wantFailure = "worker_pid"
				}
				if decodeErr := json.Unmarshal(execution.evidence[0].Content, &diagnostic); decodeErr != nil || diagnostic.Run.ID != 73 || diagnostic.Output != output || !strings.Contains(diagnostic.Error, wantFailure) {
					t.Fatalf("diagnostic = %+v, %v", diagnostic, decodeErr)
				}
				_, statErr := os.Stat(filepath.Join(backend.request.Workspace, execution.evidence[0].Name))
				if test.publicationFailed {
					if statErr != nil || !strings.Contains(err.Error(), backend.request.Workspace) {
						t.Fatalf("lost unpublished diagnostics: %v, %v", statErr, err)
					}
				} else if !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("published workspace cleanup = %v", statErr)
				}
			}
			if test.failed {
				if !errors.Is(err, ErrValidatorInfrastructure) || execution.audit != nil {
					t.Fatalf("backend failure became a finding: %+v, %v", execution.audit, err)
				}
				return
			}
			if approved == test.blocking {
				t.Fatalf("approved = %t", approved)
			}
			if test.disabled {
				if backend.calls != 0 || execution.versions != 0 || execution.audit != nil {
					t.Fatal("disabled audit ran")
				}
				return
			}
			if isolatedBackend != nil {
				wantPolicy := ambient
				if req.Issue.IsolationPolicy != nil {
					wantPolicy = *req.Issue.IsolationPolicy
				}
				if !reflect.DeepEqual(isolatedBackend.policy, wantPolicy) {
					t.Fatalf("audit isolation = %+v, want %+v", isolatedBackend.policy, wantPolicy)
				}
			}
			if test.large {
				if len(chunks.requests) < 2 || chunks.covered.String() != patch || execution.audit == nil || execution.audit.Run.HeadSHA != "head" || execution.audit.Run.BaseSHA != "base" || execution.audit.SessionID != 73 || execution.audit.DiffDigest == "" {
					t.Fatal("native aggregate lost complete source or immutable receipt identity")
				}
				return
			}
			if backend.calls != 1 || execution.audit == nil || execution.audit.Run.BaseSHA != "base" || execution.audit.Run.HeadSHA != "head" || execution.audit.Run.ReviewerDigest == "" || execution.audit.SessionID != 73 || execution.audit.Identity.Role != RoleSecurityAudit || execution.audit.Identity.BackendKind != kind || execution.audit.Identity.BackendID != "audit" || execution.audit.Run.AuthenticationMode != authentication || backend.request.Model != "audit-model" {
				t.Fatalf("audit evidence = %+v; turns=%d", execution.audit, backend.calls)
			}
			if execution.audit.Run.ProjectID != string(execution.recovery.Issue.ProjectID) {
				t.Fatalf("audit project = %q, want claimed project %q", execution.audit.Run.ProjectID, execution.recovery.Issue.ProjectID)
			}
		})
	}
}

type landingAuditDeadlineBackend struct {
	started bool
}

func (b *landingAuditDeadlineBackend) RunTurn(ctx context.Context, _ AgentTurnRequest, _ AgentUpdateHandler) (AgentTurnResult, error) {
	b.started = true
	<-ctx.Done()
	return AgentTurnResult{}, ctx.Err()
}

func TestLandingAuditKeepsClaimProvider(t *testing.T) {
	for _, test := range []struct {
		name, held, alternate string
		expires, verify       bool
	}{
		{name: "first landing with opposite audit route", held: "first", alternate: "second"},
		{name: "second landing verifies on its held account", held: "second", alternate: "first", verify: true},
		{name: "deadline leaves no host acquisition to wake", held: "first", alternate: "second", expires: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lease := tracker.NativeLease{ID: tracker.LeaseID("lease_" + test.held), FencingToken: 7}
				reserved := providercapacity.Requirement{Role: RoleMerge, Backend: test.held, Model: "reserved-model"}
				owner := &nativeSecurityAuditTestExecution{reservation: &providercapacity.Reservation{
					Requirement: reserved, Report: providercapacity.Report{Backend: test.held, SharedAccountAlias: test.held, MaxConcurrent: 1},
				}}
				owner.recovery.Lease = lease
				request := RunRequest{Execution: owner}
				wire := NewSSHRunRequest(request)
				wire.Native = true
				left, right := net.Pipe()
				t.Cleanup(func() { left.Close(); right.Close() })
				release := make(chan struct{})
				var acquisitions, late atomic.Int32
				callback := NewSSHCallbackHandler(request, nil, nil, nil)
				hostCtx, stopHost := context.WithCancel(t.Context())
				defer stopHost()
				host := NewSSHPeer(hostCtx, left, left, func(ctx context.Context, method string, arguments []json.RawMessage) (any, error) {
					if method != "execution.SetPhaseProvider" {
						return callback(ctx, method, arguments)
					}
					acquisitions.Add(1)
					if !test.expires {
						return nil, errors.New("the opposite landing holds the only slot")
					}
					select {
					case <-release:
						late.Add(1)
						return nil, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				})
				t.Cleanup(host.Close)
				worker := NewSSHPeer(t.Context(), right, right, nil)
				t.Cleanup(worker.Close)
				execution := wire.Bind(t.Context(), worker).Execution

				cfg := config.Default()
				cfg.Gate.SecurityAudit.TurnTimeoutMS = 250
				cfg.Agents.ModelSelection.Enabled = new(false)
				cfg.Agents.Backends = []config.AgentBackend{
					{ID: test.held, Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "test-held"},
					{ID: test.alternate, Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "test-alternate"},
				}
				cfg.Agents.Routes = []config.AgentRoute{{Name: "audit", Role: RoleSecurityAudit, Backend: test.alternate, Model: "other-model", Default: true}}
				success := &fakeCodexClient{updates: []AgentUpdate{{Type: AgentUpdateMessageDelta, Delta: `{"verdict":"pass","summary":"No findings","findings":[]}`}}}
				alternate := &fakeCodexClient{}
				deadline := &landingAuditDeadlineBackend{}
				verification := &verificationAuditBackend{t: t, outputs: []string{
					`{"verdict":"undetermined","summary":"Potential authorization issue","findings":[{"id":"auth","certainty":"undetermined","body":"Requires caller context","unresolved_fact":"Whether the caller checks access","status":"unresolved"}]}`,
					`{"verdict":"pass","summary":"Lead disproved","findings":[{"id":"auth","certainty":"disproved","body":"The caller checks access","status":"rejected"}]}`,
				}}
				var held AgentBackend = success
				var sessions SessionStore = &fakeSessionStore{sessionID: 73}
				switch {
				case test.expires:
					held = deadline
				case test.verify:
					held = verification
					sessions = &verificationAuditSessionStore{fakeSessionStore: &fakeSessionStore{sessionID: 73}}
				}
				r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: cfg}, Workspace: &fakeWorkspaceBackend{},
					AgentBackends:     map[string]AgentBackend{test.held: held, test.alternate: alternate},
					SecurityAuditRoot: t.TempDir(), Store: sessions,
				})
				if err != nil {
					t.Fatal(err)
				}
				result, err := r.Audit(t.Context(), SecurityAuditRequest{landing: true, usageExecution: execution, Snapshot: securityaudit.Snapshot{
					ProjectID: "prj_example", IssueID: "wi_example", Repository: "owner/repository", BaseSHA: "base", HeadSHA: "head", Diff: "+change",
				}})
				close(release)
				synctest.Wait()
				if acquisitions.Load() != 0 || late.Load() != 0 {
					t.Fatalf("audit requested another slot: acquisitions=%d after deadline=%d, error=%v", acquisitions.Load(), late.Load(), err)
				}
				if test.expires {
					if !errors.Is(err, context.DeadlineExceeded) || !deadline.started {
						t.Fatalf("audit deadline did not stop a turn on the held backend: started=%t error=%v", deadline.started, err)
					}
				} else if test.verify {
					if err != nil || result.Verification == nil || len(verification.requests) != 2 || verification.requests[0].Model != reserved.Model || verification.requests[1].Model != reserved.Model || result.RuntimeIdentity.BackendID != reserved.Backend {
						t.Fatalf("verification left the held backend/model: turns=%d identity=%+v error=%v", len(verification.requests), result.RuntimeIdentity, err)
					}
				} else if err != nil || success.calls != 1 || success.request.Model != reserved.Model || result.RuntimeIdentity.BackendID != reserved.Backend {
					t.Fatalf("audit missed its held backend/model: calls=%d model=%q identity=%+v error=%v", success.calls, success.request.Model, result.RuntimeIdentity, err)
				}
				current := execution.Recovery().Lease
				reservation := execution.(ProviderCapacityExecution).ProviderCapacity()
				if alternate.calls != 0 || current.ID != lease.ID || current.FencingToken != lease.FencingToken || reservation == nil || reservation.Requirement != reserved {
					t.Fatalf("audit changed its execution authority: alternate calls=%d lease=%s/%d reservation=%+v", alternate.calls, current.ID, current.FencingToken, reservation)
				}
			})
		})
	}
}

type verificationAuditSessionStore struct {
	*fakeSessionStore
	secondStartEntered chan struct{}
	holdSecondStart    chan struct{}
}

func (s *verificationAuditSessionStore) StartSession(ctx context.Context, attrs store.SessionStart) (int64, error) {
	id, err := s.fakeSessionStore.StartSession(ctx, attrs)
	if err != nil {
		return 0, err
	}
	if s.startCalls == 2 && s.secondStartEntered != nil {
		close(s.secondStartEntered)
		select {
		case <-s.holdSecondStart:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return id + int64(s.startCalls-1), nil
}

type verificationAuditBackend struct {
	fakeCodexClient
	t                *testing.T
	outputs          []string
	requests         []AgentTurnRequest
	deadline         time.Time
	failVerification bool
}

func (b *verificationAuditBackend) RunTurn(ctx context.Context, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	b.t.Helper()
	deadline, ok := ctx.Deadline()
	if !ok || !b.deadline.IsZero() && !deadline.Equal(b.deadline) {
		b.t.Fatal("verification reset the stage deadline")
	}
	b.deadline = deadline
	if !agentResumeEmpty(req.Resume) || !req.ReadOnly || !strings.Contains(req.ToolInstructions, "Use no tools") {
		b.t.Fatal("verification weakened the fresh no-tools audit boundary")
	}
	b.requests = append(b.requests, req)
	if len(b.requests) == 2 {
		if !strings.Contains(req.Prompt, `"verification_of"`) || !strings.Contains(req.Prompt, `"textual_diff":"+change"`) || !strings.Contains(req.Prompt, `"id":"auth"`) {
			b.t.Fatal("verification lost supplied evidence or lead identity")
		}
		if b.failVerification {
			return AgentTurnResult{}, errors.New("verification provider unavailable")
		}
	}
	b.updates = []AgentUpdate{
		{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 4242, GroupID: 4242, StartedAt: time.Now().UTC()}},
		{Type: AgentUpdateTokenUsage, Tokens: AgentTokenUsage{TotalTokens: 10, ThreadTotal: &AgentTokenCounts{TotalTokens: 10}}},
		{Type: AgentUpdateMessageDelta, Delta: b.outputs[len(b.requests)-1]},
	}
	return b.fakeCodexClient.RunTurn(ctx, req, update)
}

func TestNativeSecurityAuditVerification(t *testing.T) {
	t.Parallel()
	confirmed := `{"verdict":"fail","summary":"Confirmed authorization bypass","findings":[{"id":"auth","certainty":"confirmed","severity":"p1","body":"Attacker reaches unchecked handler","status":"unresolved"}]}`
	undetermined := `{"verdict":"undetermined","summary":"Potential cross-tenant access","findings":[{"id":"auth","certainty":"undetermined","body":"A p2 lead requires caller context","unresolved_fact":"Whether the caller enforces tenant authorization","path":"auth.go","status":"unresolved"}]}`
	disproved := `{"verdict":"pass","summary":"Lead disproved","findings":[{"id":"auth","certainty":"disproved","body":"The supplied caller validates tenant authorization","status":"rejected"}]}`
	for _, tt := range []struct {
		name, initial, final, verdict string
		failed                        bool
	}{
		{name: "confirmed first session", initial: confirmed, verdict: "rework"},
		{name: "fresh verification confirms p2", initial: undetermined, final: strings.ReplaceAll(confirmed, "p1", "p2"), verdict: "rework"},
		{name: "fresh verification rejects", initial: undetermined, final: disproved, verdict: "pass"},
		{name: "fresh verification returns unresolved facts to implementation", initial: undetermined, final: undetermined, verdict: "rework"},
		{name: "verifier failure stays instance owned", initial: undetermined, final: undetermined, failed: true},
		{name: "verifier omission stays instance owned", initial: undetermined, final: `{"verdict":"pass","summary":"Safe","findings":[]}`, failed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			backend := &verificationAuditBackend{t: t, outputs: []string{tt.initial}, failVerification: tt.failed && tt.name == "verifier failure stays instance owned"}
			if tt.final != "" {
				backend.outputs = append(backend.outputs, tt.final)
			}
			backend.models = []AgentModel{{ID: "audit-model", Model: "audit-model", SupportedReasoningEfforts: []string{"low", "medium", "high"}}}
			cfg := config.Default()
			cfg.Agents.ModelSelection.Enabled = new(false)
			cfg.Agents.Backends = []config.AgentBackend{{ID: "audit", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "test-audit"}}
			cfg.Agents.Routes = []config.AgentRoute{{Name: "audit", Role: RoleSecurityAudit, Backend: "audit", Model: "audit-model", Default: true}}
			initialModel := "audit-model"
			sessions := &verificationAuditSessionStore{fakeSessionStore: &fakeSessionStore{sessionID: 73}}
			baseTime := time.Date(2026, time.November, 3, 12, 0, 0, 0, time.UTC)
			verifyEntryTime := baseTime.Add(5 * time.Minute)
			var clockMu sync.Mutex
			currentTime := baseTime
			clock := func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return currentTime
			}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, ProjectID: "prj_example", Workflow: config.Workflow{Config: cfg}, Workspace: &fakeWorkspaceBackend{}, AgentBackends: map[string]AgentBackend{"audit": backend}, SecurityAuditRoot: t.TempDir(), Store: sessions})
			if err != nil {
				t.Fatal(err)
			}
			runner.now = clock
			execution := &nativeSecurityAuditTestExecution{diff: "+change", workspace: func() string { return backend.requests[len(backend.requests)-1].Workspace }}
			execution.recovery.Issue = tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_example", WorkItemID: "wi_example"}}
			var releaseHold sync.Once
			if tt.final != "" {
				sessions.secondStartEntered = make(chan struct{})
				sessions.holdSecondStart = make(chan struct{})
				t.Cleanup(func() { releaseHold.Do(func() { close(sessions.holdSecondStart) }) })
				execution.onObserve = func(observation tracker.NativeRuntimeObservation) {
					if observation.Phase == "finalizing" {
						clockMu.Lock()
						if currentTime.Equal(baseTime) {
							currentTime = verifyEntryTime
						}
						clockMu.Unlock()
					}
				}
			}
			var usage []int64
			type auditResult struct {
				approved bool
				err      error
			}
			done := make(chan auditResult, 1)
			go func() {
				approved, runErr := runner.auditNativeChange(t.Context(), RunRequest{Execution: execution, Issue: connector.Issue{ID: "wi_example"}, OnUsageUpdate: func(update UsageUpdate) error { usage = append(usage, update.Tokens.TotalTokens); return nil }})
				done <- auditResult{approved: approved, err: runErr}
			}()
			if tt.final != "" {
				select {
				case <-sessions.secondStartEntered:
					obs := execution.latestRuntimeObservation()
					releaseHold.Do(func() { close(sessions.holdSecondStart) })
					if obs.Phase != "security_audit" || !obs.HeartbeatAt.Equal(verifyEntryTime) {
						t.Errorf("verification start observation = {phase:%q heartbeat:%s}, want {phase:%q heartbeat:%s}", obs.Phase, obs.HeartbeatAt, "security_audit", verifyEntryTime)
					}
				case res := <-done:
					t.Fatalf("audit exited before verification session start: approved=%v err=%v", res.approved, res.err)
				}
			}
			res := <-done
			approved, err := res.approved, res.err
			if tt.failed {
				if !errors.Is(err, ErrValidatorInfrastructure) || execution.audit != nil || approved {
					t.Fatalf("verification failure became a result: %+v, %v", execution.audit, err)
				}
				return
			}
			if err != nil || execution.audit == nil || execution.audit.Verdict != tt.verdict || approved != (tt.verdict == "pass") {
				t.Fatalf("audit = %+v, approved=%v, error=%v", execution.audit, approved, err)
			}
			calls := len(backend.outputs)
			if len(backend.requests) != calls || sessions.startCalls != calls || sessions.finishCalls != calls {
				t.Fatalf("audit session counts: requests=%d starts=%d finishes=%d", len(backend.requests), sessions.startCalls, sessions.finishCalls)
			}
			if usage[len(usage)-1] != int64(10*calls) {
				t.Fatalf("stage usage = %v", usage)
			}
			if execution.audit.SessionID != int64(72+calls) {
				t.Fatal("verification reused the original Detent session")
			}
			if calls == 2 {
				if backend.requests[0].Model != initialModel || backend.requests[1].Model != initialModel || backend.requests[0].Workspace == backend.requests[1].Workspace {
					t.Fatal("verification did not run in a fresh workspace with the configured audit model")
				}
				if execution.audit.Run.Verification == nil || execution.audit.Run.Verification.Initial.Findings[0].Certainty != securityaudit.CertaintyUndetermined {
					t.Fatal("initial verdict was not retained on the Change")
				}
			}
			if tt.verdict == "pass" && (execution.audit.Run.Findings[0].Status != "rejected" || execution.audit.Run.Findings[0].Body == "") {
				t.Fatal("rejected lead or reasoning was discarded")
			}
			if execution.audit.Run.Verdict == securityaudit.VerdictUndetermined {
				feedback := execution.audit.Run.RepairEvidence()
				if execution.audit.Verdict != "rework" || !strings.Contains(feedback, "Whether the caller enforces tenant authorization") {
					t.Fatalf("undetermined lead did not return evidence to Rework: %q", feedback)
				}
			}
			if sessions.finished.TotalTokens != 10 {
				t.Fatalf("session accounting double-counted verification: %+v", sessions.finished)
			}
		})
	}
}
