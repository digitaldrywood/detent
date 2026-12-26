package nativechange

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	executioncontract "github.com/digitaldrywood/detent/internal/hubclient/execution"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestLargeValidatorPublicationUsesLiveFence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		stale bool
	}{
		{name: "archive upload recovers from 503"},
		{name: "prior receipt survives review fence refusal", stale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				descriptor := clientTestPolicy()
				lease := tracker.NativeLease{ID: "lease", WorkItemID: "wi_example", FencingToken: 1, PolicyID: descriptor.ID}
				const changeID, versionID = "change_example", "version_example"
				var guarded context.Context
				var archivePayload, reviewPayload []byte
				var archiveRef attachment.ArchiveReference
				var receipt string
				var diff tracker.AttemptDiffRequest
				var completion tracker.NativeRunEvent
				uploads, posts, reviews, reads, diffs, completions := 0, 0, 0, 0, 0, 0
				client, err := newTestClient(t, Config{URL: "https://hub.example.test", TokenSource: func() string { return "fixture" }, HTTPClient: &http.Client{Transport: executionRoundTrip(func(req *http.Request) (*http.Response, error) {
					response := httptest.NewRecorder()
					switch {
					case strings.HasSuffix(req.URL.Path, "/validate"):
						io.WriteString(response, "{}")
					case strings.HasSuffix(req.URL.Path, "/capabilities"):
						json.NewEncoder(response).Encode(map[string]any{"features": []string{tracker.NativeValidatorReceiptCapability}})
					case req.URL.Query().Get("view") == "validator_receipt":
						reads++
						var cause *runner.CancellationCause
						if !errors.As(context.Cause(guarded), &cause) || cause.Reason != "execution_authority_unavailable" {
							t.Error("receipt read started before typed fence cancellation")
						}
						json.NewEncoder(response).Encode(map[string]string{"request_sha256": receipt})
					case req.URL.Query().Get("view") == "bounded":
						sections := map[string]operatortool.ChangeReadPage{}
						for _, name := range []string{"versions", "reviews", "checks", "discussion"} {
							sections[name] = operatortool.ChangeReadPage{Complete: true}
						}
						json.NewEncoder(response).Encode(operatortool.ChangeResult{
							OrganizationID: "org_example", ProjectID: "prj_example", WorkItemID: string(lease.WorkItemID),
							Detail: &tracker.ChangeDetail{
								Change:  tracker.ChangeRequest{ID: changeID, CurrentVersion: versionID, ProjectID: "prj_example", WorkItemID: lease.WorkItemID},
								Summary: tracker.ChangeSummary{Status: "reviewed"},
							},
							Read: &operatortool.ChangeRead{VersionID: versionID, Sections: sections},
						})
					case strings.HasSuffix(req.URL.Path, "/archives"):
						uploads++
						raw, err := io.ReadAll(req.Body)
						if err != nil {
							return nil, err
						}
						if req.Header.Get(attachment.ArchiveLeaseHeader) != string(lease.ID) || req.Header.Get(attachment.ArchiveFenceHeader) != "1" {
							t.Fatal("archive upload omitted the original fence")
						}
						if archivePayload != nil && !bytes.Equal(archivePayload, raw) {
							t.Fatal("archive upload replay changed the payload")
						}
						archivePayload = raw
						if !tc.stale && uploads == 1 {
							response.WriteHeader(http.StatusServiceUnavailable)
							io.WriteString(response, `{"code":"unavailable"}`)
							break
						}
						var archive changerequest.ValidatorArchive
						if err := json.Unmarshal(raw, &archive); err != nil {
							return nil, err
						}
						command, err := json.Marshal(archive.Review)
						if err != nil {
							return nil, err
						}
						digest := sha256.Sum256(command)
						receipt = hex.EncodeToString(digest[:])
						archiveRef, _, err = attachment.PrepareArchive("org_example", 1, bytes.NewReader(raw))
						if err != nil {
							return nil, err
						}
						json.NewEncoder(response).Encode(archiveRef)
					case strings.HasSuffix(req.URL.Path, "/reviews"):
						posts++
						raw, err := io.ReadAll(req.Body)
						if err != nil {
							return nil, err
						}
						var submission changerequest.ReviewSubmission
						if json.Unmarshal(raw, &submission) != nil || submission.LeaseID != lease.ID || submission.FencingToken != lease.FencingToken ||
							submission.ValidatorArchive == nil || submission.ValidatorArchive.SHA256 != archiveRef.SHA256 {
							t.Fatal("review did not carry the reserved archive and original fence")
						}
						if tc.stale && posts == 2 {
							if !bytes.Equal(raw, reviewPayload) {
								t.Fatal("review replay changed the original command")
							}
							response.WriteHeader(http.StatusConflict)
							io.WriteString(response, `{"code":"stale_fencing_token"}`)
							break
						}
						reviews++
						reviewPayload = raw
						if tc.stale {
							return nil, io.ErrUnexpectedEOF
						}
						io.WriteString(response, `{"review_id":"review_example","version_id":"version_example"}`)
					case strings.HasSuffix(req.URL.Path, "/diff"):
						diffs++
						if err := json.NewDecoder(req.Body).Decode(&diff); err != nil {
							return nil, err
						}
						io.WriteString(response, "{}")
					case strings.HasSuffix(req.URL.Path, "/events"):
						completions++
						if err := json.NewDecoder(req.Body).Decode(&completion); err != nil {
							return nil, err
						}
						response.WriteHeader(http.StatusNoContent)
					case strings.HasSuffix(req.URL.Path, "/release"):
						response.WriteHeader(http.StatusNoContent)
					default:
						t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
					}
					return response.Result(), nil
				})}})
				if err != nil {
					t.Fatal(err)
				}
				native, err := client.Native("org_example", "prj_example")
				if err != nil {
					t.Fatal(err)
				}
				scheduler, err := newTestScheduler(client, SchedulerConfig{Now: time.Now, LeaseTTL: time.Minute, HeartbeatInterval: time.Second, Machine: Machine{ID: "machine", Hostname: "host", Version: "test", Capacity: 1}})
				if err != nil {
					t.Fatal(err)
				}
				source := fixtureConnector(native)
				execution := NewExecution(scheduler, executioncontract.ExecutionClaim{Source: source, Lease: lease}).(*nativeExecution)
				fixtureInstallClaim(t, scheduler, nativeClaim{source: source, lease: lease, deadline: time.Now().Add(time.Minute), execution: execution}, descriptor, "project")
				execution.data.Identity = &tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "example"}
				head := nativeChangeFixtureHead("c")
				execution.SetDiffSource(nativeChangeDiff(head, "README.md"))
				execution.change = &runner.NativeChange{ChangeID: changeID, VersionID: versionID, Changed: true, HeadSHA: head, BaseSHA: nativeChangeFixtureHead("a")}
				execution.settled = true
				var stop func()
				guarded, stop, err = execution.Guard(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer stop()
				result := gate.ValidatorResult{VersionID: versionID, SessionID: 41, Verdict: "pass", Commands: []gate.CommandResult{{Command: "make test", Output: strings.Repeat("x", 1300<<10)}}}
				if err := execution.RecordValidator(guarded, result); err != nil {
					t.Fatal(err)
				}
				if execution.change.Validator == nil || execution.change.Validator.SessionID != result.SessionID {
					t.Fatal("committed validator result was not recorded")
				}
				if tc.stale {
					for _, ctx := range []context.Context{context.WithoutCancel(guarded), t.Context()} {
						if err := execution.Finish(ctx, "succeeded"); !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
							t.Errorf("finish after review fence refusal = %v", err)
						}
					}
					if uploads != 1 || posts != 2 || reviews != 1 || reads != 1 || diffs != 0 || completions != 0 {
						t.Fatalf("after refusal: uploads=%d posts=%d reviews=%d receipt reads=%d diffs=%d completions=%d", uploads, posts, reviews, reads, diffs, completions)
					}
					return
				}
				if err := execution.Finish(guarded, "succeeded"); err != nil {
					t.Fatal(err)
				}
				if uploads != 2 || posts != 1 || reviews != 1 || reads != 0 || diffs != 1 || completions != 1 ||
					completion.Data.Outcome != "succeeded" || diff.Generation.Seq != completion.Data.Sequence {
					t.Fatalf("publication did not recover: uploads=%d posts=%d reviews=%d receipt reads=%d diffs=%d completions=%d outcome=%q",
						uploads, posts, reviews, reads, diffs, completions, completion.Data.Outcome)
				}
			})
		})
	}
}

