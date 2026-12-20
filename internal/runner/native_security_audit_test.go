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

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type nativeSecurityAuditTestExecution struct {
	attachmentValidatorExecution
	mu             sync.Mutex
	audit          *tracker.SecurityAuditReview
	versions       int
	workspace      func() string
	submitErr      error
	publicationErr error
	cleanWorkspace bool
	evidence       []ValidationEvidence
	diff           string
	reservation    *providercapacity.Reservation
	observedPhases []string
}

func (e *nativeSecurityAuditTestExecution) ObserveRuntime(_ context.Context, observation tracker.NativeRuntimeObservation) error {
	e.mu.Lock()
	if observation.Phase != "" && (len(e.observedPhases) == 0 || e.observedPhases[len(e.observedPhases)-1] != observation.Phase) {
		e.observedPhases = append(e.observedPhases, observation.Phase)
	}
	e.mu.Unlock()
	return nil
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
	if e.workspace != nil {
		if ws := e.workspace(); ws != "" {
			if _, err := os.Stat(ws); err != nil {
				return errors.New("audit workspace disappeared before submission")
			}
		}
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
		expires               bool
	}{
		{name: "first landing with opposite audit route", held: "first", alternate: "second"},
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
				var held AgentBackend = success
				var sessions SessionStore = &fakeSessionStore{sessionID: 73}
				if test.expires {
					held = deadline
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

func TestNativeSecurityAuditSinglePass(t *testing.T) {
	t.Parallel()
	confirmed := `{"verdict":"fail","summary":"Confirmed authorization bypass","findings":[{"id":"auth","certainty":"confirmed","severity":"p1","body":"Attacker reaches unchecked handler","status":"unresolved"}]}`
	undetermined := `{"verdict":"undetermined","summary":"Potential cross-tenant access","findings":[{"id":"auth","certainty":"undetermined","body":"A lead requires caller context","unresolved_fact":"Whether the caller enforces tenant authorization","path":"auth.go","status":"unresolved"}]}`
	for _, tt := range []struct {
		name, output, verdict string
	}{
		{name: "confirmed finding returns rework in one session", output: confirmed, verdict: "rework"},
		{name: "undetermined finding returns rework in one session without second pass", output: undetermined, verdict: "rework"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			backend := &fakeCodexClient{updates: []AgentUpdate{
				{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 4242, GroupID: 4242, StartedAt: time.Now().UTC()}},
				{Type: AgentUpdateTokenUsage, Tokens: AgentTokenUsage{TotalTokens: 10, ThreadTotal: &AgentTokenCounts{TotalTokens: 10}}},
				{Type: AgentUpdateMessageDelta, Delta: tt.output},
			}}
			cfg := config.Default()
			cfg.Agents.ModelSelection.Enabled = new(false)
			cfg.Agents.Backends = []config.AgentBackend{{ID: "audit", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "test-audit"}}
			cfg.Agents.Routes = []config.AgentRoute{{Name: "audit", Role: RoleSecurityAudit, Backend: "audit", Model: "audit-model", Default: true}}
			sessions := &fakeSessionStore{sessionID: 73}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, ProjectID: "prj_example", Workflow: config.Workflow{Config: cfg}, Workspace: &fakeWorkspaceBackend{}, AgentBackends: map[string]AgentBackend{"audit": backend}, SecurityAuditRoot: t.TempDir(), Store: sessions})
			if err != nil {
				t.Fatal(err)
			}
			execution := &nativeSecurityAuditTestExecution{diff: "+change", workspace: func() string { return backend.request.Workspace }}
			execution.recovery.Issue = tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_example", WorkItemID: "wi_example"}}
			approved, err := runner.auditNativeChange(t.Context(), RunRequest{Execution: execution, Issue: connector.Issue{ID: "wi_example"}})
			if err != nil || execution.audit == nil || execution.audit.Verdict != tt.verdict || approved {
				t.Fatalf("audit = %+v, approved=%v, error=%v", execution.audit, approved, err)
			}
			if backend.calls != 1 || sessions.startCalls != 1 || sessions.finishCalls != 1 {
				t.Fatalf("single-pass audit counts: calls=%d starts=%d finishes=%d", backend.calls, sessions.startCalls, sessions.finishCalls)
			}
			if execution.audit.Run.Verdict == securityaudit.VerdictUndetermined {
				feedback := execution.audit.Run.RepairEvidence()
				if !strings.Contains(feedback, "Whether the caller enforces tenant authorization") {
					t.Fatalf("undetermined lead did not return evidence to Rework: %q", feedback)
				}
			}
		})
	}
}

