package orchestrator

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/procgroup"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
)

type independentClaimHeartbeat struct {
	hubSchedulingSource
	renewed chan time.Duration
	expires time.Time
	err     error
}

type blockedClaimHeartbeatPersistence struct {
	store.WorkAttemptStore
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockedClaimHeartbeatPersistence) RecordWorkAttemptHeartbeat(ctx context.Context, _ store.WorkAttemptHeartbeat) error {
	s.once.Do(func() { close(s.entered) })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.release:
		return nil
	}
}

func (s *independentClaimHeartbeat) RenewClaimHeartbeat(ctx context.Context, _ string, _ time.Time) (Claimed, error) {
	deadline, _ := ctx.Deadline()
	s.renewed <- time.Until(deadline)
	if !time.Now().Before(s.expires) {
		return Claimed{}, ErrSchedulingClaimLost
	}
	select {
	case <-ctx.Done():
		return Claimed{}, ctx.Err()
	case <-time.After(40 * time.Second):
		now := time.Now()
		return Claimed{LeaseRenewedAt: now, LocalLeaseDeadline: now.Add(2 * time.Minute)}, s.err
	}
}

func TestClaimHeartbeatPrecedesBlockedAttemptPersistence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expiry := time.Now().Add(2 * time.Minute)
		source := &independentClaimHeartbeat{renewed: make(chan time.Duration, 1), expires: expiry}
		attempts := &blockedClaimHeartbeatPersistence{entered: make(chan struct{}), release: make(chan struct{})}
		manager := newHeartbeatManager(Config{Claiming: ClaimingConfig{LeaseTTL: 2 * time.Minute}}, nil, attempts, time.Now, nil, source)
		manager.upsert(heartbeatTarget{issueID: "wi_example", localLeaseDeadline: expiry, workAttemptHeartbeat: store.WorkAttemptHeartbeat{AttemptID: 42}})
		target := manager.targets["wi_example"]

		source.err = errors.New("temporary renewal failure")
		manager.execute(t.Context(), target)
		if result := <-manager.results; !errors.Is(result.claimError, source.err) || result.claimOwnerLost || result.workAttemptRenewed {
			t.Fatalf("failed renewal lost=%t attempt renewed=%t, error %v", result.claimOwnerLost, result.workAttemptRenewed, result.claimError)
		}
		if budget := <-source.renewed; budget != 2*time.Minute {
			t.Fatalf("initial renewal budget = %s, want 2m", budget)
		}
		select {
		case <-attempts.entered:
			t.Fatal("attempt persistence started before claim renewal")
		default:
		}
		retryDue := manager.targets["wi_example"].nextDue
		if delay := time.Until(retryDue); delay < 875*time.Millisecond || delay > time.Second {
			t.Fatalf("claim retry delay = %s, want jittered 1s", delay)
		}
		<-time.After(time.Until(retryDue))
		source.err = nil
		due := manager.due(time.Now())
		if len(due) != 1 {
			t.Fatalf("due renewals = %d, want 1", len(due))
		}
		done := make(chan struct{})
		go func() { defer close(done); manager.execute(t.Context(), due[0]) }()
		t.Cleanup(func() {
			select {
			case <-attempts.release:
			default:
				close(attempts.release)
			}
			<-done
		})
		select {
		case <-attempts.entered:
		case <-done:
			t.Fatal("claim renewal failed before attempt persistence")
		}
		synctest.Wait()
		select {
		case budget := <-source.renewed:
			if want := expiry.Sub(retryDue); budget != want {
				t.Errorf("renewal budget = %s, want %s", budget, want)
			}
		default:
			t.Error("claim renewal waited behind attempt persistence")
		}
		close(attempts.release)
		<-done
		if result := <-manager.results; !result.claimRenewed || !result.workAttemptRenewed {
			t.Fatalf("claim renewed=%t attempt renewed=%t, errors %v / %v", result.claimRenewed, result.workAttemptRenewed, result.claimError, result.workAttemptError)
		}

		source.expires = time.Now()
		target.localLeaseDeadline = source.expires
		manager.execute(t.Context(), target)
		if result := <-manager.results; !result.claimOwnerLost || !errors.Is(result.claimError, ErrSchedulingClaimLost) || result.workAttemptRenewed {
			t.Fatalf("expired claim lost=%t attempt renewed=%t, error %v", result.claimOwnerLost, result.workAttemptRenewed, result.claimError)
		}
	})
}