func TestNativePrepareReviewAcrossAttempts(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"audit publication failed", "succeeded"} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			h := newNativeChangeHub(t, true)
			previousPolicy := h.descriptor.ID
			h.descriptor.Gates.AutomatedReview = gate.AutomatedReviewRequired
			h.descriptor.Gates.SecurityAudit = true
			h.descriptor = h.descriptor.WithID()
			if _, err := h.admin.ApproveProjectPolicy(t.Context(), policy.Change{ExpectedID: previousPolicy, Policy: h.descriptor}); err != nil {
				t.Fatal(err)
			}
			issue := h.createInProgress(t, "Review preserved source")
			item := tracker.NativeWorkItemID(issue.ID)
			head := nativeChangeFixtureHead("c")
			start := func() *nativeExecution {
				t.Helper()
				h.claim(t, issue.ID)
				e := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
				e.SetRepository(nativeChangeRepository)
				e.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
					return nativeChangeSourceFixture(ctx, t, base, head), nil
				})
				e.SetDiffSource(nativeChangeDiff(head, "README.md"))
				if err := e.Start(t.Context(), tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
					t.Fatal(err)
				}
				if err := e.Checkpoint(t.Context(), tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: head, ExternalEffect: "none", EffectState: "none"}); err != nil {
					t.Fatal(err)
				}
				if err := e.PrepareFinish(t.Context(), "succeeded", "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", nil); err != nil {
					t.Fatal(err)
				}
				return e
			}
			first := start()
			change := first.NativeChange()
			original, err := h.admin.Change(t.Context(), item, change.ChangeID)
			if err != nil || len(original.Versions) != 1 {
				t.Fatalf("first publication: %+v, %v", original, err)
			}
			finish := "succeeded"
			if outcome == "audit publication failed" {
				audit := tracker.SecurityAuditReview{VersionID: change.VersionID, Verdict: "pass", Run: securityaudit.Run{BaseSHA: change.BaseSHA, HeadSHA: change.HeadSHA}}
				if err := first.RecordSecurityAudit(t.Context(), audit); err == nil {
					t.Fatal("audit without execution evidence was accepted")
				}
				finish = "failed"
			}
			if err := first.Finish(t.Context(), finish); err != nil {
				t.Fatal(err)
			}
			if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
				t.Fatal(err)
			}
			current, err := h.admin.Issue(t.Context(), item)
			if err != nil {
				t.Fatal(err)
			}
			if current.State != "In Progress" || finish == "succeeded" {
				target := "In Progress"
				if current.State == "Done" || current.State == "In Progress" {
					target = "Todo"
				}
				if _, err := h.admin.Transition(t.Context(), item, tracker.Transition{Mutation: nativeMutationKey(), ExpectedRevision: current.Revision, State: target, Reason: "user_requested"}); err != nil {
					t.Fatal(err)
				}
				confirmIssueContract(t, h.admin, issue.ID)
			}
			second := start()
			if second.data.AttemptID == first.data.AttemptID {
				t.Fatal("second execution reused the first attempt identity")
			}
			change = second.NativeChange()
			ref := tracker.NativeChangeReference{ChangeID: change.ChangeID, VersionID: change.VersionID, HeadSHA: change.HeadSHA}
			if err := second.PrepareReview(t.Context(), ref); err != nil {
				t.Fatalf("prepare second attempt review: %v", err)
			}
			review, err := second.ReviewVersion(t.Context())
			if err != nil || review.Version == nil || review.Version.ID != ref.VersionID || review.Version.BaseSHA != original.Versions[0].BaseSHA || review.Version.HeadSHA != head || review.Version.PolicyID != h.descriptor.ID || review.Version.Policy.ID != h.descriptor.ID || review.Version.AttemptID != first.data.AttemptID || review.Version.RunID != first.data.RunID {
				t.Fatalf("review lost source or recorded owner binding: %+v, %v", review.Version, err)
			}
			latest, err := h.admin.Change(t.Context(), item, ref.ChangeID)
			if err != nil || !reflect.DeepEqual(original.Versions, latest.Versions) {
				t.Fatalf("prior version provenance changed: %+v, %v", latest.Versions, err)
			}
			for _, test := range []struct {
				name            string
				code            string
				previousVersion string
				wantReady       bool
				mutate          func(*tracker.ChangeDetail)
				prepare         func(*nativeExecution)
			}{
				{name: "missing change", code: "change_missing", prepare: func(e *nativeExecution) { e.change = nil }},
				{name: "landing", code: "change_landed", prepare: func(e *nativeExecution) { e.change.Landing = &runner.NativeLanding{} }},
				{name: "change id", code: "change_id_mismatch", prepare: func(e *nativeExecution) { e.change.ChangeID = "private id" }},
				{name: "version id", code: "version_id_mismatch", prepare: func(e *nativeExecution) { e.change.VersionID = "private version" }},
				{name: "published head", code: "head_mismatch", prepare: func(e *nativeExecution) { e.change.HeadSHA = "private head" }},
				{name: "missing disposition", code: "disposition_missing", prepare: func(e *nativeExecution) { e.preparedDisposition = nil }},
				{name: "incomplete disposition", code: "disposition_incomplete", prepare: func(e *nativeExecution) { e.preparedDisposition.Status = "private status" }},
				{name: "blockers", code: "disposition_blockers", prepare: func(e *nativeExecution) { e.preparedDisposition.Blockers = true }},
				{name: "human action", code: "disposition_human_action", prepare: func(e *nativeExecution) { e.preparedDisposition.HumanAction = true }},
				{name: "reason without blockers", wantReady: true, prepare: func(e *nativeExecution) { e.preparedDisposition.ReasonCode = "private reason" }},
				{name: "no change", code: "no_change_source_mismatch", prepare: func(e *nativeExecution) { e.change.NoChange = &tracker.NativeNoChangeCompletion{} }},
				{name: "changed current version", code: "version_not_current", previousVersion: "version_previous"},
				{name: "landed current version", code: "version_not_current", mutate: func(d *tracker.ChangeDetail) { d.Change.Landed = &tracker.ChangeLanding{VersionID: ref.VersionID} }},
				{name: "unavailable version", code: "version_missing", mutate: func(d *tracker.ChangeDetail) { d.Versions = nil }},
				{name: "head", code: "source_owner_mismatch", mutate: func(d *tracker.ChangeDetail) { d.Versions[0].HeadSHA = nativeChangeFixtureHead("d") }},
				{name: "base", code: "source_owner_mismatch", mutate: func(d *tracker.ChangeDetail) { d.Versions[0].BaseSHA = nativeChangeFixtureHead("b") }},
				{name: "policy", code: "source_owner_mismatch", mutate: func(d *tracker.ChangeDetail) { d.Versions[0].PolicyID = "policy_other" }},
				{name: "frozen policy", code: "source_owner_mismatch", mutate: func(d *tracker.ChangeDetail) { d.Versions[0].Policy.ID = "policy_other" }},
				{name: "item", code: "", mutate: func(d *tracker.ChangeDetail) { d.Change.WorkItemID = "wi_other" }},
				{name: "project", code: "", mutate: func(d *tracker.ChangeDetail) { d.Change.ProjectID = "prj_other" }},
				{name: "attempt", code: "source_owner_mismatch", mutate: func(d *tracker.ChangeDetail) { d.Versions[0].AttemptID = "attempt_other" }},
				{name: "run", code: "source_owner_mismatch", mutate: func(d *tracker.ChangeDetail) { d.Versions[0].RunID = "run_other" }},
				{name: "unrecovered source", code: "source_owner_mismatch", prepare: func(e *nativeExecution) { e.recoveredSource = nil }},
				{name: "source owner absent from attempt history", wantReady: true, prepare: func(e *nativeExecution) { e.claim.recovery.Attempts = nil }},
				{name: "same run includes another attempt", wantReady: true, prepare: func(e *nativeExecution) {
					e.claim.recovery.Attempts = []tracker.NativeAttempt{{NativeRunData: tracker.NativeRunData{RunID: original.Versions[0].RunID, AttemptID: "another_attempt"}}}
				}},
			} {
				t.Run(test.name, func(t *testing.T) {
					savedChange, savedDisposition := second.change, second.preparedDisposition
					change, disposition := *savedChange, *savedDisposition
					second.change, second.preparedDisposition = &change, &disposition
					t.Cleanup(func() { second.change, second.preparedDisposition = savedChange, savedDisposition })
					source, recovery := second.recoveredSource, second.claim.recovery
					t.Cleanup(func() { second.recoveredSource, second.claim.recovery = source, recovery })
					if test.prepare != nil {
						test.prepare(second)
					}
					transport := fixtureClient(h.native.Transport()).requests.Load()
					fixtureClient(h.native.Transport()).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
						response, err := transport.RoundTrip(request)
						if err != nil || request.Method != http.MethodGet || !strings.HasSuffix(request.URL.Path, "/"+ref.ChangeID) {
							return response, err
						}
						var page operatortool.ChangeResult
						if err := json.NewDecoder(response.Body).Decode(&page); err != nil {
							response.Body.Close()
							return nil, err
						}
						response.Body.Close()
						if test.mutate != nil && page.Detail != nil && len(page.Detail.Versions) != 0 {
							test.mutate(page.Detail)
						}
						body, err := json.Marshal(page)
						if err != nil {
							return nil, err
						}
						response.Body = io.NopCloser(strings.NewReader(string(body)))
						return response, nil
					}))
					t.Cleanup(func() { fixtureClient(h.native.Transport()).requests.Store(transport) })
					expected := ref
					if test.previousVersion != "" {
						expected.VersionID = test.previousVersion
						second.change.VersionID = test.previousVersion
					}
					err := second.PrepareReview(t.Context(), expected)
					if test.wantReady {
						if err != nil {
							t.Fatalf("valid version could not be reviewed: %v", err)
						}
						return
					}
					if test.code == "" {
						var readErr *runner.NativeImplementationReviewError
						if !errors.As(err, &readErr) || !errors.Is(err, ErrUnavailable) {
							t.Fatalf("invalid Hub response = %v, want unavailable review", err)
						}
						return
					}
					var check reviewRefusal
					if !errors.Is(err, runner.ErrNativeRecoveryRequired) || !errors.As(err, &check) || string(check) != test.code || err.Error() != runner.ErrNativeRecoveryRequired.Error()+": "+test.code {
						t.Fatalf("review refusal = %v, want recovery with fixed check %q", err, test.code)
					}
				})
			}
		})
	}
}