func TestNativeSecurityAuditDiffFiltering(t *testing.T) {
	t.Parallel()
	testOnlyPatch := "diff --git a/internal/auth/handler_test.go b/internal/auth/handler_test.go\n@@ -1 +1 @@\n+test\n" +
		"diff --git a/README.md b/README.md\n@@ -1 +1 @@\n+docs\n" +
		"diff --git a/internal/store/queries.sql.go b/internal/store/queries.sql.go\n@@ -1 +1 @@\n+generated\n"
	prodPatch := "diff --git a/internal/auth/handler.go b/internal/auth/handler.go\n@@ -1 +1 @@\n+prod\n"

	for _, tt := range []struct {
		name      string
		patch     string
		landing   bool
		wantCalls int
	}{
		{name: "change with only tests docs and generated auto-passes without LLM", patch: testOnlyPatch, wantCalls: 0},
		{name: "landing with only tests docs and generated auto-passes without LLM", patch: testOnlyPatch, landing: true, wantCalls: 0},
		{name: "mixed diff sends only security-relevant hunks to LLM", patch: testOnlyPatch + prodPatch, wantCalls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			now := time.Now().UTC()
			backend := &fakeCodexClient{updates: []AgentUpdate{
				{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 4242, GroupID: 4242, StartedAt: now}},
				{Type: AgentUpdateMessageDelta, Delta: `{"verdict":"pass","summary":"No findings","findings":[]}`},
			}}
			cfg := config.Default()
			cfg.Tracker.Kind = config.TrackerHubNative
			cfg.Gate.AutomatedReview = gate.AutomatedReviewOff
			cfg.Agents.ModelSelection.Enabled = new(false)
			cfg.Agents.Backends = []config.AgentBackend{{ID: "audit", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "test-audit"}}
			cfg.Agents.Routes = []config.AgentRoute{{Name: "audit", Role: RoleSecurityAudit, Backend: "audit", Model: "audit-model", Default: true}}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, ProjectID: "prj_example", Workflow: config.Workflow{Config: cfg}, Workspace: &fakeWorkspaceBackend{}, AgentBackends: map[string]AgentBackend{"audit": backend}, SecurityAuditRoot: t.TempDir(), Store: &fakeSessionStore{sessionID: 73}, Now: func() time.Time { return now }})
			if err != nil {
				t.Fatal(err)
			}
			execution := &nativeSecurityAuditTestExecution{diff: tt.patch, workspace: func() string { return backend.request.Workspace }}
			execution.recovery.Issue = tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_example", WorkItemID: "wi_example"}}
			req := RunRequest{Execution: execution, Issue: connector.Issue{ID: "wi_example", Identifier: "prj_example#1"}}

			if tt.landing {
				review, err := runner.auditNativeLanding(t.Context(), req, NativeLandingTarget{VersionID: "version", Repository: "https://github.com/example-org/example-project"}, workspace.FileDiffs{BaseSHA: "base", HeadSHA: "head", Files: []workspace.FileDiff{{Path: "internal/auth/handler_test.go", Patch: tt.patch}}})
				if err != nil || review == nil || review.Verdict != "pass" {
					t.Fatalf("auditNativeLanding() = %+v, %v", review, err)
				}
			} else {
				approved, err := runner.auditNativeChange(t.Context(), req)
				if err != nil || !approved {
					t.Fatalf("auditNativeChange() = %v, %v", approved, err)
				}
			}
			if backend.calls != tt.wantCalls {
				t.Fatalf("backend calls = %d, want %d", backend.calls, tt.wantCalls)
			}
			if execution.audit == nil {
				t.Fatal("missing recorded security audit")
			}
			if tt.wantCalls == 0 {
				run := execution.audit.Run
				if run.Verdict != securityaudit.VerdictPass || run.Summary != autoPassSecurityAuditSummary || run.Findings != nil || run.ExitStatus != securityaudit.ExitStatusSuccess || run.AuthenticationMode != securityaudit.AuthenticationNotRun {
					t.Fatalf("auto-pass run = %+v", run)
				}
				eval := securityaudit.Evaluate(run, nil, securityaudit.Key{ProjectID: "prj_example", Repository: run.Repository, PRNumber: run.PRNumber, BaseSHA: "base", HeadSHA: "head"}, securityaudit.ServiceIdentity("prj_example"), []string{"p1"})
				if !eval.Allowed {
					t.Fatalf("Evaluate(auto-pass) = %+v, want allowed", eval)
				}
				return
			}
			if !strings.Contains(backend.request.Prompt, "handler.go") || strings.Contains(backend.request.Prompt, "handler_test.go") || strings.Contains(backend.request.Prompt, "README.md") || strings.Contains(backend.request.Prompt, "queries.sql.go") {
				t.Fatalf("prompt was not filtered to security-relevant files: %s", backend.request.Prompt)
			}
		})
	}
}

type typedSecurityAuditRefusalError struct {
	providerCode string
	operation    string
}

func (e *typedSecurityAuditRefusalError) Error() string {
	return "provider turn failed: " + e.providerCode
}

func (e *typedSecurityAuditRefusalError) BackendErrorBody() string {
	return "private refusal body"
}

func (e *typedSecurityAuditRefusalError) BackendErrorMessage() string {
	return e.providerCode
}