type claimCleanupScheduling struct {
	hubSchedulingSource
	forgotten []string
}

func (s *claimCleanupScheduling) ForgetClaim(issueID string) {
	s.forgotten = append(s.forgotten, issueID)
}

func TestClaimLostHeartbeatPreservesCompletionOwner(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		t.Run(strconv.FormatBool(deferred), func(t *testing.T) {
			cfg := normalizeConfig(claimTestConfig("worker", "worker"))
			state := newState(cfg)
			issue := claimTestIssue("issue-claim-cleanup")
			cancelled := false
			running := Running{Issue: issue, cancel: func() { cancelled = true }}
			state.Claimed[issue.ID] = Claimed{Issue: issue}
			if deferred {
				state.deferredCompletions[issue.ID] = deferredCompletion{Running: running, Result: runpkg.RunResult{FinalMessage: "finished"}}
				state.Retry[issue.ID] = Retry{Issue: issue, CompletionDeferred: true}
			} else {
				state.Running[issue.ID] = running
			}
			source := &claimCleanupScheduling{}
			manager := newHeartbeatManager(cfg, nil, nil, time.Now, nil)
			manager.targets[issue.ID] = heartbeatTarget{issueID: issue.ID, sequence: 1}
			o := &Orchestrator{cfg: cfg, scheduling: source, heartbeats: manager}
			o.handleHeartbeatResult(&state, heartbeatResult{issueID: issue.ID, sequence: 1, claimOwnerLost: true})
			if len(source.forgotten) != 1 || source.forgotten[0] != issue.ID || manager.current(issue.ID, 1) {
				t.Fatal("lost claim did not retire its scheduler and heartbeat ownership")
			}
			if deferred {
				if record, ok := state.deferredCompletions[issue.ID]; !ok || record.Result.FinalMessage != "finished" || !state.Retry[issue.ID].CompletionDeferred || cancelled {
					t.Fatal("claim loss discarded the deferred completion owner")
				}
			} else if !cancelled || len(state.Running) != 0 || len(state.Claimed) != 0 {
				t.Fatal("claim loss retained the active worker")
			}
		})
	}
}

func TestHeartbeatManagerSchedulesFromRemainingLeaseLifetime(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{Claiming: ClaimingConfig{HeartbeatInterval: 20 * time.Second, LeaseTTL: 60 * time.Second}})
	manager := newHeartbeatManager(cfg, nil, nil, func() time.Time { return now }, nil)
	o := &Orchestrator{cfg: cfg, heartbeats: manager}
	state := newState(cfg)

	o.trackRunningHeartbeat(&state, Running{Issue: claimTestIssue("fresh")}, Claimed{
		Issue:              claimTestIssue("fresh"),
		LeaseExpiresAt:     now.Add(60 * time.Second),
		LocalLeaseDeadline: now.Add(60 * time.Second),
	}, now)
	if got := manager.targets["fresh"].nextDue.Sub(now); got != 20*time.Second {
		t.Fatalf("fresh lease first due = %v, want 20s", got)
	}

	o.trackRunningHeartbeat(&state, Running{Issue: claimTestIssue("skewed")}, Claimed{
		Issue:              claimTestIssue("skewed"),
		LeaseExpiresAt:     now.Add(72 * time.Second),
		LocalLeaseDeadline: now.Add(12 * time.Second),
	}, now)
	if got := manager.targets["skewed"].nextDue.Sub(now); got != 4*time.Second {
		t.Fatalf("skewed partially consumed lease first due = %v, want 4s", got)
	}

	o.trackRunningHeartbeat(&state, Running{Issue: claimTestIssue("expired")}, Claimed{
		Issue:              claimTestIssue("expired"),
		LeaseExpiresAt:     now.Add(time.Minute),
		LocalLeaseDeadline: now.Add(-time.Second),
	}, now)
	if got := manager.targets["expired"].nextDue.Sub(now); got != 0 {
		t.Fatalf("expired lease first due = %v, want 0", got)
	}
}