func TestRecordValidatorRecoversCommittedLegacyReview(t *testing.T) {
	t.Parallel()
	h := newNativeChangeHub(t, true)
	previousPolicy := h.descriptor.ID
	h.descriptor.Gates.Validator = true
	h.descriptor = h.descriptor.WithID()
	if _, err := h.admin.ApproveProjectPolicy(t.Context(), policy.Change{ExpectedID: previousPolicy, Policy: h.descriptor}); err != nil {
		t.Fatal(err)
	}
	issue := h.createInProgress(t, "Recover committed validator review")
	item := tracker.NativeWorkItemID(issue.ID)
	h.claim(t, issue.ID)
	execution := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
	head := nativeChangeFixtureHead("c")
	execution.SetRepository(nativeChangeRepository)
	execution.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
		return nativeChangeSourceFixture(ctx, t, base, head), nil
	})
	execution.SetDiffSource(nativeChangeDiff(head, "README.md"))
	if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "example"}); err != nil {
		t.Fatal(err)
	}
	sessions := api.NewRunnerSessions(h.native)
	ctx := sessions.BindExecution(t.Context(), execution)
	finishSession := func(role string) int64 {
		t.Helper()
		now := h.clock()
		id, err := sessions.StartSession(ctx, store.SessionStart{IssueID: issue.ID, StartedAt: now, AgentRole: role, Model: "example"})
		if err != nil {
			t.Fatal(err)
		}
		if err := sessions.FinishSession(ctx, id, store.SessionFinish{CompletedAt: now, FinalState: "completed"}); err != nil {
			t.Fatal(err)
		}
		if _, err := sessions.RecordUsageEvent(ctx, store.UsageEvent{IssueID: issue.ID, SessionID: id, StartedAt: now, FinishedAt: now, Outcome: "completed"}); err != nil {
			t.Fatal(err)
		}
		if _, err := sessions.RecordWorkflowPhaseEvent(ctx, store.WorkflowPhaseEvent{IssueID: issue.ID, SessionID: id, StartedAt: now, FinishedAt: now, PhaseType: store.WorkflowPhaseTypeAgentSession, PhaseName: "agent_active", Status: "completed"}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	if err := execution.ObserveRuntime(ctx, tracker.NativeRuntimeObservation{Phase: "implementation", Activity: &workflowmetrics.ActivityProfile{Schema: 1, SessionID: finishSession(runner.RoleCode)}}); err != nil {
		t.Fatal(err)
	}
	if err := execution.Checkpoint(ctx, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: head, ExternalEffect: "none", EffectState: "none"}); err != nil {
		t.Fatal(err)
	}
	if err := execution.PrepareFinish(ctx, "succeeded", "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", nil); err != nil {
		t.Fatal(err)
	}
	change := execution.NativeChange()
	input, err := execution.ValidatorVersion(ctx)
	if err != nil || input.Version == nil {
		t.Fatalf("validator input: %v", err)
	}
	version := input.Version
	result := gate.ValidatorResult{
		VersionID: version.ID, SessionID: finishSession("validator"), Submitted: true, Verdict: "pass", Score: 1,
		Repository: version.Repository, BaseSHA: version.BaseSHA, HeadSHA: version.HeadSHA, DiffDigest: version.Source.DiffSHA256,
		CriteriaEvidence: []gate.CriterionEvidence{{Criterion: "Complete the requested work.", Kind: "test", Reference: "go test ./...", Behavior: "The test checks the completed work"}},
	}
	command := tracker.ReviewChange{
		Mutation:          tracker.Mutation{IdempotencyKey: fmt.Sprintf("%s:validator:%d", execution.data.AttemptID, result.SessionID), LeaseID: execution.claim.lease.ID, FencingToken: execution.claim.lease.FencingToken},
		ExpectedVersionID: version.ID, Decision: "approved", Validator: &result,
	}
	raw, err := json.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	result.CriteriaEvidence[0].Behavior += strings.Repeat("x", maxResponseBytes-len(raw))
	for i := range 201 {
		if _, err := h.admin.DiscussChange(t.Context(), item, change.ChangeID, tracker.DiscussChange{Mutation: nativeMutationKey(), Body: fmt.Sprintf("Retained discussion %d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.admin.Change(t.Context(), item, change.ChangeID); err == nil {
		t.Fatal("legacy detail read accepted more than 200 records")
	} else {
		var refusal *APIError
		if !errors.As(err, &refusal) || refusal.Code != "change_detail_too_large" {
			t.Fatal(err)
		}
	}
	cfg := fixtureClient(h.native.Transport()).config
	transport := cfg.HTTPClient.Transport
	posts := 0
	cfg.HTTPClient = &http.Client{Transport: executionRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("view") == "validator_receipt" {
			r = r.Clone(r.Context())
			r.URL.RawQuery = ""
		}
		response, err := transport.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			response.Body.Close()
			response.Body = io.NopCloser(strings.NewReader(`{"version":"0.190.2","features":["native_runtime_evidence"]}`))
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reviews") && response.StatusCode == http.StatusOK {
			posts++
			ack, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil {
				return nil, err
			}
			t.Logf("committed inline review request=%d bytes acknowledgement=%d bytes", r.ContentLength, len(ack))
			if len(ack) <= maxResponseBytes {
				t.Errorf("committed review acknowledgement has %d bytes", len(ack))
			}
			response.Body = io.NopCloser(bytes.NewReader(ack))
		}
		return response, nil
	})}
	client, err := newTestClient(t, cfg)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := client.Native(h.organization, h.project)
	if err != nil {
		t.Fatal(err)
	}
	execution.claim.source = fixtureConnector(legacy)
	if err := execution.RecordValidator(ctx, result); err != nil {
		t.Fatal(err)
	}
	if posts != 1 || execution.stepReviews == nil || len(execution.stepReviews.Reviews) != 1 {
		t.Fatal("runner did not recover the single committed review")
	}
	review := execution.stepReviews.Reviews[0]
	if review.Validator == nil || review.Validator.SessionID != result.SessionID || review.SessionMachineID != execution.claim.lease.MachineID || !reflect.DeepEqual(review.Validator.CriteriaEvidence, result.CriteriaEvidence) {
		t.Fatal("recovered validator review differs from the committed evidence")
	}
}