func (e *typedSecurityAuditRefusalError) NativeTerminalFailure() tracker.NativeTerminalFailure {
	return tracker.NativeTerminalFailure{
		Provider:     "codex",
		Operation:    e.operation,
		ProviderCode: e.providerCode,
		ErrorClass:   "provider_refusal",
	}.Public()
}

func TestNativeSecurityAuditPreservesTypedProviderRefusal(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name         string
		providerCode string
		landing      bool
	}{
		{name: "change audit other refusal", providerCode: "other"},
		{name: "change audit unauthorized refusal", providerCode: "unauthorized"},
		{name: "landing audit other refusal", providerCode: "other", landing: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
			refusalErr := &typedSecurityAuditRefusalError{
				providerCode: tt.providerCode,
				operation:    "turn/start",
			}
			backend := &fakeCodexClient{err: refusalErr}
			cfg := config.Default()
			cfg.Tracker.Kind = config.TrackerHubNative
			cfg.Gate.AutomatedReview = gate.AutomatedReviewOff
			cfg.Agents.ModelSelection.Enabled = new(false)
			cfg.Agents.Backends = []config.AgentBackend{{ID: "audit", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "test-audit"}}
			cfg.Agents.Routes = []config.AgentRoute{{Name: "audit", Role: RoleSecurityAudit, Backend: "audit", Model: "audit-model", Default: true}}
			r, err := NewRunner(Dependencies{
				ProcessSource:     emptyProcessSource,
				ProjectID:         "prj_example",
				Workflow:          config.Workflow{Config: cfg},
				Workspace:         &fakeWorkspaceBackend{},
				AgentBackends:     map[string]AgentBackend{"audit": backend},
				SecurityAuditRoot: t.TempDir(),
				Store:             &fakeSessionStore{sessionID: 73},
				Now:               func() time.Time { return now },
			})
			if err != nil {
				t.Fatal(err)
			}
			execution := &nativeSecurityAuditTestExecution{
				diff:      "diff --git a/internal/auth/handler.go b/internal/auth/handler.go\n@@ -1 +1 @@\n+prod\n",
				workspace: func() string { return backend.request.Workspace },
			}
			execution.recovery.Issue = tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_example", WorkItemID: "wi_example"}}
			req := RunRequest{Execution: execution, Issue: connector.Issue{ID: "wi_example", Identifier: "prj_example#1"}}

			var (
				approved    bool
				auditReview *tracker.SecurityAuditReview
				cleanup     func()
			)
			if tt.landing {
				auditReview, err = r.auditNativeLanding(t.Context(), req, NativeLandingTarget{VersionID: "version", Repository: "https://github.com/example-org/example-project"}, workspace.FileDiffs{BaseSHA: "base", HeadSHA: "head", Files: []workspace.FileDiff{{Path: "internal/auth/handler.go", Patch: execution.diff}}})
				approved = auditReview != nil && auditReview.Verdict == "pass"
			} else {
				approved, _, auditReview, _, cleanup, err = r.evaluateNativeSecurityAudit(t.Context(), t.Context(), req, true)
				if cleanup != nil {
					defer cleanup()
				}
			}
			if err == nil {
				t.Fatal("security audit succeeded on provider refusal, want error")
			}
			if approved || auditReview != nil || execution.audit != nil {
				t.Fatalf("provider refusal resolved or auto-passed audit: approved=%t review=%+v recorded=%+v", approved, auditReview, execution.audit)
			}
			if !errors.Is(err, ErrValidatorInfrastructure) {
				t.Fatalf("err = %v, want ErrValidatorInfrastructure", err)
			}
			var gotRefusal *typedSecurityAuditRefusalError
			if !errors.As(err, &gotRefusal) || gotRefusal.providerCode != tt.providerCode {
				t.Fatalf("typed refusal lost in error chain: %v", err)
			}
			if capacityErr, isCapacity := backendcapacity.As(err); isCapacity {
				t.Fatalf("non-capacity provider refusal triggered capacity outage: %+v", capacityErr)
			}
			decision, ok := FailureDecision(err)
			if !ok || decision.Outcome != "instance" || decision.Reason != "provider account refused turn" {
				t.Fatalf("FailureDecision() = %+v, %v, want instance provider account refused turn", decision, ok)
			}
			failure := nativeTerminalFailure(err, now, false)
			if failure == nil || failure.Stage != "security_audit" || failure.ErrorClass != "provider_refusal" || failure.Provider != "codex" || failure.Operation != "turn/start" || failure.ProviderCode != tt.providerCode || failure.Attribution != "instance" || failure.Error != "Codex provider refused turn: "+tt.providerCode {
				t.Fatalf("nativeTerminalFailure() = %+v", failure)
			}
			if strings.Contains(failure.Error+failure.Summary, "private refusal body") {
				t.Fatalf("private refusal body leaked into terminal failure: %+v", failure)
			}
		})
	}
}