func TestHeartbeatRetryUsesRemainingLease(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{Claiming: ClaimingConfig{HeartbeatInterval: 20 * time.Second, LeaseTTL: time.Minute}})
	manager := newHeartbeatManager(cfg, nil, nil, func() time.Time { return now }, nil)
	deadline := now.Add(25 * time.Second)
	manager.upsert(heartbeatTarget{issueID: "example", localLeaseDeadline: deadline})
	now = manager.targets["example"].nextDue
	for _, limit := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		due := manager.due(now)
		if len(due) != 1 {
			t.Fatalf("no renewal due at %v: %v", now, due)
		}
		manager.finish(due[0], heartbeatResult{issueID: "example", sequence: due[0].sequence, claimError: errors.New("hub unavailable")})
		current := manager.targets["example"]
		if delay := current.nextDue.Sub(now); delay <= 0 || delay > limit || !current.nextDue.Before(deadline) || !current.localLeaseDeadline.Equal(deadline) {
			t.Fatalf("failed heartbeat retry delay=%v deadline=%v, want retry within %v under %v", delay, current.localLeaseDeadline, limit, deadline)
		}
		now = current.nextDue
	}
	due := manager.due(now)
	if len(due) != 1 {
		t.Fatalf("no renewal due before the late response: %v", due)
	}
	now = deadline.Add(-900 * time.Millisecond)
	manager.finish(due[0], heartbeatResult{issueID: "example", sequence: due[0].sequence, claimError: errors.New("hub unavailable")})
	if delay := manager.nextDelay(now); delay < 100*time.Millisecond || delay > 450*time.Millisecond {
		t.Fatalf("last-second retry delay = %v, want a retry after Hub recovery and within half the remaining lease", delay)
	}
	now = now.Add(manager.nextDelay(now))
	due = manager.due(now)
	if len(due) != 1 {
		t.Fatalf("no renewal due after Hub recovery: %v", due)
	}
	renewed := now.Add(time.Minute)
	manager.finish(due[0], heartbeatResult{issueID: "example", sequence: due[0].sequence, claimRenewed: true, claim: Claimed{LocalLeaseDeadline: renewed}})
	if got := manager.targets["example"]; !got.localLeaseDeadline.Equal(renewed) || got.nextDue.Sub(now) != 20*time.Second {
		t.Fatalf("heartbeat schedule after recovery: %+v", got)
	}
}

func TestHeartbeatManagerRenewsWithoutSchedulerLoop(t *testing.T) {
	initial := time.Now().UTC().Add(-30 * time.Second)
	issue := claimTestIssue("issue-dedicated-heartbeat")
	issue.AssigneeID = "alpha"
	issue.Assignees = []string{"alpha"}
	issue.Fields["Detent Lease"] = formatClaimTime(initial)
	claimStore := newClaimTestStore([]connector.Issue{issue})
	attempts := &recordingWorkAttemptStore{}
	cfg := normalizeConfig(claimTestConfig("alpha", "alpha"))
	cfg.Claiming.HeartbeatInterval = 5 * time.Millisecond
	manager := newHeartbeatManager(cfg, claimTestConnector{store: claimStore, login: "alpha"}, attempts, time.Now, nil)

	result := runHeartbeatManagerOnce(t, manager, heartbeatTarget{
		issueID:              issue.ID,
		claimOwner:           "alpha",
		workAttemptHeartbeat: store.WorkAttemptHeartbeat{AttemptID: 1433},
	})

	if !result.workAttemptRenewed || !result.claimRenewed {
		t.Fatalf("heartbeat result = %#v, want durable and tracker renewal", result)
	}
	if len(attempts.heartbeats) != 1 || attempts.heartbeats[0].AttemptID != 1433 {
		t.Fatalf("durable heartbeats = %#v, want attempt 1433", attempts.heartbeats)
	}
	lease, ok := parseClaimTime(claimStore.issue(issue.ID).Fields["Detent Lease"])
	if !ok || !lease.After(initial) {
		t.Fatalf("tracker lease = %v, %v, want after %v", lease, ok, initial)
	}
}

