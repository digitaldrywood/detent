package runnerruntime_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnersession"
	sessionmodel "github.com/digitaldrywood/detent/internal/runnersession/model"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func testRunnerSessionFinalizationRecovery(t *testing.T, f, other hubfixture.LeasedRunners, index int) {
	t.Helper()
	t.Run(fmt.Sprintf("%s/runner_%d/legacy_finalization", f.Organization, index), func(t *testing.T) {
		native, ctx := f.Client(t, index)
		owner := api.NewRunnerSessions(native)
		started := time.Now().UTC()
		id, err := owner.StartSession(ctx, store.SessionStart{ProjectID: "local-project", IssueID: string(f.Leases[index].WorkItemID), StartedAt: started, AgentRole: "code"})
		if err != nil {
			t.Fatal(err)
		}
		missingPhase := &sessionmodel.Finalization{SessionID: id, Finish: store.SessionFinish{CompletedAt: started.Add(time.Second), FinalState: "completed"}, Usage: store.UsageEvent{ProjectID: "local-project", IssueID: string(f.Leases[index].WorkItemID), SessionID: id, StartedAt: started, FinishedAt: started.Add(time.Second), Outcome: "completed"}}
		missingKey, err := missingPhase.Key("finish")
		if err != nil {
			t.Fatal(err)
		}
		if err := native.Transport().Request(ctx, http.MethodPost, native.Scope()+"/runner-sessions", runnersession.Mutation{SessionID: id, ExpectedRevision: 1, LeaseID: f.Leases[index].ID, FencingToken: f.Leases[index].FencingToken, Key: missingKey, Finalization: missingPhase, Finish: &missingPhase.Finish}, nil); err == nil || !strings.Contains(err.Error(), "session finalization phase differs") {
			t.Fatalf("session finalization omitted required phase: %v", err)
		}
		if err := owner.FinishSession(ctx, id, store.SessionFinish{CompletedAt: started.Add(time.Second), FinalState: "completed"}); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.RecordUsageEvent(ctx, store.UsageEvent{ProjectID: "local-project", IssueID: string(f.Leases[index].WorkItemID), SessionID: id, StartedAt: started, FinishedAt: started.Add(time.Second), Outcome: "completed"}); err != nil {
			t.Fatal(err)
		}
		if err := api.NewRunnerSessions(native).ReconcileSessionFinalization(ctx, id, nil); err == nil {
			t.Fatal("legacy receipt bypassed missing durable phase")
		}
		if _, err := owner.RecordWorkflowPhaseEvent(ctx, store.WorkflowPhaseEvent{ProjectID: "local-project", IssueID: string(f.Leases[index].WorkItemID), SessionID: id, StartedAt: started, FinishedAt: started.Add(time.Second), PhaseType: store.WorkflowPhaseTypeAgentSession, PhaseName: "agent_active", Status: "completed"}); err != nil {
			t.Fatal(err)
		}
		if err := api.NewRunnerSessions(native).ReconcileSessionFinalization(ctx, id, nil); err != nil {
			t.Fatal(err)
		}
		if err := f.Hub.Config.TenantRepository.ReadTenant(t.Context(), f.Organization, corestore.Serving, func(r tenantstore.Reader) error {
			history, err := r.(runnersession.Reader).RunnerSessionHistory(t.Context(), "prj_runner", id, 0, 8)
			if err != nil {
				return err
			}
			if len(history) != 4 {
				t.Fatalf("legacy proof duplicated finalization: %d", len(history))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.SaveWorkflowActivityProfile(ctx, 0, store.WorkflowPhaseEvent{SessionID: id, PhaseName: "profile"}, workflowmetrics.ActivityProfile{Schema: 1, SessionID: id, Status: "completed"}); err != nil {
			t.Fatal(err)
		}
		if err := api.NewRunnerSessions(native).ReconcileSessionFinalization(ctx, id, nil); err != nil {
			t.Fatalf("activity profile hid complete legacy finalization: %v", err)
		}
	})
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("%s/runner_%d/finalization_committed_%t", f.Organization, index, committed), func(t *testing.T) {
			native, ctx := f.Client(t, index)
			started := time.Now()
			sessions := api.NewRunnerSessions(native)
			id, err := sessions.StartSession(ctx, store.SessionStart{ProjectID: "local-project", IssueID: string(f.Leases[index].WorkItemID), StartedAt: started, RequestedModel: string(f.Organization), AgentBackendID: "example", AgentBackendKind: "example", AgentRole: "code"})
			if err != nil {
				t.Fatal(err)
			}
			value := &sessionmodel.Finalization{SessionID: id,
				Finish: store.SessionFinish{CompletedAt: started.Add(time.Second), Turns: 1, InputTokens: 100, OutputTokens: 10, TotalTokens: 110, FinalState: "completed", Model: string(f.Organization)},
				Usage:  store.UsageEvent{ProjectID: "local-project", IssueID: string(f.Leases[index].WorkItemID), SessionID: id, StartedAt: started, FinishedAt: started.Add(time.Second), InputTokens: 100, OutputTokens: 10, TotalTokens: 110, Outcome: "completed", Model: string(f.Organization)},
				Phase:  &store.WorkflowPhaseEvent{ProjectID: "local-project", IssueID: string(f.Leases[index].WorkItemID), SessionID: id, StartedAt: started, FinishedAt: started.Add(time.Second), PhaseType: store.WorkflowPhaseTypeAgentSession, PhaseName: "agent_active", Status: "completed", Turns: 1, InputTokens: 100, OutputTokens: 10, TotalTokens: 110},
			}
			var failed atomic.Bool
			fault := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				selected := false
				if r.Method == http.MethodPost {
					raw, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
						return
					}
					if err := r.Body.Close(); err != nil {
						t.Error(err)
						return
					}
					r.Body = io.NopCloser(bytes.NewReader(raw))
					var mutation runnersession.Mutation
					if err := json.Unmarshal(raw, &mutation); err != nil {
						t.Error(err)
						return
					}
					selected = mutation.SessionID == id && failed.CompareAndSwap(false, true)
					if selected && (mutation.Finish == nil || mutation.Usage == nil || mutation.Phase == nil) {
						t.Error("finalization did not carry finish, usage and phase together")
					}
				}
				if !selected {
					f.Hub.Handler().ServeHTTP(w, r)
					return
				}
				if !committed {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					if _, err := w.Write([]byte(`{"code":"unavailable"}`)); err != nil {
						t.Error(err)
					}
					return
				}
				response := httptest.NewRecorder()
				f.Hub.Handler().ServeHTTP(response, r)
				if response.Code != http.StatusOK {
					t.Errorf("finalization did not commit before response loss: status=%d", response.Code)
				}
				w.Header().Set("Content-Length", strconv.Itoa(response.Body.Len()+1))
				w.WriteHeader(response.Code)
				if _, err := w.Write(response.Body.Bytes()); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(fault.Close)
			transport, err := api.New(api.Config{URL: fault.URL, TokenSource: func() string { return f.Tokens[index] }, HTTPClient: &http.Client{Transport: &http.Transport{}}})
			if err != nil {
				t.Fatal(err)
			}
			uncertain, err := transport.Native(f.Organization, "prj_runner")
			if err != nil {
				t.Fatal(err)
			}
			if err := api.NewRunnerSessions(uncertain).ReconcileSessionFinalization(ctx, id, value); err == nil || !failed.Load() {
				t.Fatalf("finalization failure not reported: error=%v fault=%t", err, failed.Load())
			}
			readHistory := func() []runnersession.History {
				t.Helper()
				var history []runnersession.History
				if err := f.Hub.Config.TenantRepository.ReadTenant(t.Context(), f.Organization, corestore.Serving, func(r tenantstore.Reader) error {
					var err error
					history, err = r.(runnersession.Reader).RunnerSessionHistory(t.Context(), "prj_runner", id, 0, 8)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return history
			}
			wantBefore := 1
			if committed {
				wantBefore++
			}
			if history := readHistory(); len(history) != wantBefore {
				t.Fatalf("wrong durable prefix after failure: entries=%d want=%d", len(history), wantBefore)
			}
			restarted, restartedCtx := f.Client(t, index)
			if err := api.NewRunnerSessions(restarted).ReconcileSessionFinalization(restartedCtx, id, value); err != nil {
				t.Fatal(err)
			}
			var snapshot runnersession.Snapshot
			if err := restarted.Transport().Request(restartedCtx, http.MethodGet, restarted.Scope()+"/runner-sessions/"+strconv.FormatInt(id, 10), nil, &snapshot); err != nil {
				t.Fatal(err)
			}
			if snapshot.Finalization == nil || !snapshot.Finalization.Finished || !snapshot.Finalization.UsageRecorded || !snapshot.Finalization.PhaseRecorded || snapshot.Finish == nil || snapshot.ID != id || snapshot.Finalization.Input.SessionID != id || snapshot.Start.RequestedModel != string(f.Organization) {
				t.Fatalf("restarted finalization lost immutable identity or durable stages: %+v", snapshot)
			}
			history := readHistory()
			if len(history) != 2 {
				t.Fatalf("start and finalization wrote %d revisions, want 2", len(history))
			}
			raw, err := f.Hub.Config.RunDetails.ReadDetail(t.Context(), string(f.Organization), history[1].Reference)
			if err != nil {
				t.Fatal(err)
			}
			var mutation runnersession.Mutation
			if err := json.Unmarshal(raw, &mutation); err != nil {
				t.Fatal(err)
			}
			if mutation.Finish == nil || mutation.Usage == nil || mutation.Phase == nil || !mutation.Finalization.Equal(*value) {
				t.Fatal("one finalization revision did not retain the immutable inputs")
			}
			mutation.ExpectedRevision = snapshot.Revision
			var replay runnersession.Snapshot
			if err := restarted.Transport().Request(restartedCtx, http.MethodPost, restarted.Scope()+"/runner-sessions", mutation, &replay); err != nil {
				t.Fatal(err)
			}
			if replay.Revision != snapshot.Revision {
				t.Fatalf("committed replay wrote another revision: got=%d want=%d", replay.Revision, snapshot.Revision)
			}
			conflict := runnersession.Mutation{SessionID: id, Finalization: value, Usage: &value.Usage, ExpectedRevision: snapshot.Revision, LeaseID: f.Leases[index].ID, FencingToken: f.Leases[index].FencingToken, Key: mutation.Key}
			if err := restarted.Transport().Request(restartedCtx, http.MethodPost, restarted.Scope()+"/runner-sessions", conflict, nil); err == nil {
				t.Fatal("finalization replay bypassed mutation hash conflict")
			}
			changed := *value
			changed.Usage.InputTokens++
			if err := api.NewRunnerSessions(restarted).ReconcileSessionFinalization(restartedCtx, id, &changed); err == nil {
				t.Fatal("changed immutable finalization was accepted")
			}
			otherNative, otherCtx := other.Client(t, index)
			if err := api.NewRunnerSessions(otherNative).ReconcileSessionFinalization(otherCtx, id, value); err == nil {
				t.Fatal("foreign tenant reconciled session finalization")
			}
			if history := readHistory(); len(history) != 2 {
				t.Fatalf("reconciliation duplicated durable effects: %d", len(history))
			}
		})
	}
}

func TestPostgresHostSessionRecordsOnlyBoundaries(t *testing.T) {
	f := hubfixture.NewLeasedRunners(t)
	for index, lease := range f.Leases {
		client, ctx := f.Client(t, index)
		sessions := api.NewRunnerSessions(client)
		started := time.Now().UTC()
		worker := store.WorkerProcessRegistration{
			WorkerProcessIdentity: store.WorkerProcessIdentity{PID: 10000 + index, GroupID: 10000 + index, StartedAt: started, StartKey: "example-identity"},
			CleanupRoot:           t.TempDir(),
		}
		id, err := sessions.StartSession(ctx, store.SessionStart{
			IssueID: string(lease.WorkItemID), StartedAt: started, AgentBackendKind: "host",
			AgentRole: store.WorkerProcessRoleHostValidation, Worker: &worker,
		})
		if err != nil {
			t.Fatal(err)
		}
		path := client.Scope() + "/runner-sessions/" + strconv.FormatInt(id, 10)
		var running runnersession.Snapshot
		if err := client.Transport().Request(ctx, http.MethodGet, path, nil, &running); err != nil {
			t.Fatal(err)
		}
		if running.Revision != 1 || running.Worker == nil || running.Worker.PID != worker.PID || running.Reaped != nil {
			t.Fatalf("start did not record its fenced process at the first revision: %+v", running)
		}
		finish := time.Now().UTC()
		if err := sessions.FinishSession(ctx, id, store.SessionFinish{
			CompletedAt: finish, FinalState: "completed",
			Reap: &store.WorkerProcessReap{ReapedAt: finish, Outcome: "already_exited", Reason: "host_validation"},
		}); err != nil {
			t.Fatal(err)
		}
		var stopped runnersession.Snapshot
		if err := client.Transport().Request(ctx, http.MethodGet, path, nil, &stopped); err != nil {
			t.Fatal(err)
		}
		if stopped.Revision != 2 || stopped.Finish == nil || stopped.Reaped == nil || !stopped.Reaped.ReapedAt.Equal(finish) {
			t.Fatalf("finish did not retain reap evidence in the second revision: %+v", stopped)
		}
	}
}

func TestPostgresSessionCreatePersistsWorkerIdentity(t *testing.T) {
	f := hubfixture.NewLeasedRunners(t)
	for index, mode := range []string{"tenant transaction", "runner command"} {
		t.Run(mode, func(t *testing.T) {
			repository := f.Hub.Repository
			lease := f.Leases[index]
			ref, err := f.Hub.Config.RunDetails.StoreDetail(t.Context(), string(f.Organization), []byte(mode))
			if err != nil {
				t.Fatal(err)
			}
			at := time.Now().UTC().Truncate(time.Microsecond)
			record := runnersession.Record{
				Organization: f.Organization, Project: "prj_runner", IssueID: string(lease.WorkItemID),
				AttemptID: f.Data[index].AttemptID, StartedAt: at, PolicyID: f.Policy.PolicyID,
				WorkerPID: 10000 + index, WorkerGroupID: 9000 + index, WorkerStartedAt: &at,
				Reference: ref,
			}
			var created runnersession.Record
			create := func(ctx context.Context, w tenantstore.Writer) error {
				var err error
				created, err = w.(runnersession.Writer).CreateRunnerSession(ctx, record, runnersession.History{Key: fmt.Sprintf("start_worker_%d", index), Reference: ref})
				return err
			}
			if index == 0 {
				err = repository.WriteTenant(t.Context(), f.Organization, corestore.Serving, func(w tenantstore.Writer) error {
					return create(t.Context(), w)
				})
			} else {
				command := eventstore.RunCommand{Project: "prj_runner", WorkItem: lease.WorkItemID, LeaseID: string(lease.ID)}
				err = repository.WriteRunnerEventCommand(t.Context(), f.Organization, "credential_"+strconv.Itoa(index+1), f.Bindings[index].RunnerID, command, create)
			}
			if err != nil {
				t.Fatal(err)
			}
			if created.ID <= 0 || created.WorkerPID != record.WorkerPID || created.WorkerGroupID != record.WorkerGroupID || created.WorkerStartedAt == nil || !created.WorkerStartedAt.Equal(at) {
				t.Fatalf("create did not persist the process identity: id=%d pid=%d group=%d start=%v", created.ID, created.WorkerPID, created.WorkerGroupID, created.WorkerStartedAt)
			}
		})
	}
}

func TestPostgresFinishedSessionRetainsUnreapedWorker(t *testing.T) {
	f := hubfixture.NewLeasedRunners(t)
	for index, lease := range f.Leases {
		native, ctx := f.Client(t, index)
		sessions := api.NewRunnerSessions(native)
		at := time.Now().UTC().Truncate(time.Microsecond)
		worker := store.WorkerProcessRegistration{WorkerProcessIdentity: store.WorkerProcessIdentity{
			PID: 10000 + index, GroupID: 9000 + index, StartedAt: at, StartKey: "example-process",
		}}
		id, err := sessions.StartSession(ctx, store.SessionStart{
			IssueID: string(lease.WorkItemID), StartedAt: at, AgentBackendKind: "host",
			AgentRole: store.WorkerProcessRoleHostValidation, Worker: &worker,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := sessions.FinishSession(ctx, id, store.SessionFinish{CompletedAt: at.Add(time.Second), FinalState: "failed"}); err != nil {
			t.Fatal(err)
		}
		path := native.Scope() + "/runner-processes?attempt=" + f.Data[index].AttemptID
		var processes runnersession.Processes
		if err := native.Transport().Request(ctx, http.MethodGet, path, nil, &processes); err != nil {
			t.Fatal(err)
		}
		if processes.Unobserved || len(processes.Workers) != 1 || processes.Workers[0].SessionID != id {
			t.Fatalf("finished session hid its unreaped worker: %+v", processes)
		}
		got := processes.Workers[0].WorkerProcessIdentity
		if got.PID != worker.PID || got.GroupID != worker.GroupID || !got.StartedAt.Equal(worker.StartedAt) || got.StartKey != worker.StartKey {
			t.Fatalf("process read lost registered identity: got=%+v want=%+v", got, worker.WorkerProcessIdentity)
		}
		reap := store.WorkerProcessReap{ReapedAt: at.Add(2 * time.Second), Outcome: "already_exited", Reason: "host_validation"}
		if err := sessions.MarkSessionWorkerProcessReaped(ctx, id, reap); err != nil {
			t.Fatal(err)
		}
		processes = runnersession.Processes{}
		if err := native.Transport().Request(ctx, http.MethodGet, path, nil, &processes); err != nil {
			t.Fatal(err)
		}
		if processes.Unobserved || len(processes.Workers) != 0 {
			t.Fatalf("authorized reap did not retire the worker: %+v", processes)
		}
	}
}

func TestPostgresSessionFinalizationCompletesLegacyPrefix(t *testing.T) {
	f := hubfixture.NewLeasedRunners(t)
	for _, stagedUsage := range []bool{false, true} {
		t.Run(fmt.Sprintf("usage_already_recorded_%t", stagedUsage), func(t *testing.T) {
			const index = 0
			native, ctx := f.Client(t, index)
			lease := f.Leases[index]
			started := time.Now().UTC()
			ended := started.Add(time.Second)
			issue := string(lease.WorkItemID)
			id, err := api.NewRunnerSessions(native).StartSession(ctx, store.SessionStart{ProjectID: "local-project", IssueID: issue, StartedAt: started, AgentRole: "code"})
			if err != nil {
				t.Fatal(err)
			}
			value := &sessionmodel.Finalization{SessionID: id,
				Finish: store.SessionFinish{CompletedAt: ended, FinalState: "completed"},
				Usage:  store.UsageEvent{SessionID: id, ProjectID: "local-project", IssueID: issue, StartedAt: started, FinishedAt: ended, Outcome: "completed"},
				Phase:  &store.WorkflowPhaseEvent{SessionID: id, ProjectID: "local-project", IssueID: issue, StartedAt: started, FinishedAt: ended, PhaseType: store.WorkflowPhaseTypeAgentSession, PhaseName: "agent_active", Status: "completed"},
			}
			revision := int64(1)
			writeStage := func(stage string, mutation runnersession.Mutation) {
				t.Helper()
				key, err := value.Key(stage)
				if err != nil {
					t.Fatal(err)
				}
				mutation.Key, mutation.SessionID, mutation.ExpectedRevision, mutation.Finalization = key, id, revision, value
				mutation.LeaseID, mutation.FencingToken = lease.ID, lease.FencingToken
				if err := native.Transport().Request(ctx, http.MethodPost, native.Scope()+"/runner-sessions", mutation, nil); err != nil {
					t.Fatal(err)
				}
				revision++
			}
			writeStage("finish", runnersession.Mutation{Finish: &value.Finish})
			if stagedUsage {
				writeStage("usage", runnersession.Mutation{Usage: &value.Usage})
			}
			for _, recovery := range []*sessionmodel.Finalization{value, nil} {
				restarted, recoveryCtx := f.Client(t, index)
				if err := api.NewRunnerSessions(restarted).ReconcileSessionFinalization(recoveryCtx, id, recovery); err != nil {
					t.Fatalf("reconcile prefix at revision %d: %v", revision, err)
				}
				var snapshot runnersession.Snapshot
				if err := restarted.Transport().Request(recoveryCtx, http.MethodGet, restarted.Scope()+"/runner-sessions/"+strconv.FormatInt(id, 10), nil, &snapshot); err != nil {
					t.Fatal(err)
				}
				state := snapshot.Finalization
				if snapshot.Revision != revision+1 || state == nil || !state.Finished || !state.UsageRecorded || !state.PhaseRecorded || !state.Input.Equal(*value) {
					t.Fatalf("prefix recovery lost a stage or duplicated a write: revision=%d, want %d, finalization=%+v", snapshot.Revision, revision+1, state)
				}
			}
		})
	}
}

type rollbackTestBackend struct{}

func (rollbackTestBackend) RunTurn(context.Context, runner.AgentTurnRequest, runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return runner.AgentTurnResult{}, errors.New("unexpected provider turn")
}

func TestPostgresHostSessionReapsAfterLostStartAcknowledgement(t *testing.T) {
	for _, test := range []struct {
		name          string
		lostResponses int32
		deadline      bool
		disconnect    bool
	}{
		{name: "one lost response", lostResponses: 1},
		{name: "both responses lost", lostResponses: 2},
		{name: "caller deadline after commit", lostResponses: 1, deadline: true},
		{name: "local worker disconnect after commit", lostResponses: 1, disconnect: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			testPostgresHostSessionStartRollback(t, hubfixture.NewLeasedRunners(t), test.lostResponses, test.deadline, test.disconnect)
		})
	}
}

func testPostgresHostSessionStartRollback(t *testing.T, f hubfixture.LeasedRunners, lostResponses int32, deadline, disconnect bool) {
	t.Helper()
	const index = 0
	lease := f.Leases[index]
	native, ctx := f.Client(t, index)
	caller, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	type startReceipt struct {
		ID         int64
		Key        string
		ProcessKey string
	}
	var first atomic.Pointer[startReceipt]
	var attempts atomic.Int32
	var disconnectWorker func()
	fault := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/runner-sessions") {
			f.Hub.Handler().ServeHTTP(w, r)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if err := r.Body.Close(); err != nil {
			t.Error(err)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var mutation runnersession.Mutation
		if err := json.Unmarshal(raw, &mutation); err != nil {
			t.Error(err)
			return
		}
		if mutation.Start == nil || mutation.Worker == nil {
			f.Hub.Handler().ServeHTTP(w, r)
			return
		}
		attempt := attempts.Add(1)
		if attempt > 1 {
			start := first.Load()
			if start == nil || start.Key != mutation.Key || start.ProcessKey != mutation.ProcessKey {
				t.Error("start was reconciled with different authority keys")
			}
			if attempt > lostResponses {
				f.Hub.Handler().ServeHTTP(w, r)
				return
			}
		}
		response := httptest.NewRecorder()
		f.Hub.Handler().ServeHTTP(response, r)
		var snapshot runnersession.Snapshot
		if err := json.Unmarshal(response.Body.Bytes(), &snapshot); err != nil || snapshot.ID <= 0 || snapshot.Revision != 1 || snapshot.Worker == nil {
			t.Errorf("worker start did not commit: status=%d id=%d revision=%d error=%v", response.Code, snapshot.ID, snapshot.Revision, err)
			return
		}
		if attempt == 1 {
			first.Store(&startReceipt{ID: snapshot.ID, Key: mutation.Key, ProcessKey: mutation.ProcessKey})
			if deadline {
				cancel(context.DeadlineExceeded)
				<-r.Context().Done()
				return
			}
			if disconnect {
				disconnectWorker()
				return
			}
		}
		w.Header().Set("Content-Length", strconv.Itoa(response.Body.Len()+1))
		w.WriteHeader(response.Code)
		if _, err := w.Write(response.Body.Bytes()); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(fault.Close)
	transport, err := api.New(api.Config{URL: fault.URL, TokenSource: func() string { return f.Tokens[index] }, HTTPClient: &http.Client{Transport: &http.Transport{}}})
	if err != nil {
		t.Fatal(err)
	}
	uncertain, err := transport.Native(f.Organization, "prj_runner")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	owner, err := runner.NewRunner(runner.Dependencies{Workspace: &workspace.LocalGit{}, Store: api.NewRunnerSessions(uncertain), ProjectID: "prj_runner", AgentBackend: rollbackTestBackend{}})
	if err != nil {
		t.Fatal(err)
	}
	request := runner.RunRequest{
		Issue:            connector.Issue{ID: string(lease.WorkItemID)},
		AttemptWorkspace: workspace.AttemptWorkspace{Organization: string(f.Organization), Project: "prj_runner", Attempt: f.Data[index].AttemptID},
	}
	var callbacks *runner.SSHCallbacks
	if disconnect {
		callbacks = owner.LocalRunCallbacks(request)
		left, right := net.Pipe()
		controller := runner.NewSSHPeer(ctx, left, left, callbacks.Handle)
		worker := runner.NewSSHPeer(caller, right, right, nil)
		t.Cleanup(func() {
			_ = left.Close()
			_ = right.Close()
			<-controller.Context().Done()
			<-worker.Context().Done()
		})
		disconnectWorker = func() {
			_ = right.Close()
			<-controller.Context().Done()
		}
		sessions := runner.LocalSessionStore{SSHSessionStore: runner.SSHSessionStore{Peer: worker}, Combined: true}
		caller = (&runner.SSHExecutionSources{}).BindWorkerProcesses(caller, "prj_runner", sessions, request)
	} else {
		caller = owner.WorkerCommandContext(caller, request)
	}
	launchCtx, finish := (runner.AgentProcessRequest{Workspace: root}).OwnProviderLaunch(caller)
	cmd := exec.CommandContext(launchCtx, "git", "init")
	cmd.Dir = root
	procgroup.Configure(launchCtx, cmd)
	t.Cleanup(func() {
		if cmd.Process != nil && cmd.ProcessState == nil {
			_ = procgroup.TerminateTree(cmd, procgroup.GroupID(cmd))
			_ = procgroup.Wait(cmd)
		}
	})
	err = procgroup.StartAuthorized(launchCtx, cmd)
	if err == nil {
		_ = procgroup.Wait(cmd)
		t.Fatal("command launched after the start response was lost")
	}
	if disconnect {
		if !errors.Is(err, runner.ErrWorkerSessionStartUncertain) {
			t.Fatalf("worker disconnect was not an uncertain launch: %v", err)
		}
		if err := callbacks.Finish(ctx, time.Now()); err != nil {
			t.Fatalf("controller disconnect cleanup: %v", err)
		}
	} else if err := finish(err); !api.NativeTransportUnavailable(err) || deadline && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("rollback changed the start error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused command ran: %v", err)
	}
	start := first.Load()
	if start == nil {
		t.Fatal("the Hub did not commit a start before losing the response")
	}
	var snapshot runnersession.Snapshot
	if err := native.Transport().Request(ctx, http.MethodGet, native.Scope()+"/runner-sessions/"+strconv.FormatInt(start.ID, 10), nil, &snapshot); err != nil {
		t.Fatal(err)
	}
	var processes runnersession.Processes
	if err := native.Transport().Request(ctx, http.MethodGet, native.Scope()+"/runner-processes?attempt="+f.Data[index].AttemptID, nil, &processes); err != nil {
		t.Fatal(err)
	}
	if snapshot.Revision != 2 || snapshot.Reaped == nil || snapshot.Finish == nil || snapshot.Finish.FinalState != "failed" || len(processes.Workers) != 0 || processes.Unobserved || attempts.Load() != lostResponses+1 {
		t.Fatalf("rollback did not retire the committed worker: revision=%d finished=%t reaped=%t workers=%d unobserved=%t start requests=%d", snapshot.Revision, snapshot.Finish != nil, snapshot.Reaped != nil, len(processes.Workers), processes.Unobserved, attempts.Load())
	}
}