func TestRecordedValidatorRequiresExactPublication(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		change  func(*tracker.ChangeDetail, *gate.ValidatorResult)
		matches bool
	}{
		{name: "matching publication", matches: true},
		{name: "empty stored attribution", matches: true, change: func(d *tracker.ChangeDetail, _ *gate.ValidatorResult) { d.Reviews[0].Validator.Attribution = "" }},
		{name: "current version changed", change: func(d *tracker.ChangeDetail, _ *gate.ValidatorResult) { d.Change.CurrentVersion = "version_new" }},
		{name: "different machine", change: func(d *tracker.ChangeDetail, _ *gate.ValidatorResult) {
			d.Reviews[0].SessionMachineID = "machine_other"
		}},
		{name: "human comment", change: func(d *tracker.ChangeDetail, _ *gate.ValidatorResult) { d.Reviews[0].Actor.Kind = "human" }},
		{name: "different decision", change: func(d *tracker.ChangeDetail, _ *gate.ValidatorResult) { d.Reviews[0].Decision = "changes_requested" }},
		{name: "different body", change: func(d *tracker.ChangeDetail, _ *gate.ValidatorResult) { d.Reviews[0].Body = "Other publication" }},
		{name: "different session", change: func(_ *tracker.ChangeDetail, r *gate.ValidatorResult) { r.SessionID++ }},
		{name: "different attribution", change: func(_ *tracker.ChangeDetail, r *gate.ValidatorResult) { r.Attribution = "independent" }},
		{name: "different source", change: func(_ *tracker.ChangeDetail, r *gate.ValidatorResult) { r.HeadSHA = strings.Repeat("d", 40) }},
		{name: "different evidence", change: func(_ *tracker.ChangeDetail, r *gate.ValidatorResult) {
			r.Commands = []gate.CommandResult{{Command: "other check"}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := gate.ValidatorResult{VersionID: "version_current", SessionID: 42, Submitted: true, Verdict: "pass", HeadSHA: strings.Repeat("c", 40)}
			stored := result
			gate.NormalizeAttribution(&stored)
			detail := tracker.ChangeDetail{
				Change:  tracker.ChangeRequest{CurrentVersion: result.VersionID},
				Reviews: []tracker.ChangeReview{{ID: "review_current", VersionID: result.VersionID, SessionMachineID: "machine_current", Actor: tracker.Actor{Kind: "runner"}, Decision: "approved", Body: "Validated", Validator: &stored}},
			}
			if test.change != nil {
				test.change(&detail, &stored)
			}
			if got := recordedValidatorMatches(detail, result, "approved", "Validated", "machine_current"); got != test.matches {
				t.Fatalf("publication matched = %t, want %t", got, test.matches)
			}
		})
	}
}