func TestTrackerHeartbeatFencesClaimHandoff(t *testing.T) {
	for _, path := range []string{"dedicated", "tick"} {
		for _, change := range []string{"owner", "generation", "expiry"} {
			t.Run(path+"/"+change, func(t *testing.T) {
				now := time.Date(2026, 11, 28, 1, 0, 0, 0, time.UTC)
				cfg := normalizeConfig(claimTestConfig("alpha", "alpha"))
				issue := claimTestIssue("item")
				issue.AssigneeID = "alpha"
				stamp := now.Add(-cfg.Claiming.LeaseTTL / 2)
				issue = issueWithLeaseField(issue, cfg.Claiming.LeaseField, stamp)
				expires := stamp.Add(cfg.Claiming.LeaseTTL)
				backend := newClaimTestStore([]connector.Issue{issue})
				backend.clock = func() time.Time { return now }
				successorStamp := stamp
				backend.renewalHook = func() {
					switch change {
					case "owner":
						backend.setAssignee(issue.ID, "beta")
					case "generation":
						successorStamp = stamp.Add(time.Second)
						backend.setField(issue.ID, cfg.Claiming.LeaseField, formatClaimTime(successorStamp))
					case "expiry":
						now = expires
					}
				}
				tracker := claimTestConnector{store: backend, login: "alpha"}
				if path == "tick" {
					orch := &Orchestrator{cfg: cfg, connector: tracker, now: backend.clock}
					state := newState(cfg)
					state.Running[issue.ID] = Running{Issue: issue}
					state.Claimed[issue.ID] = Claimed{Issue: issue, Owner: "alpha", LeaseRenewedAt: stamp, LeaseExpiresAt: expires}
					orch.heartbeatRunningClaims(t.Context(), &state, now)
					if _, owned := state.Claimed[issue.ID]; owned {
						t.Fatal("tick retained obsolete claim")
					}
				} else {
					manager := newHeartbeatManager(cfg, tracker, nil, backend.clock, nil)
					manager.upsert(heartbeatTarget{issueID: issue.ID, claimOwner: "alpha", localLeaseDeadline: expires})
					manager.execute(t.Context(), manager.targets[issue.ID])
					if result := <-manager.results; !result.claimOwnerLost || result.claimRenewed {
						t.Fatalf("obsolete renewal proceeded: %+v", result)
					}
				}
				if got := backend.issue(issue.ID).Fields[cfg.Claiming.LeaseField]; got != formatClaimTime(successorStamp) {
					t.Fatalf("lease timestamp changed: got %s, want %s", got, formatClaimTime(successorStamp))
				}
			})
		}
	}
}

func TestCompleteTerminalRunningStopsInFlightHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		issue := claimTestIssue("issue-terminal-heartbeat")
		issue.State = "Done"
		issue.AssigneeID = "alpha"
		issue.Assignees = []string{"alpha"}
		issue.Fields["Detent Lease"] = formatClaimTime(now.Add(-30 * time.Second))
		claimStore := newClaimTestStore([]connector.Issue{issue})
		connectorBackend := &terminalHeartbeatConnector{
			claimTestConnector: claimTestConnector{store: claimStore, login: "alpha"},
			renewalStarted:     make(chan struct{}),
			allowRenewal:       make(chan struct{}),
		}
		cfg := normalizeConfig(claimTestConfig("alpha", "alpha"))
		cfg.Claiming.HeartbeatInterval = 5 * time.Millisecond
		manager := newHeartbeatManager(cfg, connectorBackend, nil, time.Now, nil)
		orchestrator := &Orchestrator{cfg: cfg, connector: connectorBackend, heartbeats: manager}
		state := newState(cfg)
		running := Running{Issue: cloneIssue(issue), StartedAt: now.Add(-time.Minute)}
		state.Running[issue.ID] = running
		state.Claimed[issue.ID] = Claimed{Issue: cloneIssue(issue), Owner: "alpha"}
		manager.upsert(heartbeatTarget{issueID: issue.ID, claimOwner: "alpha"})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		managerDone := make(chan struct{})
		go func() {
			defer close(managerDone)
			manager.Run(ctx)
		}()
		select {
		case <-connectorBackend.renewalStarted:
		case <-time.After(time.Second):
			cancel()
			<-managerDone
			t.Fatal("timed out waiting for claim heartbeat renewal")
		}

		completionDone := make(chan struct{})
		go func() {
			defer close(completionDone)
			orchestrator.completeTerminalRunning(t.Context(), &state, issue.ID, running, now, TokenTotals{}, now)
		}()
		synctest.Wait()
		completedBeforeRenewal := false
		select {
		case <-completionDone:
			completedBeforeRenewal = true
		default:
		}
		close(connectorBackend.allowRenewal)
		select {
		case <-completionDone:
		case <-t.Context().Done():
			t.Fatal("timed out waiting for terminal completion")
		}
		cancel()
		<-managerDone

		if completedBeforeRenewal {
			t.Fatal("terminal completion returned before the in-flight heartbeat finished")
		}
		if got := claimStore.issue(issue.ID).Fields["Detent Lease"]; got == "" {
			t.Fatal("terminal completion cleared the tracker lease instead of leaving it to expire")
		}
		manager.mu.Lock()
		_, tracked := manager.targets[issue.ID]
		manager.mu.Unlock()
		if tracked {
			t.Fatalf("heartbeat target %q remains after terminal completion", issue.ID)
		}
	})
}

