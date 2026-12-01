package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnersession"
	sessionmodel "github.com/digitaldrywood/detent/internal/runnersession/model"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestRunnerReapsWorkerWithIncompleteHubProcessList(t *testing.T) {
	survived := errors.New("process group remained alive after SIGKILL")
	for _, tt := range []struct {
		name             string
		more             bool
		unobserved       bool
		reapErr          error
		restoreConflicts bool
	}{
		{name: "complete page"},
		{name: "truncated page", more: true},
		{name: "truncated page with surviving process", more: true, reapErr: survived},
		{name: "unobserved worker", unobserved: true},
		{name: "unobserved surviving worker", unobserved: true, reapErr: survived},
		{name: "unobserved worker with concurrent registration change", unobserved: true, restoreConflicts: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			startedAt := time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)
			const sessionID = int64(201)
			identity := procgroup.Identity{PID: 4242, GroupID: 4242, StartedAt: startedAt}
			worker := store.WorkerProcessRegistration{
				WorkerProcessIdentity: store.WorkerProcessIdentity{PID: identity.PID, GroupID: identity.GroupID, StartedAt: identity.StartedAt},
			}
			var checked, recorded bool
			registered := !tt.unobserved
			revision := int64(1)
			var lookups []string
			client, err := New(Config{URL: "http://hub.test", TokenSource: func() string { return "token" }, HTTPClient: &http.Client{Transport: executionRoundTrip(func(r *http.Request) (*http.Response, error) {
				response := httptest.NewRecorder()
				response.Header().Set("Content-Type", "application/json")
				var payload any
				switch {
				case strings.HasSuffix(r.URL.Path, "/runner-processes"):
					if got := r.URL.Query().Get("sessions"); got != "201" {
						t.Fatalf("process list requested sessions %q, want 201", got)
					}
					page := runnersession.Processes{More: tt.more, Unobserved: tt.unobserved}
					if tt.more {
						page.Workers = []store.WorkerProcess{{SessionID: 1}}
					} else if !tt.unobserved {
						page.Workers = []store.WorkerProcess{{SessionID: sessionID}}
					}
					payload = page
				case r.Method == http.MethodGet:
					lookups = append(lookups, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
					snapshot := runnersession.Snapshot{ID: sessionID, Revision: revision}
					if registered {
						snapshot.Worker = &store.WorkerProcessRegistration{}
					}
					payload = snapshot
				default:
					var request runnersession.Mutation
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Fatal(err)
					}
					if request.Start != nil {
						payload = runnersession.Snapshot{ID: sessionID, Revision: 1}
						break
					}
					if request.Worker != nil {
						if !checked || registered || request.SessionID != sessionID || request.ProcessKey == "" || *request.Worker != worker || request.ExpectedRevision != revision {
							t.Fatalf("invalid worker registration after process check %t: %+v", checked, request)
						}
						if tt.restoreConflicts {
							revision++
							response.WriteHeader(http.StatusConflict)
							payload = map[string]string{"code": "revision_conflict", "current_revision": fmt.Sprint(revision)}
							break
						}
						registered = true
						revision++
						payload = runnersession.Snapshot{ID: sessionID, Revision: revision, Worker: &worker}
						break
					}
					if !checked || request.SessionID != sessionID || request.ProcessKey == "" ||
						request.Finish == nil || request.Reaped == nil || request.Reaped.Outcome != store.WorkerProcessOutcomeKilled {
						t.Fatalf("invalid reap receipt after process check %t: %+v", checked, request)
					}
					if !registered {
						response.WriteHeader(http.StatusConflict)
						payload = map[string]string{"code": runnersession.WorkerRegistrationMissingCode, "current_revision": fmt.Sprint(revision)}
						break
					}
					if request.ExpectedRevision != revision {
						t.Fatalf("finish revision = %d, want %d", request.ExpectedRevision, revision)
					}
					recorded = true
					payload = runnersession.Snapshot{ID: sessionID, Revision: revision + 1}
				}
				if err := json.NewEncoder(response).Encode(payload); err != nil {
					t.Fatal(err)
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
			run, err := runner.NewRunner(runner.Dependencies{
				Workspace:    struct{ workspace.Backend }{},
				AgentBackend: struct{ runner.AgentBackend }{},
				Store:        NewRunnerSessions(native),
				ReapWorkerProcess: func(_ context.Context, got procgroup.Identity, _ time.Duration) (procgroup.TerminationOutcome, error) {
					if got != identity {
						t.Fatalf("verified process = %+v, want local registration %+v", got, identity)
					}
					checked = true
					if tt.reapErr != nil {
						return "", tt.reapErr
					}
					return procgroup.TerminationOutcomeKilled, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx := WithMutationAuthority(t.Context(), native.base(), tracker.NativeLease{ID: "lease_example", FencingToken: 1}, nil)
			callbacks := run.LocalRunCallbacks(runner.RunRequest{})
			start, err := json.Marshal(store.SessionStart{StartedAt: startedAt, Worker: &worker})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := callbacks.Handle(ctx, "local.start", []json.RawMessage{start, json.RawMessage(`"800fa288-df77-49ed-9182-7511ac0a65e1"`)}); err != nil {
				t.Fatal(err)
			}
			err = callbacks.Finish(ctx, startedAt.Add(time.Second))
			if tt.restoreConflicts {
				if HubErrorCode(err) != "revision_conflict" {
					t.Fatalf("finish with concurrent registration change = %v, want revision conflict", err)
				}
			} else if !errors.Is(err, tt.reapErr) {
				t.Fatalf("finish after Hub process list = %v, want %v", err, tt.reapErr)
			}
			if !checked || recorded != (tt.reapErr == nil && !tt.restoreConflicts) {
				t.Fatalf("process checked = %t, reap recorded = %t", checked, recorded)
			}
			var wantLookups []string
			if tt.more || tt.unobserved {
				wantLookups = []string{"201"}
			}
			if !slices.Equal(lookups, wantLookups) {
				t.Fatalf("session lookups = %v, want %v", lookups, wantLookups)
			}
		})
	}
}

func TestRunnerSessionsUseAcknowledgedRevision(t *testing.T) {
	for _, tc := range []struct {
		name                                                        string
		conflicts                                                   int
		status                                                      int
		code                                                        string
		uncertain, newFence, newLease, switchSession, cancelRefresh bool
		wantReads                                                   int
	}{
		{name: "serial"},
		{name: "foreign revision", conflicts: 1, wantReads: 1},
		{name: "repeated conflict", conflicts: 2, wantReads: 1},
		{name: "cancelled revision refresh", conflicts: 1, cancelRefresh: true, wantReads: 1},
		{name: "unauthorized", status: http.StatusUnauthorized, code: "unauthorized"},
		{name: "forbidden", status: http.StatusForbidden, code: "forbidden"},
		{name: "stale fencing", status: http.StatusConflict, code: "stale_fencing_token"},
		{name: "policy mismatch", status: http.StatusConflict, code: "policy_mismatch"},
		{name: "unavailable", status: http.StatusServiceUnavailable, code: "unavailable"},
		{name: "uncertain acknowledgement", uncertain: true},
		{name: "new lease", newLease: true, wantReads: 1},
		{name: "new fence", newFence: true, wantReads: 1},
		{name: "session switch", switchSession: true, wantReads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads, writes, rejected := 0, 0, 0
			revisions := map[int64]int64{}
			var rejectedKey string
			var cancellation error
			errorEnabled := true
			client, err := New(Config{URL: "http://hub.test", TokenSource: func() string { return "token" }, HTTPClient: &http.Client{Transport: executionRoundTrip(func(r *http.Request) (*http.Response, error) {
				response := httptest.NewRecorder()
				response.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					reads++
					if tc.cancelRefresh && rejected > 0 {
						cancellation = runner.ErrOperatorStopped
					}
					var id int64
					if _, err := fmt.Sscanf(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], "%d", &id); err != nil {
						t.Fatal(err)
					}
					if err := json.NewEncoder(response).Encode(runnersession.Snapshot{ID: id, Revision: revisions[id]}); err != nil {
						t.Fatal(err)
					}
					return response.Result(), nil
				}
				var request runnersession.Mutation
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Fatal(err)
				}
				writes++
				wantLease, wantFence := tracker.LeaseID("lease_example"), tracker.FencingToken(1)
				if request.Start == nil && tc.newLease {
					wantLease = "lease_other"
				}
				if request.Start == nil && tc.newFence {
					wantFence = 2
				}
				if request.LeaseID != wantLease || request.FencingToken != wantFence {
					t.Fatalf("missing execution authority: %+v", request)
				}
				if request.Start != nil {
					id := int64(len(revisions) + 1)
					revisions[id] = 1
					if err := json.NewEncoder(response).Encode(runnersession.Snapshot{ID: id, Revision: 1}); err != nil {
						t.Fatal(err)
					}
					return response.Result(), nil
				}
				if rejected < tc.conflicts {
					rejected++
					revisions[request.SessionID]++
					rejectedKey = request.Key
					response.WriteHeader(http.StatusConflict)
					response.WriteString(`{"code":"revision_conflict"}`)
					return response.Result(), nil
				}
				if tc.status != 0 && errorEnabled {
					response.WriteHeader(tc.status)
					if err := json.NewEncoder(response).Encode(map[string]string{"code": tc.code}); err != nil {
						t.Fatal(err)
					}
					return response.Result(), nil
				}
				if request.ExpectedRevision != revisions[request.SessionID] {
					t.Fatalf("write revision=%d want=%d", request.ExpectedRevision, revisions[request.SessionID])
				}
				if rejectedKey != "" && request.Key == rejectedKey {
					t.Fatal("changed revision reused rejected mutation key")
				}
				revisions[request.SessionID]++
				if tc.uncertain && errorEnabled {
					return nil, errors.New("committed response lost")
				}
				if err := json.NewEncoder(response).Encode(runnersession.Snapshot{ID: request.SessionID, Revision: revisions[request.SessionID]}); err != nil {
					t.Fatal(err)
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
			sessions := NewRunnerSessions(native)
			lease := tracker.NativeLease{ID: "lease_example", FencingToken: 1}
			var execution *sessionMutationExecution
			bind := func() context.Context {
				execution = &sessionMutationExecution{sessionLeaseExecution: sessionLeaseExecution{lease: lease}}
				ctx := WithMutationAuthority(t.Context(), native.base(), lease, func() error { return cancellation })
				return sessions.BindExecution(ctx, execution)
			}
			ctx := bind()
			id, err := sessions.StartSession(ctx, store.SessionStart{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.switchSession {
				if _, err := sessions.StartSession(ctx, store.SessionStart{}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.newLease {
				lease.ID = "lease_other"
				ctx = bind()
			}
			if tc.newFence {
				lease.FencingToken++
				ctx = bind()
			}
			err = sessions.UpdateSessionResumeState(ctx, id, store.SessionResumeState{})
			wantError := tc.status != 0 || tc.uncertain || tc.conflicts > 1 || tc.cancelRefresh
			if (err != nil) != wantError {
				t.Fatalf("mutation error=%v wantError=%t", err, wantError)
			}
			if reads != tc.wantReads {
				t.Fatalf("pre-write reads=%d want=%d", reads, tc.wantReads)
			}
			wantWrites := 2
			if tc.switchSession {
				wantWrites++
			}
			if tc.conflicts > 0 && !tc.cancelRefresh {
				wantWrites++
			}
			if writes != wantWrites {
				t.Fatalf("writes=%d want=%d", writes, wantWrites)
			}
			if tc.status == http.StatusUnauthorized || tc.status == http.StatusForbidden || tc.code == "stale_fencing_token" || tc.code == "policy_mismatch" {
				if !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
					t.Fatalf("authority refusal lost classification: %v", err)
				}
				errorEnabled = false
				if err := sessions.FinishSession(context.WithoutCancel(ctx), id, store.SessionFinish{}); !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
					t.Errorf("session finish after refusal = %v", err)
				}
				if HubErrorCode(execution.rejected) != tc.code || reads != tc.wantReads || writes != wantWrites {
					t.Fatalf("refusal=%v reads=%d writes=%d", execution.rejected, reads, writes)
				}
				return
			}
			if wantError && !tc.cancelRefresh {
				errorEnabled = false
				if err := sessions.UpdateSessionResumeState(ctx, id, store.SessionResumeState{}); err != nil {
					t.Fatal(err)
				}
				if reads != tc.wantReads+1 || writes != wantWrites+1 {
					t.Fatalf("error did not invalidate acknowledged revision: reads=%d writes=%d", reads, writes)
				}
			}

			if tc.name == "serial" {
				if err := sessions.FinishSession(ctx, id, store.SessionFinish{}); err != nil {
					t.Fatal(err)
				}
				if _, err := sessions.RecordUsageEvent(ctx, store.UsageEvent{SessionID: id}); err != nil {
					t.Fatal(err)
				}
				if reads != 0 {
					t.Fatalf("completion reads=%d want=0", reads)
				}
			}
		})
	}
}

type sessionMutationExecution struct {
	sessionLeaseExecution
	rejected error
}

func (e *sessionMutationExecution) ExecutionAuthorityError() error { return e.rejected }

func (e *sessionMutationExecution) RejectMutationAuthority(_ context.Context, err error) error {
	e.rejected = errors.Join(runner.ErrExecutionAuthorityUnavailable, err)
	return e.rejected
}

type sessionLeaseExecution struct {
	runner.Execution
	lease tracker.NativeLease
	retry func(context.Context, func() error) error
}

func (e sessionLeaseExecution) Recovery() tracker.NativeRecovery {
	return tracker.NativeRecovery{Lease: e.lease}
}

func (e sessionLeaseExecution) RetryPhasePublication(ctx context.Context, send func() error) error {
	if e.retry != nil {
		return e.retry(ctx, send)
	}
	return send()
}

func TestDetachedSessionFinalizationSendsUnderLiveFence(t *testing.T) {
	for _, tc := range []struct {
		name, boundary string
		expires        bool
		hubRejects     bool
	}{
		{name: "ordinary parent timeout"},
		{name: "Hub rejects stale fence", hubRejects: true},
		{name: "expires during token resolution", boundary: "token", expires: true},
		{name: "revoked during token resolution", boundary: "token"},
		{name: "expires during budget wait", boundary: "budget", expires: true},
		{name: "revoked during budget wait", boundary: "budget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testDetachedSessionFinalization(t, tc.boundary, tc.expires, tc.hubRejects)
			})
		})
	}
}

func testDetachedSessionFinalization(t *testing.T, boundary string, expires, hubRejects bool) {
	t.Helper()
	lease := tracker.NativeLease{ID: "lease_review", FencingToken: 17}
	finalization := &sessionmodel.Finalization{SessionID: 42, Phase: &workflowmetrics.PhaseEvent{}}
	parent, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	if expires {
		var cancel context.CancelFunc
		parent, cancel = context.WithTimeoutCause(parent, time.Second, runner.ErrExecutionAuthorityUnavailable)
		defer cancel()
	}
	writes, tokens := 0, 0
	var deferBudget func(string, time.Time)
	client, err := New(Config{URL: "http://hub.test", TokenSource: func() string {
		tokens++
		if boundary == "token" && tokens == 2 {
			if expires {
				<-parent.Done()
			} else {
				stop(runner.ErrExecutionAuthorityUnavailable)
			}
		}
		return "token"
	}, HTTPClient: &http.Client{Transport: executionRoundTrip(func(req *http.Request) (*http.Response, error) {
		response := httptest.NewRecorder()
		if req.Method == http.MethodGet {
			if boundary == "budget" {
				deferBudget(strings.TrimSuffix(req.URL.Path, "/42"), time.Now().Add(5*time.Second))
			}
			if err := json.NewEncoder(response).Encode(runnersession.Snapshot{ID: 42, Revision: 1}); err != nil {
				t.Fatal(err)
			}
			return response.Result(), nil
		}
		writes++
		var mutation runnersession.Mutation
		if err := json.NewDecoder(req.Body).Decode(&mutation); err != nil || mutation.LeaseID != lease.ID || mutation.FencingToken != lease.FencingToken || mutation.Finalization == nil || !mutation.Finalization.Equal(*finalization) {
			t.Fatalf("finalization = %+v, %v", mutation, err)
		}
		if hubRejects {
			response.WriteHeader(http.StatusConflict)
			response.WriteString(`{"code":"stale_fencing_token"}`)
		} else {
			if err := json.NewEncoder(response).Encode(runnersession.Snapshot{ID: 42, Revision: 2,
				Finalization: &runnersession.Finalization{Input: *finalization, Finished: true, UsageRecorded: true, PhaseRecorded: true}}); err != nil {
				t.Fatal(err)
			}
		}
		return response.Result(), nil
	})}})
	if err != nil {
		t.Fatal(err)
	}
	deferBudget = client.DeferRequestBudget
	sessions := NewRunnerSessions(&NativeClient{client: client, organization: "org_example", project: "prj_example"})
	bound := sessions.BindExecution(parent, sessionLeaseExecution{lease: lease})
	switch {
	case boundary == "":
		stop(context.DeadlineExceeded)
	case boundary == "budget" && !expires:
		timer := time.AfterFunc(time.Second, func() { stop(runner.ErrExecutionAuthorityUnavailable) })
		defer timer.Stop()
	}
	detached, cancel := context.WithTimeout(context.WithoutCancel(bound), 10*time.Second)
	defer cancel()
	start := time.Now()
	err = sessions.ReconcileSessionFinalization(detached, finalization.SessionID, finalization)
	if boundary != "" {
		wantTokens, wantElapsed := 2, time.Duration(0)
		if expires || boundary == "budget" {
			wantElapsed = time.Second
		}
		if boundary == "budget" {
			wantTokens = 1
		}
		if writes != 0 || tokens != wantTokens || time.Since(start) != wantElapsed || !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
			t.Fatalf("sent %d POSTs, resolved %d tokens in %v, error = %v", writes, tokens, time.Since(start), err)
		}
		return
	}
	if writes != 1 || (!hubRejects && err != nil) || (hubRejects && !errors.Is(err, runner.ErrExecutionAuthorityUnavailable)) {
		t.Fatalf("finalization sent %d POSTs, result = %v", writes, err)
	}
}

func TestWaitingSessionDoesNotBlockAnotherItemsFinalization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const firstSession, secondSession = 41, 42
		firstLease := tracker.NativeLease{WorkItemID: "wi_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ID: "lease_first", FencingToken: 17}
		secondLease := tracker.NativeLease{WorkItemID: "wi_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", ID: "lease_second", FencingToken: 18}
		waiting, hubReady, heartbeat := make(chan struct{}), make(chan struct{}), make(chan struct{})
		releaseHeartbeat := sync.OnceFunc(func() { close(heartbeat) })
		defer releaseHeartbeat()
		finalization := &sessionmodel.Finalization{SessionID: secondSession, Phase: &workflowmetrics.PhaseEvent{}}
		var firstWrite []byte
		var firstPosts, secondPosts int
		client, err := New(Config{URL: "http://hub.test", TokenSource: func() string { return "token" }, HTTPClient: &http.Client{Transport: executionRoundTrip(func(req *http.Request) (*http.Response, error) {
			response := httptest.NewRecorder()
			var snapshot runnersession.Snapshot
			if req.Method == http.MethodGet {
				if _, err := fmt.Sscanf(req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:], "%d", &snapshot.ID); err != nil {
					return nil, err
				}
				snapshot.Revision = 1
			} else {
				body, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				var mutation runnersession.Mutation
				if err := json.Unmarshal(body, &mutation); err != nil {
					return nil, err
				}
				snapshot.ID, snapshot.Revision = mutation.SessionID, mutation.ExpectedRevision+1
				switch mutation.SessionID {
				case firstSession:
					firstPosts++
					if mutation.LeaseID != firstLease.ID || mutation.FencingToken != firstLease.FencingToken || mutation.Key == "" {
						t.Errorf("first session lost its fenced mutation: %+v", mutation)
					}
					switch firstPosts {
					case 1:
						firstWrite = body
						return nil, io.ErrUnexpectedEOF
					case 2:
						if !bytes.Equal(firstWrite, body) || mutation.ExpectedRevision != 1 {
							t.Errorf("retry changed the original session mutation: %+v", mutation)
						}
					case 3:
						if mutation.ExpectedRevision != 2 || mutation.Resume == nil {
							t.Errorf("next write did not use the acknowledged revision: %+v", mutation)
						}
					}
				case secondSession:
					secondPosts++
					select {
					case <-hubReady:
					default:
						return nil, io.ErrUnexpectedEOF
					}
					if mutation.LeaseID != secondLease.ID || mutation.FencingToken != secondLease.FencingToken || mutation.Finalization == nil || !mutation.Finalization.Equal(*finalization) {
						t.Errorf("second session lost its finalization: %+v", mutation)
					}
					snapshot.Finalization = &runnersession.Finalization{Input: *finalization, Finished: true, UsageRecorded: true, PhaseRecorded: true}
				default:
					t.Errorf("unexpected session mutation: %+v", mutation)
				}
			}
			if err := json.NewEncoder(response).Encode(snapshot); err != nil {
				return nil, err
			}
			return response.Result(), nil
		})}})
		if err != nil {
			t.Fatal(err)
		}
		sessions := NewRunnerSessions(&NativeClient{client: client, organization: "org_example", project: "prj_example"})
		first := sessions.BindExecution(t.Context(), sessionLeaseExecution{lease: firstLease, retry: func(ctx context.Context, send func() error) error {
			err := send()
			if !NativeTransportUnavailable(err) {
				return err
			}
			close(waiting)
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-heartbeat:
				return send()
			}
		}})
		second := sessions.BindExecution(t.Context(), sessionLeaseExecution{lease: secondLease})
		firstResult, nextResult, secondResult := make(chan error, 1), make(chan error, 1), make(chan error, 1)
		go func() { firstResult <- sessions.SaveSessionProgress(first, firstSession, store.SessionProgress{}) }()
		select {
		case <-waiting:
		case err := <-firstResult:
			t.Fatalf("first session did not wait: %v", err)
		}
		close(hubReady)
		go func() {
			nextResult <- sessions.UpdateSessionResumeState(first, firstSession, store.SessionResumeState{})
		}()
		go func() {
			detached, cancel := context.WithTimeout(context.WithoutCancel(second), 10*time.Second)
			defer cancel()
			secondResult <- sessions.ReconcileSessionFinalization(detached, secondSession, finalization)
		}()
		synctest.Wait()
		select {
		case err := <-secondResult:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Error("second session could not finalize before the first lease heartbeat")
		}
		if firstPosts != 1 || secondPosts != 1 {
			t.Errorf("before the heartbeat, first session sent %d POSTs and second sent %d", firstPosts, secondPosts)
		}
		releaseHeartbeat()
		if err := <-firstResult; err != nil {
			t.Fatal(err)
		}
		if err := <-nextResult; err != nil {
			t.Fatal(err)
		}
		if firstPosts != 3 {
			t.Fatalf("first session sent %d POSTs, want 3", firstPosts)
		}
	})
}