func TestSourceReviewNoChangeRefusalReturnsRework(t *testing.T) {
	t.Parallel()
	base := strings.Repeat("a", 40)
	moved := strings.Repeat("b", 40)
	cases := []struct {
		name           string
		result         workspace.LandResult
		err            error
		wantInfraErr   bool
		wantCode       string
		wantErrorMatch string
	}{
		{
			name:           "head_moved returns rework with version code and clears reviews",
			err:            &workspace.LandRefusal{Kind: workspace.LandRefusalHeadMoved, Reason: "the final checkpoint differs from the integration base"},
			wantCode:       workspace.LandRefusalHeadMoved,
			wantErrorMatch: "the final checkpoint differs from the integration base",
		},
		{
			name:           "base_moved returns rework with version code and clears reviews",
			err:            &workspace.LandRefusal{Kind: workspace.LandRefusalBaseMoved, Reason: "integration base moved"},
			wantCode:       workspace.LandRefusalBaseMoved,
			wantErrorMatch: "integration base moved",
		},
		{
			name:           "mismatched verified base returns rework instead of infra error",
			result:         workspace.LandResult{BaseBefore: moved, BaseRef: "main"},
			wantCode:       workspace.LandRefusalBaseMoved,
			wantErrorMatch: "differs from the reviewed base",
		},
		{
			name:         "transient git error stays validator infrastructure failure",
			err:          errors.New("git fetch failed"),
			wantInfraErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			descriptor := clientTestPolicy()
			lease := tracker.NativeLease{ID: "lease", WorkItemID: "wi_example", FencingToken: 1, PolicyID: descriptor.ID}
			client, err := newTestClient(t, Config{URL: "https://hub.example.test", TokenSource: func() string { return "fixture" }, HTTPClient: &http.Client{Transport: executionRoundTrip(func(req *http.Request) (*http.Response, error) {
				response := httptest.NewRecorder()
				io.WriteString(response, "{}")
				return response.Result(), nil
			})}})
			if err != nil {
				t.Fatal(err)
			}
			native, err := client.Native("org_example", "prj_example")
			if err != nil {
				t.Fatal(err)
			}
			scheduler, err := newTestScheduler(client, SchedulerConfig{Now: time.Now, LeaseTTL: time.Minute, HeartbeatInterval: time.Second, Machine: Machine{ID: "machine", Hostname: "host", Version: "test", Capacity: 1}})
			if err != nil {
				t.Fatal(err)
			}
			source := fixtureConnector(native)
			execution := NewExecution(scheduler, executioncontract.ExecutionClaim{Source: source, Lease: lease}).(*nativeExecution)
			fixtureInstallClaim(t, scheduler, nativeClaim{source: source, lease: lease, deadline: time.Now().Add(time.Minute), execution: execution}, descriptor, "project")
			execution.change = &runner.NativeChange{
				NoChange: &tracker.NativeNoChangeCompletion{
					VerifiedSHA: base,
					ReportedSHA: base,
					PolicyID:    descriptor.ID,
				},
				ImplementationReview: &gate.ValidatorResult{Verdict: gate.ValidatorVerdictPass},
				Validator:            &gate.ValidatorResult{Verdict: gate.ValidatorVerdictPass},
				SecurityAudit:        &tracker.SecurityAuditReview{Verdict: "pass"},
			}
			execution.integrationSource = func(context.Context, tracker.ChangeVersion, string) (workspace.LandResult, error) {
				return tc.result, tc.err
			}

			got, err := execution.SourceReview(t.Context())
			if tc.wantInfraErr {
				if !errors.Is(err, runner.ErrValidatorInfrastructure) {
					t.Fatalf("SourceReview() error = %v, want ErrValidatorInfrastructure", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("SourceReview() error = %v, want nil", err)
			}
			if got.VersionCode != tc.wantCode || !strings.Contains(got.VersionError, tc.wantErrorMatch) {
				t.Fatalf("SourceReview() = {VersionCode:%q VersionError:%q}, want code=%q error containing %q", got.VersionCode, got.VersionError, tc.wantCode, tc.wantErrorMatch)
			}
			if got.ImplementationReview != nil || got.Validator != nil || got.SecurityAudit != nil {
				t.Fatalf("SourceReview() did not clear stale reviews: %+v", got)
			}
			execution.integrationSource = func(context.Context, tracker.ChangeVersion, string) (workspace.LandResult, error) {
				return workspace.LandResult{}, io.EOF
			}
			second, err := execution.SourceReview(t.Context())
			if err != nil {
				t.Fatalf("second SourceReview() after worker peer close error = %v, want nil", err)
			}
			if second.VersionCode != tc.wantCode || !strings.Contains(second.VersionError, tc.wantErrorMatch) {
				t.Fatalf("second SourceReview() = {VersionCode:%q VersionError:%q}, want code=%q error containing %q", second.VersionCode, second.VersionError, tc.wantCode, tc.wantErrorMatch)
			}
			if second.ImplementationReview != nil || second.Validator != nil || second.SecurityAudit != nil {
				t.Fatalf("second SourceReview() retained stale reviews: %+v", second)
			}
		})
	}
}

func TestLargeImplementationReviewPublication(t *testing.T) {
	t.Parallel()
	const maxAPIRequestBodyBytes = 1 << 20
	const maxReviewBodyBytes = 64 << 10
	for _, tc := range []struct {
		name        string
		result      func(versionID, head, base string) gate.ValidatorResult
		wantArchive bool
		wantBounded bool
	}{
		{
			name: "oversized command output uses archive without 413",
			result: func(versionID, head, base string) gate.ValidatorResult {
				return gate.ValidatorResult{
					VersionID: versionID,
					HeadSHA:   head,
					BaseSHA:   base,
					SessionID: 41,
					Verdict:   gate.ValidatorVerdictRework,
					Summary:   "Found issues across 45 changed files.",
					Findings: []gate.Finding{
						{Severity: "p1", Path: "pkg/handler.go", Body: "nil pointer dereference on empty input"},
					},
					Commands: []gate.CommandResult{
						{Command: "go test ./...", HeadSHA: head, TreeSHA: "tree_example", ExitCode: 1, Output: strings.Repeat("x", 1300<<10)},
					},
				}
			},
			wantArchive: true,
		},
		{
			name: "oversized summary and findings bounds review body while preserving structured findings",
			result: func(versionID, head, base string) gate.ValidatorResult {
				findings := make([]gate.Finding, 0, 20)
				for i := range 20 {
					findings = append(findings, gate.Finding{
						Severity: "p2",
						Path:     fmt.Sprintf("pkg/file_%02d.go", i),
						Body:     strings.Repeat("detailed review finding ", 200),
					})
				}
				return gate.ValidatorResult{
					VersionID: versionID,
					HeadSHA:   head,
					BaseSHA:   base,
					SessionID: 42,
					Verdict:   gate.ValidatorVerdictRework,
					Summary:   "Review of 45 files with extensive findings.",
					Findings:  findings,
				}
			},
			wantBounded: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			descriptor := clientTestPolicy()
			lease := tracker.NativeLease{ID: "lease", WorkItemID: "wi_example", FencingToken: 1, PolicyID: descriptor.ID}
			const changeID, versionID = "change_example", "version_example"
			head, base := nativeChangeFixtureHead("c"), nativeChangeFixtureHead("a")
			var uploads, posts int
			var published tracker.ReviewChange
			client, err := newTestClient(t, Config{URL: "https://hub.example.test", TokenSource: func() string { return "fixture" }, HTTPClient: &http.Client{Transport: executionRoundTrip(func(req *http.Request) (*http.Response, error) {
				response := httptest.NewRecorder()
				switch {
				case strings.HasSuffix(req.URL.Path, "/validate"):
					io.WriteString(response, "{}")
				case req.URL.Query().Get("view") == "bounded":
					sections := map[string]operatortool.ChangeReadPage{}
					for _, name := range []string{"versions", "reviews", "checks", "discussion"} {
						sections[name] = operatortool.ChangeReadPage{Complete: true}
					}
					json.NewEncoder(response).Encode(operatortool.ChangeResult{
						OrganizationID: "org_example", ProjectID: "prj_example", WorkItemID: string(lease.WorkItemID),
						Detail: &tracker.ChangeDetail{
							Change:  tracker.ChangeRequest{ID: changeID, CurrentVersion: versionID, ProjectID: "prj_example", WorkItemID: lease.WorkItemID},
							Summary: tracker.ChangeSummary{Status: "needs_evidence"},
						},
						Read: &operatortool.ChangeRead{VersionID: versionID, Sections: sections},
					})
				case strings.HasSuffix(req.URL.Path, "/archives"):
					uploads++
					raw, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					var archive changerequest.ValidatorArchive
					if err := json.Unmarshal(raw, &archive); err != nil {
						return nil, err
					}
					published = archive.Review
					archiveRef, _, err := attachment.PrepareArchive("org_example", 1, bytes.NewReader(raw))
					if err != nil {
						return nil, err
					}
					json.NewEncoder(response).Encode(archiveRef)
				case strings.HasSuffix(req.URL.Path, "/reviews"):
					posts++
					raw, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					if len(raw) > maxAPIRequestBodyBytes {
						response.WriteHeader(http.StatusRequestEntityTooLarge)
						io.WriteString(response, `{"code":"payload_too_large","message":"Request body is too large"}`)
						break
					}
					var submission changerequest.ReviewSubmission
					if err := json.Unmarshal(raw, &submission); err != nil {
						return nil, err
					}
					if submission.ValidatorArchive == nil {
						published = submission.ReviewChange
					}
					if len(published.Body) > maxReviewBodyBytes {
						response.WriteHeader(http.StatusUnprocessableEntity)
						io.WriteString(response, `{"code":"invalid_request","message":"An idempotency key of at most 128 bytes and a review body up to 64 KiB are required"}`)
						break
					}
					io.WriteString(response, `{"review_id":"review_example","version_id":"version_example"}`)
				default:
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
				}
				return response.Result(), nil
			})}})
			if err != nil {
				t.Fatal(err)
			}
			native, err := client.Native("org_example", "prj_example")
			if err != nil {
				t.Fatal(err)
			}
			scheduler, err := newTestScheduler(client, SchedulerConfig{Now: time.Now, LeaseTTL: time.Minute, HeartbeatInterval: time.Second, Machine: Machine{ID: "machine", Hostname: "host", Version: "test", Capacity: 1}})
			if err != nil {
				t.Fatal(err)
			}
			source := fixtureConnector(native)
			execution := NewExecution(scheduler, executioncontract.ExecutionClaim{Source: source, Lease: lease}).(*nativeExecution)
			fixtureInstallClaim(t, scheduler, nativeClaim{source: source, lease: lease, deadline: time.Now().Add(time.Minute), execution: execution}, descriptor, "project")
			execution.SetDiffSource(nativeChangeDiff(head, "README.md"))
			execution.lastDiff = &tracker.AttemptDiffRequest{BaseSHA: base, HeadSHA: head}
			execution.change = &runner.NativeChange{ChangeID: changeID, VersionID: versionID, Changed: true, HeadSHA: head, BaseSHA: base}
			guarded, stop, err := execution.Guard(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer stop()

			want := tc.result(versionID, head, base)
			if err := execution.RecordReview(guarded, want); err != nil {
				t.Fatalf("RecordReview() error = %v", err)
			}
			wantUploads := 0
			if tc.wantArchive {
				wantUploads = 1
			}
			if uploads != wantUploads || posts != 1 {
				t.Fatalf("uploads=%d posts=%d, want %d/1", uploads, posts, wantUploads)
			}
			if len(published.Body) > maxReviewBodyBytes {
				t.Fatalf("published body length = %d, want <= %d", len(published.Body), maxReviewBodyBytes)
			}
			if tc.wantBounded && !strings.Contains(published.Body, "structured implementation review result") {
				t.Fatalf("bounded body = %q, want structured fallback note", published.Body)
			}
			if published.Decision != "changes_requested" || published.ImplementationReview == nil ||
				published.ImplementationReview.Verdict != want.Verdict ||
				!reflect.DeepEqual(published.ImplementationReview.Findings, want.Findings) {
				t.Fatalf("published implementation review lost verdict or findings: %+v", published.ImplementationReview)
			}
		})
	}
}

func TestPrepareSourceIterationUnpublishedVersionError(t *testing.T) {
	t.Parallel()
	head := strings.Repeat("a", 40)
	otherHead := strings.Repeat("b", 40)
	changeID := "change_" + strings.Repeat("1", 32)
	complete := &tracker.NativeDisposition{Status: "complete"}

	cases := []struct {
		name        string
		change      *runner.NativeChange
		disposition *tracker.NativeDisposition
		expected    tracker.NativeChangeReference
		wantErr     string
	}{
		{
			name:        "postDiff refusal without change identity resets for repair",
			change:      &runner.NativeChange{VersionError: `checkpoint could not be safely published: excluded source path ".env"`, VersionCode: "invalid_request"},
			disposition: complete,
			expected:    tracker.NativeChangeReference{},
		},
		{
			name:        "publish refusal with change id and empty version resets for repair",
			change:      &runner.NativeChange{ChangeID: changeID, HeadSHA: head, VersionError: "source version refused", VersionCode: "invalid_request"},
			disposition: complete,
			expected:    tracker.NativeChangeReference{ChangeID: changeID, HeadSHA: head},
		},
		{
			name:        "mismatched change id is refused",
			change:      &runner.NativeChange{ChangeID: changeID, HeadSHA: head, VersionError: "source version refused"},
			disposition: complete,
			expected:    tracker.NativeChangeReference{HeadSHA: head},
			wantErr:     "change_id_mismatch",
		},
		{
			name:        "unexpected version id is refused",
			change:      &runner.NativeChange{VersionError: "excluded source path"},
			disposition: complete,
			expected:    tracker.NativeChangeReference{VersionID: "version_unexpected"},
			wantErr:     "version_id_mismatch",
		},
		{
			name:        "mismatched head sha is refused",
			change:      &runner.NativeChange{HeadSHA: head, VersionError: "excluded source path"},
			disposition: complete,
			expected:    tracker.NativeChangeReference{HeadSHA: otherHead},
			wantErr:     "head_mismatch",
		},
		{
			name:        "incomplete disposition is refused",
			change:      &runner.NativeChange{VersionError: "excluded source path"},
			disposition: &tracker.NativeDisposition{Status: "in_progress"},
			expected:    tracker.NativeChangeReference{},
			wantErr:     "disposition_incomplete",
		},
		{
			name:        "blocked disposition is refused",
			change:      &runner.NativeChange{VersionError: "excluded source path"},
			disposition: &tracker.NativeDisposition{Status: "complete", Blockers: true},
			expected:    tracker.NativeChangeReference{},
			wantErr:     "disposition_blockers",
		},
		{
			name:        "human action disposition is refused",
			change:      &runner.NativeChange{VersionError: "excluded source path"},
			disposition: &tracker.NativeDisposition{Status: "complete", HumanAction: true},
			expected:    tracker.NativeChangeReference{},
			wantErr:     "disposition_human_action",
		},
		{
			name:        "unpublished change without version error is refused without calling hub",
			change:      &runner.NativeChange{},
			disposition: complete,
			expected:    tracker.NativeChangeReference{},
			wantErr:     "change_missing",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			descriptor := clientTestPolicy()
			lease := tracker.NativeLease{ID: "lease", WorkItemID: "wi_example", FencingToken: 1, PolicyID: descriptor.ID}
			changeReads := 0
			client, err := newTestClient(t, Config{URL: "https://hub.example.test", TokenSource: func() string { return "fixture" }, HTTPClient: &http.Client{Transport: executionRoundTrip(func(req *http.Request) (*http.Response, error) {
				response := httptest.NewRecorder()
				if strings.Contains(req.URL.Path, "/changes/") {
					changeReads++
				}
				io.WriteString(response, "{}")
				return response.Result(), nil
			})}})
			if err != nil {
				t.Fatal(err)
			}
			native, err := client.Native("org_example", "prj_example")
			if err != nil {
				t.Fatal(err)
			}
			scheduler, err := newTestScheduler(client, SchedulerConfig{Now: time.Now, LeaseTTL: time.Minute, HeartbeatInterval: time.Second, Machine: Machine{ID: "machine", Hostname: "host", Version: "test", Capacity: 1}})
			if err != nil {
				t.Fatal(err)
			}
			source := fixtureConnector(native)
			execution := NewExecution(scheduler, executioncontract.ExecutionClaim{Source: source, Lease: lease}).(*nativeExecution)
			fixtureInstallClaim(t, scheduler, nativeClaim{source: source, lease: lease, deadline: time.Now().Add(time.Minute), execution: execution}, descriptor, "project")
			execution.settled = true
			execution.change = tc.change
			execution.preparedOutcome = "succeeded"
			execution.preparedDisposition = tc.disposition

			reviewErr := execution.PrepareReview(t.Context(), tc.expected)
			if !errors.Is(reviewErr, runner.ErrNativeRecoveryRequired) || !strings.Contains(reviewErr.Error(), "change_missing") {
				t.Fatalf("PrepareReview() error = %v, want ErrNativeRecoveryRequired(change_missing)", reviewErr)
			}
			if changeReads != 0 {
				t.Fatalf("PrepareReview() performed %d Hub change reads, want 0", changeReads)
			}

			err = execution.PrepareSourceIteration(t.Context(), tc.expected)
			if changeReads != 0 {
				t.Fatalf("PrepareSourceIteration() performed %d Hub change reads, want 0", changeReads)
			}
			if tc.wantErr != "" {
				if !errors.Is(err, runner.ErrNativeRecoveryRequired) || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("PrepareSourceIteration() error = %v, want ErrNativeRecoveryRequired(%s)", err, tc.wantErr)
				}
				if !execution.settled || execution.change == nil {
					t.Fatalf("refused PrepareSourceIteration() mutated execution state: settled=%v change=%+v", execution.settled, execution.change)
				}
				return
			}
			if err != nil {
				t.Fatalf("PrepareSourceIteration() error = %v, want nil", err)
			}
			if execution.settled || execution.change != nil || execution.preparedOutcome != "" || execution.preparedDisposition != nil {
				t.Fatalf("PrepareSourceIteration() did not reset state: settled=%v change=%+v outcome=%q disp=%+v", execution.settled, execution.change, execution.preparedOutcome, execution.preparedDisposition)
			}
		})
	}
}