func TestHeartbeatManagerReportsProcessLivenessWhileRenewingActiveRun(t *testing.T) {
	identity := startHeartbeatWorkerProcess(t)
	exited := startHeartbeatWorkerProcess(t, true)

	tests := []struct {
		name        string
		identity    procgroup.Identity
		wantRenewed bool
		wantChecked bool
		wantAlive   bool
	}{
		{name: "startup before process identity", wantRenewed: true},
		{name: "matching live process", identity: identity, wantRenewed: true, wantChecked: true, wantAlive: true},
		{name: "reused pid identity", identity: procgroup.Identity{PID: identity.PID, GroupID: identity.GroupID, StartedAt: identity.StartedAt.Add(time.Second)}, wantRenewed: true, wantChecked: true},
		{name: "normally exited provider", identity: exited, wantRenewed: true, wantChecked: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attempts := &recordingWorkAttemptStore{}
			cfg := normalizeConfig(Config{Claiming: ClaimingConfig{LeaseTTL: time.Minute, HeartbeatInterval: 5 * time.Millisecond}})
			now := time.Now()
			manager := newHeartbeatManager(cfg, nil, attempts, func() time.Time { return now }, nil)
			manager.upsert(heartbeatTarget{
				issueID:              tt.name,
				workAttemptHeartbeat: store.WorkAttemptHeartbeat{AttemptID: 1433},
				workerProcess:        tt.identity,
			})
			due := manager.due(now.Add(cfg.Claiming.HeartbeatInterval))
			if len(due) != 1 {
				t.Fatalf("due heartbeat count = %d, want 1", len(due))
			}
			manager.execute(t.Context(), due[0])
			result := <-manager.results

			if result.workAttemptRenewed != tt.wantRenewed || result.workerChecked != tt.wantChecked || result.workerAlive != tt.wantAlive {
				t.Fatalf("heartbeat result = %#v, want renewed=%v checked=%v alive=%v", result, tt.wantRenewed, tt.wantChecked, tt.wantAlive)
			}
			if tt.wantChecked && manager.protects(tt.name) != tt.wantAlive {
				t.Fatal("claim renewal changed provider process liveness")
			}
			if got := len(attempts.heartbeats); got != boolCount(tt.wantRenewed) {
				t.Fatalf("durable heartbeat count = %d, want %d", got, boolCount(tt.wantRenewed))
			}
		})
	}
}

func TestHeartbeatWorkerProcessHelper(t *testing.T) {
	if os.Getenv("DETENT_HEARTBEAT_PROCESS_HELPER") != "1" {
		return
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestWorkHeartbeatInterval(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want time.Duration
	}{
		{name: "configured interval", cfg: Config{Claiming: ClaimingConfig{LeaseTTL: 10 * time.Minute, HeartbeatInterval: time.Minute}}, want: time.Minute},
		{name: "lease midpoint clamped", cfg: Config{Claiming: ClaimingConfig{LeaseTTL: time.Minute}}, want: 20 * time.Second},
		{name: "default lease", want: defaultWorkAttemptLeaseTTL / 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := workHeartbeatInterval(tt.cfg); got != tt.want {
				t.Fatalf("workHeartbeatInterval() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestClaimableChecksLocalWorkerLivenessBeforeReclaim(t *testing.T) {
	now := time.Now().UTC()
	issue := claimTestIssue("issue-reclaim-guard")
	issue.AssigneeID = "beta"
	issue.Assignees = []string{"beta"}
	issue.Fields["Detent Lease"] = formatClaimTime(now.Add(-2 * time.Minute))
	cfg := normalizeConfig(claimTestConfig("alpha", "alpha"))

	tests := []struct {
		name        string
		workerAlive bool
		want        bool
	}{
		{name: "matching live worker blocks reclaim", workerAlive: true},
		{name: "dead worker permits reclaim", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := newHeartbeatManager(cfg, nil, nil, time.Now, nil)
			manager.upsert(heartbeatTarget{issueID: issue.ID, workAttemptHeartbeat: store.WorkAttemptHeartbeat{AttemptID: 1433}})
			manager.mu.Lock()
			target := manager.targets[issue.ID]
			target.workerChecked = true
			target.workerAlive = tt.workerAlive
			manager.targets[issue.ID] = target
			manager.mu.Unlock()
			orchestrator := &Orchestrator{cfg: cfg, heartbeats: manager}

			if got := orchestrator.claimable(t.Context(), issue, "alpha", now); got != tt.want {
				t.Fatalf("claimable() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestClaimableChecksPersistedProcessIdentityBeforeReclaim(t *testing.T) {
	now := time.Now().UTC()
	identity := startHeartbeatWorkerProcess(t)
	issue := claimTestIssue("issue-persisted-reclaim-guard")
	issue.AssigneeID = "beta"
	issue.Assignees = []string{"beta"}
	issue.Fields["Detent Lease"] = formatClaimTime(now.Add(-2 * time.Minute))
	cfg := normalizeConfig(claimTestConfig("alpha", "alpha"))

	tests := []struct {
		name     string
		identity procgroup.Identity
		want     bool
	}{
		{name: "matching persisted identity blocks reclaim", identity: identity},
		{name: "stale persisted identity permits reclaim", identity: procgroup.Identity{PID: identity.PID, GroupID: identity.GroupID, StartedAt: identity.StartedAt.Add(time.Second)}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attempts := &heartbeatProcessStore{
				recordingWorkAttemptStore: &recordingWorkAttemptStore{},
				processes: []store.WorkerProcess{{
					SessionID:  1433,
					IssueID:    issue.ID,
					Identifier: issue.Identifier,
					WorkerProcessIdentity: store.WorkerProcessIdentity{
						PID:       tt.identity.PID,
						GroupID:   tt.identity.GroupID,
						StartedAt: tt.identity.StartedAt,
					},
				}},
			}
			orchestrator := &Orchestrator{cfg: cfg, workAttempts: attempts}
			if got := orchestrator.claimable(t.Context(), issue, "alpha", now); got != tt.want {
				t.Fatalf("claimable() = %v, want %v", got, tt.want)
			}
		})
	}
}

func runHeartbeatManagerOnce(t *testing.T, manager *heartbeatManager, target heartbeatTarget) heartbeatResult {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		manager.Run(ctx)
	}()
	manager.upsert(target)
	select {
	case result := <-manager.results:
		manager.remove(target.issueID)
		cancel()
		<-done
		return result
	case <-time.After(time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for dedicated heartbeat")
		return heartbeatResult{}
	}
}

func boolCount(value bool) int {
	if value {
		return 1
	}
	return 0
}

func startHeartbeatWorkerProcess(t *testing.T, exitNormally ...bool) procgroup.Identity {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestHeartbeatWorkerProcessHelper$")
	cmd.Env = append(os.Environ(), "DETENT_HEARTBEAT_PROCESS_HELPER=1")
	procgroup.Configure(t.Context(), cmd)
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	identity, err := procgroup.Inspect(cmd)
	if err != nil {
		_ = procgroup.TerminateTree(cmd, procgroup.GroupID(cmd))
		_ = cmd.Wait()
		t.Fatalf("Inspect() error = %v", err)
	}
	if len(exitNormally) > 0 && exitNormally[0] {
		if err := input.Close(); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatalf("normal provider exit: %v", err)
		}
	} else {
		t.Cleanup(func() {
			_ = input.Close()
			_ = procgroup.TerminateTree(cmd, identity.GroupID)
			_ = cmd.Wait()
		})
	}
	return identity
}

type terminalHeartbeatConnector struct {
	claimTestConnector
	renewalStarted chan struct{}
	allowRenewal   chan struct{}
	renewalOnce    sync.Once
}

func (c *terminalHeartbeatConnector) CompareAndRenewClaimLease(ctx context.Context, observed connector.Issue, ownerField, leaseField string, renewedAt, expiresAt time.Time) (bool, error) {
	c.renewalOnce.Do(func() {
		close(c.renewalStarted)
	})
	select {
	case <-c.allowRenewal:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	return c.claimTestConnector.CompareAndRenewClaimLease(ctx, observed, ownerField, leaseField, renewedAt, expiresAt)
}

type heartbeatProcessStore struct {
	*recordingWorkAttemptStore
	processes []store.WorkerProcess
}

func (s *heartbeatProcessStore) ListActiveWorkerProcesses(context.Context) ([]store.WorkerProcess, error) {
	return append([]store.WorkerProcess(nil), s.processes...), nil
}