func TestPrepareSourceIterationRecoversFromExcludedSourcePath(t *testing.T) {
	t.Parallel()
	h := newNativeChangeHub(t)
	issue := h.createInProgress(t, "Repair unpublished diff refusal in session")
	item := tracker.NativeWorkItemID(issue.ID)
	_ = h.claim(t, issue.ID)
	execution := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
	guarded, stop, err := execution.Guard(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	execution.SetRepository(nativeChangeRepository)
	if err := execution.Start(guarded, tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	firstHead := nativeChangeFixtureHead("c")
	secondHead := nativeChangeFixtureHead("d")
	execution.SetChangeSource(func(ctx context.Context, base, sha string) (tracker.ChangeSourceCapture, error) {
		return tracker.ChangeSourceCapture{}, fmt.Errorf(`%w: excluded source path ".env"`, workspace.ErrCheckpointUnsafe)
	})
	execution.SetDiffSource(nativeChangeDiff(firstHead, ".env"))

	completeMsg := "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
	if err := execution.Checkpoint(guarded, tracker.NativeCheckpoint{HeadSHA: firstHead, Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", ExternalEffect: "none", EffectState: "none"}); err != nil {
		t.Fatalf("Checkpoint(first) error = %v", err)
	}
	if err := execution.PrepareFinish(guarded, "succeeded", completeMsg, nil); err != nil {
		t.Fatalf("PrepareFinish(first) error = %v", err)
	}
	firstChange, err := execution.SourceReview(guarded)
	if err != nil {
		t.Fatalf("SourceReview(first) error = %v", err)
	}
	if firstChange.ChangeID != "" || firstChange.VersionID != "" || !strings.Contains(firstChange.VersionError, `excluded source path ".env"`) {
		t.Fatalf("SourceReview(first) = %+v, want unpublished excluded source path VersionError", firstChange)
	}

	ref := tracker.NativeChangeReference{ChangeID: firstChange.ChangeID, VersionID: firstChange.VersionID, HeadSHA: firstChange.HeadSHA}
	if err := execution.PrepareSourceIteration(guarded, ref); err != nil {
		t.Fatalf("PrepareSourceIteration() error = %v, want nil", err)
	}

	execution.SetChangeSource(func(ctx context.Context, base, sha string) (tracker.ChangeSourceCapture, error) {
		capture := nativeChangeSourceFixture(ctx, t, base, sha)
		capture.Patch = "diff --git a/README.md b/README.md\n+change\n"
		return capture, nil
	})
	execution.SetDiffSource(nativeChangeDiff(secondHead, "README.md"))
	if err := execution.Checkpoint(guarded, tracker.NativeCheckpoint{HeadSHA: secondHead, Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", ExternalEffect: "none", EffectState: "none"}); err != nil {
		t.Fatalf("Checkpoint(second) error = %v", err)
	}
	if err := execution.PrepareFinish(guarded, "succeeded", completeMsg, nil); err != nil {
		t.Fatalf("PrepareFinish(second) error = %v", err)
	}
	secondChange, err := execution.SourceReview(guarded)
	if err != nil {
		t.Fatalf("SourceReview(second) error = %v", err)
	}
	if secondChange.ChangeID == "" || secondChange.VersionID == "" || secondChange.HeadSHA != secondHead || secondChange.VersionError != "" {
		t.Fatalf("SourceReview(second) = %+v, want published version for %s", secondChange, secondHead)
	}
	if err := execution.Finish(guarded, "succeeded"); err != nil {
		t.Fatalf("Finish() error = %v", err)
	}
	detail, err := h.admin.Change(t.Context(), item, secondChange.ChangeID)
	if err != nil {
		t.Fatalf("Change() error = %v", err)
	}
	if detail.Change.CurrentVersion != secondChange.VersionID {
		t.Fatalf("CurrentVersion = %q, want %q", detail.Change.CurrentVersion, secondChange.VersionID)
	}
}
